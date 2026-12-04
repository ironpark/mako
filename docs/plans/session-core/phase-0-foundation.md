# Phase 0 세부 실행 계획서: 생존 기반 정비 및 Breaking Changes

상위 문서: [`../session-core-plan.md`](../session-core-plan.md) · 인덱스: [`README.md`](README.md)
선행 조건: `main` (`15313fdf`) · 목표 PR 단위: **Phase 0 단독 머지 가능 PR (회귀 0)**

---

## 1. 단계 목표 및 범위

코어(`cmd/mako-core`) 바이너리를 도입하기 전에, 데몬 주변의 **프로세스 트리 정리(`procscope`)**, **재연결 클라이언트 헬퍼(`helper`)**, **세션별 독립 256-bit 파일 토큰 인증**, **내장 루프백 HTTP MCP 제거(`agents.sock` 일원화)**, **세션 비파괴 분리 프리미티브(`Detach`/`Detached`)**를 먼저 정비한다.

> [!IMPORTANT]
> Phase 0 시점에는 아직 `mako-core` 코어가 없으므로 `daemon.go`의 데몬 종료 경로는 기존 `closeAll()`을 유지한다(`detachAll()` 전환은 Phase 1에서 수행). 따라서 Phase 0 PR이 단독 머지되어도 데몬 종료 시 고아 `directProc`가 남지 않는다.

---

## 2. Phase 0 내부 병렬 실행 분류 (Waves & File Ownership)

Phase 0의 작업은 **파일 충돌이 전혀 없는 4개의 병렬 트랙(Wave 1)**과, 이를 `daemon.HookMain()` 및 세션 종료 감시 경로에 결합하는 **1개의 직렬 통합 단계(Wave 2)**로 구성된다.

```mermaid
flowchart TD
    subgraph W1["Wave 1: 4개 트랙 완전 병렬 진행 (파일 중복 0%)"]
        P0A["Track P0-A<br/>internal/agent/procscope<br/>동기식 SweepSync & Win Job/Cmdline"]
        P0B["Track P0-B<br/>internal/agent/session<br/>Detach() / Detached() 프리미티브"]
        P0C["Track P0-C<br/>internal/wire/agentcli + internal/agent/helper<br/>11개 재연결 헬퍼 패키지 신설"]
        P0D["Track P0-D<br/>드라이버 StdioMCP 제거 +<br/>데몬 독립 토큰 & HTTP MCP 제거"]
    end

    subgraph W2["Wave 2: 직렬 통합 및 정리"]
        P0E["Track P0-E<br/>daemon.HookMain() → helper.Dispatch 위임<br/>데몬 내 구 헬퍼 코드 제거 & 전체 검증"]
    end

    P0A --> P0E
    P0B --> P0E
    P0C --> P0E
    P0D --> P0E
```

### Wave별 파일 소유권 매트릭스

| 단계 | 트랙 | 병렬 여부 | 독점 소유(신규·수정) 파일 경로 | 비고 (충돌 방지 경계) |
|---|---|---|---|---|
| **Wave 1** | **P0-A** (`procscope`) | 병렬 가능 | `internal/agent/procscope/**`<br/>`internal/agent/session/sweep_{unix,darwin,linux,other}.go`<br/>`internal/agent/session/sweep_unix_test.go` | `session.go`는 건드리지 않음 |
| **Wave 1** | **P0-B** (`session` 분리) | 병렬 가능 | `internal/agent/session/session.go`<br/>`internal/agent/session/lifecycle_test.go` | `sweep_*.go`는 건드리지 않음 |
| **Wave 1** | **P0-C** (`agentcli` + `helper`) | 병렬 가능 | `internal/wire/agentcli/**`<br/>`internal/agent/helper/**`<br/>`internal/sys/makoenv/depgraph_test.go` | **신규 패키지 전용** (`internal/app/daemon/*` 미수정) |
| **Wave 1** | **P0-D** (토큰 + HTTP MCP 제거) | 병렬 가능 | `internal/agent/{agent.go,capabilities_test.go}`<br/>`internal/agent/codex/codex.go`<br/>`internal/app/daemon/{daemon,live,mcp}.go`<br/>`internal/app/daemon/{sandbox,side_fork,hook_auth,agent_mcp,acp_bridge}_test.go`<br/>*(단, `hook.go`/`agent_mcp.go`/`acp_bridge_clients.go`는 서버·토큰 파트만 수정)* | 클라이언트 `run*` 헬퍼 삭제는 Wave 2(`P0-E`)에서 일괄 수행 |
| **Wave 2** | **P0-E** (통합 및 위임) | Wave 1 완료 후 | `internal/app/daemon/{hook,agent_mcp,agent_cli,agent_cli_tools,agent_secret_cli,agent_sidecar,clipboard,secret_refs,saved_sessions,acp_bridge_clients}.go`<br/>`cmd/mako-gui/helper_test.go` (회귀 확인) | `HookMain()` 위임, 중복 헬퍼 제거, `s.Detached()` 가드 연결 |

---

## 3. 트랙별 세부 작업 명세

### Track P0-A: `internal/agent/procscope` 공용 프로세스 트리 정리 (Wave 1)

1. **Unix 동기식 `SweepSync(scope string, leader int, stepGrace time.Duration)` 구현**:
   - 기존 `internal/agent/session/sweep_{unix,darwin,linux,other}.go`의 프로세스 열거·환경변수 `MAKO_SCOPE` 매칭 로직을 `internal/agent/procscope`로 이전한다.
   - 매칭 조건 확장: `pid > 1 && pid != self && pid != leader` 중 `Getsid(pid) == leader || Getpgid(pid) == leader || HasEnvEntry(environ(pid), "MAKO_SCOPE="+scope)`.
   - `SweepSync`: 즉시 `SIGHUP`(또는 지정 초기 시그널) 전송 후 폴링(예: 25~50ms 간격)하며 대상이 남아 있으면 `SIGTERM` → `SIGKILL` 순으로 에스컬레이션해 **최대 2초 내 잔여 프로세스 0개를 동기적으로 보장**하고 반환한다.
   - 기존 `session` 패키지용 비동기 `SweepAsync(scope, leader)` 래퍼도 함께 제공해 `internal/agent/session/sweep_*.go`가 이를 위임 호출하도록 정리한다.
2. **Windows Job Object 및 `ComSpec` 명령행 빌더 구현 (`job_windows.go`, `cmdline_windows.go`)**:
   - `JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE`가 설정된 비-상속(non-inheritable) Job Object 생성·`AssignProcessToJobObject`·`TerminateJobObject`·`Close` 래퍼 작성.
   - `internal/agent/session/proc_windows.go:178`의 `commandLine(argv, comspec)` 및 UTF-16 `envBlock(env)`를 `procscope.FormatWindowsCommandLine` / `procscope.BuildWindowsEnvBlock`으로 공용화(Phase 1/2의 Windows `pty`/`exec`/`stdio` 3모드에서 `.cmd`/`.bat` 에이전트 실행에 재사용).
3. **검증**:
   - `go test -count=1 ./internal/agent/procscope ./internal/agent/session`
   - `CGO_ENABLED=0 GOOS=windows go build ./internal/agent/procscope`

---

### Track P0-B: `internal/agent/session` 비파괴 분리 프리미티브 (Wave 1)

1. **`Session.Detach() error` 및 `Session.Detached() bool` 추가 (`internal/agent/session/session.go`)**:
   - `Session`에 `detached atomic.Bool`(또는 `mu` 보호 상태) 추가.
   - `Detach()` 호출 시:
     - 이미 `closing`이거나 종료된 경우 no-op 처리.
     - `detached` 플래그를 `true`로 설정하고, 로컬 파이프/핸들 및 구독 채널(`s.done`)만 정리하되 파괴적 종료 부수효과(`Spec.OnClose` 파괴 훅, `EndUntold` 세션 종료 보고 등)가 실행되지 않도록 구분한다.
     - Headless 세션(`StartHeadless`)용 `Spec.OnDetach func() error` 선택적 콜백 필드도 함께 정의해 Phase 2 ACP `Detach()`가 자연스럽게 연결되도록 한다.
   - `Detached()`는 `Detach()` 경유 여부를 반환한다.
2. **단위 테스트 (`lifecycle_test.go`)**:
   - 일반 `Close()` 시 `Detached() == false`, `Detach()` 시 `Detached() == true` 및 `<-s.Done()` 정상 해제 검증.
   - Headless 세션에서 `Detach()` 시 `OnClose`가 호출되지 않고 `OnDetach`(설정 시)만 호출되는지 검증.
3. **검증**:
   - `go test -race -count=1 ./internal/agent/session`

---

### Track P0-C: 경량 와이어 DTO(`agentcli`) + `internal/agent/helper` 추출 (Wave 1)

> [!CAUTION]
> **최소 TCB(`I8`) 위반 방지 필수 규칙**:
> 1. 현행 `agent_cli.go:146`과 `agent_cli_tools.go:18`은 `internal/plugin`의 `plugin.ContributedTool` / `plugin.ScopeContext`를 import하며, 이는 `wasmtime-pure-go`·`modernc.org/sqlite`·`qngg`·`go-git`을 끌어온다. 반드시 순수 JSON 와이어 구조체를 `internal/wire/agentcli`로 분리해야 한다.
> 2. 현행 `agent_sidecar.go:19,207`은 `internal/agent/registry` → `internal/agent/agy` → `internal/agent`를 import해 `gostty`와 `acp-go`를 끌어온다. `agy-sidecar`의 실제 동작(`agy agentapi send-message`)은 `os/exec` + `internal/sys/safeexec`만으로 동작하므로 `internal/agent/helper/agy_sidecar.go`에서 직접 실행한다.

1. **`internal/wire/agentcli` 신설**:
   - `Request`, `Response`, `Message`, `ContributedTool`, `ScopeContext`, `ToolUsableInScope`, `MCPExecSpec`, `RequestSecretArgs`, `RequestSecretResult`, `SidecarPush`, `SidecarAck`, `SidecarFrame`, `HookMessage`, `HookReply`(`Retry bool` 필드 포함!), `AgentMCPHello` 정의.
   - 토큰 파일 경로 계산 유틸(`TokenFileKey(sessionID string) string` = `hex(sha256(id)[:16])`, `ReadTokenFile(dir, subdir, sessionID string) string`) 공용화.
2. **`internal/agent/helper` 11개 헬퍼 및 재연결 로직 구현**:
   - `dispatch.go`: `Dispatch(args []string) bool` — `protocol.HelperArgs()` 중 `ssh-bridge`/`--ssh-bridge-check`를 제외한 11개(`agent-mcp`, `agent-mcp-exec`, `agent-msg`, `agent-secret`, `agent-secret-askpass`, `agent-plugin`, `agent-project`, `agy-sidecar`, `hook`, `clip`, `statusline`) 분기.
   - `mcp_proxy.go` (`agent-mcp` 재연결 프록시):
     - 에이전트가 보낸 최초 `initialize` 요청과 `notifications/initialized` 알림 원문을 메모리에 캐시.
     - `agents.sock` 연결 단절(EOF/`ECONNRESET`) 감지 시 에이전트 `stdin`/`stdout`을 닫지 않고 유지한 채 지수 백오프(초기 100ms, 최대 10초)로 `agents.sock` 재접속.
     - 재접속 후 `AgentMCPHello` 전송 → 캐시된 `initialize` 재생 및 새 데몬의 합성 응답 내부 소비 → `notifications/initialized` 재생 → 에이전트 `stdout`으로 `{"jsonrpc":"2.0","method":"notifications/tools/list_changed"}` 1회 합성 전송.
     - 단절 시점에 응답 미수신(in-flight)이던 `tools/call` 등 요청 ID에는 즉시 `-32000: mako daemon restarted; retry if safe` JSON-RPC 에러를 에이전트 `stdout`으로 반환.
   - `hook_client.go` (`hook`, `clip`, `statusline`):
     - `RunHook`: `Dial` 실패(`ENOENT`, `ECONNREFUSED`, `ECONNRESET`) 또는 데몬이 `HookReply{Retry: true}`를 반환한 경우 지터 포함 백오프(150ms~1s, 총 상한 8초)로 동일 `seq`와 페이로드를 재전송.
   - `cli_msg.go` (`agent-msg`):
     - `mako-msg wait`: 대기 중 소켓 EOF/단절 발생 시 남은 `--timeout` 예산 내에서 동일 `AfterID`(수신한 메시지가 없을 때)로 자동 재연결.
     - `mako-msg send` 등 비멱등 쓰기 명령: `Dial` 단계 연결 실패만 짧게(최대 3초) 재시도하고 요청 전송 이후 EOF는 중복 발송 방지를 위해 에러 반환.
   - `mcp_exec.go`, `cli_plugin.go`, `cli_project.go`, `cli_secret.go`: `Dial` 단계 재시도 적용 및 기존 CLI 플래그·출력 포맷 100% 호환 유지.
   - `agy_sidecar.go`: `sidecar.token` 인증 에러(`unauthorized sidecar subscription`) 수신 시 즉시 종료하기 전에 디스크의 `sidecar.token`을 재로드해 짧게(최대 3회) 재시도(데몬 콜드 재시작으로 토큰이 교체된 경우 무중단 복구).
3. **최소 TCB 가드 선반영 (`internal/sys/makoenv/depgraph_test.go`)**:
   - `TestCoreMinimalTCB`를 신설하여 우선 `internal/wire/agentcli`, `internal/agent/procscope`, `internal/agent/helper` 3개 패키지가 `internal/app/`, `internal/plugin`, `internal/agent/registry`, `internal/mesh/p2p`, `gostty`, `acp-go`, `wasmtime-pure-go`, `modernc.org/sqlite`, `go-git`을 전이 import하지 않음을 강제한다.
4. **검증**:
   - `go test -race -count=1 ./internal/wire/agentcli/... ./internal/agent/helper/... ./internal/sys/makoenv`

---

### Track P0-D: 내장 HTTP MCP 제거(`agents.sock` 일원화) 및 독립 256-bit 세션 토큰 전환 (Wave 1)

1. **마스터 HMAC 제거 및 세션별 독립 256-bit 랜덤 토큰 전환**:
   - `daemon.go`: `d.hookSecret`, `d.liveSecret` 필드 및 `rand.Read` 초기화 제거.
   - `hook.go`, `live.go`, `agent_mcp.go`:
     - 인메모리 토큰 맵 `hookTokens map[string]string`, `liveTokens map[string]string`(뮤텍스 보호) 도입.
     - 세션 시작 시 32바이트 `crypto/rand` hex(64자) 토큰 생성 → `run/{hook-tokens,live-tokens,agent-tokens}/<sha256(id)[:16]>` (`0600`) 원자적 기록 + 인메모리 맵 등록 (`subtle.ConstantTimeCompare`로 검증).
     - **경로 바인딩과 리스너 오픈 분리**: `bindHookTokenDir(run)`, `bindLiveTokenDir(run)`, `projectAgents.bindTokenDir(run)`은 디렉터리(`0700`) 생성만 수행하며 절대 `os.RemoveAll`을 호출하지 않는다.
     - 미참조 토큰 파일 선별 삭제 헬퍼 `gcTokenFiles(run string, keepSessionIDs map[string]bool)` 작성(Phase 0에서는 부팅 시 `keepSessionIDs = nil`로 호출해 기존과 동일하게 정리하고, Phase 1 Stage 4에서 `liveIDs`를 전달).
2. **내장 루프백 HTTP MCP 제거 및 `agents.sock` 상시 오픈**:
   - `internal/agent/agent.go`: `StdioMCP` 인터페이스 삭제.
   - `internal/agent/codex/codex.go`: `PrefersStdioMCP()` 및 `_ agent.StdioMCP` 단언 삭제.
   - `internal/agent/capabilities_test.go`: `StdioMCP` 관련 테스트 제거.
   - **주의 (`internal/agent/claude/claude.go` 보존!)**: 사용자가 `config.json`에 등록한 외부 원격 HTTP MCP 서버 지원을 위해 `claude.go:71`의 `case s.URL != "":` 분기는 **절대 삭제하지 않는다**. 내장 `mako` 서버가 `s.URL = ""` + `s.Command = d.hookBinary`를 반환하면 `claude.go:80`이 자동으로 `"type": "stdio"`를 기록한다.
   - `agent_mcp.go`: `listenAgentMCPHTTP`, `serveAgentMCPHTTP`, `ensureHTTPPeerHandler`, `projectAgents.url` 삭제. `agent_mcp.go:439`의 `if d.hookBinary == ""` 가드를 제거해 `agents.sock`을 항상 리슨한다.
   - **인프로세스 테스트 가드 (`mcp.go:143-163`, `acp_bridge_clients.go:762-778`)**:
     - `d.projectAgents.server(...)`는 `d.hookBinary == ""`인 단위 테스트(`resume_test.go:272`, `secret_refs_test.go:151` 등)에서도 피어(`p.peers[id]`)와 토큰 파일은 정상 등록하되, `servers = append(servers, builtin)`은 **`builtin.Command != ""`일 때만** 수행해 빈 `agent.Server{ID: "mako"}` 주입을 방지한다.
3. **기존 테스트 갱신**:
   - `agent_mcp_test.go`: HTTP 엔드포인트(`d.projectAgents.url`) 테스트를 `agents.sock` stdio 브리지 연결 테스트로 전환.
   - `sandbox_test.go:398,687-696`, `side_fork_test.go:58`, `hook_auth_test.go:197,214`, `acp_bridge_test.go`: `hookSecret`/`liveSecret` 직접 대입 및 `RemoveAll` 가정 단언을 신규 독립 토큰 발급/GC 헬퍼 기준으로 갱신.
4. **검증**:
   - `go test -race -count=1 ./internal/agent/... ./internal/app/daemon/...`

---

### Track P0-E: Wave 2 통합 (`HookMain` 위임, 데몬 코드 정리, 분리 가드 연결)

Wave 1의 `P0-A~D`가 모두 완료된 후 단일 통합 트랙에서 수행한다:

1. **`daemon.HookMain()` → `helper.Dispatch` 위임 (`internal/app/daemon/hook.go`)**:
   - `ssh-bridge` 및 `--ssh-bridge-check` 2개만 `HookMain()`에 남기고, 나머지 11개 서브커맨드는 `if helper.Dispatch(os.Args[1:]) { return true }`로 일괄 위임한다.
   - `cmd/mako-gui/helper_test.go`의 `TestHelperArgsMatchDaemon`이 100% 통과하는지 확인한다.
2. **데몬 내 중복 클라이언트 코드 삭제 및 `agentcli` DTO 연결**:
   - `agent_cli.go`, `agent_cli_tools.go`, `agent_secret_cli.go`, `agent_sidecar.go`, `clipboard.go`, `secret_refs.go`, `hook.go`, `agent_mcp.go`에서 `internal/agent/helper`로 이전된 `run*` 클라이언트 함수들을 제거하고 서버 측 핸들러가 `internal/wire/agentcli` DTO를 사용하도록 정리한다.
3. **종료 감시 고루틴 비파괴 가드 및 `sidecar.token` 보존 연결**:
   - `saved_sessions.go:1041` 및 `acp_bridge_clients.go:991`: `<-s.Done()` 직후 `if s.Detached() { return }` 가드를 추가해 비파괴 분리 시 `sessionEndHooks`·`cleanup()`·`releaseSession`이 실행되지 않도록 보장한다(불변식 I1).
   - `agent_cli.go:207-215`: `context.AfterFunc`에서 `_ = os.Remove(tokenPath)`를 제거해 데몬 종료 시 `sidecar.token` 파일을 보존한다.

---

## 4. Phase 0 완료 게이트 (Acceptance Criteria)

- [ ] `go test -race -count=1 ./internal/wire/agentcli/... ./internal/agent/... ./internal/app/daemon/... ./cmd/mako-gui/... ./internal/sys/makoenv` 통과
- [ ] `TestCoreMinimalTCB`(`agentcli`, `procscope`, `helper`) 및 기존 모든 레이어 경계 테스트 통과
- [ ] `TestHelperArgsMatchDaemon` 통과
- [ ] 재연결 단위 테스트 통과:
  - `agent-mcp` 소켓 재시작 후 `initialize` 투명 재생 + `notifications/tools/list_changed` 수신 + in-flight 도구 `-32000` 반환
  - `hook` `Retry: true` 및 소켓 부재 시 백오프 재시도 성공
  - `mako-msg wait` 소켓 단절 후 동일 `AfterID` 자동 재대기
- [ ] 3 OS 무-CGO 크로스 빌드 통과:
  ```sh
  CGO_ENABLED=0 GOOS=darwin go build ./cmd/...
  CGO_ENABLED=0 GOOS=linux go build ./cmd/...
  CGO_ENABLED=0 GOOS=windows go build ./cmd/...
  ```
