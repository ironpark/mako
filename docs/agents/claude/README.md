# Claude Code (`claude`) 통합 상세

`internal/agent/claude` 드라이버는 Mako에서 가장 풍부한 네이티브 계약을 구현합니다. **`--plugin-dir`로 주입되는 내장 `mako-live` Mod(`MAKO_LIVE_SOCKET`)**, **`--settings` JSON 병합 훅 & 상태줄**, **`PermissionRequest` 훅 기반 다중 승인 옵션(`ApprovalOptions`) 및 질문 직접 응답(`HookAnswers`)**, **Sidechain 서브에이전트 및 `BackgroundTasks` 파싱**까지 전 영역을 지원합니다.

상위 공통 설계는 [공통 인터페이스 설계 문서](../README.md)를 참고하세요.

---

## 1. 통합 아키텍처 개요

```mermaid
flowchart TB
    subgraph Daemon["Mako Daemon"]
        HK["hooks.sock (serveHook / approvals)"]
        LS["live.sock (HTTP over Unix Socket)"]
        LH["liveHub"]
        MCP["HTTP Loopback MCP Server"]
        TR["transcript Watcher"]
    end

    subgraph Claude["Claude Code Process (PTY)"]
        MOD["mako-live Mod (--plugin-dir)"]
        CH["Hooks & StatusLine (--settings JSON)"]
        CMCP["MCP Client (--mcp-config=<runDir>/mcp-<id>.json)"]
    end

    subgraph Disk["$CLAUDE_CONFIG_DIR (~/.claude)"]
        LOG["projects/<proj>/<id>.jsonl"]
        SUB["projects/<proj>/<id>/subagents/agent-*.jsonl + .meta.json"]
        CAT["cache/model-catalog/*-cc.json"]
    end

    MOD -->|"POST /live (turn.step 60ms 배치)"| LS
    LS --> LH
    MOD <-->|"POST /poll (20s 롱폴링: 메시지 + 요청) & /messages/ack, /reply"| LS
    MOD -->|"POST /state (권한 모드, 턴 상태)"| LS
    MOD <-->|"POST /mako/status (/mako 커맨드 & 상태바)"| LS
    CH -->|"SessionStart..Stop + PermissionRequest(장기대기)"| HK
    CH -->|"statusLine JSON"| HK
    CMCP <-->|"Streamable HTTP + Bearer Token"| MCP
    Claude --> LOG
    Claude --> SUB
    TR --> LOG
    TR --> SUB
```

---

## 2. 구현된 Capability 요약

| 인터페이스 | 구현 파일 | 핵심 동작 |
| --- | --- | --- |
| `Driver`, `Launcher`, `Prompter`, `DirTaker`, `ModelFlag`, `EffortFlag` | `claude.go` (`agent.Flags`) | `--session-id` 선점(Pin), `--resume`/`-r`, `--add-dir=`, `--model`, `--effort` |
| `YoloFlag`, `OneShot` | `oneshot.go` | `--dangerously-skip-permissions`, `--print --no-session-persistence --permission-prompts none` |
| `Servers` | `claude.go` | `<runDir>/mcp-<session>.json` 생성 + `--mcp-config=<path>` (종료 시 삭제) |
| `LiveReplies` | `live.go`, `mod/*`, `daemon/live.go`, `daemon/live_mod.go` | 내장 `mako-live` Mod 추출·검증(`plugin validate`)·주입(`--plugin-dir`), Mod와의 양방향 링크 |
| `Hooks`, `StatusLine` | `hooks.go` | `--settings` 기존 JSON 병합, 13개 훅 이벤트, 컨텍스트/쿼터 수집 + 사용자 statusLine 포워딩 |
| `InterruptHooks` | `hooks.go`, `probe.go` | v2.1.335 이상에서만 `Interrupt` 훅 등록 |
| `ApprovalOptions` | `approvals.go` | `permission_suggestions` (`setMode`/`addRules`) & `ExitPlanMode` 모드 승인 |
| `HookAnswers` | `answers.go` | `AskUserQuestion`을 `PermissionRequest` 훅의 `updatedInput.answers`로 직접 응답 |
| `Logs`, `Tools` | `log.go`, `tools.go`, `tags.go`, `logcommands.go` | 프로젝트 JSONL 디코딩(UUID 중복 제거, `pluginPrompt` 언래핑), 도구 정규화 |
| `SubAgents`, `SubAgentLogs` | `subagents.go`, `log.go` | `subagents/agent-*.meta.json` + `.jsonl` (`sidechain: true` 전용 디코더) |
| `BackgroundTasks` | `tasks.go` | `Bash(run_in_background)` → `backgroundTaskId`/`.output` → `<task-notification>`/`TaskStop` |
| `Screen`, `Recaller`, `Modes`, `Models` | `screen.go`, `recall.go`, `controls.go` | TUI 상태 감지, `Ctrl+O`/에이전트 리스트 복귀, `shift+tab` 모드, Mod 또는 `/model`+`ConfirmKeys` |
| `ModelCatalog`, `Commands` | `catalog.go`, `commands.go` | `cache/model-catalog/*-cc.json` 읽기, Mod의 `$.command.list()`, 없으면 내장·사용자·프로젝트·활성 플러그인 커맨드/스킬 스캔 |

---

## 3. 내장 `mako-live` Mod & `MAKO_LIVE_SOCKET` 양방향 연동

`internal/agent/claude/mod/`에는 TypeScript 기반 Claude Code 플러그인(`mako-live`)이 `//go:embed all:mod`로 바이너리에 내장되어 있습니다.

### 3.1 추출, 버전 프로빙 및 인증 (`live.go`, `daemon/live.go`)
1. `LiveMod(runDir)`가 `<runDir>/mako-live/`에 `.claude-plugin/plugin.json`, `hooks/hooks.json`, `hooks/register.ts`, `types/index.d.ts`(Mod가 `$.state`에 두는 값의 선언)를 추출합니다(동일 내용이면 건너뛰어 실행 중 세션 보호). 데몬은 시작할 때도 추출합니다. 내용이 바뀌면 이전 데몬부터 살아 있는 세션의 Claude Code가 Mod를 핫 리로드해 새 프로토콜로 붙습니다.
2. `LiveCheck(folder)`가 `claude plugin validate <folder>` 출력에 `"turn.step"`이 포함되는지 1회 프로빙(캐시)합니다. Mod를 지원하지 않는 구버전 Claude Code에서는 자동으로 건너뜁니다.
3. 지원 시 `WithLive`가 `--plugin-dir <folder>`를 추가하고, 데몬은 다음 환경변수를 주입합니다:
   - `MAKO_LIVE_SOCKET`: `<runDir>/live.sock`
   - `MAKO_LIVE_TOKEN`: 데몬 랜덤 32바이트 시크릿으로 생성한 `HMAC-SHA256(sessionID)` — 타 세션 위조 차단

### 3.2 실시간 응답 스트리밍 (`POST /live`)
- `register.ts`는 `turn.step` async generator 훅을 감싸 모델이 생성하는 청크를 관찰하면서 그대로 `yield`합니다:
  - `text` → `{k: "text", i, t}`
  - `thinking` → 블록당 최초 1회 `{k: "thinking", i}` (사고 본문은 유출하지 않고 진행 표시만 전송)
  - `tool` → `{k: "tool", i, n}`
  - `input` → `{k: "input", i, t}` (데몬은 블록당 최대 2KiB `liveArgs`만 유지)
- `BATCH_MS = 60ms` 간격으로 직렬 큐를 통해 `http://mako/live` (`socketPath: MAKO_LIVE_SOCKET`)로 전송하고, `finally`에서 `end: true`를 보냅니다.
- `e.agentId`를 함께 전달하므로 **메인 대화뿐 아니라 실행 중인 서브에이전트의 실시간 스트리밍**도 Chat UI에서 볼 수 있습니다.
- `liveHub.look()`은 대상 JSONL 로그 파일 크기가 증가하는 순간 이미 기록된 블록을 제거해 중복 표시를 없앱니다.

### 3.3 링크: 롱폴링 하나로 받는 메시지와 요청 (`register.ts`, `daemon/live_mod.go`)

Mod는 `session.start`부터 `POST /poll` 하나만 롱폴링합니다. 응답에는 다른 에이전트의 메시지와 데몬의 요청이 함께 실립니다.

```mermaid
sequenceDiagram
    participant Mod as mako-live Mod
    participant D as Daemon (live.sock)
    participant CC as Claude Code Runtime

    loop session.start부터 (404/403이면 중단)
        Mod->>D: POST /poll {session, token, after_message, after_request, mode, mode_at, turn, turn_at, wait_seconds: 20}
        Note over D: addCLIWaiter + markModActive(3s)로 PTY 타이핑 억제
        D-->>Mod: {child_status, message: {last_id, prompt, summary}, requests: [{id, kind, …}]}
        par 메시지 (엄격한 FIFO 큐)
            Mod->>CC: $.prompt.submit({text: prompt})
            Mod->>D: POST /messages/ack {ack_through: last_id}
        and 요청 (서로 기다리지 않음)
            Mod->>CC: $.model.fork / $.config.set / $.command.run / $.command.list
            Mod->>D: POST /reply {id, text | reason | type | commands}
        end
    end
```

| 요청 `kind` | Mod가 하는 일 | 용도 |
| --- | --- | --- |
| `fork` | `$.model.fork({ prompt })` | 사이드 질문 (3.5) |
| `set` | `$.config.set` 또는 `$.command.run` | 모델, effort, fast 모드 (6장) |
| `commands` | `$.command.list()` | 컴포저의 슬래시 커맨드 목록 (6장) |

- **순서와 확인**: 메시지와 요청은 각각 증가하는 ID를 갖고, 폴마다 마지막으로 받은 ID(커서)를 보냅니다. 데몬은 메시지는 `/messages/ack`까지, 요청은 `/reply`가 오거나 묻는 쪽이 포기할 때까지 보관합니다. 그래서 끊긴 폴이 놓친 것은 다음 폴이 가져오고, 같은 Mod에 두 번 전달되지 않습니다. 요청 ID는 시각에서 시작하므로 데몬이 재시작해도 커서보다 작아지지 않습니다.
- **재연결**: 데몬이 시작 중이거나(503) 닿지 않으면 2초 뒤 다시 폴링합니다. `/clear`는 `session.end`만 일으키고 `session.start`를 일으키지 않으므로, 링크는 `session.end`에서 멈추지 않습니다.
- **Mod 리로드**: 새로 로드된 Mod는 요청 커서 없이 시작해 끝나지 않은 요청을 다시 받습니다. 요청은 두 번 해도 되는 것만 둡니다. 반면 제출해 둔 메시지는 이전 Mod가 사라져도 Claude Code가 실행하므로, 제출 직전의 메시지 ID를 `$.state`(`mako-live.handedOver`)에 적어 두고 새 Mod가 이를 확인 처리해 중복 전달을 막습니다.
- **미응답**: 요청은 Mod가 3초 안에 가져가지 않으면 아무 일도 하지 않은 것으로 보고 다른 방법으로 처리합니다. 가져간 뒤 링크가 끊기면(마지막 폴이 끝나고 3초) 오류입니다.
- **인증**: 모든 `POST`는 `liveRequest` 하나를 거쳐 세션과 토큰을 확인합니다. 요청과 응답은 토큰이 증명한 세션의 큐에만 닿습니다.
- **중단된 제출**: 사용자가 세션을 중단해 제출이 거절되면 큐의 맨 앞에 두고 확인을 미뤘다가 다음 `turn.complete`에서 다시 제출합니다.
- **내장 `/mako` 커맨드 & 상태바**: `session.start` 시 `$.command.register({name: "mako"})`를 등록해 `/mako` 입력 시 `POST /mako/status`로 프로젝트 에이전트 목록과 대기 메시지 요약을 표시하고, 실행 중인 자식 세션 요약을 `$.ui.status(...)`에 반영합니다.

### 3.4 세션 상태 (`POST /state`)

Mod는 권한 모드와 메인 턴의 상태를 바뀔 때마다 순서대로 보내고, 매 폴에도 전체를 싣습니다. 각 값에는 그렇게 된 시각(마이크로초)이 붙어, 늦게 도착한 옛 값은 무시됩니다.

- **권한 모드**: 엔진의 `$.state` 값(`engine.mode`)을 읽고 `state.set` 이벤트로 변화를 듣습니다. 링크가 살아 있는 동안 이 값이 화면과 트랜스크립트에서 읽은 모드보다 우선합니다(`session.ReportMode`). 링크가 끊기면(`ForgetMode`) 다시 화면을 읽습니다. 엔진 모드를 내놓지 않는 구버전(v2.1.310에서 확인)에서도 화면을 읽습니다.
- **턴**: `running`, `aborted`, `ended`. 중단된 턴은 `Stop` 훅이 없으므로 `aborted`에서 바로 `Idle`이 되고, 턴 도중 대기시킨 프롬프트는 시작할 때 훅이 없으므로 `running`에서 `Working`이 됩니다. 정상 종료는 `Stop` 훅이 알립니다.

### 3.5 사이드 질문 (`fork` 요청 — `register.ts`, `daemon/side_fork.go`)

Mako의 사이드 질문은 Mod가 연결되어 있으면 터미널을 거치지 않고 답합니다. PTY에 `/btw`를 붙여넣고 오버레이를 화면에서 읽는 방식과 달리, 프롬프트에 무엇이 떠 있든(다이얼로그, 미전송 텍스트, 다른 뷰) 물을 수 있고 답변을 원문 그대로 받습니다.

- **Mod**: `$.model.fork({ prompt })`로 세션 자신의 대화 위에서 한 번 답하게 합니다(도구 없음, 대화에 남지 않음, 프롬프트 캐시 사용 — `/btw`가 하는 일). 답이 비면(`empty-reply`) 한 번 더 묻습니다.
- **데몬**: `askSideQuestion`이 Codex app-server 다음, PTY 네이티브 경로 앞에서 이 경로를 씁니다(`mode: "fork"`). Mod가 요청을 가져가지 않거나 `reason`을 돌려주면(`nothing-to-fork`: 첫 턴이 끝나기 전과 `/clear` 직후, `api-error`, `aborted`) 기존 경로(PTY `/btw` → 트랜스크립트 폴백)로 내려갑니다.
- **프롬프트** (`sideForkPrompt`): 질문이 진행 중인 작업의 일부가 아니며 도구를 부르지 말라고 못박습니다. 턴 도중의 fork는 그 턴의 마지막 스텝에서 끝나므로, 이 지시가 없으면 모델이 작업을 이어가려다 도구를 부르고 답이 비게 됩니다. 이전 사이드 문답(`history`)은 프롬프트에 그대로 넣습니다.
- **한계**: fork는 메인 스레드가 마지막으로 보낸 요청까지만 봅니다. 턴 도중에 물으면 그 뒤에 일어난 일(실행 중인 도구 호출 등)은 답에 반영되지 않습니다.

---

## 4. 훅(`--settings`), 승인 옵션, 질문 응답 및 상태줄

### 4.1 `--settings` 병합 훅 (`hooks.go`)
- 명령어에 이미 `--settings`가 있으면(인라인 JSON 또는 파일 경로, `~/` 확장 지원) 기존 `hooks` 매처 배열을 유지한 채 Mako 핸들러를 추가하고, `statusLine`이 없을 때만 Mako 상태줄을 설정합니다. 읽을 수 없는 `--settings`이면 안전하게 `false`를 반환해 건드리지 않습니다.
- **훅 이벤트 (13개 + `Interrupt`)**:
  - `SessionStart`, `UserPromptSubmit`, `PostToolUse`, `PermissionRequest`(`ApprovalTimeout = 24h`), `PreCompact`, `Stop`, `SessionEnd`
  - `PostToolUseFailure` → `agent.ToolDone` (실패한 도구는 `PostToolUse`를 일으키지 않음)
  - `PostCompact`: `trigger: auto` → `agent.ToolDone`(턴이 계속됨), `manual` → `agent.Idle`. 압축은 턴 도중에도 `SessionStart(source: compact)`를 일으키므로 이 `SessionStart`는 무시합니다.
  - `Interrupt` → `agent.Interrupted`: `Esc`나 거절로 턴이 끊긴 즉시 `Idle`. 대기시킨 프롬프트의 턴이 이미 시작했으면(3.4) 무시합니다. v2.1.335에서 생긴 이벤트이고, 이를 모르는 버전은 시작할 때 "Settings Warning" 다이얼로그에서 멈추므로 버전을 확인한 뒤에만(`ProbeInterruptHook`) 등록합니다. 그 밖의 버전에서는 화면이 멈춘 것을 보고 판단합니다.
  - `SubagentStart` / `SubagentStop` (`agent_id != ""` → `ChildStarted`/`ChildStopped`)
  - `Notification`: `idle_prompt` → `agent.Idle`; `permission_prompt` / `elicitation_dialog` → `agent.Waiting`
  - `StopFailure` → `agent.Idle`

### 4.2 다중 승인 옵션 (`ApprovalOptions` — `approvals.go`)
`PermissionRequest` 훅은 단순 1회 허용/거절을 넘어 Claude Code의 `permission_suggestions`와 `ExitPlanMode`를 Mako UI의 선택지로 노출합니다:
- **일반 도구 권한**: `permission_suggestions` 배열에서 `type == "setMode"` 또는 `type == "addRules" && behavior == "allow"` 항목을 `protocol.ApprovalOption`으로 변환하고, 사용자가 선택한 인덱스의 원본 JSON을 `updatedPermissions`에 담아 반환합니다.
- **플랜 승인 (`ExitPlanMode`)**:
  - 선택지로 `auto`, `acceptEdits`, `default` 모드를 제공합니다.
  - 승인 시 `updatedInput`(원본 입력 유지) + `updatedPermissions: [{"type":"setMode","mode":<선택모드>,"destination":"session"}]`을 반환합니다.
  - 거절 시 사용자가 별도 사유를 적지 않으면 `DenyMessage`가 `"The user has not approved the plan yet; keep planning."`을 전달해 에이전트가 작업을 중단하지 않고 계속 계획을 수정하도록 유도합니다.

### 4.3 질문 직접 응답 (`HookAnswers` — `answers.go`)
- `AskUserQuestion` 도구 호출 시 `PermissionRequest` 훅이 잡히면, Mako UI에서 사용자가 고른 옵션과 자유 입력 텍스트를 `", "`로 결합해 `updatedInput.answers[question]` 맵으로 채운 뒤 `behavior: "allow"`로 반환합니다.
- PTY 키 입력 없이 100% 구조화된 JSON으로 응답하므로 터미널 화면 상태나 포커스에 영향을 받지 않습니다.

### 4.4 상태줄 (`StatusLine` — `hooks.go`)
- `Status(input)`은 `context_window.context_window_size`와 `rate_limits` (`five_hour`, `seven_day`의 `used_percentage`, `resets_at`)를 추출합니다.
- `UserStatusLine(input)`은 Claude Code의 설정 우선순위대로 `<project>/.claude/settings.local.json` → `<project>/.claude/settings.json` → `$CLAUDE_CONFIG_DIR/settings.json`을 조회해 사용자의 기존 `statusLine` 명령을 찾아 포워딩합니다.

---

## 5. 트랜스크립트, Sidechain 서브에이전트, 백그라운드 태스크

### 5.1 메인 로그 디코딩 (`log.go`, `tools.go`, `tags.go`)
- **경로**: `$CLAUDE_CONFIG_DIR/projects/<project>/<id>.jsonl` (기본 `~/.claude`, `LogName = "<id>.jsonl"`).
- **대화 ID 선점 (`Pin`)**: 신규 세션 시작 시 Mako가 UUID를 생성해 `--session-id <uuid>`로 고정하므로 첫 턴이 쓰이기 전에도 대화 ID가 확정됩니다.
- **중복 및 특수 레코드 처리**:
  - 재개 시 복사되는 중복 레코드는 `uuid` 기반 `agent.Seen`으로 1회만 디코딩합니다.
  - `isSidechain`, `isMeta` 레코드는 메인 대화에서 제외하고, `isCompactSummary`는 `agent.Summary`로 변환합니다.
  - `mako-live` Mod 등이 `$.prompt.submit`으로 보낸 메시지는 `pluginPrompt.text`가 있으면 `"The <name> plugin sent a message: ..."` 래퍼를 벗겨 깔끔하게 표시합니다.
  - `/compact` 직후 중복 기록되는 슬래시 커맨드(`retyped`)를 제거합니다.
- **토큰 집계 (`usage`)**: 멀티 레코드로 나뉘어 기록되는 동일 `message.id`의 사용량은 1회만 합산하며, `user` 레코드의 `permissionMode`와 메인 `assistant` 레코드의 `model`/`effort`를 추적합니다(`"<synthetic>"` 모델 무시).
- **도구 출력 정리**: `<system-reminder>...</system-reminder>` 태그를 제거하고 `Read` 결과의 `"  12→line"` 줄번호 접두사를 벗겨냅니다.

### 5.2 서브에이전트 스캔 (`SubAgents` + `SubAgentLogs` — `subagents.go`)
- **파일 구조**: `<session-log-without-ext>/subagents/agent-<id>.jsonl` 및 `agent-<id>.meta.json`.
- **호출 매칭**: 백그라운드 에이전트는 `meta.toolUseId`로, 포그라운드 에이전트는 자식 로그의 첫 사용자 프롬프트(`byPrompt`)로 부모의 `Agent`/`Task` 도구 호출과 매칭합니다.
- **성능 최적화**: 디렉터리/메타파일 mtime 캐싱, 완료된 서브에이전트는 `settledFor = 1m` 동안 파일 재조회를 생략, 로그 스캔 시 프롬프트를 확보한 뒤에는 `"tool_use"`가 없는 라인은 JSON 파싱 자체를 건너뜁니다.
- **`SubAgentLogs`**: 서브에이전트 로그의 모든 레코드는 `isSidechain: true`이므로 `NewAgentDecoder()`가 `sidechain: true` 모드로 전용 디코딩합니다.

### 5.3 백그라운드 태스크 추적 (`BackgroundTasks` — `tasks.go`)
- 빠른 사전 필터(`run_in_background`, `backgroundTaskId`, `<task-notification>`, `"TaskStop"`, `"KillShell"`)에 걸리는 라인만 파싱합니다.
- `Bash` 도구에 `run_in_background: true` → `TaskCalled`
- `toolUseResult.backgroundTaskId` 및 `written to: <path>.output` → `TaskStarted`
- `<task-notification>` (`user` 메시지, `queue-operation` `enqueue`, 또는 `attachment` `queued_command`) 및 `TaskStop`/`KillShell` 호출 → `TaskEnded` (종료 코드 추출)

---

## 6. MCP, 화면 제어(`Modes`/`Models`/`Recaller`), 카탈로그, OneShot

- **MCP 서버 (`claude.go`)**: `<runDir>/mcp-<session>.json` (`0600`)에 HTTP(`type: "http"`, `Authorization: Bearer ...`) 또는 stdio 서버를 기록하고 `--mcp-config=<path>` (`=` 형식으로 가변 인자 흡수 방지)로 전달합니다. 세션 종료 시 파일을 삭제합니다.
- **화면 감지 & `Recaller` (`screen.go`, `recall.go`)**:
  - 타이틀 점자/반원 스피너(`Working`), `✳ `(`Idle`), 프롬프트 박스(`❯`), 각종 권한/폼/MCP elicitation 다이얼로그를 감지합니다.
  - `Ctrl+O` 상세 트랜스크립트 오버레이에서는 `Ctrl+O` (`\x0f`)로 복귀하고, 백그라운드 에이전트 뷰가 선택된 상태에서는 `Esc`(에이전트 중단 위험) 대신 하단 에이전트 목록을 `↓`/`↑`/`Enter`로 탐색해 `main`으로 복귀합니다.
- **모드 & 모델 제어 (`controls.go`)**:
  - `Modes`: `default`, `acceptEdits`, `plan`, `auto`를 `Shift+Tab` (`\x1b[Z`)로 순환하며 Mod가 알리는 모드(3.4), 없으면 프롬프트 박스 하단 문구(`accept edits on`, `plan mode on`, `auto mode on` 등)로 현재 모드를 판독합니다. 다이얼로그에서 `Shift+Tab`은 승인이 될 수 있으므로, 화면에 프롬프트 박스가 보일 때만 누릅니다. 모드를 직접 설정하는 Mod API는 없습니다.
  - `Models`: Mod가 연결되어 있으면 `set` 요청으로 바꾸고 결과나 거절 사유를 `Configure`에 돌려줍니다. 모델은 `$.config.set`으로 턴 도중에도 즉시, 대화에 흔적 없이 바뀝니다. effort와 fast에는 해당 설정 행이 없고 `$.command.run`은 유휴 상태까지 기다리므로, 유휴일 때만 `$.command.run`을 쓰고 턴 도중에는 즉시 적용되는 커맨드 입력으로 넘깁니다(프롬프트에 미전송 텍스트가 있으면 함께 전송되지 않도록 오류). `/model`, `/effort`처럼 새 세션의 기본값도 바뀝니다.
  - Mod가 없거나 요청을 가져가지 않으면 `/model <m>`, `/effort <e>`를 입력하며, 캐시된 모델 전환 시 나타나는 `"Switch model?"` 확인 다이얼로그를 `ConfirmKeys`가 감지해 `"Yes"` 옵션으로 커서를 옮기고 `Enter`를 누릅니다.
- **모델 카탈로그 & 커맨드 (`catalog.go`, `commands.go`)**:
  - `$CLAUDE_CONFIG_DIR/cache/model-catalog/*-cc.json` 중 최신 파일에서 모델/effort/overflow 섹션을 읽고, 없으면 기본 별칭(`fable`, `opus`, `sonnet`, `haiku`)으로 폴백합니다.
  - Mod가 연결되어 있으면 `$.command.list()`가 커맨드 목록이 됩니다(플러그인과 MCP 서버의 커맨드 포함, `_`로 시작하는 내부 커맨드 제외). 인자 힌트와 사용자/프로젝트 구분은 Mod가 알려주지 않으므로 아래 스캔에서 채웁니다.
  - 1.5초 안에 답이 없으면 스캔을 씁니다: 내장 커맨드 + 사용자/프로젝트의 `commands/` 및 `skills/` + `installed_plugins.json` 중 `settings.json`/`settings.local.json`에서 활성화된 플러그인의 커맨드/스킬(`<plugin>:<name>`)을 모두 수집합니다.
- **중단은 `Esc` 키 유지**: `$.turn.abort`는 실행 중인 도구를 죽이지 않고 백그라운드로 넘기며, 트랜스크립트에 `[Request interrupted by user]`를 남기지 않습니다. `Esc`는 도구를 끝내고 기록도 남기므로 Stop 버튼은 `Esc`를 보냅니다.
- **OneShot (`oneshot.go`)**: `--print --no-session-persistence [--permission-prompts none] --output-format text|json [--json-schema <schema>]`로 프롬프트를 stdin 전달하고 `structured_output` → `result` 순으로 결과를 추출합니다.
