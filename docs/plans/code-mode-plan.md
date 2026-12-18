# QuickJS Code Mode 설계 및 구현 계획 (Issue #231)

기준일: 2026년 12월 19일 (`main` 기준, 내장 `mako` MCP 서버 31개 도구 + `qngg` QuickJS-in-Wasm 런타임 포함). 상태: **설계 검토 대기**.

Mako 내장 `mako` MCP 서버에 **QuickJS Code Mode**를 도입해, 에이전트가 31개 이상의 개별 MCP 도구를 매 턴 스키마로 로드하고 순차 라운드트립을 반복하는 대신, Mako에 이미 내장된 `qngg`(QuickJS-in-Wasm) 샌드박스에서 짧은 JS/TS 스크립트로 Mako를 프로그래밍 방식으로 조회·제어할 수 있게 한다.

---

## 1. 배경 및 현재 코드베이스 진단

### 1.1 커진 도구 표면적과 컨텍스트 비용
현재 [internal/app/daemon/agent_mcp_tools.go](../../internal/app/daemon/agent_mcp_tools.go)가 세션당 등록하는 내장 도구는 브라우저 9종이 합류하며 **31개(+ `rename_session` + 플러그인 도구)**로 늘어났다.

| 그룹 | 현재 MCP 도구 | 수량 | 비고 |
| --- | --- | ---: | --- |
| 에이전트 오케스트레이션 | `list_agents`, `list_agent_profiles`, `spawn_agent`, `read_agent`, `watch_agent`, `stop_agent`, `rename_session` | 7 | `rename_session`은 `auto_name_sessions` 게이트; `list_*`/`spawn_agent`는 동적 프리셋 요약 포함 |
| 메시징 | `send_message`, `read_messages` | 2 | 프로젝트/크로스-노드 스코프 |
| 레이아웃 & UI | `list_blocks`, `get_layout`, `set_layout`, `patch_layout`, `undo_layout`, `show_ui`, `update_ui`, `close_ui` | 8 | `set_layout`/`patch_layout` 사용자 승인 게이트 |
| 인앱 브라우저 | `browser_tabs`, `browser_navigate`, `browser_snapshot`, `browser_click`, `browser_type`, `browser_press_key`, `browser_evaluate`, `browser_screenshot`, `browser_console_messages` | 9 | 샌드박스 세션 거부; `browser_screenshot`은 `ImageContent` 반환 |
| 메타 프롬프트 | `list_meta_prompts`, `save_meta_prompt` | 2 | 프로젝트 신뢰 및 검증 규칙 |
| 시크릿 & 클라이언트 | `request_secret`, `list_clients`, `trigger_client_action` | 3 | `request_secret` 대역 외(out-of-band) ID; `clients`는 `remoteControl` & 비샌드박스 게이트 |
| **합계** | **내장 31개 + 플러그인 기여 도구** | **31+** | 매 턴 스키마 + 설명 토큰 ~3.5k–5k 소비 |

### 1.2 재사용 가능한 기존 QuickJS (`qngg`) 자산
`makod`에는 이미 검증된 QuickJS-in-Wasm 실행 인프라가 세 곳에 존재한다:
- [internal/agent/metaprompt/run.go](../../internal/agent/metaprompt/run.go) & [host.go](../../internal/agent/metaprompt/host.go): **일회성(ephemeral) VM + 이중 예산(`scriptBudget`: CPU 5s vs 호스트 호출 Wall 60s) + `rt.NewPromise()` 비동기 콜백 + 동시성 세마포어 + TypeScript 트랜스파일(`qngg/typescript`)**.
- [internal/customactions/engine.go](../../internal/customactions/engine.go): 공유 `_qngg` 디스크 AOT 캐시(`.hmac-key` 무결성 검증), `hostWG` 안전한 취소/종료 패턴.
- [internal/plugin/runtime.go](../../internal/plugin/runtime.go): 동일 `_qngg` AOT 캐시 경로(`plugin-data/.compiled/_qngg`).

**기술 부채 정리 기회**: 현재 `loadOrCreateCacheHMACKey` / `qngg.NewDirCache` 초기화 로직이 `customactions`, `metaprompt`, `plugin` 3곳에 중복되어 있다. 이번 작업에서 `internal/sys/qnggcache` 공용 패키지로 통합해 4개 런타임이 하나의 공유 AOT 캐시 인스턴스를 안전하게 공유하도록 정리한다.

---

## 2. 핵심 설계 원칙

1. **단일 진실 공급원(Single Source of Truth)**:
   - MCP 개별 도구와 QuickJS `mako.*` 바인딩은 **권한 검사·핸들러·스키마를 절대 중복 구현하지 않는다.**
   - 하나의 `agentToolSpec` 레지스트리가 ① MCP 개별 도구 등록, ② QuickJS `__makoCall` 디스패치, ③ 세션 권한별 `.d.ts` 타입 선언 생성을 모두 구동한다.
2. **최소 권한 불변식(Zero Privilege Escalation)**:
   - Code Mode는 호출 세션이 개별 MCP 도구로 할 수 없는 어떤 행위도 허용하지 않는다.
   - `CallerSessionID`는 인증된 소켓 피어에서 데몬이 직접 바인딩하며 JS 인자로 위조할 수 없다.
3. **일회성 격리 VM & 멀티모달 일급 지원**:
   - 매 `run_mako_script` 호출마다 새 `qngg.Runtime`을 띄우고 종료 시 폐기한다(호출 간 상태·시크릿 잔류 차단).
   - `mako.browser.screenshot()` 같은 바이너리 이미지 결과는 JS 힙에 base64를 쏟아붓지 않고 **호스트 측 첨부 핸들**로 전달해 `sdk.CallToolResult`의 `ImageContent`로 자동 승격한다.
4. **점진적 전환 (`tools` / `hybrid` / `code`) & 실시간 리로드**:
   - 기존 기본값(`tools`)의 동작을 깨지 않으면서 글로벌 및 에이전트/프로필별 `mcp_mode` 설정과 MCP `notifications/tools/list_changed` 실시간 전환을 지원한다.

---

## 3. 아키텍처 개요

```mermaid
flowchart LR
    Agent["Coding Agent (Claude / Codex / AGY / Pi)"]

    subgraph MCP["makod: Built-in mako MCP Server (per-session)"]
        Mode{"mcp_mode"}
        Discrete["Discrete MCP Tools (31+)"]
        Discover["search_mako_api"]
        Exec["run_mako_script"]
    end

    subgraph Registry["Unified Session-Scoped Tool Registry"]
        Specs["agentToolSpec Table (Namespace, Method, Schema, Permitted, Invoke)"]
        DTS["Session-Filtered .d.ts / Search Generator"]
    end

    subgraph Runner["internal/agent/codemode (Ephemeral QuickJS-in-Wasm)"]
        TS["qngg/typescript Transform"]
        VM["Fresh qngg.Runtime + Frozen mako.* Prelude"]
        Budget["Dual Budget: CPU 5s / Wall 30-180s + Call Cap 64 + Sem 8"]
        Attach["Execution-Scoped Image Attachment Store"]
        Cache["internal/sys/qnggcache (Shared HMAC _qngg AOT)"]
    end

    subgraph Daemon["Authoritative Daemon Handlers & Policies"]
        H1["agents / messages / layout / ui / browser / meta / clients / secrets / plugins"]
        Sec["launchgate Floor · sandboxed · direct-SSH · user approvals"]
    end

    Agent --> Mode
    Mode -- "tools / hybrid" --> Discrete
    Mode -- "hybrid / code" --> Discover
    Mode -- "hybrid / code" --> Exec

    Discrete --> Specs
    Discover --> DTS --> Specs
    Exec --> TS --> VM
    Cache -.-> VM
    VM -- "__makoCall(op, json)" --> Budget --> Specs
    Specs --> H1 --> Sec
    H1 -- "PNG bytes" --> Attach
    Attach -. "sdk.ImageContent" .-> Exec
```

---

## 4. MCP 도구 인터페이스 설계 (`code` / `hybrid` 모드)

`code` 모드에서 에이전트에 노출되는 도구는 **단 2개**다.

### 4.1 `search_mako_api` (`ReadOnlyHint: true`)
세션에 실제로 허용된 `mako.*` API만 필터링해 간결한 TypeScript 선언(`.d.ts`) 또는 검색 결과를 반환한다.

- **입력 스키마**:
  ```json
  {
    "namespace": "string (optional: agents | messages | ui | layout | browser | meta | clients | secrets | plugins)",
    "query": "string (optional: keyword filter across method names, params, and descriptions)",
    "detail": "string (optional: 'overview' | 'full', default 'overview' when unfiltered, 'full' when filtered)"
  }
  ```
- **출력**:
  - `namespace`·`query` 생략 시: 허용된 네임스페이스 목록 + 모든 허용 메서드의 1줄 시그니처 개요(`~600–900 tokens`).
  - `namespace` 또는 `query` 지정 시: 해당 메서드의 전체 TypeScript 입력/출력 인터페이스(`.d.ts`) + 주의사항(예: `set_layout`/`request_secret` 승인 필요, `watch`는 논블로킹).
  - 허용되지 않은 API(예: 샌드박스 세션의 `browser`/`clients`/`plugins`, `auto_name_sessions=false`의 `agents.rename`)는 **출력에서 완전히 제외**된다.

### 4.2 `run_mako_script`
임시 QuickJS-in-Wasm VM에서 비동기 JS/TS 스니펫을 실행한다.

- **입력 스키마**:
  ```json
  {
    "code": "string (required, max 64 KiB: async JS/TS body; top-level await and return supported)",
    "timeout_ms": "integer (optional, 1000..180000, default 30000)"
  }
  ```
- **실행 래핑**:
  - TypeScript 타입 주석이 포함된 경우 `typescript.Transform`으로 스트립한다(실패 시 원본 JS 에러 위치 보존).
  - 본문은 `(async () => { <user code> })()`로 감싸 top-level `await`와 `return`을 모두 지원한다.
- **반환 형식 (`sdk.CallToolResult`)**:
  - `TextContent` (구조화 JSON):
    ```json
    {
      "ok": true,
      "value": { "...": "JSON-serializable return value" },
      "logs": ["[log] ..."],
      "truncated": false,
      "stats": {
        "duration_ms": 142,
        "cpu_ms": 4,
        "host_calls": 5,
        "attached_images": 1
      }
    }
    ```
  - 실패 시 (`ok: false`, `IsError: true`):
    ```json
    {
      "ok": false,
      "error": {
        "kind": "js_error | syntax_error | cpu_budget | wall_timeout | memory_limit | host_call_limit | permission_denied | host_error",
        "message": "...",
        "op": "browser.click (when host_error)",
        "line": 7
      },
      "logs": ["..."],
      "stats": { "...": "..." }
    }
    ```
  - `ImageContent`: 스크립트 반환값에 포함된 이미지 핸들 또는 `mako.attachImage(handle)`로 등록한 스크린샷 PNG를 `sdk.ImageContent{MIMEType: "image/png", Data: ...}`로 자동 첨부한다.

---

## 5. `mako.*` JS 네임스페이스 매핑 & 단일 레지스트리

### 5.1 전체 바인딩 매핑

| JS 네임스페이스 | 메서드 | 대응 기존 MCP 도구 | 세션 권한 게이트 |
| --- | --- | --- | --- |
| `mako.self` | *(frozen 객체)* `session_id`, `node_id`, `node_name`, `project`, `mode`, `parent_session_id` | *(인라인 메타)* | 항상 허용 |
| `mako.agents` | `list()`, `profiles(args?)`, `spawn(args)`, `read(args)`, `watch(args)`, `stop(args)` | `list_agents`, `list_agent_profiles`, `spawn_agent`, `read_agent`, `watch_agent`, `stop_agent` | 프로젝트 스코프 · direct-SSH 마스킹 · `stop` 직속 자식 검증 |
| `mako.agents` | `rename(args)` | `rename_session` | `d.sessionAutoNameEnabled(peer.id)` |
| `mako.messages` | `send(args)`, `read(args)` | `send_message`, `read_messages` | 프로젝트 스코프 |
| `mako.ui` | `show(args)`, `update(args)`, `close(args)` | `show_ui`, `update_ui`, `close_ui` | 세션 소유 블록 격리 |
| `mako.layout` | `listBlocks()`, `get()`, `set(args)`, `patch(args)`, `undo()` | `list_blocks`, `get_layout`, `set_layout`, `patch_layout`, `undo_layout` | `set`/`patch` 사용자 승인 게이트 |
| `mako.browser` | `tabs(args?)`, `navigate(args)`, `snapshot(args?)`, `click(args)`, `type(args)`, `pressKey(args)`, `evaluate(args)`, `screenshot(args?)`, `consoleMessages(args?)` | `browser_*` 9종 | `!d.sandboxed(peer.id)` · 세션 소유 탭 격리 |
| `mako.meta` | `list()`, `save(args)` | `list_meta_prompts`, `save_meta_prompt` | 기존 메타 프롬프트 정책 |
| `mako.clients` | `list()`, `trigger(args)` | `list_clients`, `trigger_client_action` | `remoteControl` & `!d.sandboxed(peer.id)` |
| `mako.secrets` | `request(args)` | `request_secret` | 사용자 승인 게이트 · 대역 외 ID만 반환 |
| `mako.plugins` *(M4)* | `list()`, `call(plugin, tool, args?)` | 플러그인 기여 도구 | `!d.sandboxed(peer.id)` · `sessionPluginAllow` · `toolUsableInScope` |
| 유틸리티 | `mako.log(...args)`, `console.log(...args)`, `mako.attachImage(handle)` | *(런타임 내장)* | 로그/첨부 상한 적용 |

> **의도적 제외 항목**:
> - `run_mako_script` / `search_mako_api`는 `mako.*` 내부에 노출하지 않는다(재귀 VM 실행 차단).
> - `setTimeout` / `setInterval` / `mako.sleep`은 제공하지 않는다(폴링 루프 조장 방지 — 기존 `watch_agent` + 자동 푸시 규칙 유지).
> - 호스트 파일시스템(`fs`), 네트워크(`fetch`), 환경변수(`process.env`), 서브프로세스 API는一切 노출하지 않는다.

### 5.2 단일 `agentToolSpec` 구조 & `.d.ts` 드리프트 방지

```go
type agentToolResult struct {
    JSON   any              // JSON 직렬화 가능한 구조체 (MCP structured output & JS 반환값 공통)
    Images []attachedImage  // optional: browser_screenshot 등 바이너리 이미지
}

type agentToolSpec struct {
    ToolName   string // MCP 도구명 (예: "spawn_agent")
    Namespace  string // JS 네임스페이스 (예: "agents")
    Method     string // JS 메서드명 (예: "spawn")
    Summary    string // 짧은 1줄 설명 (.d.ts 주석 및 overview용)
    ReadOnly   bool
    Approval   bool   // 사용자 승인 대기 가능 여부 (벽시계 안내용)
    ArgsType   reflect.Type // nil이면 0-인자 메서드
    ResultType reflect.Type // .d.ts 반환 타입 자동 도출용
    Permitted  func(d *Daemon, peer *agentPeer) bool
    Invoke     func(ctx context.Context, d *Daemon, peer *agentPeer, rawArgs json.RawMessage) (agentToolResult, error)
}
```

- **`.d.ts` 자동 생성**: `ArgsType` / `ResultType`의 Go 구조체 태그(`json`, `jsonschema`)를 리플렉션(프로세스 초기화 시 1회 캐시)으로 순회해 정확한 TypeScript 타입 선언을 생성한다.
- **패리티 테스트**: `TestAgentToolSpecParity`가 ① `agentMCPAllToolNames`의 모든 내장 도구가 `agentToolSpec`에 빠짐없이 1:1 매핑되었는지, ② 생성된 `.d.ts`가 `qngg/typescript` 파싱을 통과하는지, ③ `mako.*` 프렐류드의 모든 메서드 이름이 레지스트리와 정확히 일치하는지를 검증한다.

### 5.3 멀티모달 이미지 핸들 흐름 (`mako.browser.screenshot`)
1. JS에서 `const shot = await mako.browser.screenshot({ tab_id });` 호출.
2. Go 호스트가 `d.callAgentBrowserTool(...)` 실행 후 반환된 PNG 바이트를 실행 스코프 `attachmentStore`에 저장(`id = "img_1"`, 최대 4장 / 합계 16 MiB).
3. JS에는 경량 객체만 반환:
   ```ts
   interface BrowserScreenshotResult {
     tab_id: string;
     url: string;
     title: string;
     width: number;
     height: number;
     image: MakoImageHandle; // { __mako_image_id: "img_1", mime_type: "image/png", bytes: 48120 }
   }
   ```
4. 스크립트 종료 시 Go 러너가 반환값 JSON 트리를 순회해 `__mako_image_id` 핸들을 자동 수집(또는 `mako.attachImage` 명시 등록분 병합)하여 `sdk.CallToolResult.Content`에 `sdk.ImageContent`로 첨부한다.

---

## 6. 런타임 실행 모델, 보안 및 리소스 예산

### 6.1 `internal/agent/codemode` 패키지 구조
데몬과 분리된 순수 Go 패키지 `internal/agent/codemode`로 구현한다(데몬은 `codemode.Host` 어댑터만 구현).

- `runner.go`: `Runner`, `Config`, `RunRequest`, `RunResult`, `ExecutionStats`, 동시성 제한(세션당 최대 2개 동시 스크립트).
- `budget.go`: `metaprompt`의 검증된 이중 예산 모델 채택:
  - **CPU 예산 (기본 5s)**: 순수 JS 연산 시간만 카운트(`while(true){}` 즉시 차단).
  - **Wall-clock 예산 (기본 30s, 최대 180s)**: 호스트 호출 대기 시간 포함(`set_layout`/`request_secret` 승인 대기 허용, `ctx` 취소 시 즉시 중단).
- `prelude.js` (`//go:embed`):
  - `mako.*` 네임스페이스를 동적으로 구성(세션별 허용 메서드 목록만 바인딩)하고 `Object.freeze`로 재귀 동결.
  - `console.log`/`warn`/`error` 및 `mako.log`를 직렬화·길이 제한된 호스트 로거에 연결.
  - `__makoCall(op, payloadJSON)`이 `rt.NewPromise()`를 반환하고, Go 워커 고루틴이 세마포어(`maxConcurrentHostCalls = 8`) 아래에서 실행 후 결과를 `res.Resolve` / `res.Reject`로 전달.
- `dts.go`: `reflect.Type` + `jsonschema` 태그 → TypeScript `.d.ts` 렌더러 + `namespace`/`query` 검색기.
- `internal/sys/qnggcache`: `customactions`·`metaprompt`·`plugin`·`codemode`가 공용으로 쓰는 HMAC 보호 `qngg.DirCache` 싱글턴.

### 6.2 하드 리소스 상한

| 항목 | 기본값 | 하드 상한 | 초과 시 동작 |
| --- | ---: | ---: | --- |
| 스크립트 코드 크기 | — | 64 KiB | 실행 전 거부 (`syntax_error`) |
| QuickJS 힙 메모리 | 32 MiB | 32 MiB | VM 중단 (`memory_limit`) |
| QuickJS 호출 스택 | 1 MiB | 1 MiB | Wasm trap 포착 (`js_error`) |
| CPU 실행 예산 | 5s | 10s | 인터럽트 (`cpu_budget`) |
| Wall-clock 타임아웃 | 30s | 180s | 모든 호스트 호출 `ctx` 취소 + VM 중단 (`wall_timeout`) |
| 스크립트당 총 호스트 호출 수 | 64회 | 64회 | 65번째 호출 즉시 Reject (`host_call_limit`) |
| 동시 호스트 호출 (`Promise.all`) | 8개 | 8개 | 세마포어 대기 (취소 즉시 해제) |
| 세션당 동시 실행 스크립트 | 2개 | 2개 | 즉시 거부 (`rate_limited`) |
| 캡처 로그 | 100줄 / 16 KiB | 100줄 / 16 KiB | 상한 도달 시 이후 로그 생략 + `truncated: true` |
| 반환 JSON 직렬화 크기 | 128 KiB | 128 KiB | 요약/절단 + `truncated: true` |
| 첨부 이미지 | 4장 / 16 MiB | 4장 / 16 MiB | 상한 초과 첨부 거부 |

### 6.3 보안 불변식 체크리스트
1. **권한 이중 검증**: `prelude.js`에서 비허용 메서드를 생략하는 것은 UX용이고, 실제 보안 경계는 Go 측 `__makoCall` 디스패처의 `spec.Permitted(d, peer)` 체크 + 기존 데몬 핸들러의 정책 검사다.
2. **샌드박스 플로어 전파**: `mako.agents.spawn`은 기존 `d.spawnProjectAgent(ctx, peer, in)`을 그대로 호출하므로 `launchgate`의 `SandboxOrigin` / `withSandboxFloor` / `refuseRemoteFromSandbox`가 100% 보존된다.
3. **시크릿 메모리 무유입**: `mako.secrets.request`는 기존 `d.requestSecret`을 호출해 승인 후 불투명(opaque) 시크릿 ID만 반환한다. 원시 시크릿 바이트는 절대 QuickJS 힙에 들어오지 않는다.
4. **고루틴 누수 제로**: `defer stopHostCalls()`가 `cancelHost()` → `rt.Interrupt()` → `hostWG.Wait()` → `rt.Close()` 순서를 보장해, `Promise.all` 도중 타임아웃/취소가 발생해도 잔존 고루틴이 없다.
5. **로그 안전성**: 스크립트 반환값과 로그에서 제어문자·초대형 중첩 객체 순환 참조(`JSON.stringify` 실패)를 안전하게 처리하고, 데몬 감사 로그에는 `session_id`, `duration_ms`, `cpu_ms`, `host_calls`, `error_kind`만 기록한다(스크립트 원문이나 인자 내 민감 문자열은 기록하지 않음).

---

## 7. 설정, 실시간 동기화 및 에이전트 프롬프트

### 7.1 설정 스키마 (`config.go` & `agentspec`)
- 글로벌 설정 ([internal/wire/config/config.go](../../internal/wire/config/config.go)):
  - `AgentMCPMode string` (`json:"agent_mcp_mode,omitempty"`): `""` / `"tools"` (기본값), `"hybrid"`, `"code"`.
  - 잘못된 값은 `"tools"`로 fail-safe 정규화.
  - [internal/wire/config/doc.go](../../internal/wire/config/doc.go) TOML/JSON 직렬화 및 [internal/wire/config/merge.go](../../internal/wire/config/merge.go) 3-way 머지 규칙 추가.
- 에이전트/프로필별 오버라이드 ([internal/agent/agentspec/spec/spec.go](../../internal/agent/agentspec/spec/spec.go)):
  - `MCPMode string` (`toml:"mcp_mode,omitempty"`): 비어 있으면 글로벌 `AgentMCPMode` 상속.

### 7.2 실시간 서버 동기화 (`syncPeerServerLocked`)
- `peerMCPSignature(peer, snap)`에 `mode=<tools|hybrid|code>`와 `sandbox=<0|1>` / `remote=<0|1>`를 포함한다.
- `syncPeerServerLocked`는 모드 전환 시 기존 도구 집합을 정확히 `RemoveTools` → 새 모드 도구 집합 등록으로 교체해 MCP 클라이언트에 `notifications/tools/list_changed`를 자동 푸시한다.
- `agentInstructions(peer)`는 모드별 분기:
  - `tools`: 기존 지침 유지.
  - `hybrid`: 기존 지침 말미에 `run_mako_script` / `search_mako_api`로 다단계 작업을 1회 호출로 묶을 수 있음을 1줄 안내.
  - `code`: `search_mako_api` + `run_mako_script` 중심의 간결한 지침으로 축소(토큰 절감 극대화).

---

## 8. 단계별 구현 마일스톤 & 검증 계획

### M0 — 공유 `_qngg` 캐시 통합 (선행 리팩터링)
- `internal/sys/qnggcache` 신설 및 `customactions` / `metaprompt` / `plugin`의 중복 HMAC 캐시 코드 제거.
- 기존 `TestJSRuntimeCacheDir`, `TestMetaPromptCacheDir`, `customactions` 테스트 통과 확인.

### M1 — `internal/agent/codemode` 런타임 & 통합 `agentToolSpec` 레지스트리
- `internal/agent/codemode` 구현 (이중 예산, `Promise.all` 세마포어, `typescript.Transform`, 이미지 첨부 스토어, 로그/반환값 절단).
- `internal/app/daemon/agent_mcp_registry.go`에 31개 내장 도구를 `agentToolSpec`으로 단일화하고, 기존 개별 MCP 핸들러와 `codemode` 호스트가 동일 핸들러를 공유하도록 연결.
- `run_mako_script`에서 `mako.agents.*`, `mako.messages.*`, `mako.ui.*`, `mako.layout.*`, `mako.browser.*`(이미지 첨부 포함), `mako.meta.*`, `mako.clients.*`, `mako.secrets.request` E2E 동작 확인.

### M2 — 세션 스코프 `search_mako_api` (`.d.ts` 생성기 & 패리티 게이트)
- Go 타입 리플렉션 기반 `.d.ts` 생성기 및 `namespace`/`query` 검색 구현.
- `TestAgentToolSpecParity`: 31개 도구 ↔ `mako.*` ↔ `.d.ts` 100% 일치 + `typescript.Transform` 문법 검증 + 권한별 필터링 검증.

### M3 — `agent_mcp_mode` (`tools` / `hybrid` / `code`) 설정·UI·관측성 + 집중 검증
- `config.go` / `doc.go` / `merge.go` / `agentspec` / GUI Settings 옵션 및 `syncPeerServerLocked` 라이브 전환 구현.
- **`homun v0.11.0` 기반 검증**:
  - PBT + `homun.Fuzz`: 임의 JS/TS 입력, 로그/반환값 절단 경계, `.d.ts` 필터링 불변식.
  - 동시성/리소스 소진 테스트(`-race` + `sched.Run`): 무한 루프(`cpu_budget`), OOM(`memory_limit`), 65+ 호스트 호출(`host_call_limit`), `Promise.all` 중간 취소 시 고루틴 누수 제로 검증.
  - 보안 매트릭스 테스트: 샌드박스 세션의 `browser`/`clients`/`plugins` 거부, `launchgate` 플로어 상속, direct-SSH 마스킹, `stop_agent` 직속 자식 제한, `request_secret` 원시값 미노출.

### M4 (후속) — 플러그인 도구 브리지 & CLI
- `mako.plugins.list()` / `mako.plugins.call(plugin, tool, args)` 연결 (`sessionPluginAllow` + `toolUsableInScope` + 비샌드박스 게이트).
- 필요 시 `mako eval` / `mako-script` CLI 및 읽기 전용 `apicatalog` 조회 브리지 검토.

---

## 9. 구현 전 확정할 설계 결정 사항

1. **초기 기본 모드**: 글로벌 기본값은 안전한 **`tools`**로 두고, Settings / `config.json`에서 **`hybrid`** 또는 **`code`**로 옵트인할지, 아니면 **`hybrid`**를 기본값으로 둘지?
   - *권장*: M1–M3 초기에는 `tools` 기본값 유지 + `hybrid`/`code` 옵트인, 실사용 검증 후 `hybrid` 또는 `code` 승격.
2. **TypeScript 입력 허용 여부**: `run_mako_script`가 순수 JS뿐 아니라 TypeScript(`const x: string = ...`)도 자동 트랜스파일(`qngg/typescript`)로 허용할지?
   - *권장*: 허용(`metaprompt`가 이미 동일 의존성을 사용 중이며, LLM이 `.d.ts`를 보고 타입 주석을 자연스럽게 섞어 쓰는 경우 불필요한 구문 오류를 제거함).
3. **브라우저 이미지 반환 전략**: `mako.browser.screenshot()` 결과를 위 §5.3의 **호스트 첨부 핸들 → `sdk.ImageContent` 자동 승격** 방식으로 갈지?
   - *권장*: 자동 승격(멀티모달 에이전트가 `navigate → click → screenshot`을 단일 스크립트 호출로 처리 가능).
4. **M4 플러그인 브리지 포함 시점**: M1–M3 완료 후 별도 PR(M4)로 분리할지, M1–M3에 바로 포함할지?
   - *권장*: `mako.plugins.{list, call}`는 구조가 단순해(`usablePluginIDs`와 기존 플러그인 호출기 재사용) M3에 함께 포함해도 리스크가 낮음.
