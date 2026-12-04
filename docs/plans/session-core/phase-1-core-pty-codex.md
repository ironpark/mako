# Phase 1 세부 실행 계획서: `cmd/mako-core` + PTY/Codex 심 + 4상태 부팅 복구

상위 문서: [`../session-core-plan.md`](../session-core-plan.md) · 인덱스: [`README.md`](README.md)
선행 조건: [Phase 0](phase-0-foundation.md) 머지 완료 · 목표 PR 단위: **핵심 마일스톤 PR (PTY + Codex 무중단 생존 달성)**

---

## 1. 단계 목표 및 범위

초경량 런타임·헬퍼 바이너리 **`cmd/mako-core`**(~3~5 MB)와 **`--mode pty` / `--mode exec` 코어 호스트**, **`Session` 사일런트 리플레이·경량 활성 화면 체크포인트**, **4상태 Write-Ahead `intent` + 5단계 부팅 복구(불변식 I2)**, 그리고 **전 플랫폼 빌드·번들·원격 SSH 설치 파이프라인**을 완성한다.

Phase 1 완료 시점부터 `makod`가 `SIGKILL`·패닉·`SIGTERM`·업그레이드로 재시작되어도 실행 중인 모든 로컬 PTY 에이전트(Claude, Gemini, OpenCode, Pi, Agy, Shell 등)와 Codex(`app-server` + TUI 쌍) 세션이 중단 없이 `StateRunning`으로 자동 재부착된다.

---

## 2. Phase 1 내부 병렬 실행 분류 (Pre-Gate + 3 Waves)

Phase 1은 규모가 가장 크므로 **짧은 선행 계약 고정(Pre-Gate `P1-0`)** 직후 **4개 트랙 병렬(Wave 1) → 2개 트랙 병렬(Wave 2) → 최종 데몬 부팅/E2E 통합(Wave 3)**으로 분리해 병렬 효율을 극대화한다.

```mermaid
flowchart TD
    P10["Pre-Gate P1-0 (선행 고정)<br/>1. Codex 동시 구독 실기 확인<br/>2. makoenv.CoreSocketDir + internal/wire/corewire 계약 스텁"]

    subgraph W1["Wave 1: 4개 트랙 완전 병렬 진행 (파일 중복 0%)"]
        P1A["Track P1-A<br/>corewire 완성 + internal/agent/core<br/>(ring, esc_track, PrepareBinary, pty/exec host, client)<br/>+ cmd/mako-core"]
        P1B["Track P1-B<br/>internal/agent/session<br/>proc 인터페이스, Spawner, feedReplay,<br/>activeScreenCheckpoint, SetColors 가드"]
        P1C["Track P1-C<br/>빌드·릴리스·패키징·SSH 설치<br/>Makefile, ggui.toml, repro-build,<br/>check-bundle, release.yml, sshremote, depgraph"]
        P1D["Track P1-D<br/>데몬 격리·GC 모듈<br/>daemon/sandbox.go (Seatbelt I7) +<br/>daemon/core_gc.go (선별 GC 헬퍼)"]
    end

    subgraph W2["Wave 2: 2개 트랙 병렬 결합 (파일 중복 0%)"]
        P1E["Track P1-E<br/>internal/agent/session/core_proc.go<br/>Session ↔ core.Client 실결합 & 터미널 회귀 검증"]
        P1F["Track P1-F<br/>internal/app/daemon/codex_appserver*.go<br/>--mode exec 서버 심 전환 & 재부착 어댑터"]
    end

    subgraph W3["Wave 3: 직렬 통합 및 E2E"]
        P1G["Track P1-G<br/>daemon.go 5단계 부팅(I2) + saved_sessions.go 4상태 intent/reattachCores<br/>+ e2e 생존/크래시/샌드박스/Footprint 검증"]
    end

    P10 --> P1A
    P10 --> P1B
    P10 --> P1C
    P10 --> P1D

    P1A --> P1E
    P1B --> P1E
    P1A --> P1F

    P1C --> P1G
    P1D --> P1G
    P1E --> P1G
    P1F --> P1G
```

### Wave별 파일 소유권 매트릭스

| 단계 | 트랙 | 병렬 여부 | 독점 소유(신규·수정) 파일 경로 | 비고 (충돌 방지 경계) |
|---|---|---|---|---|
| **Pre-Gate** | **P1-0** | 선행 고정 | `internal/sys/makoenv/{makoenv.go,makoenv_test.go}`<br/>`internal/wire/corewire/{meta.go,protocol.go}`<br/>`cmd/mako-core/main.go` (`-version` + `helper.Dispatch` 최소 스텁) | Wave 1 4개 트랙이 동시에 컴파일·빌드 가능하도록 기반 제공 |
| **Wave 1** | **P1-A** (`core` + `mako-core`) | 병렬 가능 | `internal/wire/corewire/**`<br/>`internal/agent/core/**` (`stdio_host.go` 제외)<br/>`cmd/mako-core/main.go` | `session`·`daemon` 미수정 |
| **Wave 1** | **P1-B** (`session` 리플레이) | 병렬 가능 | `internal/agent/session/{proc.go,proc_unix.go,proc_windows.go,checkpoint.go,replay.go,session.go,terminal_test.go,close_unix_test.go,replay_test.go}` | 인메모리 mock `CoreStream`으로 선검증 (`core_proc.go` 실결합은 Wave 2 `P1-E`) |
| **Wave 1** | **P1-C** (빌드·배포·SSH·TCB) | 병렬 가능 | `Makefile`, `ggui.toml`<br/>`release/{repro-build.sh,check-bundle.sh}`<br/>`.github/workflows/release.yml`<br/>`internal/mesh/sshremote/{install.go,install_test.go}`<br/>`internal/sys/makoenv/depgraph_test.go` | `P1-0`의 `cmd/mako-core` 스텁만으로 즉시 빌드·검증 가능 |
| **Wave 1** | **P1-D** (샌드박스 & 선별 GC) | 병렬 가능 | `internal/app/daemon/{sandbox.go,sandbox_test.go}`<br/>`internal/app/daemon/{core_gc.go,core_gc_test.go}` | `daemon.go`·`saved_sessions.go` 미수정 |
| **Wave 2** | **P1-E** (`session` ↔ `core`) | `P1-F`와 병렬 | `internal/agent/session/{core_proc.go,core_proc_test.go,terminal_test.go,close_unix_test.go}` | `internal/agent/session`만 수정 |
| **Wave 2** | **P1-F** (`codex` 심 전환) | `P1-E`와 병렬 | `internal/app/daemon/codex_appserver*.go` | `codex_appserver*.go`만 수정 |
| **Wave 3** | **P1-G** (부팅·수명 통합 & E2E) | 최종 합류 | `internal/app/daemon/{daemon.go,saved_sessions.go,reattach.go,reattach_test.go}`<br/>`e2e/{helpers_test.go,secrets_e2e_test.go,session_core_e2e_test.go}` | 전체 배선 및 E2E 완결 |

---

## 3. Pre-Gate 및 트랙별 세부 작업 명세

### Pre-Gate P1-0: 선행 실기 확인 및 공용 와이어 계약 고정

1. **Codex `NonOriginatingClientName` 동시 구독 1회 실기 확인**:
   - 실제 `codex app-server` + `codex --remote` 활성 턴 실행 도중 두 번째 `AppServerClient`(`Initialize(NonOriginatingClientName, ...)`)로 접속해 `thread/loaded/list` → `thread/read(includeTurns=true)` → `thread/resume(excludeTurns=true)` 호출 시 TUI 연결 끊김 없이 실시간 이벤트가 수신되는지 확인한다(미지원 시 `thread/read` + rollout JSONL 테일링 폴백을 `P1-F` 스펙으로 확정).
2. **`makoenv.CoreSocketDir(runDir string)` 추가 (`internal/sys/makoenv/makoenv.go`)**:
   - `filepath.Join(runDir, "cores", strings.Repeat("a", 32)+".sock")` 길이가 96바이트 초과 시 `/tmp/mako-c-<uid>-<sha256(runDir)[:6]>` 반환.
   - 폴백 디렉터리 보안 검증 함수 `EnsureCoreSocketDir(runDir string) (string, error)` 제공: `os.Lstat`으로 심볼릭 링크 거부, 소유자 UID == `os.Getuid()`, 퍼미션 `0700` 강제.
3. **`internal/wire/corewire` 스키마 및 프레이밍 정의**:
   - `TestMeshLayerBoundary`([depgraph_test.go](../../../internal/sys/makoenv/depgraph_test.go))를 준수해 Phase 1(`e2e` 정리)과 Phase 3(`daemonctl.Stop`)에서도 호스트 코드 없이 사용할 수 있도록 `BootConfig`, `ReadyResult`, `Metadata`, `CodexMeta`, `ACPMeta`, `FileKey(sessionID, runID)`, 8바이트 프레임 리더/라이터(`0x01`~`0x25`)를 `internal/wire/corewire`에 정의한다.
4. **`cmd/mako-core/main.go` 최소 스텁**:
   - `-version` (`"mako-core " + config.Version`) 및 `helper.Dispatch(os.Args[1:])` 진입점 생성(`--mode` 플래그는 `P1-A`에서 연결).

---

### Track P1-A: `corewire` 전송 + `internal/agent/core` 호스트/클라이언트 + `cmd/mako-core` (Wave 1)

1. **전송 및 제어 클라이언트 (`internal/wire/corewire`)**:
   - Unix: `AF_UNIX` `0600` 리스너 + `LOCAL_PEERCRED`(macOS `XUcred.Uid`) / `SO_PEERCRED`(Linux `Ucred.Uid`) 동일 UID 검증 + 256-bit `token` `subtle.ConstantTimeCompare`.
   - Windows: `go-winio` Named Pipe `\\.\pipe\mako-core-<dirhash8>-<file_key>` + 현재 사용자 SID 전용 SDDL DACL `D:P(A;;GA;;;<USER_SID>)` + `PIPE_REJECT_REMOTE_CLIENTS` + 256-bit `token`.
   - `CloseAllInDir(ctx context.Context, runDir string, grace time.Duration) (closed int, err error)`: `run/cores/*.json`의 살아 있는 코어에 `AUTH` + `CLOSE`를 보내 정리하는 공용 제어 함수(테스트 `t.Cleanup` 및 Phase 3 `daemonctl` 공용).
2. **`PrepareBinary(runDir string)` (`internal/agent/core/binary.go`)**:
   - 탐색 순서: `MAKO_CORE_BIN` → 실행 파일 인접 `mako-core(.exe)` → `exec.LookPath("mako-core")`.
   - SHA-256 앞 12-hex(`buildHash`) 산출 → `run/cores/bin/mako-core-<buildHash>(.exe)` 스테이징(존재+크기 일치 시 재사용, Unix 동일 FS 하드링크 우선 → 임시 파일 복사 후 `0700` 원자적 `Rename`).
3. **링 버퍼 & 무상태 ESC 추적기 (`ring.go`, `esc_track.go`)**:
   - 4 MiB 바이트 링 버퍼(`ring_start_seq`, `head_seq` 단조 증가 `uint64`).
   - `esc_track.go` (~60 LOC): `Ground`, `Escape`, `CSI`, `String(OSC/DCS/APC/PM)` 최소 상태기로 청크별 마지막 `Ground` + 유효 UTF-8 안전 오프셋과 `TrackedModes{AltScreen, BracketedPaste, KittyKbdDepth}` 실시간 갱신.
4. **호스트 공통 수명 및 `--mode pty` / `--mode exec` (`host.go`, `pty_unix.go`, `pty_windows.go`, `exec_host.go`)**:
   - 익명 파이프(`BootConfig` 1회 수신 → 즉시 close) + `ReadyResult` 파이프 응답 + `Metadata` 원자적 기록(`0600`).
   - 단일 컨트롤러 불변식(I3): 새 `AUTH` 성공 시 `control_gen++`, 구 컨트롤러 연결 즉시 close.
   - `pty` 호스트:
     - Unix: `Setsid` 분리된 심 내부에서 PTY 마스터/슬레이브 생성, `TIOCGPGRP` 비차단 주기 폴링/이벤트로 `IDLE_CHANGED` 푸시, `RESIZE` 수신 시 구 크기 `CHECKPOINT` 즉시 무효화.
     - Windows: `procscope.FormatWindowsCommandLine` + `BuildWindowsEnvBlock` 적용, `CREATE_SUSPENDED` → `procscope` Job Object 할당 → `ResumeThread`. 자식 종료 시 출력 파이프 최대 1초 drain 완료 **후** `ClosePseudoConsole` 및 `TerminateJobObject` 호출.
   - `exec` 호스트 (`codex app-server` 및 로컬 `acphttp` 서버용):
     - `stdin = /dev/null`, `stdout = /dev/null`, `stderr`는 프로세스 수명 내내 drain하며 64 KiB 링 버퍼 + `OUTPUT` 실시간 프레임 스트리밍. `UPDATE_META`로 `{codex, acp, cleanup_paths}` 부분 갱신 지원.
   - 종료·링거·회수:
     - 컨트롤러 연결 중 자연 종료 → `EXITED` 전송 후 심 종료.
     - 컨트롤러 부재 중 자연 종료 → `Metadata{Exited: true, ExitCode, ExitedAt}` 원자적 저장 후 링거 유지(최대 유휴 TTL 후 자동 종료 또는 재부착 데몬의 `REAP` 수신 시 즉시 종료).
     - `CLOSE {grace_ms}` 수신 → 자식 종료 시그널 → `procscope.SweepSync`(Unix) / Job 종료(Windows) 완료 대기 → 소켓·메타 정리 후 심 종료.
5. **`cmd/mako-core/main.go` 완성**: `--mode pty|exec --meta <path>` 실행 배선.
6. **검증**: `go test -race -count=1 ./internal/wire/corewire/... ./internal/agent/core/...`

---

### Track P1-B: `internal/agent/session` `proc` 추상화 및 사일런트 리플레이/체크포인트 (Wave 1)

1. **`proc` 인터페이스 및 `Spawner` 추출 (`proc.go`, `proc_unix.go`, `proc_windows.go`)**:
   - 기존 OS별 `*proc` 구조체를 `*directProc`로 개명하고 `proc` 인터페이스(`Read`, `Write`, `Close`, `detach`, `resize`, `pid`, `kill`, `wait`, `idle`, `endOutput`, `sweepsInternally`, `sendCheckpoint`)를 만족시킨다(`directProc.detach()`는 `Close()` 위임, `sweepsInternally()`는 `false`).
   - `Spec.Spawner` 인터페이스 도입: `Session.Start` 및 `Session.Restart`(`runRestart`)가 새 프로세스를 띄울 때 `Spawner.Spawn(ctx, SpawnRequest)`를 경유해 데몬의 Write-Ahead 갱신과 연결되도록 한다.
2. **경량 활성 화면 체크포인트 (`checkpoint.go`)**:
   - `activeScreenCheckpointLocked()`: 스크롤백을 제외한 활성 화면(`t.ActiveScreen()` `Rows()` 줄, `Unwrap: false`, `Cursor: true`) + `modesAround(t, ...)` 생성, 남은 512 KiB 예산 내일 때만 `kitty.Replay(t)` 포함.
   - 전송 트리거: (a) 30초 경과 또는 512 KiB 출력 누적, (b) `ResizeCells` 완료 직후, (c) `Detach()` 직전.
3. **사일런트 리플레이 & 3단계 복원 & `SetColors` 가드 (`replay.go`, `session.go`)**:
   - `feedReplay([]byte)`: `s.term.Write` 후 `stream`을 drain하며 `StreamEventTitleChanged`만 반영하고 `queueRepliesLocked`(PTY stdin 자동 응답), `s.bells`, `s.notice`, `ProgressStateRemove` 발화를 전부 억제한다(불변식 I5).
   - `AttachCore` 3단계 분기 구현:
     - Case 1 (`ring_start_seq == 0`): `[0, head_seq]` 전체 `feedReplay`.
     - Case 2 (`has_checkpoint && checkpoint_seq >= ring_start_seq` && 크기 일치): `CHECKPOINT_DATA` → `[checkpoint_seq, head_seq]` `feedReplay`.
     - Case 3 (4 MiB 초과 폭주 또는 크기 불일치): `HELLO.tracked_modes`로 DEC `?1049`/`?2004`/Kitty 키보드 깊이 선주입 → 첫 안전 `Ground`+UTF-8 경계부터 `feedReplay` → `AltScreen == true`이면 동일 크기 `RESIZE` 1회 전송으로 TUI 재드로우 유도.
   - `AttachCore` 세션은 초기 `s.colorsSynced = false`에서 첫 `SetColors` 호출 시 팔레트·`s.scheme`만 저장하고 Mode 2031 PTY 알림을 발행하지 않는다.
   - `Session.PID()`는 항상 `agent_pid`를 반환한다(불변식 I6).
4. **검증**: 인메모리 mock `proc`/스트림 기반 `replay_test.go` (DA1/OSC 10/11 쿼리 무응답, 벨 무발화, Case 1/2/3 화면 일치 검증).

---

### Track P1-C: 빌드·패키징·릴리스·원격 SSH 설치·TCB 가드 (Wave 1)

1. **로컬 및 데스크톱 번들 설정**:
   - `Makefile`: `build` 및 `dev` 타깃에 `go build -ldflags "$(LDFLAGS)" -o bin/mako-core$(EXE) ./cmd/mako-core` 추가.
   - `ggui.toml`: `[[build.binaries]]`에 `{ name = "mako-core", package = "./cmd/mako-core" }` 추가.
2. **릴리스 및 번들 검증 스크립트**:
   - `release/check-bundle.sh`: `$app/Contents/MacOS/mako-core` 실행 가능 여부(`-x`) 검증 추가.
   - `release/repro-build.sh` 및 `.github/workflows/release.yml`: CLI 아카이브(`for bin in mako makod mako-core`), `mako-core -version` 검증, macOS `.app`, Windows `.zip`/인스톨러(`mako-core.exe`), Linux `.tar.gz`/`.deb`/`.rpm`(`usr/bin/mako-core`) 전 경로에 포함 및 `verify_binary` 수행.
3. **원격 SSH 호스트 동반 설치 (`internal/mesh/sshremote/install.go`)**:
   - `InstallMakod`의 3가지 설치 경로(`upload-local`, `cross-compile`, `remote-go-install`) 모두에서 대상 디렉터리에 `mako-core`를 동반 업로드/빌드/설치하고 원격 `mako-core -version` 출력을 검증한다.
4. **컴파일 타임 TCB 가드 완성 (`internal/sys/makoenv/depgraph_test.go`)**:
   - `TestCoreMinimalTCB` 대상에 `cmd/mako-core`, `internal/wire/corewire`, `internal/agent/core`을 추가.
   - `cmd/mako-core` 바이너리 크기 <= 8 MB(스트립 기준 ~3~5 MB) 확인.

---

### Track P1-D: Seatbelt 샌드박스 격리(I7) 및 선별 GC 순수 모듈 (Wave 1)

1. **`internal/app/daemon/sandbox.go` 갱신 (불변식 I7 + 업그레이드 호환)**:
   - `hidden`에 `filepath.Join(run, "cores")` 및 폴백 `makoenv.CoreSocketDir(run)`(`run` 외부일 때)을 추가해 모든 심 제어 소켓(`*.sock`)과 메타/토큰(`*.json`) 접근을 원천 차단한다.
   - `readable`에 실행 바이너리 전용 하위 폴더 `filepath.Join(run, "cores", "bin")`을 추가한다(`run` 전체는 이미 `ReadOnly`이므로 쓰기 불가). 이로써 데몬이 `hash1 → hash2`로 업그레이드되어 `run/clip/{mako-msg,pbcopy,...}` 래퍼가 새 `mako-core-<hash2>`를 가리켜도 살아 있던 샌드박스 세션의 CLI 헬퍼 실행이 `EPERM` 없이 동작한다.
   - `sandbox_test.go`: 샌드박스 내부 프로세스가 `run/cores/*.json` 읽기 및 코어 소켓 `connect` 시 거부되고 `run/cores/bin/mako-core-<hash2>` 실행은 허용되는지 검증.
2. **선별 GC 모듈 (`internal/app/daemon/core_gc.go`)**:
   - 입력: `runDir string`, `currentBuildHash string`, `live Metadatas/IDs`, `quarantined Metadatas`.
   - 보존 집합 계산: `keepSessionIDs = liveIDs ∪ quarantinedIDs`, `keepBuilds = liveBuilds ∪ quarantinedBuilds ∪ {currentBuildHash}` (**주의**: `currentBuildHash` 필수 포함 — `len(liveIDs) == 0`일 때 Stage 1에서 스테이징한 자기 바이너리 삭제 방지!).
   - 미참조 `run/mcp-*.json`, `run/pi-mcp-*.js`, `run/codex-*.tok`, `{hook,live,agent}-tokens/*`, 죽은 `run/cores/*.json`, 고아 `CoreSocketDir/*.sock`, 미사용 `run/cores/bin/mako-core-*`만 안전하게 삭제하는 순수 함수 및 단위 테스트 작성.

---

### Track P1-E (`Session` ↔ `core.Client` 실결합) & Track P1-F (`codex` `--mode exec` 전환) (Wave 2 — 2트랙 병렬)

#### Track P1-E (`internal/agent/session/core_proc.go`):
- `core.Client`를 감싸는 `coreProc` 구현(`detach()`는 최종 `CHECKPOINT` 전송 후 소켓만 close, `Close()`는 `CLOSE` 프레임 전송 및 완료 대기, `idle()`은 `IDLE_CHANGED`로 갱신되는 `atomic.Bool` 즉시 반환, `sweepsInternally() == true`).
- `terminal_test.go` 및 `close_unix_test.go`를 `{directProc, coreProc}` 테이블 테스트로 확장해 양쪽 100% 통과 검증 + 손자 프로세스 `SweepSync` 종료 검증.

#### Track P1-F (`internal/app/daemon/codex_appserver*.go`):
- `codex app-server`를 직접 `exec.Cmd` 대신 `role: "codex-server"`, `--mode exec` 심으로 스폰.
  - Unix: 최초 생성 시에만 소켓 `unlink`; 재부착 시 `unlink` 금지 후 `DialAppServerUnix`만 수행.
  - Windows: `waitReady`가 서버 코어의 실시간 stderr `OUTPUT` 스트림에서 `ws://127.0.0.1:\d+`를 파싱하고 `UPDATE_META`로 `CodexMeta{Transport: "ws", Addr: wsURL, TokenFile: tokPath}` 저장.
- `reattachCodexBridge`: 서버 코어(`codex_run_id`) 확인 → `DialAppServerUnix`/`WS` → `Initialize(NonOriginatingClientName, ...)` → `thread/loaded/list` + `thread/read(includeTurns=true)` 상태 동기화(`waitingOnApproval` 포함) → 확정 `threadID`에 `thread/resume(excludeTurns=true)` 구독 재개.
- `forceRestartCodexSession`: 새 서버/TUI 심 스폰 전 `sessions.json`의 `codex_run_id`/`run_id` Write-Ahead 콜백 연동.

---

### Track P1-G: 5단계 부팅 시퀀스(I2), 4상태 `intent` 배선, 및 E2E 검증 (Wave 3)

1. **`saved_sessions.go` 4상태 Write-Ahead & `d.sessionMu` 밖 스폰**:
   - `savedSession`/`savedJSON`에 `RunID`, `CodexRunID`, `Intent`(`"" | "starting" | "live" | "stopping" | "closing"`) 추가.
   - Start/Restart 시 `d.sessionMu` 안에서 `intent = "starting"` + 새 `run_id`(`codex_run_id`) 저장 후 **락을 해제한 상태**에서 심 스폰·핸드셰이크 수행 → 재획득 후 `intent = "live"` 저장 + `wireLiveSessionLocked` 호출.
   - Sleep/Switch/Promote 전단계는 `intent = "stopping"`, `CloseSession`은 `intent = "closing"` 선저장 후 심 `CLOSE` 수행.
2. **`daemon.go` 5단계 부팅 순서(불변식 I2) 및 `defer detachAll()`**:
   - **Stage 1**: `DirLock` 획득 + `core.PrepareBinary(run)` (`d.coreBinary = dst`, `d.hookBinary = dst`).
   - **Stage 2**: `loadSessions`, `loadSandboxedWorktrees`, `worktreeHooks.load`, `hosts.load`, `workspace/pluginConfigSync/agentSync/layouts/projects.load`, `syncWorkspaceProjects`, `projectAgents.messages.load` + `messages.start`, 토큰 디렉터리 경로 바인딩(`RemoveAll` 금지).
   - **Stage 3**: `reattachCores(ctx, run)` — 세션별 3초 타임아웃 병렬 복구; `intent`별 분기(`live`/`starting` → `wireLiveSessionLocked` + 락 해제 후 `postWireLiveSession`으로 `worktreeHooks.noteOccupied` 및 `<-s.Done()` 감시 고루틴 등록; `stopping` → `CLOSE` 후 `StateStopped` 보존; `closing` → `CLOSE` 후 `d.saved` 삭제; 구 `run_id`/고아 심 → `CLOSE`; 버전 불일치/3초 타임아웃 → 격리 보존).
   - **Stage 4**: `core_gc.go` 선별 GC 실행(`keepBuilds`에 `currentBuildHash` 포함) + `sweepPendingPromotions(ctx)`(`liveIDs` 점유 worktree 제외).
   - **Stage 5**: `hooks.sock`, `live.sock`, `agents.sock`, `agent-cli.sock`(`len(liveIDs) > 0`이면 기존 `sidecar.token` 재사용), `daemon.sock` 오픈 + `close(d.ready)`.
   - 종료 `defer`: `closeAll()` / `closeAllCodexBridges()` → `detachAll()` / `detachAllCodexBridges()`.
3. **`e2e/` 수정 및 생존 시나리오 스위트 (`e2e/helpers_test.go`, `e2e/secrets_e2e_test.go`, `e2e/session_core_e2e_test.go`)**:
   - `e2e/helpers_test.go`: `TestMain`에서 `cmd/mako-core`도 `binDir/mako-core`로 함께 빌드; `daemonHandle.cleanup()` 말미에 `corewire.CloseAllInDir`을 호출해 `Detach` 테스트 후 잔여 `mako-core` 프로세스 누수 원천 차단.
   - `e2e/secrets_e2e_test.go:268`: `srv.Command` 기본 파일명 검증을 `mako-core-` prefix(또는 `makod`) 호환으로 갱신.
   - `e2e/session_core_e2e_test.go`:
     1. PTY 에이전트 활성 출력 중 `makod` `SIGKILL` → 재기동 → `StateRunning`, 동일 `agent_pid`, 화면/출력 연속성 검증.
     2. `makod` 정상 `SIGTERM` 종료 → `Detach` 유지 → 재기동 재부착 검증.
     3. 4상태(`starting`, `stopping`, `closing`) 중간 크래시 시뮬레이션 → 재부착 시 의도대로 복구/정리 검증.
     4. 데몬 부재 중 자식 `exit 42` 종료(링거) → 재기동 시 종료 코드 `42` 회수 및 `REAP` 정리 검증.
     5. 연속 2회 `SIGKILL` 재부착 검증.
     6. 응답 없는 멈춘 코어 소켓 → 3초 타임아웃 격리 후 데몬 정상 부팅 검증.
     7. macOS Seatbelt 샌드박스 내부에서 코어 소켓/메타 접근 차단 + 데몬 해시 변경(`hash1 → hash2`) 후 `mako-msg` 실행 성공 검증.
     8. 유휴 `mako-core --mode pty` 프로세스 RSS <= 5 MB 검증.

---

## 4. Phase 1 완료 게이트 (Acceptance Criteria)

- [ ] `go test -race -count=1 ./internal/sys/makoenv ./internal/wire/corewire/... ./internal/agent/core/... ./internal/agent/session/... ./internal/app/daemon/...` 통과
- [ ] `go test -count=1 ./e2e/...` 전 시나리오 통과 및 테스트 종료 후 잔여 `mako-core` 프로세스 0개 확인
- [ ] `TestCoreMinimalTCB` (`cmd/mako-core`, `corewire`, `core`, `helper`, `procscope`) 통과
- [ ] `make build` 및 macOS `make app && ./release/check-bundle.sh` 통과
- [ ] 3 OS 무-CGO 크로스 빌드(`darwin`, `linux`, `windows`) 통과
