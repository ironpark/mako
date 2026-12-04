# 세션 코어(`mako-core`) 기반 에이전트 수명 분리 최종 구현 계획서

작성 기준일: 2026년 12월 4일. 분석 기준 커밋: `main` @ `15313fdf` (`protocol.Revision` 66 → `RevisionSessionCore = 67`). 관련 이슈: [#76](https://github.com/ironpark/mako/issues/76). 상태: **설계 완료 · 단계별 실행 문서 분리 완료**.

`makod`의 크래시·패닉·업그레이드·정상 재시작 시에도 실행 중인 로컬 에이전트(PTY, Codex `app-server` + TUI, ACP)와 진행 중인 턴·하위 프로세스가 중단되지 않고, 재기동된 `makod`가 살아 있는 세션에 자동 재부착(re-attach)해 `StateRunning`으로 이어 가도록 프로세스 소유권과 데몬 주변 인증·통신·헬퍼·종료 수명을 전면 재설계한다.

임시 우회나 방어적 패치 대신 다음 5가지 구조적 해법을 채택한다:
1. **독립 초경량 런타임·헬퍼 바이너리 `cmd/mako-core`** (~3–5 MB, ~2–3 MB footprint, `wasmtime`/`sqlite`/`gostty`/`acp-go`/`ivnp` 의존성 0)
2. **단일 자식 3모드(`pty` / `exec` / `stdio`) 통합** (`gostty`와 `acp-go`는 `makod`에만 유지)
3. **루프백 HTTP MCP 제거 및 `agents.sock` 일원화** + 세션별 독립 256-bit 랜덤 토큰(`sha256(id)[:16]`) + 선별 GC
4. **4상태 Write-Ahead `intent`(`starting | live | stopping | closing`)** + 부팅 순서 불변식(I2) + `wireLiveSession` 통합 배선
5. **데몬 종료 = 무조건 `Detach()`** + 명시적 종료(`CloseSession` / 로컬 전용 `ShutdownDaemon{kill_sessions}` / 데몬 부재 시 `daemonctl` 직접 심 `CLOSE`)

---

## 1. 불변식 및 확정된 Breaking Changes

### 1.1 불변식 (Invariants)

1. **I1 (`Detach` ≠ `Close`)**: 데몬 종료 경로는 절대 코어에 `CLOSE`를 보내거나 `cleanup()`·`sessionEndHooks`·`sidecar.token` 삭제를 실행하지 않는다.
2. **I2 (5단계 부팅 순서)**: `(1) DirLock & PrepareBinary` → `(2) sessions.json·sandboxedWorktrees·worktreeHooks·workspace/projects/agentSync·projectAgents.messages 로드/시작 + 토큰 경로 바인딩(RemoveAll 금지)` → `(3) run/cores/*.json 스캔 및 세션별 3초 타임아웃 병렬 재부착 + wireLiveSession` → `(4) 선별 GC(keepBuilds = liveBuilds ∪ {currentBuildHash}; 죽은 심·미참조 MCP·codex.tok·토큰·비활성 promotion)` → `(5) hooks/live/agents/agent-cli/daemon.sock 오픈 + bootWatchGrace(10s) + close(d.ready)`.
3. **I3 (단일 자식·단일 컨트롤러)**: 심 1개는 OS 자식 1개(`run_id`)만 소유·`wait()`한다. 인증된 새 컨트롤러 연결마다 `control_gen`이 증가하며 이전 연결을 즉시 차단한다.
4. **I4 (민감 데이터 디스크 미기록)**: `argv`/`env`(해결된 외부 시크릿 포함)는 익명 파이프로만 전달하고 CLI 인자·메타데이터 JSON에 기록하지 않는다. 터미널 링·VT 체크포인트·`app-server` stderr tail·ACP 미확정 상태 역시 RAM 전용이다.
5. **I5 (사일런트 리플레이)**: `REPLAY_DONE` 이전의 모든 바이트는 `Session.feedReplay()`로 처리해 PTY stdin 응답(`queueRepliesLocked`)과 과거 벨·알림·턴 종료 발화를 차단한다. 재부착 후 첫 `SetColors`도 Mode 2031 응답을 발행하지 않는다.
6. **I6 (`agent_pid` 일관성)**: `Session.PID()`는 항상 `core_pid`가 아닌 `agent_pid`를 반환한다.
7. **I7 (샌드박스 격리)**: 코어는 샌드박스 밖에서 실행된다. `run/cores`와 Unix 폴백 `CoreSocketDir`은 `sandbox.Spec.Hidden`으로 차단하고, 비밀·소켓이 없는 실행 바이너리 전용 하위 폴더 `run/cores/bin`(`ReadOnly` 보호)만 `sandbox.Spec.Readable`로 허용한다(데몬 업그레이드 시 `run/clip/*` 래퍼가 새 `mako-core-<hash2>`를 가리켜도 기존 샌드박스 세션의 CLI 헬퍼 실행이 `EPERM`으로 깨지지 않도록 보장). (참고: `internal/sys/sandbox/sandbox.go:134-136`은 현재 macOS Seatbelt만 지원, Linux는 `ErrUnsupported`.)
8. **I8 (컴파일 타임 최소 TCB 및 레이어 경계)**: `cmd/mako-core`, `internal/wire/corewire`, `internal/wire/agentcli`, `internal/agent/core`, `internal/agent/helper`, `internal/agent/procscope`는 `internal/app/...`, `internal/plugin`, `internal/agent/registry`, `internal/mesh/p2p`, `gostty`, `acp-go`, `wasmtime`, `sqlite`를 import하지 않는다(`depgraph_test.go`로 강제). 또한 `internal/mesh/daemonctl`은 `TestMeshLayerBoundary`를 준수하도록 호스트 코드 없는 `internal/wire/corewire`만 참조한다.

### 1.2 비목표 (명시적 제외)

- `d.secrets` OOB 시크릿 메모리 슬롯(`docs/plans/secrets-plan.md` 불변식 3 유지 — 재시작 시 만료, 재요청)
- Direct-SSH 원격 세션(`ssh_hosts.go:1240`)
- 일시적 컨트롤 플레인 상태(ADB 포트 포워딩, `agentUI` 메모리 블록, 진행 중 `sideQuestions`/`sideForks`/`routines`/`worktreeHooks` setup)
- OS 재부팅을 넘는 영속성(기존 `StateStopped` 콜드 재개)
- Phase 2의 ACP v1 클라이언트 호스트 터미널(`acp_fs.go:653-800`, 재부착 후 구 terminal ID 조회 시 명시적 에러)

### 1.3 확정된 Breaking Changes

1. **신규 번들 바이너리 `mako-core` 추가**: `Makefile`(`build`, `dev`), `ggui.toml`, `release/repro-build.sh`, `release/check-bundle.sh`, `.github/workflows/release.yml`, `internal/mesh/sshremote/install.go`, `e2e/helpers_test.go` 전부에 `mako-core`를 동반 빌드·배포·검증한다.
2. **내장 루프백 HTTP MCP 제거**: `listenAgentMCPHTTP`, `serveAgentMCPHTTP`, `projectAgents.url`, `agent.StdioMCP`를 제거하고 `agent_mcp.go:439`의 `if d.hookBinary == ""` 가드를 없애 `agents.sock`을 항상 연다. Claude 포함 6개 드라이버 전부를 `mako-core agent-mcp`로 일원화한다.
3. **마스터 HMAC 비밀 제거**: `d.hookSecret`(`daemon.go:183,241`)과 `d.liveSecret`(`live.go:513`)을 삭제하고 전 서버를 세션별 독립 256-bit 랜덤 토큰 파일(`sha256(id)[:16]`, `0600`)로 통일한다.
4. **데몬 종료 기본 의미 변경**: `SIGTERM`/`SIGINT`/`mako daemon stop`/업그레이드는 세션을 유지(`Detach`)한다. 전체 세션 종료는 `mako daemon stop --kill-sessions` 또는 GUI 2액션 `guardStop`으로 명시 요청한다.
5. **프로토콜 개정 (`RevisionSessionCore = 67`)**: `proto/mako/v2/envelope.proto`에 로컬 전용 `ShutdownDaemon` / `ShutdownDaemonResult`(필드 208/209) 추가.

---

## 2. 패키지 구조 및 핵심 데이터 모델

### 2.1 신규 패키지 경계

```text
cmd/mako-core/main.go               # 초경량 바이너리: --mode pty|exec|stdio + helper 서브커맨드 + -version
internal/wire/agentcli/             # agent-cli.sock / hooks.sock 공용 경량 JSON 와이어 DTO (internal/plugin 비의존)
internal/wire/corewire/             # 심 메타·8B 프레이밍·전송·제어 전용 클라이언트 (daemonctl TestMeshLayerBoundary 호환)
internal/agent/procscope/           # 공용 프로세스 트리 정리 (Unix 동기식 SweepSync, Win Job Object + ComSpec cmdline)
internal/agent/helper/              # 데몬에서 추출한 경량 소켓 클라이언트 헬퍼 (agent-mcp, hook, mako-* 등; registry/gostty 비의존)
internal/agent/core/                # 코어 호스트(pty/exec/stdio), 링 버퍼, esc_track, PrepareBinary, 세션 부착 클라이언트
```

- `internal/sys/makoenv/depgraph_test.go`에 `TestCoreMinimalTCB` 추가: `cmd/mako-core`, `internal/wire/corewire`, `internal/wire/agentcli`, `internal/agent/core`, `internal/agent/helper`, `internal/agent/procscope`의 전이 의존성에 `internal/app/`, `internal/plugin`, `internal/agent/registry`, `internal/mesh/p2p`, `github.com/ironpark/gostty`, `github.com/ironpark/acp-go`, `github.com/ironpark/wasmtime-pure-go`, `modernc.org/sqlite`, `github.com/go-git/go-git`가 포함되면 테스트 실패. (`mako-plugin`용 `ContributedTool` DTO는 `internal/wire/agentcli`로, `agy-sidecar`의 `agentapi send-message` 실행기는 `internal/agent/helper` 내부 경량 함수로 분리해 `internal/plugin`·`internal/agent/registry` 유입을 원천 차단.)
- `daemon.HookMain()`은 기존 `protocol.HelperArgs()` 중 `ssh-bridge`/`--ssh-bridge-check`를 제외한 11개 헬퍼를 `helper.Dispatch(os.Args[1:])`로 위임한다(`cmd/mako-gui/helper_test.go`의 `TestHelperArgsMatchDaemon` 100% 유지).

### 2.2 `cmd/mako-core` 진입점 및 안정 실행 경로

```text
mako-core -version
mako-core --mode <pty|exec|stdio> --meta <path>
mako-core <agent-mcp|agent-mcp-exec|agent-msg|agent-secret|agent-secret-askpass|agent-plugin|agent-project|agy-sidecar|hook|clip|statusline> [args...]
```

- **해시 사본 스테이징 (`core.PrepareBinary(runDir string) (binPath, buildHash string, err error)`)**:
  1. 원본 탐색 순서: `MAKO_CORE_BIN` → `filepath.Join(filepath.Dir(os.Executable()), "mako-core"+exe)` → `exec.LookPath("mako-core")`.
  2. 원본 바이너리의 SHA-256 앞 12-hex(`buildHash`) 계산 → `dst = filepath.Join(runDir, "cores", "bin", "mako-core-"+buildHash+exe)`.
  3. `dst`가 이미 존재하고 크기가 일치하면 재사용; 없으면 임시 파일 복사(Unix 동일 FS면 하드링크 우선) 후 `0700` 원자적 `Rename`.
  4. `makod`는 `d.coreBinary = dst`, `d.hookBinary = dst`로 설정해 심과 세션 헬퍼 모두가 안정 해시 사본을 사용하도록 한다.

### 2.3 핵심 Go 타입 및 인터페이스

#### A. 심 부트스트랩 및 메타데이터 (`internal/agent/core/meta.go`)

```go
const ProtoVersion = 1

type Mode string
const (
    ModePTY   Mode = "pty"
    ModeExec  Mode = "exec"
    ModeStdio Mode = "stdio"
)

// BootConfig는 익명 파이프(FD 3 / 상속 핸들)로 1회 전달되며 디스크·argv에 절대 기록하지 않는다.
type BootConfig struct {
    SessionID     string            `json:"session_id"` // ^[a-zA-Z0-9_-]{1,64}$
    RunID         string            `json:"run_id"`     // 16-hex random
    Role          string            `json:"role"`       // "pty" | "codex-server" | "acp"
    Mode          Mode              `json:"mode"`
    BuildHash     string            `json:"build_hash"`
    Argv          []string          `json:"argv"`
    Dir           string            `json:"dir"`
    Env           []string          `json:"env"`        // 해결된 시크릿 포함 가능; RAM 전용
    Scope         string            `json:"scope"`      // 자식 env의 MAKO_SCOPE에만 주입
    Cols          uint16            `json:"cols,omitempty"`
    Rows          uint16            `json:"rows,omitempty"`
    Token         string            `json:"token"`      // 64-hex (256-bit random)
    SockPath      string            `json:"sock_path"`  // Unix AF_UNIX 또는 Win \\.\pipe\...
    TranscriptEnv map[string]string `json:"transcript_env,omitempty"` // 비민감 경로 화이트리스트만
    CleanupPaths  []string          `json:"cleanup_paths,omitempty"`
    Codex         *CodexMeta        `json:"codex,omitempty"`
    ACP           *ACPMeta          `json:"acp,omitempty"`
}

type ReadyResult struct {
    CorePID        int    `json:"core_pid"`
    CoreStartedNS  int64  `json:"core_started_ns"`
    AgentPID       int    `json:"agent_pid"`
    AgentStartedNS int64  `json:"agent_started_ns"`
    SockPath       string `json:"sock_path"`
    Error          string `json:"error,omitempty"`
}

// Metadata는 run/cores/<file_key>.json (0600)에 원자적 저장된다.
// file_key = hex(sha256(session_id + "\x00" + run_id)[:16]) (32바이트 고정)
type Metadata struct {
    ProtoVersion   int               `json:"proto_version"`
    CoreBuild      string            `json:"core_build"`
    SessionID      string            `json:"session_id"`
    RunID          string            `json:"run_id"`
    Role           string            `json:"role"`
    Mode           Mode              `json:"mode"`
    CorePID        int               `json:"core_pid"`
    CoreStartedNS  int64             `json:"core_started_ns"`
    AgentPID       int               `json:"agent_pid"`
    AgentStartedNS int64             `json:"agent_started_ns"`
    Token          string            `json:"token"`
    Scope          string            `json:"scope"`
    Cols           uint16            `json:"cols,omitempty"`
    Rows           uint16            `json:"rows,omitempty"`
    TranscriptEnv  map[string]string `json:"transcript_env,omitempty"`
    CleanupPaths   []string          `json:"cleanup_paths,omitempty"`
    Codex          *CodexMeta        `json:"codex,omitempty"`
    ACP            *ACPMeta          `json:"acp,omitempty"`
    Exited         bool              `json:"exited"`
    ExitCode       int64             `json:"exit_code"`
    ExitedAt       *time.Time        `json:"exited_at,omitempty"`
}

type CodexMeta struct {
    Transport string `json:"transport"`            // "unix" | "ws"
    Addr      string `json:"addr"`                 // unix:///... 또는 ws://127.0.0.1:<port>
    TokenFile string `json:"token_file,omitempty"` // Windows capability-token 경로
}

type ACPMeta struct {
    Transport       string `json:"transport"`                  // "stdio" | "acphttp" | "acpws" | "unix"
    ProtocolVersion string `json:"protocol_version"`           // "v1" | "v2"
    AgentSessionID  string `json:"agent_session_id"`
    Endpoint        string `json:"endpoint,omitempty"`         // acphttp/acpws URL 또는 unix:///... 경로
    TokenFile       string `json:"token_file,omitempty"`       // 인증 토큰 파일 경로(필요 시)
    ConnectionID    string `json:"connection_id,omitempty"`    // acphttp Acp-Connection-Id
}
```

#### B. 바이너리 프레이밍 프로토콜 (`internal/agent/core/protocol.go`)

8바이트 헤더: `[u32be payload_len (<= 4 MiB)][u8 frame_type][u8 flags][u16be reserved]` + `payload`.

| Type ID | 이름 | 방향 | Payload 형식 | 설명 |
|---|---|---|---|---|
| `0x01` | `AUTH` | `makod → core` | JSON `{proto_version, token, session_id, run_id, daemon_pid}` | 최초 필수 인증. 성공 시 `control_gen++`, 구 연결 즉시 종료 |
| `0x02` | `HELLO` | `core → makod` | JSON `{proto_version, control_gen, mode, agent_pid, cols, rows, cell_w, cell_h, idle, exited, exit_code, ring_start_seq, head_seq, has_checkpoint, checkpoint_seq, checkpoint_cols, checkpoint_rows, checkpoint_title, tracked_modes}` | 현재 심 상태 응답 |
| `0x03` | `ATTACH` | `makod → core` | JSON `{from_seq, include_checkpoint}` | 리플레이 및 라이브 스트림 시작 |
| `0x04` | `REPLAY_DONE` | `core → makod` | JSON `{head_seq}` | 사일런트 리플레이 경계 (`feedReplay` → `feed`) |
| `0x05` | `SIGNAL` | `makod → core` | JSON `{sig}` | 시그널 전달 |
| `0x06` | `CLOSE` | `makod → core` | JSON `{grace_ms}` | 자식 종료 → 동기 `SweepSync`/Job 정리 → drain → 심 종료 |
| `0x07` | `REAP` | `makod → core` | `{}` | 링거 상태 심 회수 완료 → 심 즉시 종료 |
| `0x08` | `UPDATE_META` | `makod → core` | JSON `{codex?, acp?, cleanup_paths?}` | 메타데이터 부분 갱신(원자적 쓰기) |
| `0x09` | `EXITED` | `core → makod` | JSON `{exit_code, exited_at}` | 자식 자연 종료 통지 |
| `0x10` | `WRITE` | `makod → core` | raw bytes | PTY 마스터 입력 쓰기 |
| `0x11` | `OUTPUT` | `core → makod` | `[u64be seq_end]` + raw bytes | PTY 출력 또는 `exec` stderr 스트림 |
| `0x12` | `RESIZE` | `makod → core` | JSON `{cols, rows, cell_w, cell_h}` | PTY/ConPTY 크기 변경(구 크기 체크포인트 무효화) |
| `0x13` | `CHECKPOINT` | `makod → core` | JSON header + raw `vt_bytes` (<= 512 KiB) | 활성 화면 VT + `modesAround` + `(cols, rows, cell_w, cell_h, seq, title)` RAM 저장 |
| `0x14` | `CHECKPOINT_DATA` | `core → makod` | 동일 | `ATTACH` 응답 선두 1회 전송 |
| `0x15` | `IDLE_CHANGED` | `core → makod` | JSON `{idle}` | Unix `TIOCGPGRP` 비차단 푸시 |
| `0x20` | `RPC_SEND` | `makod → core` | raw NDJSON line | `makod → ACP agent` JSON-RPC 프레임(`wire_id` 재매핑 적용) |
| `0x21` | `RPC_RECV` | `core → makod` | `[u64be seq]` + raw NDJSON line | `ACP agent → makod` JSON-RPC 프레임 |
| `0x22` | `ACK_RECV` | `makod → core` | JSON `{seq}` | 라이브 수신 확인(코어 전송 큐 즉시 해제, 무데드락 흐름제어) |
| `0x23` | `ACP_CHECKPOINT` | `makod → core` | JSON `{seq, init_raw, control_state, open_turn_state}` | ACP 초기 협상·제어 상태·미확정 턴 스냅샷 RAM 저장 |
| `0x24` | `ACP_CHECKPOINT_DATA` | `core → makod` | 동일 | `ATTACH` 응답 선두 1회 전송 |
| `0x25` | `ORPHAN_RPC_RESULT` | `core → makod` | JSON `{method, result, error}` | 이전 `control_gen` 요청의 지연 응답 |

#### C. `internal/agent/session` 인터페이스 및 `sessions.json` / Proto 확장

```go
// internal/agent/session/proc.go
type proc interface {
    Read([]byte) (int, error)
    Write([]byte) (int, error)
    Close() error           // 파괴적 종료 (directProc: PTY close; coreProc: CLOSE 전송 후 연결 종료)
    detach() error          // 비파괴 분리 (coreProc: 소켓만 닫음; directProc: Close 위임)
    resize(cols, rows, cellW, cellH uint16) error
    pid() int               // 항상 agent_pid 반환 (불변식 I6)
    kill()
    wait() int64
    idle() bool             // coreProc: atomic.Bool 캐시 즉시 반환
    endOutput(grace time.Duration)
    sweepsInternally() bool // coreProc: true (pump가 중복 sweep 호출 안 함)
    sendCheckpoint(seq uint64, cols, rows, cellW, cellH uint16, title string, vt []byte) error
}

// Spec.Spawner는 Session.Start 및 Session.Restart가 새 코어를 띄우기 전
// 데몬의 sessions.json write-ahead 갱신을 거치도록 한다.
type Spawner interface {
    Spawn(ctx context.Context, req SpawnRequest) (proc, error)
}
```

```go
// internal/app/daemon/saved_sessions.go (savedSession / savedJSON 추가 선택 필드)
type sessionIntent string
const (
    intentNone     sessionIntent = ""
    intentStarting sessionIntent = "starting" // 스폰 진행 중
    intentLive     sessionIntent = "live"     // 정상 실행 중
    intentStopping sessionIntent = "stopping" // Sleep/Switch/Promote: 심 종료 후 d.saved[id] 보존
    intentClosing  sessionIntent = "closing"  // CloseSession: 심 종료 후 d.saved[id] 삭제
)

// savedJSON 추가 필드:
//   RunID      string        `json:"run_id,omitempty"`
//   CodexRunID string        `json:"codex_run_id,omitempty"`
//   Intent     sessionIntent `json:"intent,omitempty"`
```

```protobuf
// proto/mako/v2/mesh.proto (Revision 67 — 로컬 front-end 전용, !fromPeer 강제)
message ShutdownDaemon {
  bool kill_sessions = 1; // false: Detach 후 종료, true: 전 로컬 세션 Close 후 종료
}
message ShutdownDaemonResult {
  uint32 closed_sessions = 1;
}

// proto/mako/v2/envelope.proto oneof body 추가:
//   ShutdownDaemon shutdown_daemon = 208;
//   ShutdownDaemonResult shutdown_daemon_result = 209;
```

---

## 3. 모드별 상세 설계

### 3.1 PTY 모드 (`--mode pty`)

1. **경량 체크포인트 + `ResizeCells` 정합성**:
   - `Session.activeScreenCheckpointLocked()` 신규 작성: 전체 스크롤백을 포함하는 `snapshotLocked(true)` 대신, 활성 화면(`t.ActiveScreen()`의 `Rows()` 줄, `Unwrap: false`, `Cursor: true`) + `modesAround(t, ...)`만 직렬화한다. `kitty.Replay(t)`는 남은 512 KiB 예산 내에 들어갈 때만 포함한다.
   - 전송 시점: (a) 30초 경과 또는 512 KiB 출력 누적 시, (b) `ResizeCells` 완료 직후, (c) `Detach()` 직전.
   - `RESIZE` 수신 시 `pty_host`는 구 크기의 체크포인트를 즉시 무효화해 크기 불일치 리플레이를 차단한다.
2. **심 내부 무상태 ESC 추적기 (`internal/agent/core/esc_track.go`, ~60 LOC)**:
   - 링 버퍼 쓰기 경로에서 최소 VT 상태기(`Ground`, `Escape`, `CSI`, `String(OSC/DCS/APC/PM)`)를 돌려 **(a) 각 청크 이후 `Ground` 상태가 된 마지막 바이트 오프셋**과 **(b) 핵심 모드 3종 현재값(`alt_screen ?1049`, `bracketed_paste ?2004`, `kitty_kbd_depth`)**을 추적한다.
3. **3단계 재부착 복원 (`Session.AttachCore`)**:
   - **Case 1 (`ring_start_seq == 0`)**: `[0, head_seq]` 전체를 `feedReplay`로 주입(스크롤백 포함 100% 복원).
   - **Case 2 (`ring_start_seq > 0` && `has_checkpoint` && `checkpoint_seq >= ring_start_seq` && 크기 일치)**: `CHECKPOINT_DATA` 주입 후 `[checkpoint_seq, head_seq]`를 `feedReplay`로 주입.
   - **Case 3 (4 MiB 초과 폭주 또는 크기 변경 후 체크포인트 없음)**: `HELLO.tracked_modes`로 **현재 시점의 실제 DEC/Kitty 모드**를 먼저 설정한 뒤, `ring_start_seq` 이후 **첫 안전한 `Ground` + UTF-8 경계**부터 `head_seq`까지 `feedReplay`로 주입한다. `tracked_modes.alt_screen == true`이면 리플레이 완료 직후 현재 크기로 무해한 `RESIZE`(`SIGWINCH`)를 1회 전송해 TUI 재드로우를 유도한다.
4. **사일런트 리플레이 & `SetColors` 가드**:
   - `REPLAY_DONE` 수신 전까지 `feedReplay`는 `s.term.Write` 후 `stream`을 drain하면서 `StreamEventTitleChanged`만 반영하고 `queueRepliesLocked`, `s.bells`, `s.notice`, `ProgressStateRemove`는 전부 무시한다(불변식 I5).
   - `AttachCore`으로 복원된 세션은 `s.colorsSynced = false`에서 첫 `SetColors` 호출 시 팔레트·`s.scheme`만 저장하고 `ColorSchemeChanged` PTY 응답을 쓰지 않는다.

### 3.2 Codex 모드 (`--mode exec` + `--mode pty` 쌍)

- **서버 심 (`role: "codex-server"`, `--mode exec`)**: `codex app-server`를 단일 자식으로 실행(Unix `Setpgid: true`, Windows `CREATE_SUSPENDED` + Job Object). stdout은 `/dev/null`, stderr는 수명 내내 drain해 64 KiB RAM 링 + 부팅 중 실시간 스트림으로 전송한다.
  - Unix: 최초 생성 시에만 `unlink`; 재부착 시 `DialAppServerUnix`만 수행.
  - Windows: `waitReady`(`codex_appserver_windows.go:65-118`)가 서버 코어의 stderr `OUTPUT` 스트림에서 `ws://127.0.0.1:\d+`를 파싱하고 `UPDATE_META`로 `{transport: "ws", addr: wsURL, token_file: tokPath}`를 저장한다.
- **TUI 심 (`role: "pty"`, `--mode pty`)**: `codex --remote <addr>` 실행.
- **재부착**: `(session_id, codex_run_id)`로 서버 심, `(session_id, run_id)`로 TUI 코어에 각각 재부착 → `AppServerClient` 재연결 + `Initialize(NonOriginatingClientName, ...)` → `thread/loaded/list` + `thread/read(includeTurns=true)` 동기화 → 확정된 `threadID`에 한해 `thread/resume(excludeTurns=true)` 구독 재개.
- **승인 계약 및 재시작**: `makod` 단절 중 이미 발행된 서버→클라이언트 승인 요청은 재부착 시 `waitingOnApproval` 상태로 복원되며 실제 승인 입력은 연결을 유지한 `codex --remote` TUI에서 처리한다(`codex_appserver_events.go:199`). `forceRestartCodexSession`(`codex_appserver_lifecycle.go:915`)은 새 서버/TUI 심 스폰 전 `sessions.json`의 `codex_run_id`/`run_id`를 write-ahead 갱신한다.

### 3.3 ACP 모드 (`--mode stdio` 및 `acphttp`/Unix 소켓 확장)

ACP 에이전트가 지원하는 전송에 따라 기존 3개 심 모드 중 적합한 경로를 선택한다(추가 심 모드 불필요):

| ACP 에이전트 전송 | 심 모드 | 재부착 경로 및 특성 |
|---|---|---|
| **로컬 `stdio` (현재 기본)** | `--mode stdio` | 코어가 `stdin`/`stdout` 소유 + JSON-RPC 릴레이·버퍼링 → 단절 중 델타 무손실 |
| **로컬 `acphttp` (Streamable HTTP / WS) 또는 Unix 소켓** | `--mode exec` | Codex `app-server`와 동일하게 코어는 프로세스 수명·`SweepSync`/Job Object·stderr 주소 탐색만 담당. `makod`가 HTTP(TCP 또는 Unix 소켓 `DialContext`), WS, 원시 Unix NDJSON으로 직접 재접속 |
| **외부·원격 `acphttp` / WS 서버** | 심 불필요 | `sessions.json`의 엔드포인트 + `agent_session_id`로 재접속 |

- **`acphttp` / Unix 소켓 전송 경계**:
  - `acpBridge`는 전송별 `Detach()`와 `Close()`를 추상화한다. 특히 `acp-go/acphttp.ClientTransport.Close()`는 서버로 `DELETE` (`Acp-Connection-Id`)를 보내 서버 측 연결을 삭제하므로, **`Detach()` 시에는 `DELETE`를 보내지 않고 로컬 SSE/WS 스트림만 중단**한다.
  - Unix 소켓 위 `acphttp`는 `acphttp.WithHTTPClient(&http.Client{Transport: &http.Transport{DialContext: unixDial}})`로, 원시 Unix NDJSON은 `acp.NewStdioTransport(conn, conn)`으로 연결한다.
  - `acp-go/acphttp` 문서상 ACP v1 HTTP/WS는 단절 중 서버 측 이벤트 리플레이가 없으므로, v1 HTTP/WS 재연결 시에는 `initialize` + `session/load`로 확정 상태를 복원한다(실시간 델타 무손실은 서버가 v2/리플레이를 지원하거나 `--mode stdio` 코어를 경유할 때 보장).

#### `--mode stdio` 상세 동작

1. **`auto` 버전 협상과 단일 자식 불변식**: `verPref == "auto"`일 때 데몬은 먼저 `v2` 코어를 스폰해 `Initialize`를 시도하고, 실패 시 해당 코어를 `CLOSE`한 뒤 새 `run_id`로 `v1` 코어를 스폰한다.
2. **초기 협상·제어 상태 및 `b.v1Sess` 복원**:
   - 최초 협상 완료 시와 `Modes`/`ConfigOptions`/`AvailableCommands`/`CurrentMode` 변경 시, 그리고 진행 중 턴에서 주기적(15초 또는 128 KiB 델타)·`Detach()` 직전에 `ACP_CHECKPOINT { seq, init_raw, control_state, open_turn_state }`를 심 RAM에 전송한다. `UPDATE_META`로 `{transport: "stdio", protocol_version: "v1"|"v2", agent_session_id}`를 기록한다.
   - 재부착 시 `Initialize` 없이 확정 버전의 `acp1`/`acp2.NewClientSideConnection`을 직결하고, `"v1"`이면 `b.v1Sess = conn.Session(agentSessionID)`를 복원한 뒤, `ACP_CHECKPOINT_DATA`의 `init_raw`·`control_state`를 기존 `applyV1*`/`applyV2*` 파서에 재주입해 `supportsFork`/`supportsRes`/`supportsCls`/`supportsDel`·모델/모드/effort/슬래시 명령을 100% 복원한다.
3. **`wire_id` 재매핑 & 정규화 JSON-RPC `id`**:
   - `makod → agent` 요청 `id`는 단조 증가 정수 `wire_id`로 치환(`pendingDaemonReq[wire_id] = {control_gen, local_id_raw, method}`).
   - `agent → makod` 역방향 요청 `id`는 문자열 UUID, 정수 `0` 등을 모두 보존하는 정규화 `json.RawMessage` 키로 관리한다.
4. **v1/v2 분기 `ORPHAN_RPC_RESULT`**:
   - `protocol_version == "v1"`: `session/prompt` 고아 응답 수신 시 정상/에러 모두 턴 종료(`flushOpenMessage`, `finishLiveStep`, `ReportTurnEnd`).
   - `protocol_version == "v2"`: `session/prompt` 고아 응답은 **에러일 때만** `handlePromptError` 호출, 정상 응답은 무시(실제 턴 종료는 `state_update: idle` 알림으로 수신).
5. **역방향 RPC 분류 (`pendingAgentReq`)**:
   - 미전달(부재 중 도착): 버퍼 보관 후 재부착 즉시 전달.
   - 전달 후 크래시(`delivered_gen < current_gen`): `session/request_permission`·`fs/read_text_file`은 재전달(승인 카드 복구); `fs/write_text_file`·`terminal/create` 등 비멱등 메서드는 코어가 `-32000: daemon restarted during host tool execution` JSON-RPC 에러를 에이전트에 반환.
6. **무데드락 흐름제어(`ACK_RECV`) + 단절 중 8 MiB 델타 코얼레싱**:
   - `makod` 연결 중에는 알림 수신 즉시 `ACK_RECV { seq }`를 보내 심 큐를 비운다(`.acp.jsonl` 플러시와 완전 분리 → 정상 턴 데드락 0%).
   - `makod` 부재 중 알림은 8 MiB 바이트 상한 버퍼(프레임 수 상한 없음)에 보관하며, 4 MiB 도달 시 동일 메시지/종류의 연속 `session/update` 텍스트·사고 델타를 인플레이스 병합(coalescing)해 압축 유지한다. 8 MiB 상한 도달 시에만 `stdout` 읽기를 일시 중지해 프레임 손실을 막는다.
   - 재부착 시 `.acp.jsonl` 로드 → `ACP_CHECKPOINT.open_turn_state` 복원 → `checkpoint.seq` 이후 심 버퍼 알림을 리플레이한다.

---

## 4. 수명주기, 부팅 복구, 및 주변 생태계 연속성

### 4.1 4상태 Write-Ahead 흐름 및 `d.sessionMu` 탈출

- **Start / Restart**: `claimStart` 획득 → `d.sessionMu` 안에서 `intent = "starting"`, 새 `run_id`(+ `codex_run_id`) `saveSessionsLocked()` 후 락 해제 → **`d.sessionMu` 밖에서** 심 스폰·부트스트랩·핸드셰이크(Codex 서버 심 포함) → `d.sessionMu` 안에서 `intent = "live"` 저장 및 `d.wireLiveSession(...)` 호출 → (`Restart` 시 구 `run_id` 코어에 `CLOSE`).
- **Sleep / Switch / Promote 전단계**: `intent = "stopping"` 저장 → 심 `CLOSE` + `cleanup()` → `d.saved[id]`를 `StateStopped`·`run_id = ""`·`intent = ""`로 보존 저장.
- **CloseSession**: `intent = "closing"` 저장 → 심 `CLOSE` + `cleanup()` + `sessionEndHooks` → `d.saved[id]` 삭제 저장.
- **Detach (`SIGTERM` / `mako daemon stop` / 업그레이드)**:
  - `daemon.go:392-394`의 `closeAll()` 3종 → `detachAll()` (PTY/ACP 최종 체크포인트 전송 후 연결만 닫음).
  - `saved_sessions.go:1039-1048`·`acp_bridge_clients.go:989-1000` 종료 감시 고루틴은 `if s.Detached() { return }`.
  - `agent_cli.go:207-215`의 `context.AfterFunc`에서 `os.Remove(tokenPath)` 제거(`sidecar.token` 보존).
- **`mako daemon stop --kill-sessions`**:
  1. `daemon.sock` 응답 시 로컬 전용 `ShutdownDaemon{KillSessions: true}` RPC 호출(`!fromPeer` 강제).
  2. 데몬 미실행(`daemon.sock` 부재) 또는 RPC 타임아웃/`--force` 종료 후에는 `daemonctl.Stop`이 직접 `DirLock`을 획득해 `run/cores/*.json`의 살아 있는 코어에 `CLOSE`를 보내 정리.
  3. GUI `guardStop`(`daemonlink.go:316-327`)은 **"데몬만 중지(세션 유지)"** / **"데몬 중지 및 모든 세션 종료"** 두 버튼 제공.

### 4.2 부팅 5단계 시퀀스 및 공용 `d.wireLiveSession` (불변식 I2)

1. **Stage 1 (`DirLock` & `PrepareBinary`)**: 홈 잠금 획득, `mako-core-<hash>` 해시 사본 스테이징.
2. **Stage 2 (상태 로드 & 토큰 경로 바인딩)**: `loadSessions(dir)`, `loadSandboxedWorktrees(dir)`, `worktreeHooks.load(dir)`, `hosts.load`, `workspace/pluginConfigSync/agentSync/layouts/projects.load`, `syncWorkspaceProjects()`, `projectAgents.messages.load(dir)` + `messages.start(ctx)` 실행(Stage 3의 `wireLiveSession`이 에이전트 설정과 메시지 스토어를 즉시 참조하므로 선행 필수). `d.hookRun = run`, `d.liveRun = run`, `d.projectAgents.bindTokenDir(run)`으로 경로만 바인딩(디렉터리 `0700` 보장, `RemoveAll` 금지).
3. **Stage 3 (`reattachCores()` 병렬 프로브)**:
   - `run/cores/*.json` 전체 스캔 → `(session_id, run_id)` / `(session_id, codex_run_id)` 매칭.
   - 심별 전체 복구(`Dial + AUTH + HELLO + REPLAY_DONE`)에 **3초 컨텍스트 타임아웃**을 걸어 병렬 수행.
   - 살아 있는 세션마다 신규 시작과 동일한 공용 헬퍼 **`d.wireLiveSessionLocked(...)`**(`d.sessionMu` 내부) + **`postWireLiveSession(...)`**(`d.sessionMu` 해제 직후) 호출:
     1. (`sessionMu` 내부) `d.sessions.add(s)` + `d.seedDynamicModels(s)`
     2. (`sessionMu` 내부) `hookTokens[id]`·`liveTokens[id]`·`projectAgents.peers[id]`(토큰 파일 `sha256(id)[:16]` 읽기 + `ParentID`/`ParentNodeID` 복원)
     3. (`sessionMu` 내부) `d.projectAgents.activate(s)` + `go d.deliverAgentMessages(peer)` + `d.projectAgents.setRefresh(...)`
     4. (`sessionMu` 내부) `d.trackConversation(s)`
     5. (`sessionMu` 내부) `if parent != "" && parentNode == ""` → `d.reportProjectAgent(s, parent)` + `go d.followProjectAgent(s, parent)` + `d.registerSessionCleanup(s)`
     6. (`sessionMu` 외부) `d.worktreeHooks.noteOccupied(wtRoot)` + `cleanup` 클로저(`cleanup_paths` 화이트리스트 검증) 및 종료 감시 고루틴 재등록(락 역전 방지)
   - `intent == "stopping"` 살아 있는 심 → `CLOSE` + `cleanup()` + `StateStopped` 보존.
   - `intent == "closing"` 살아 있는 심 → `CLOSE` + `cleanup()` + `d.saved[id]` 삭제.
   - `run_id` 불일치 구세대·미등록 고아 심 → `CLOSE` 후 정리.
   - 비호환 버전 또는 3초 타임아웃 심 → 격리 표시(프로세스·파일·토큰 보존).
4. **Stage 4 (선별 GC & Promotion 정리)**:
   - `liveIDs`, `liveTokenKeys = {sha256(id)[:16]}`, `keepBuilds = liveBuilds ∪ {currentBuildHash}` 확정(Stage 1에서 방금 스테이징한 현재 데몬 해시 사본이 `len(liveIDs) == 0`일 때 삭제되지 않도록 보장).
   - 미참조 `run/mcp-*.json`, `run/pi-mcp-*.js`, `run/codex-*.tok`, `hook-tokens/*`, `live-tokens/*`, `agent-tokens/*`, 죽은 `run/cores/*.json`, `CoreSocketDir/*.sock`, 미사용 `run/cores/bin/mako-core-<hash>*`만 선별 삭제.
   - `sweepPendingPromotions(ctx)` 실행(`liveIDs`가 점유 중인 worktree 제외).
5. **Stage 5 (리스너 오픈 & `bootWatchGrace`)**:
   - `hooks.sock`, `live.sock`, `agents.sock`(상시 오픈), `agent-cli.sock`(`sidecar.token` 재사용, `len(liveIDs) == 0`이면 교체), `daemon.sock` 오픈.
   - `len(liveIDs) > 0`이면 `d.approvals.setBootWatchGrace(time.Now().Add(10 * time.Second))` 설정 후 `close(d.ready)`.

### 4.3 헬퍼 연속성 (`internal/agent/helper`)

- **`agent-mcp` 재연결 프록시**: `initialize` + `notifications/initialized` 캐시 → `agents.sock` 단절 시 에이전트 stdio 유지한 채 최대 10초 지수 백오프 재접속 → `agentMCPHello` + 핸드셰이크 투명 재생(합성 응답 소비) → 에이전트 `stdout`으로 **`notifications/tools/list_changed` 1회 합성 전송** → 단절 시점에 in-flight였던 도구 호출은 `-32000: mako daemon restarted; retry if safe` 반환.
- **`hook` 승인 훅 무중단 재시도**:
  - `approvals.ask`(`approvals.go:371-376`)가 데몬 종료(`ctx.Done()`) 또는 세션 비파괴 분리(`<-s.Done()` && `s.Detached()`)로 깨어나면 빈 `{}` 대신 `hookReply{Retry: true}` 반환.
  - `helper.RunHook`은 `Dial` 실패(`ENOENT`/`ECONNREFUSED`/`ECONNRESET`) 또는 `hookReply{Retry: true}` 수신 시 지터 포함 최대 8초 재시도.
  - 새 `makod`는 `bootWatchGrace`(10초) 동안 `watchingSession == false` 및 `watchingQuestions == false`(`AskUserQuestion` 포함)여도 초기 진입부와 1초 틱 모두에서 즉시 `{}`로 기각하지 않고 프런트엔드 재구독을 대기한 뒤 승인 카드를 띄운다.
- **`mako-msg wait` 및 CLI 백오프**: `mako-msg wait`는 대기 중 EOF 발생 시 남은 `--timeout` 내에서 동일 `AfterID`로 자동 재연결한다. 비멱등 쓰기 CLI(`mako-msg send` 등)는 `Dial` 단계만 재시도한다.
- **`live.sock` & `agy-sidecar`**: `live.go`는 일시 복구 중 상태에 `503` 반환(`register.ts`의 404 영구 중단 방지). `agy-sidecar`는 `mako-core`로 실행되며 서버 인증 에러 시 `sidecar.token`을 다시 읽어 짧게 재시도한다.

---

## 5. 보안 모델 및 OS별 구현 명세

- **소켓 경로 파생 및 검증**: `session_id`는 `^[a-zA-Z0-9_-]{1,64}$`, `run_id`는 16-hex 검증 → `file_key = hex(sha256(session_id + "\x00" + run_id)[:16])`. 메타데이터의 임의 경로를 열거나 삭제하지 않고 `file_key`와 화이트리스트 패턴만으로 경로를 계산한다.
- **Unix (macOS / Linux)**:
  - `AF_UNIX`, 디렉터리 `0700`, 소켓·메타 `0600` + `LOCAL_PEERCRED`(macOS) / `SO_PEERCRED`(Linux) 동일 UID 검증 + 256-bit `token` 상수시간 검증.
  - `makoenv.CoreSocketDir(runDir)`: `filepath.Join(runDir, "cores", "<32hex>.sock")` > 96B이면 `/tmp/mako-c-<uid>-<sha256(runDir)[:6]>` 폴백(`Lstat` 비-심볼릭·소유자 UID·`0700` 검증, `sandbox.go` `Hidden` 추가).
  - 분리 실행: `SysProcAttr{Setsid: true}`, 상속 FD 차단(`configPipe`/`readyPipe` 외 전부 close). `stdio`/`exec` 자식은 `Setpgid: true`.
  - **동기식 `procscope.SweepSync`**: `SIGHUP` 후 남은 대상(`Getsid == leader || Getpgid == leader || hasEntry(environ, scope)`)이 0개가 될 때까지(최대 2초 내 `SIGTERM`→`SIGKILL`) **동기적으로 완료**한 뒤에야 코어가 종료한다.
  - **Linux `systemd`**: `makod.service`에 `KillMode=process`(또는 `Delegate=yes` cgroup v2 직접 이동) 적용. `ExtraFiles` 파이프를 깨뜨리는 `systemd-run` 외부 CLI 래퍼는 사용하지 않는다.
- **Windows**:
  - `github.com/Microsoft/go-winio` Named Pipe(`\\.\pipe\mako-core-<dirhash8>-<file_key>`) + 소유자 SID 전용 SDDL DACL(`D:P(A;;GA;;;<USER_SID>)`) + `PIPE_REJECT_REMOTE_CLIENTS` + 256-bit `token`.
  - 분리 실행: `CREATE_NEW_PROCESS_GROUP | CREATE_NO_WINDOW | CREATE_BREAKAWAY_FROM_JOB`(권한 제한 시 breakaway 제외 폴백).
  - **Job Object & ConPTY & `.cmd` 실행**: `pty`/`exec`/`stdio` 3모드 모두 `ComSpec` 배치 래핑(`commandLine` + `envBlock`, npm `.cmd` 에이전트 호환) 및 `CREATE_SUSPENDED` → 심 소유 `JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE` Job Object 할당(비-상속 핸들) → `ResumeThread`를 수행한다. 자식 종료 시 출력 파이프 drain 유예(최대 1초) **후** `ClosePseudoConsole` 및 `TerminateJobObject` 수행.
  - **무잠금 업그레이드**: `makod.exe`는 심·헬퍼 어느 쪽도 잠그지 않으며, `mako-core.exe`는 `run/cores/bin/mako-core-<hash>.exe` 사본으로 실행된다.

---

## 6. 단계별 구현 계획 및 검증 명령

각 Phase는 독립 PR로 머지 가능하며 기존 회귀를 깨지 않도록 설계한다. Phase별 병렬 트랙(Wave)·파일 소유권·세부 실행 절차는 아래 분리 문서를 따른다:

| 단계 | 세부 실행 문서 | 핵심 목표 및 병렬 구성 |
|---|---|---|
| **전체 실행 인덱스** | [`session-core/README.md`](session-core/README.md) | 전체 Phase 간 의존성 DAG, 병렬 Wave 요약표, 검토 보완 사항 매핑 |
| **Phase 0** | [`session-core/phase-0-foundation.md`](session-core/phase-0-foundation.md) | `Detach` 프리미티브, 독립 세션 토큰, HTTP MCP 제거(`agents.sock` 일원화), `procscope`/`helper` 추출 (Wave 1: 4트랙 병렬 → Wave 2: 통합) |
| **Phase 1** | [`session-core/phase-1-core-pty-codex.md`](session-core/phase-1-core-pty-codex.md) | `cmd/mako-core`, `corewire`/`core`(`pty`·`exec`), `Session` 리플레이, 5단계 부팅·4상태 `intent` 복구 (Pre-Gate → Wave 1: 4트랙 병렬 → Wave 2: 2트랙 병렬 → Wave 3: 통합) |
| **Phase 2** | [`session-core/phase-2-acp-stdio.md`](session-core/phase-2-acp-stdio.md) | ACP `--mode stdio` 코어(`wire_id`, `ACK_RECV`, 8 MiB 코얼레싱) 및 `acphttp`/Unix `Detach` 복구 (Pre-Gate → Wave 1: 3트랙 병렬 → Wave 2: 통합) |
| **Phase 3** | [`session-core/phase-3-continuity-cli-gui.md`](session-core/phase-3-continuity-cli-gui.md) | 승인 `Retry`·`bootWatchGrace`, `ShutdownDaemon`(Rev 67), `stop --kill-sessions`, GUI 2액션 `guardStop`, 플랫폼 실기 마감 (Pre-Gate → Wave 1: 4트랙 병렬 → Wave 2: 통합) |

### Phase 0: 생존 기반 정비 및 Breaking Changes (심 도입 전 선행 PR)
- **작업**:
  1. `internal/agent/session`: `Detach()`/`Detached()` 추가, `saved_sessions.go`·`acp_bridge_clients.go` `<-s.Done()` 가드, `agent_cli.go:207-215` `sidecar.token` 종료 삭제 제거.
  2. `internal/app/daemon/{daemon,hook,live,agent_mcp,agent_cli,secret_refs}.go`: `d.hookSecret`·`d.liveSecret` 제거, 독립 256-bit 세션 토큰 파일(`sha256(id)[:16]`), 경로 바인딩/리스너 오픈 분리, 선별 GC 헬퍼 (`sandbox_test.go`, `side_fork_test.go`, `hook_auth_test.go` 갱신 포함).
  3. `listenAgentMCPHTTP` / `agent.StdioMCP` 제거, `agent_mcp.go:439` 가드 제거(`agents.sock` 상시 오픈하되 `mcp.go`·`acp_bridge_clients.go`에서 `builtin.Command != ""`일 때만 내장 서버 주입; 외부 원격 MCP 호환을 위해 `claude.go`의 `s.URL != ""` 분기는 유지), `codex.go`/`capabilities_test.go`/`agent_mcp_test.go`/`acp_bridge_test.go` 정리.
  4. `internal/wire/agentcli`(경량 DTO 분리), `internal/agent/procscope`(Unix `SweepSync` + Win Job Object + `ComSpec` cmdline) 및 `internal/agent/helper`(재연결 `agent-mcp` + `tools/list_changed`, 훅 `Retry`/백오프, `mako-msg wait` 재연결, `agy` `agentapi` 경량 실행기 포함 11개 헬퍼 추출, `daemon.HookMain()` 위임) 작성.
- **검증**: `go test ./internal/wire/agentcli/... ./internal/agent/... ./internal/app/daemon/... ./cmd/mako-gui/... ./internal/sys/makoenv` 및 `CGO_ENABLED=0` 3 OS 크로스 빌드.

### Phase 1: `cmd/mako-core` + PTY/Codex `exec` 심 + 4상태 복구 (핵심 마일스톤)
- **사전 1회 확인**: 실제 `codex` CLI로 활성 턴 도중 두 번째 `NonOriginatingClientName` 클라이언트의 `thread/read` + `thread/resume(excludeTurns=true)` 동작 확인(미지원 시 `thread/read` + rollout JSONL 테일링 보완).
- **작업**:
  1. `internal/sys/makoenv/makoenv.go`(`CoreSocketDir`) + `internal/wire/corewire/`(메타·프레이밍·전송·`CloseAllInDir`) + `internal/agent/core/`(링, `esc_track`, `PrepareBinary` 해시 사본, `pty`/`exec` 호스트, 클라이언트) + `cmd/mako-core/main.go`.
  2. 빌드·배포 통합: `Makefile`(`build`, `dev`), `ggui.toml`, `release/repro-build.sh`, `release/check-bundle.sh`, `.github/workflows/release.yml`, `internal/mesh/sshremote/install.go`(3개 설치 경로 + `mako-core -version`), `e2e/helpers_test.go`(`mako-core` 빌드 + `cleanup()` 시 `corewire.CloseAllInDir`), `e2e/secrets_e2e_test.go`(`mako-core-` prefix 허용), `internal/sys/makoenv/depgraph_test.go`(`TestCoreMinimalTCB`).
  3. `internal/agent/session`: `proc` 인터페이스 추출, `coreProc`, `Spawner`, `AttachCore`, `feedReplay`, 활성 화면 `CHECKPOINT`(+ `ResizeCells`), `SetColors` 초기 가드, `Restart` write-ahead 연동.
  4. `internal/app/daemon`: `daemon.go` 5단계 부팅(I2) + `defer detachAll()`, `saved_sessions.go` 4상태 `intent` + `d.sessionMu` 밖 스폰 + `reattachCores()`(3s/세션 병렬) + `wireLiveSessionLocked`/`postWireLiveSession`, `sandbox.go`(`run/cores`·`CoreSocketDir` `Hidden` + `run/cores/bin` `Readable`), `codex_appserver*.go`(`--mode exec` 전환 + `forceRestartCodexSession` write-ahead + 재부착).
- **검증**:
  - `go test -count=1 ./internal/sys/makoenv ./internal/wire/corewire ./internal/agent/core ./internal/agent/session ./internal/app/daemon`
  - `terminal_test.go` & `close_unix_test.go` `directProc`/`coreProc` 양쪽 통과, `SweepSync` 자손 정리 테스트
  - `e2e`: PTY/Codex `SIGKILL`·`SIGTERM`·4상태 크래시 경합·부재 중 `exit 42` 링거·연속 2회 `SIGKILL`·3초 타임아웃 심 격리·macOS Seatbelt 샌드박스 차단(업그레이드 해시 변경 포함)·`mako-core` footprint <= 5 MB 측정.

### Phase 2: ACP Stdio 심 (`--mode stdio`)
- **작업**:
  1. `internal/agent/core/stdio_host.go`(정규화 JSON-RPC `id`, `wire_id`, `ACK_RECV`, `ACP_CHECKPOINT`, 8 MiB 델타 코얼레싱, `pendingAgentReq`, `ORPHAN_RPC_RESULT`).
  2. `internal/app/daemon/acp_bridge*.go` & `acp_fs.go`: `--mode stdio` 및 로컬 `--mode exec`(`acphttp`/Unix) 전환, `auto` 심 재스폰 협상, `ACP_CHECKPOINT`(`init_raw`/제어 상태/진행 턴) 저장·복원, `b.v1Sess` 복원, v1/v2 분기 `ORPHAN_RPC_RESULT`, `acphttp` `DELETE` 억제 `Detach()`, 재부착 후 구 v1 호스트 터미널 ID 명시적 에러.
- **검증**: ACP v1/v2(`auto` 포함) 모의 에이전트 통합 테스트 — 10,000+ 연속 델타 무데드락, 단절 중 코얼레싱, 진행 중 턴 완료, 승인 카드 재표시, 비멱등 `fs/write` `-32000` 반환, 재부착 후 모델/모드 전환·슬래시 명령·`.acp.jsonl` 무중복 확인.

### Phase 3: 승인/CLI 연속성, `stop --kill-sessions`, GUI·플랫폼 마감
- **작업**:
  1. `approvals.go` `hookReply{Retry}`(`ctx.Done()` + `s.Detached()`) + 10초 `bootWatchGrace`(`watchingSession` + `watchingQuestions`), `live.go` `503` 응답.
  2. `proto/mako/v2/`(`ShutdownDaemon`, `RevisionSessionCore = 67`, `make proto`), `daemon.go` 로컬 전용(`!fromPeer`) 핸들러, `daemonctl`(`corewire.CloseAllInDir` 경유) + `cmd/mako/daemon.go`(`--kill-sessions` 이중 경로), `internal/app/gui/{daemonlink,confirm,settings}.go` + `i18n`(`Restart` 경고 분리 + `Stop` 2액션 `guardStop`).
  3. Claude Code `mako-core agent-mcp` 재초기화 + `tools/list_changed` 실기 확인, Windows 네이티브 실기 검증(`CREATE_SUSPENDED` Job Object, ConPTY drain, Named Pipe DACL, 해시 사본 업그레이드), Linux `systemd` `KillMode=process` 검증.
- **검증**: `make build && make test && make vet`, `(cd app/mobile && GOWORK=off go test ./... && GOWORK=off staticcheck ./...)`, `CGO_ENABLED=0 GOOS={darwin,linux,windows} go build ./cmd/makod ./cmd/mako-core ./cmd/mako`.
