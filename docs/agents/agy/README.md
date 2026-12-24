# Antigravity CLI (`agy`) 통합 상세

`internal/agent/agy` 드라이버는 Antigravity CLI(`agy`)를 Mako에 통합합니다. `agy`는 설정을 전역 파일(`~/.gemini/config/*`)에서 읽고 대화별 폴더(`~/.gemini/antigravity-cli/brain/<id>`)에 로그를 저장하며, Mako는 **훅 응답을 통한 턴 중 메시지 전달**, **전역 `hooks.json` + 서브에이전트 필터링**, **인라인 `--settings` 상태줄 이중 활용**, **PTY 화면 기반 실시간 스트리밍(`ScreenLive*`)** 을 조합해 깊은 통합을 제공합니다.

상위 공통 설계는 [공통 인터페이스 설계 문서](../README.md)를 참고하세요.

---

## 1. 통합 아키텍처 개요

```mermaid
flowchart TB
    subgraph Daemon["Mako Daemon"]
        SS["startSessionAs / mcp.go"]
        HK["hooks.sock (serveHook)"]
        DLV["agent_delivery.go / agent_offer.go"]
        SLP["screenLivePoller (live_screen.go)"]
        LH["liveHub"]
    end

    subgraph Home["~/.gemini (또는 ~/.mako/home/agy/.gemini)"]
        HJ["config/hooks.json (mako-<hash>)"]
        MJ["config/mcp_config.json (mcpServers.mako)"]
        BR["antigravity-cli/brain/<id>/.system_generated/"]
    end

    subgraph Agy["Antigravity CLI (agy)"]
        PTY["agy PTY TUI (--settings statusLine, queuedMessages)"]
    end

    SS -->|"병합"| HJ
    SS -->|"병합 + Env 토큰"| MJ
    PTY -->|"SessionStart/PreInvocation/PreToolUse/PostToolUse/Stop"| HK
    HK -->|"PreToolUse 판정, PreInvocation/Stop 메시지"| PTY
    PTY -->|"statusLine JSON (토큰 + 상태)"| HK
    PTY -->|"PTY Screen"| SLP
    BR -->|"transcript_full.jsonl / subagents/*.json"| SLP
    SLP --> LH
    DLV -->|"작업 중: 훅 응답"| HK
    DLV -->|"대기 중: 프롬프트 타이핑"| PTY
    BR -->|"수신 확인"| DLV
```

---

## 2. 구현된 Capability 요약

| 인터페이스 | 구현 파일 | 핵심 동작 |
| --- | --- | --- |
| `Driver`, `Launcher`, `Prompter`, `DirTaker`, `ModelFlag`, `EffortFlag` | `agy.go` (`agent.Flags`) | `--prompt-interactive`, `--conversation`/`--resume`/`-r` 재개, `--add-dir`, `--model`, `--effort` |
| `ModelEffortNormalizer`, `ModelCatalog` | `catalog.go` | `agy models` 파싱(5분 캐시), 변형 ID(`*-high`)와 `--effort` 충돌 정규화 |
| `YoloFlag`, `OneShot` | `oneshot.go` | `--dangerously-skip-permissions`, `--print --output-format json --json-schema` |
| `TurnInbox` | `inbox.go`, `daemon/agent_offer.go` | `PreInvocation`/`Stop` 훅 응답으로 턴 중 메시지 전달, 대화 로그로 수신 확인 |
| `FollowUpKeys`, `QueueSteer` | `followup.go`, `keymap.go` | `queuedMessages` 설정과 `prompt.submit_alternate`(`Alt+M`)로 조향/대기 선택 |
| `LegacyCleaner` | `legacy.go` | 이전 릴리스가 설치한 `mako-bridge` 사이드카 정리 |
| `Hooks`, `PreToolHooks`, `SubAgentHooks` | `hooks.go` | `~/.gemini/config/hooks.json` 병합, 정책 판정, 3중 서브에이전트 훅 하이재킹 방지 |
| `StatusLine`, `StatusLineEvents` | `statusline.go` | `--settings` 인라인 statusLine 주입, 쿼터/토큰 + 실시간 대기/작업 상태 보강 |
| `Screen`, `ScreenLive`, `ScreenLiveBaseline`, `ScreenLiveTurn`, `ScreenLiveStatus`, `ScreenLiveActivity` | `screen.go`, `live.go` | PTY 화면에서 실시간 응답(불릿·유니코드 테두리/무테두리 GFM 테이블 변환)·기준선·턴 앵커·스피너 라벨·Swarm/Agent/백그라운드 Task 행 추출 |
| `Recaller` | `recall.go` | `/skills`·`/resume` 등 `Keyboard:` 모달/대체 화면 오버레이에서 `Esc`로 프롬프트 복귀 |
| `KeyedAnswers` | `questions.go` | `ask_question` 다중 질문·복수 선택(`is_multi_select`)·`Write-in...` 폼 응답 키 시퀀스 입력 |
| `Modes`, `Models` | `controls.go` | `shift+tab` 실행 모드 순환(`auto`/`acceptEdits`/`plan`, 기본 모드 및 스택 `statusLine` 허용), `/model`·`/effort` |
| `Logs`, `Folders`, `Tools` | `log.go`, `tools.go` | `brain/<id>/.system_generated/logs/transcript_full.jsonl` + `history.jsonl`, `update_steps` → `ToolPlan` |
| `SubAgents` | `subagents.go` | `.system_generated/subagents/*.json` + `swarm/members.json` 기반 워커 추적 |
| `Servers` | `servers.go` | `~/.gemini/config/mcp_config.json` 병합 + 환경변수 세션 자격증명 |
| `Commands` | `commands.go` | 내장 슬래시 커맨드 + `~/.gemini/config/skills` + `.agents`/`.agent` 스킬 |

---

## 3. 메시지 전달과 후속 메시지

agy CLI는 사이드카를 시작하지 않고, `agentapi send-message`에 필요한 자격 증명도 에이전트가 실행한 셸 명령에만 주어집니다. 그래서 Mako는 작업 중인 agy에는 훅 응답으로, 프롬프트에서 대기 중인 agy에는 타이핑으로 메시지를 전달합니다.

### 3.1 훅 응답 (`TurnInbox`)

| 시점 | 훅 응답 | 대화 로그의 기록 |
| --- | --- | --- |
| 모델 호출 직전 (`PreInvocation`) | `{"injectSteps":[{"userMessage":"…"}]}` | `USER_INPUT` (`source: SYSTEM_SDK`) |
| 턴이 끝날 때 (`Stop`) | `{"decision":"continue","reason":"…"}` | `SYSTEM_MESSAGE` (`Stop hook blocked termination: …`) |

- 텍스트는 타이핑할 때와 같은 `agentPrompt` 형식(`[Mako message N from session …]`)이며, Chat도 같은 메시지 카드로 표시합니다.
- `Stop`은 `terminationReason`이 `NO_TOOL_CALL`이고 `continuationActive`가 아닐 때만 이어 갑니다. 취소되거나 오류로 끝난 턴은 이어 가지 않고, 한 턴은 최대 한 번만 이어지므로 끝없이 반복되지 않습니다.
- 두 훅의 명령에는 `--inject`가 붙습니다. `PreInvocation`은 데몬을 찾는 데 1초, 응답을 기다리는 데 1.5초(체크포인트를 만드는 턴의 첫 호출은 5초)까지만 쓰고, 데몬이 없거나 늦으면 아무것도 출력하지 않아 턴을 막지 않습니다.
- sandbox 세션도 같은 방식으로 받습니다. 세션 자신의 토큰으로 인증된 훅이 타이핑할 것과 같은 텍스트를 출력할 뿐, sandbox 밖에서 실행되는 것은 없습니다.

### 3.2 정확히 한 번 전달

```mermaid
stateDiagram-v2
    [*] --> pending
    pending --> offered: 훅 응답 (디스크에 먼저 기록)
    offered --> delivered: 로그에 메시지가 나타남
    offered --> pending: 메시지 없이 모델이 응답했거나 3초 넘게 프롬프트에 있음
    offered --> uncertain: 프롬프트에 10초 넘게 있지만 로그를 읽을 수 없음
    pending --> delivered: 프롬프트에 타이핑
```

- 훅이 응답을 출력한 것은 수신 증거가 아닙니다. agy는 늦거나 형식이 맞지 않는 응답을 버립니다. 그래서 응답 전에 제안(`messageOffer`: 마지막 메시지 ID, 텍스트 앞부분, 로그 위치)을 `agent-messages.json`에 기록하고, 그 위치부터 로그를 읽어 결과를 확인합니다. 데몬이 다시 시작돼도 이어서 확인합니다.
- 제안은 한 번에 하나만 열리고, 열려 있는 동안에는 타이핑도 다른 제안도 하지 않습니다. 타이핑한 메시지가 로그에 나타나기 전에도 제안하지 않으므로 순서가 바뀌지 않습니다.
- 받지 않은 메시지는 훅으로 다시 시도하지 않고 프롬프트에 타이핑합니다. `uncertain`은 다시 보내지 않고 사용자에게 알립니다.
- `mako-msg wait`가 실행 중이면 그쪽이 메시지를 가져가므로 훅 응답과 타이핑을 모두 보류합니다.

### 3.3 이전 릴리스 정리 (`CleanLegacy`)
이전 릴리스는 `mako-bridge` 사이드카를 설치했습니다. 데몬은 시작할 때 실제 홈과 격리 홈(`~/.mako/home/agy`)에서 Mako가 쓴 것으로 확인되는 `config/sidecars/mako-bridge/`와 `config.json`의 `sidecars["mako-bridge"]` 항목만 지웁니다. 다른 사이드카와 설정, 손상된 파일은 그대로 둡니다. 기본 설정 디렉터리가 아닌 데몬은 사용자의 홈을 건드리지 않습니다.

### 3.4 작업 중에 보낸 사용자 메시지 (`follow_up`)
- 실행할 때 Mako의 `follow_up` 설정에 맞춰 `--settings`에 `queuedMessages`를 넣습니다: `steer` → `send-immediately`(현재 단계 뒤에 전달), `queue` → `queue`(턴이 끝난 뒤 전달). 사용자가 `--settings`나 `settings.json`에 직접 정한 값이 있으면 그대로 둡니다.
- 한 메시지만 반대로 보낼 때(⌘Enter, `submit_mode`)는 `prompt.submit_alternate` 키를 씁니다. 기본값은 `Alt+M`이고 `keybindings.json`에서 바꾼 키를 따릅니다. `queue` 설정에서 이 키로 보내면 agy는 앞서 대기 중이던 메시지도 함께 보냅니다.

---

## 4. 훅(`hooks.json`)과 서브에이전트 하이재킹 방지

### 4.1 전역 `hooks.json` 병합 (`hooks.go`)
`agy`는 CLI 플래그로 훅을 받지 않고 전역 `~/.gemini/config/hooks.json`을 읽습니다.
- Mako는 훅 명령어의 SHA-256 앞 4바이트로 생성한 고유 키 `mako-<hex8>` 아래에 5개 이벤트를 병합하며, 사용자의 기존 항목과 BOM(UTF-8)을 보존합니다.
  - `SessionStart` → `agent.Started`
  - `PreInvocation` → `agent.Prompted`. `invocationNum`이 0인 호출이 턴의 시작이며, 이때 `lastUserInput`을 이벤트의 `Prompt`로 채워 세션 자동 이름과 턴 체크포인트에 씁니다. Mako가 전달한 메시지(`[Mako message …]` 등)는 사용자의 말이 아니므로 비워 둡니다.
  - `PreToolUse` (`matcher: "*"`) → 정책 판정 (4.3), `ask_question`이면 질문 대기 표시 (4.5)
  - `PostToolUse` (`matcher: "*"`) → `agent.ToolDone`
  - `Stop` → `agent.Stopped`. `terminationReason`이 `ERROR`/`USER_CANCELED`이면 `agent.Idle`, `fullyIdle: false`이면 `Background` (4.4)
- `agy` 훅 stdin JSON에는 이벤트명이 들어있지 않으므로, 각 핸들러 명령어 끝에 이벤트명(`... hook <sock> PreInvocation`)을 인자로 붙이고 `daemon.runHook`의 `namedEvent()`가 `hook_event_name`을 주입합니다.
- Mako 외부에서 실행된 `agy`도 전역 훅을 실행하지만, `MAKO_SESSION` 환경변수가 없으면 `runHook`이 stdin만 비우고 즉시 종료하므로 무해합니다.

### 4.2 `SubAgentHooks.IsSubAgent` 3중 방어
`agy`의 서브에이전트 및 `/swarm` 워커는 부모와 같은 프로세스 환경(`MAKO_SESSION`)을 상속받지만, 훅 페이로드에 명시적인 `agent_id` 대신 **자신만의 `conversationId`** 를 담아 발송하는 경우가 있습니다. 이를 방치하면 워커의 `SessionStart`/`Stop` 훅이 부모 세션의 바인딩된 대화와 작업 상태를 덮어쓰게(하이재킹) 됩니다.

Mako는 `agy.Agent.IsSubAgent(parentID, parentLog, childID, childLog)`로 3단계 검증을 수행합니다:
1. **1차 신호 (메타데이터 파일)**: `<brainDir>/<parentID>/.system_generated/subagents/<childID>.json` 존재 여부 확인.
2. **2차 신호 (Swarm 로스터)**: `<brainDir>/<parentID>/.system_generated/swarm/members.json`에 `"<childID>"` 포함 여부 확인.
3. **3차 폴백 (트랜스크립트 첫 줄)**: 자식 로그 첫 줄이 `SYSTEM_MESSAGE`(또는 `source: "SYSTEM"`)이고 `content`에 `sender=<parentID>`가 포함되어 있는지 확인.

서브에이전트로 판별되면 `serveHook`은 부모 대화/상태를 절대 변경하지 않고 `Started`/`Stopped`만 `s.ReportSubagent(...)`로 전달해 서브에이전트 활성 카운트만 갱신합니다. 메시지 전달과 질문 대기 표시도 세션의 전경 대화에만 적용됩니다.

### 4.3 정책 판정 (`PreToolUse`)
| Mako 판정 | agy 응답 | 결과 |
| --- | --- | --- |
| 허용 규칙 일치 | `{"decision":"auto_approve"}` | 승인 대화상자 없이 실행. 사용자가 agy에 직접 설정한 규칙은 그대로 적용됩니다. |
| 거부 규칙 일치, 규칙을 읽을 수 없음, 잘못된 페이로드, 데몬 무응답 | `{"decision":"deny","reason":"…"}` | 차단 (fail-closed) |
| 일치하는 규칙 없음 | 빈 출력 | agy의 권한 모드에 맡김 |

`{"decision":"allow"}`는 agy에서 "이의 없음"일 뿐이라 승인 대화상자가 그대로 뜨므로 쓰지 않습니다. `BypassSandbox`로 agy 샌드박스 밖 실행을 요청하는 명령은 허용 규칙에 일치해도 agy의 판단에 맡깁니다. Mako 규칙에는 샌드박스 이탈을 허용한다는 뜻이 없기 때문입니다.

### 4.4 백그라운드 작업이 남은 턴
`Stop`의 `fullyIdle: false`는 에이전트가 시작한 작업이 아직 돌고 있고, 끝나면 agy가 스스로 새 턴(`invocationNum` 0, 새 사용자 입력 없음)을 시작한다는 뜻입니다.
- 세션은 계속 "작업 중"으로 표시되고 완료 알림과 `on_turn_done` 훅은 이어진 턴의 `Stop`에서 한 번만 나갑니다. 그동안에도 agy는 프롬프트에 있으므로 메시지 타이핑은 가능합니다.
- 이어진 턴은 같은 `lastUserInput`을 반복하므로 새 체크포인트를 만들지 않고 원래 턴에 포함합니다.
- 다음 중 하나면 대기를 끝냅니다: 이어진 턴의 최종 `Stop`, 취소·오류·세션 종료·대화 전환, `statusLine`이 `task_count`와 실행 중인 서브에이전트 없이 `idle`을 5초간 유지(작업이 강제 종료된 경우), 또는 턴이 끝난 뒤 2분(`backgroundHold`)이 지났을 때. 개발 서버처럼 끝나지 않는 작업이 완료 알림을 막지 않게 하는 상한이며, 그 뒤 agy가 스스로 시작한 턴은 별도의 턴으로 보고합니다.

### 4.5 질문 대기 (`ask_question`)
질문 대기는 `statusLine`에 나타나지 않습니다(`agent_state`가 계속 `tool_use`). Mako는 `ask_question`의 `PreToolUse`에서 바로 세션을 "대기"로 바꾸고 `toolCall.id`가 같은 `PostToolUse`나 턴의 끝에서 풉니다. 그 사이의 `tool_use` 하트비트나 다른 도구의 종료는 대기를 풀지 않습니다. 답변은 종전처럼 키 입력(`KeyedAnswers`)으로 넣습니다.

---

## 5. `statusLine` 이중 활용 (`StatusLine` + `StatusLineEvents`)

`agy`의 `hooks.json`에는 권한 승인 대기(`PermissionRequest`/`Notification`) 훅이 없으며, 로그 파일에는 계정 쿼터나 모델 컨텍스트 윈도우 크기가 기록되지 않습니다. Mako는 `--settings` 플래그로 `statusLine`을 인라인 주입해 두 문제를 동시에 해결합니다.

- **비파괴적 `--settings` 주입 (`attachSettingsStatusLine`)**: 디스크의 `settings.json`을 수정하지 않고, 실행 명령어에 `--settings '{"statusLine":{"type":"command","command":"...","enabled":true,"stack_with_default":true}}'`를 추가하거나 기존 `--settings`(파일 경로 또는 인라인 JSON)에 병합합니다(이미 `statusLine`이 있으면 존중). 3.4의 `queuedMessages`도 같은 플래그에 병합됩니다.
- **사용자 기존 `statusLine` 포워딩**: `UserStatusLine`이 `~/.gemini/antigravity-cli/settings.json`에서 활성화된 사용자 커맨드를 읽어 `runStatusLine`이 그 출력을 그대로 stdout에 중계합니다.
- **사용량 & 쿼터 파싱 (`Status`)**:
  - `context_window` (`total_input_tokens`, `total_output_tokens`, `context_window_size`, `current_usage` 또는 `used_percentage`/`remaining_percentage`), `model`(`display_name`/`id`, `effort`), `cycle_mode`(`auto`/`accept-edits`/`plan`), `cost.total_usd`를 파싱합니다. (`--dangerously-skip-permissions`로 시작된 세션은 `plan` 모드가 아닌 한 Mako UI에 `bypassPermissions`로 표시됩니다.)
  - `rate_limits`(`five_hour`, `seven_day`) 및 `quota`/`quotas` 맵에서 현재 모델 계열(`claude`/`gpt`/`gemini`)과 가장 잘 맞는 버킷(`5h`/`sprint`, `7d`/`week`, `24h`/`daily`)을 점수화해 Mako의 `RateLimit`으로 매핑합니다.
- **실시간 상태 보강 (`StatusHookEvent`)**:
  - `tool_confirmation_pending == true` 또는 `agent_state == "reviewing"` → `agent.Waiting` (도구 승인 대기 감지)
  - `agent_state == "working" | "tool_use"` → `agent.Prompted` (`AgentWorking`)
  - `agent_state == "idle"` → `agent.Idle` (기존 `AgentDone` 미읽음 완료 상태는 덮어쓰지 않음). `task_count`와 실행 중인 `subagents`는 `Background`로 전달해 4.4의 대기를 유지하거나 끝냅니다.
  - `conversation_id` / `transcript_path`가 아직 미바인딩이면 즉시 대화를 바인딩합니다.

---

## 6. PTY 화면 기반 실시간 스트리밍 (`ScreenLive*`) & 화면 감지

`agy`는 외부 스트리밍 Mod를 지원하지 않으므로, Mako는 `screenLivePoller`(`internal/app/daemon/live_screen.go`)와 `internal/agent/agy/live.go`를 통해 PTY 언래핑 버퍼(`PlainTextUnwrapped()`)에서 진행 중인 응답과 활동을 정밀 추출합니다.

### 6.1 5개 `ScreenLive*` 인터페이스 동작
1. **`ExtractLive(screen, lastLogged)`**:
   - **게이트 검사**: `screenRules`가 `Blocked`/`Idle`/`Hold`(오버레이)이거나 하단 10줄에 `? for shortcuts`·다이얼로그·`Keyboard:` 오버레이 푸터가 있으면 즉시 중단합니다. 반드시 작업 증거(`esc to cancel` 푸터 또는 점자 스피너)가 있을 때만 추출합니다.
   - **정제 및 마크다운 복원**: 하단 크롬(푸터, 스택 statusLine, 입력 박스 하단의 백그라운드 Task/Swarm 도크 및 `↓ N more` 오버플로, 프롬프트 입력 박스, 단계 체크리스트 `⎿ ✓/●/○`, Swarm 바, Tip 2줄 배너, 스피너) 제거 → 마지막 사용자 프롬프트(`> `) 이후 현재 턴 위치 탐색 → 도구 호출·세부 출력·접힘/펼침 사고 블록(`▸/▾/○ Thought for ...`)·접힌 액션 요약(`… N more actions ...`)·`─── Conversation compacted ───` 구분선·질문 에코(`? ...`)·일반 테두리 박스 건너뛰기 → 유니코드 박스 테이블(`┌──┬──┐`, `╭──┬──╮`) 및 `agy` 1.5.18+ 무테두리 테이블(`컬럼 │ 설명` / `───┼───`, 다중 줄 셀 포함)을 GFM 파이프 테이블로 변환 → 유니코드 불릿(`•`/`◦` 등)을 중첩 마크다운 `- ` 리스트로 정규화하고 한글 2셀 폭 및 토큰 경계(`.`,`-`,`/`, 경로 중간 절단)를 고려해 재결합 → 코드 블록 밖 `<hash>`/`<id>` 등 원시 `<tag>` 플레이스홀더 이스케이프.
   - **로그 중복 억제**: `transcript_full.jsonl`의 마지막 256KiB에서 읽은 `lastLogged`와 비교(`<br>`·`file://` 확장 경로·`\<` 이스케이프 정규화 포함)해 일치하면 중복 방출을 차단합니다.
2. **`ExtractBaseline(screen)`**: 세션이 Idle일 때 화면에 남아 있는 직전 턴의 완료 응답을 스냅샷해 두어, 새 프롬프트 제출 직후 TUI가 리페인트되기 전 짧은 틈에 이전 응답이 반짝이는 현상을 방지합니다(뷰포트가 1–2줄 이동해도 양방향 포함·중첩 비교로 억제 유지).
3. **`ExtractTurn(screen)`**: 대화 본문에 렌더링된 사용자 프롬프트 턴 수와 마지막 프롬프트 텍스트를 반환해(다이얼로그·오버레이 화면 제외), `transcript_full.jsonl`에 새 `USER_INPUT`이 기록된 뒤 아직 TUI에 새 `> 프롬프트`가 그려지기 전 구간에서 이전 턴 응답이 임시 렌더로 노출되지 않도록 차단합니다.
4. **`ExtractStatus(screen)`**: 작업 중 하단 점자 스피너 옆 라벨(예: `1/3 steps · Editing files… 1m 56s`, `Reading file…`, `Running command…`, `Thinking…`; 부분 리드로로 붙은 중복 스피너 정리 포함)과 활성 `Swarm(...)`/`Agent(...)`/`Task(...)` 행을 추출해 `thinking` 라이브 블록으로 전달합니다.
5. **`ExtractActivity(screen)`**: 메인 코디네이터가 `Idle` 상태여도 하단 도크/크롬에 남아 있는 백그라운드 `Swarm(...)` / `Agent(...)` 및 `● [HH:MM:SS] <cmd> running` → `Task(<cmd>) · running · <HH:MM:SS>` 활성 행(`Done`/`Killed` 등 완료 상태 및 `alt+s board` 같은 단축키 힌트 제거)을 추출해 Chat 컴포저 위의 라이브 활동 카드로 표시합니다.

### 6.2 `ScreenRules`, `Recaller` 및 TUI 제어 (`screen.go`, `recall.go`, `controls.go`)
- **화면 상태 감지**: `overlay_view`(`Hold: true`, `Keyboard:` + `esc Cancel`/`esc Go back` 등), `permission_prompt`(`tab amend`), `question_prompt`(`esc skip`, `space toggle`, `write-in`, `enter Submit All`), `trust_prompt`, `legacy_permission_prompt`, `slash_menu`(`tab complete`), `esc_cancel_footer_working`, `spinner_working`, `prompt_footer`(`? for shortcuts`)를 우선순위 기반으로 판별합니다. 하단 영역은 `Bottom(5)` 이상을 스캔해 스택된 사용자 `statusLine`이나 하단 도크가 있어도 감지가 깨지지 않습니다.
- **오버레이 복귀 (`Recaller`)**: `/skills`, `/resume` 등 `Keyboard:` 모달 오버레이가 열려 있으면 프롬프트 전송·모드 전환 전에 `Esc`를 보내 프롬프트로 돌아갑니다.
- **모드/모델 제어**: `ModeKey()`는 `Shift+Tab` (`\x1b[Z`), `ScreenMode()`는 하단 6줄의 `? for shortcuts` 푸터에서 `auto`/`acceptEdits`/`plan`/`bypassPermissions` 및 모드 접두사가 생략된 기본 모드(`default`)를 읽습니다. 모델 및 effort 변경은 `/model <id>`, `/effort <level>`로 수행하며 별도 확인 모달이 없습니다(`ConfirmKeys` = `nil`).

---

## 7. 로그·서브에이전트·MCP·격리 홈·카탈로그 세부사항

### 7.1 대화 로그 (`Folders`) 및 도구 정규화 (`log.go`, `tools.go`)
- **로그 경로**: `<root>/brain/<id>/.system_generated/logs/transcript_full.jsonl` (`transcript.jsonl`은 긴 필드가 잘리므로 `transcript_full.jsonl`을 사용).
- **워크스페이스 역추적 (`Whose`)**: 로그 각 줄에 `cwd`가 없으므로 `<root>/history.jsonl`에서 해당 `conversationId`의 `workspace` 필드를 조회합니다.
- **레코드 디코딩**: `USER_INPUT`(`<USER_REQUEST>` 내부 추출, `<ADDITIONAL_METADATA>` 제거), `PLANNER_RESPONSE`(텍스트 + `tool_calls`, 호출 ID는 `<step_index>.<idx>`), `GENERIC`(선입선출 `pending` 큐와 매칭해 도구 결과로 변환), `CHECKPOINT`(요약), `SYSTEM_MESSAGE`(`Stop` 훅 응답으로 전달한 Mako 메시지만 사용자 쪽 메시지로 표시하고 나머지는 숨김).
- **도구 정규화**: `run_command`, `edit_file`/`replace_file_content`, `multi_replace_file_content`, `write_file`/`write_to_file`, `read_file`/`view_file`, `grep_search`/`find_by_name`/`list_dir`, `read_url_content`, `search_web`, `invoke_subagent`, `ask_question`(`is_multi_select` 포함), `update_steps`(`ToolPlan` → 컴포저 상단 진행 체크리스트 연동)를 표준 `protocol.Tool*`로 변환하고 타임스탬프·줄번호·`[diff_block_start]` 래퍼를 벗겨냅니다.

### 7.2 네이티브 서브에이전트 & Swarm 스캔 (`subagents.go`)
- 부모 대화의 `<brainDir>/<parentID>/.system_generated/subagents/*.json` 메타파일을 디렉터리/파일 mtime 캐싱으로 증분 스캔합니다.
- `state == "SUBAGENT_STATE_ALIVE"`이면서 `.system_generated/swarm/members.json`에서 `killed: true` 또는 `phase: "KILLED"`가 아닌 항목을 `Running: true`로 표시합니다.
- 각 워커의 `spawnStepIndex`를 부모 메시지의 `<step>.<i>` 호출 ID(`invoke_subagent` 또는 `swarm` 우선)와 연결하고, 자식 `transcript_full.jsonl`을 `agent.Tail`로 추적해 도구 호출 수와 최신 도구를 실시간 표시합니다.

### 7.3 MCP 서버 주입 (`servers.go`)
- 전역 `~/.gemini/config/mcp_config.json`의 `mcpServers` 객체에 병합합니다(동시성 보호 `mcpMu` + 사용자 기존 항목 보존).
- **동시 세션 격리 트릭**: 내장 `mako` 서버는 파일에 토큰을 쓰지 않고 정적 stdio 엔트리(`command`/`args`)만 기록한 뒤, 세션별 자격증명(`MAKO_SESSION`, `MAKO_AGENT_MCP_TOKEN`)을 프로세스 환경변수(`l.Env`)로 넘겨 여러 `agy` 세션이 같은 `mcp_config.json`을 안전하게 공유합니다.

### 7.4 격리 홈 (`EnsureAgyIsolatedHome`)
- `agy`는 `CLAUDE_CONFIG_DIR` 같은 전용 루트 환경변수가 없으므로, Unix에서 `isolate_home` 활성화 시 `HOME=~/.mako/home/agy`로 실행합니다(`internal/agent/agentspec/isolate.go`).
- `.gemini/antigravity-cli`와 `.gemini/config`는 독립 디렉터리로 생성하고, 실제 `$HOME`에서는 비밀이 아닌 최소 허용 목록(`.gitconfig`, `.gitignore_global`, `.gitignore`, `.editorconfig`)만 심볼릭 링크합니다. `.ssh`, `.aws`, `.kube`, `.config` 같은 자격 증명·설정 디렉터리는 링크하지 않으며, 허용 목록 밖이거나 대상이 바뀐 최상위 심볼릭 링크는 정리합니다.
- macOS에서는 사용자 키체인을 `HOME` 아래에서 찾기 때문에, 격리 홈에 `Library/Keychains` → 실제 `~/Library/Keychains` 링크를 둡니다. 이 링크가 없으면 agy의 로그인 토큰 저장소가 키체인을 찾지 못해 macOS가 "antigravity"를 저장할 키체인을 찾을 수 없다는 대화상자를 반복해서 띄웁니다. 같은 사용자의 sandbox 밖 프로세스이므로 새로 열리는 접근은 없고, 키체인 항목은 자체 접근 제어를 그대로 따릅니다. 링크는 최선 노력(best effort)으로만 만들어서, 만들 수 없으면(읽기 전용 `Library`, 내용이 있는 기존 `Keychains` 디렉터리, 격리 홈이 실제 홈과 같은 경우 등) 이전처럼 기존 키체인 설정 그대로 실행합니다. 이미 사용자 키체인을 가리키는 경로(대소문자만 다른 별칭, 링크로 공유된 `Library` 등)는 파일시스템 identity로 판정해 건드리지 않습니다. sandbox 홈(`~/.mako/sandbox/agy`)에는 이 링크를 만들지 않습니다.
- **명령에는 사용자 홈**: agy는 데이터 경로를 옮기는 변수가 없어 `HOME`을 바꿔야 하지만, 그 `HOME`을 agy가 실행하는 명령까지 물려받으면 Go 모듈 캐시, npm, `gh`/`ssh` 로그인 등이 격리 홈에 따로 생기거나 동작하지 않습니다. agy는 명령을 `SHELL`과 무관하게 `zsh -c`로 실행하므로, 격리 실행 시 `ZDOTDIR`과 `BASH_ENV`를 Mako가 관리하는 `$MAKO_HOME/home/.agy-shell/`의 시작 파일(`.zshenv`, `bashenv`)로 지정하고, 실제 홈과 사용자의 원래 `ZDOTDIR`/`BASH_ENV`를 `MAKO_USER_HOME`/`MAKO_USER_ZDOTDIR`/`MAKO_USER_BASH_ENV`로 넘깁니다(`agyCommandEnv`). 이 시작 파일이 `HOME`·`ZDOTDIR`·`BASH_ENV`를 되돌리고 `MAKO_USER_*`를 지운 뒤 사용자의 `.zshenv`(또는 `BASH_ENV`)를 이어서 읽습니다. agy 자신은 격리 홈을 그대로 씁니다.
  - 셸(`zsh -c`, `bash -c`)을 거치는 명령에만 적용됩니다. agy가 셸 없이 직접 실행하는 MCP 서버나 내부 git 작업은 격리 홈을 봅니다.
  - 시작 파일은 agy가 쓰는 격리 홈 밖, sandbox 세션에서 숨겨지는 `$MAKO_HOME/home` 아래에 둡니다. sandbox 세션의 agy에는 적용하지 않아 명령도 sandbox 홈을 씁니다.
  - 이 변경 전에 격리 홈에 생긴 `go/`, `.npm`, `.cache` 등은 자동으로 정리하지 않습니다.

### 7.5 모델 카탈로그 & OneShot (`catalog.go`, `oneshot.go`)
- **`Catalog`**: `agy models`의 탭 구분 출력을 파싱해 `HOME`별로 5분(`catalogCacheTTL`) 캐시합니다. 동일 베이스 모델에 2개 이상의 effort 티어(`low`, `medium`, `high`, `xhigh`, `max`)가 있으면 하나의 모델 항목과 `Efforts` 목록으로 묶어 보여주고, 단일 고정 변형(예: `gpt-oss-120b-medium`)은 그대로 유지합니다.
- **`NormalizeModelEffort`**: 레거시 프로필이 변형 ID(`gemini-4-neon-high`)와 `--effort`를 동시에 넘길 때 충돌을 막기 위해 같은 티어면 `--effort`를 제거하고, 다른 티어면 베이스 ID로 정규화합니다.
- **`OneShot`**: `--output-format text|json` + 선택적 `--json-schema` + `--print <prompt>`로 실행하고 JSON 응답의 `structured_output` → `result` → `response` 순으로 추출합니다.
