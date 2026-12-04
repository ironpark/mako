# Phase 3 세부 실행 계획서: 승인/CLI 연속성, `stop --kill-sessions`, GUI·플랫폼 마감

상위 문서: [`../session-core-plan.md`](../session-core-plan.md) · 인덱스: [`README.md`](README.md)
선행 조건: [Phase 1](phase-1-core-pty-codex.md) 머지 완료 *(트랙 `P3-0/B/C`는 [Phase 2](phase-2-acp-stdio.md)와 동시 개발 가능, 최종 통합은 Phase 2 머지 후 완료)*
목표 PR 단위: **사용자 제어(`--kill-sessions` / GUI `guardStop`), 승인 무중단, 실기 검증 최종 마감 PR (`RevisionSessionCore = 67`)**

---

## 1. 단계 목표 및 범위

1. **승인 훅 및 라이브 소켓 무중단 연속성**: `makod` 재시작 순간 걸려 있던 도구 승인(`PermissionRequest`) 및 질문(`AskUserQuestion`) 훅이 기각(`{}`)되지 않고 새 `makod`와 프런트엔드 재구독(`bootWatchGrace` 10초)까지 살아남아 승인 카드를 그대로 복원한다. `live.sock`도 복구 과도기에 `404` 대신 `503`을 반환해 확장 모듈의 영구 폴링 중단을 막는다.
2. **명시적 전체 종료 제어 (`RevisionSessionCore = 67`)**: 로컬 전용 `ShutdownDaemon{kill_sessions}` RPC, 데몬 부재/무응답 시 `daemonctl` 직접 심 정리 이중 경로(`mako daemon stop --kill-sessions`), GUI 2액션 `guardStop` 모달(및 `Restart` 비파괴 분리)을 완성한다.
3. **실기·플랫폼 마감**: Claude Code `mako-core agent-mcp` 실기 재초기화 확인, Windows 네이티브 실기(Job Object, ConPTY drain, Named Pipe DACL, 무잠금 업그레이드), Linux `systemd` `KillMode=process` 검증을 완료한다.

---

## 2. Phase 3 내부 병렬 실행 분류 (Pre-Gate + 2 Waves)

5~10분 소요되는 **Proto 코드 생성(`P3-0`)**만 먼저 고정하면, **데몬(`P3-A`), CLI/daemonctl(`P3-B`), GUI/i18n(`P3-C`), 플랫폼·실기 검증(`P3-D`) 4개 트랙이 완전히 다른 디렉터리를 소유하므로 100% 병렬 진행**할 수 있다.

```mermaid
flowchart TD
    P30["Pre-Gate P3-0 (선행 고정)<br/>proto/mako/v2 ShutdownDaemon (208/209)<br/>RevisionSessionCore = 67 + make proto"]

    subgraph W1["Wave 1: 4개 트랙 완전 병렬 진행 (파일 중복 0%)"]
        P3A["Track P3-A (데몬)<br/>approvals.go Retry + bootWatchGrace(10s)<br/>live.go 503 응답<br/>daemon.go !fromPeer ShutdownDaemon 핸들러"]
        P3B["Track P3-B (CLI & daemonctl)<br/>mesh/client ShutdownDaemon 메서드<br/>mesh/daemonctl 이중 경로(RPC + corewire.CloseAllInDir)<br/>cmd/mako/daemon.go --kill-sessions 플래그"]
        P3C["Track P3-C (GUI & 다국어)<br/>gui/confirm.go 2액션 확장<br/>gui/{daemonlink,detach,settings}.go<br/>Restart 경고 분리 + Stop 2버튼 guardStop + ko.go"]
        P3D["Track P3-D (플랫폼·실기·systemd)<br/>Claude agent-mcp 실기 검증<br/>Windows 네이티브 실기 체크리스트/테스트<br/>Linux systemd KillMode=process 문서·유닛 검증"]
    end

    subgraph W2["Wave 2: 직렬 통합 및 릴리스 검증"]
        P3E["Track P3-E<br/>CLI/GUI/Daemon E2E (stop vs --kill-sessions, IVNP 피어 거부)<br/>make build/test/vet + app/mobile + 3 OS 크로스 빌드"]
    end

    P30 --> P3A
    P30 --> P3B
    P30 --> P3C
    P30 --> P3D

    P3A --> P3E
    P3B --> P3E
    P3C --> P3E
    P3D --> P3E
```

### Wave별 파일 소유권 매트릭스

| 단계 | 트랙 | 병렬 여부 | 독점 소유(신규·수정) 파일 경로 | 비고 (충돌 방지 경계) |
|---|---|---|---|---|
| **Pre-Gate** | **P3-0** (Proto 생성) | 선행 고정 | `proto/mako/v2/{mesh.proto,envelope.proto}`<br/>`internal/wire/protocol/{agent.go,*.pb.go}`<br/>`app/android/**` (`make proto` 산출물) | 모든 하위 트랙의 프로토콜 타입 고정 |
| **Wave 1** | **P3-A** (데몬 승인·라이브·RPC) | 병렬 가능 | `internal/app/daemon/{approvals.go,approvals_test.go,live.go,live_test.go,daemon.go}` | `internal/app/daemon` 독점 |
| **Wave 1** | **P3-B** (`client`·`daemonctl`·CLI) | 병렬 가능 | `internal/mesh/client/**`<br/>`internal/mesh/daemonctl/{daemonctl.go,daemonctl_test.go}`<br/>`cmd/mako/{daemon.go,daemon_test.go}` | `internal/mesh/*` 및 `cmd/mako` 독점 (`TestMeshLayerBoundary` 준수) |
| **Wave 1** | **P3-C** (GUI & i18n) | 병렬 가능 | `internal/app/gui/{confirm.go,widgets_alert.go,daemonlink.go,detach.go,settings.go,daemonlink_test.go}`<br/>`internal/app/gui/i18n/ko.go` | `internal/app/gui` 독점 |
| **Wave 1** | **P3-D** (플랫폼·실기·문서) | 병렬 가능 | `docs/usage.md` *(데몬 중지 플래그·systemd 안내)*<br/>실기 검증 스크립트 및 플랫폼별 테스트 | 코드 패키지 충돌 없음 |
| **Wave 2** | **P3-E** (최종 E2E 및 검증) | Wave 1 완료 후 | `e2e/{daemon_cli_test.go,daemon_stop_kill_sessions_test.go}` | 전 계층 통합 검증 |

---

## 3. Pre-Gate 및 트랙별 세부 작업 명세

### Pre-Gate P3-0: 프로토콜 스키마 개정 (`RevisionSessionCore = 67`)

1. **`proto/mako/v2/mesh.proto`**:
   ```protobuf
   // ShutdownDaemon requests graceful local daemon shutdown (Revision 67).
   // Accepted on local front-end streams only (!fromPeer).
   message ShutdownDaemon {
     bool kill_sessions = 1; // false: Detach live sessions; true: Close all local sessions before exit
   }

   message ShutdownDaemonResult {
     uint32 closed_sessions = 1;
   }
   ```
2. **`proto/mako/v2/envelope.proto`**:
   - `Envelope.body` `oneof`에 `ShutdownDaemon shutdown_daemon = 208;`, `ShutdownDaemonResult shutdown_daemon_result = 209;` 추가.
3. **`internal/wire/protocol/agent.go`**:
   - `const Revision = 67`, `const RevisionSessionCore = 67` 선언 및 주석 추가.
4. **코드 생성 및 린트**: `make proto` 실행(Go `internal/wire/protocol/*.pb.go` 및 `app/android` 바인딩 동시 갱신 확인).

---

### Track P3-A: 승인 연속성(`Retry` + `bootWatchGrace`), `live.sock` `503`, `ShutdownDaemon` 서버 핸들러 (Wave 1)

1. **`approvals.go` 무중단 재시도 및 `bootWatchGrace`(10초)**:
   - **종료 경합 방지 (`approvals.go:371-376`)**:
     - `case <-ctx.Done():` → `return agentcli.HookReply{Retry: true}`
     - `case <-s.Done():` → **`if s.Detached() { return agentcli.HookReply{Retry: true} }`**; 자연 종료/명시적 `Close`일 때만 `return agentcli.HookReply{}` 반환(데몬 종료 시 `s.Detach()`와 `ctx.Done()` 순서 경합으로 승인이 유실되는 버그 방지!).
   - **`bootWatchGrace` (`approvals.go:300-306, 366-370`)**:
     - Stage 5(`daemon.go`)에서 `len(liveIDs) > 0`이면 `d.approvals.setBootWatchGrace(time.Now().Add(10 * time.Second))` 설정.
     - 유예 시각 이전에는 초기 진입부([approvals.go:300-306](../../../internal/app/daemon/approvals.go#L300-L306))에서 **`watchingSession(id)` 또는 `watchingQuestions(id)`(`AskUserQuestion` 포함!)**가 `false`여도 즉시 기각하지 않고 `pending`에 등록하며, 1초 틱(`tick.C`)에서도 유예 만료 전에는 `watching* == false` 기각을 보류한다. 프런트엔드가 재접속해 세션을 구독하면 즉시 승인 카드가 노출된다.
2. **`live.go` 과도기 `503 Service Unavailable`**:
   - 부팅 직후 또는 세션 재부착 과도기 상태 조회 시 영구 미존재(`404`)와 일시 복구 중(`503`)을 구분해 반환하여 클라이언트 확장(`register.ts` 등)이 폴링을 영구 중단하지 않도록 한다.
3. **`ShutdownDaemon` 로컬 전용 핸들러 (`daemon.go`)**:
   - `serveStream`에서 `fromPeer == true`인 IVNP 원격 스트림이 `TypeShutdownDaemon`을 보내면 즉시 권한 에러(`"shutdown_daemon is only allowed on the local daemon socket"`)로 거부한다.
   - `KillSessions == true`: 모든 로컬 실행 세션을 `CloseSession` 경로(`intent = "closing"` / 필요 시 `StateStopped` 정리, 심 `CLOSE` + `SweepSync`)로 닫고 개수를 집계해 `ShutdownDaemonResult{ClosedSessions: n}` 응답 후 데몬 `cancel()` 호출.
   - `KillSessions == false`: 즉시 `ShutdownDaemonResult{ClosedSessions: 0}` 응답 후 데몬 `cancel()` 호출(`defer detachAll()` 실행).
4. **검증**: `go test -race -count=1 ./internal/app/daemon -run "TestApproval|TestLive|TestShutdownDaemon"`

---

### Track P3-B: `daemonctl` + `cmd/mako` `--kill-sessions` 이중 경로 (Wave 1)

1. **`internal/mesh/client` 확장**:
   - `Client.ShutdownDaemon(ctx context.Context, killSessions bool) (uint32, error)` 메서드 추가.
2. **`internal/mesh/daemonctl` 이중 종료 경로 (`StopOptions{Addr, Force, KillSessions}`)**:
   - **경로 1 (데몬 응답 가능 시)**: `client.Dial` → 노드 `Revision >= RevisionSessionCore`이면 `ShutdownDaemon{KillSessions: opts.KillSessions}` 호출 후 데몬 프로세스 종료 대기(`Force` 설정 시 타임아웃 후 강제 종료).
   - **경로 2 (데몬 미실행 `daemon.sock` 부재 / 구버전 데몬 / RPC 타임아웃 / `--force` 강제 종료 후)**:
     - `opts.KillSessions == true`이면 `daemonlock.Lock(dir)`(홈 잠금)을 획득한 뒤 **`corewire.CloseAllInDir(ctx, runDir, 2*time.Second)`**를 호출해 살아 있는 모든 코어에 직접 `AUTH` + `CLOSE`를 전송하고 정리한다(`internal/wire/corewire`만 import하므로 `TestMeshLayerBoundary` 100% 통과!).
3. **`cmd/mako/daemon.go` CLI 플래그 및 출력 갱신**:
   - `mako daemon stop [--kill-sessions] [-force]` 플래그 추가 및 `daemonCmdUsage` 도움말 갱신(`mako daemon stop` 기본 동작이 세션을 유지함을 명시).
4. **검증**: `go test -race -count=1 ./internal/mesh/client/... ./internal/mesh/daemonctl/... ./cmd/mako/... ./internal/sys/makoenv`

---

### Track P3-C: GUI 2액션 `guardStop` 및 `Restart` 비파괴 분리 (Wave 1)

1. **확인 다이얼로그 보조 액션 지원 (`internal/app/gui/confirm.go`, `widgets_alert.go`)**:
   - `confirmation` 및 `alertAsk` 구조체에 선택적 보조 버튼 필드(`SecondaryAction string`, `SecondaryRun func()`)를 추가해 `[취소] [데몬만 중지(세션 유지)] [데몬 중지 및 모든 세션 종료(Destructive)]` 2액션 모달을 렌더링할 수 있게 확장한다.
2. **`Restart`와 `Stop` 분리 (`internal/app/gui/settings.go`, `daemonlink.go`, `detach.go`)**:
   - `settings.go:485,532`의 **`Restart daemon` / `Restart`** 버튼은 데몬 재시작 시 세션이 그대로 보존·재부착되므로 파괴적 `guardStop` 호출을 제거하고 즉시 `m.restartLocalDaemon()` / `m.restartExternal()`을 실행한다.
   - `settings.go:533`의 **`Stop`** 버튼은 실행 중인 로컬 세션이 있을 때(`m.localRunningSessions() > 0`) 2액션 확인 모달을 표시한다:
     - 보조 액션(일반): **"Stop daemon only (keep sessions)"** → `stopExternal(killSessions: false)`
     - 주 액션(Destructive): **"Stop daemon and close sessions"** → `stopExternal(killSessions: true)`
   - `stopDetachedDaemonWith` / `daemonctl.Stop` 호출부에 `killSessions bool` 인자를 전달한다.
3. **한/영 번역 추가 (`internal/app/gui/i18n/ko.go`)**:
   - 신규 모달 제목·본문·두 버튼 문구의 한국어 번역(`"데몬만 중지 (세션 유지)"`, `"데몬 중지 및 모든 세션 종료"` 등) 등록 및 `i18n_test.go` 검증.
4. **검증**: `go test -race -count=1 ./internal/app/gui/...`

---

### Track P3-D: 실기 및 OS 플랫폼 최종 검증 (Wave 1)

1. **Claude Code 실기 검증**:
   - 실제 Claude Code 세션에서 `mako` 내장 MCP 도구를 사용 중 `makod` `SIGKILL` 및 재기동 → `mako-core agent-mcp` 자동 재연결 + `notifications/tools/list_changed` 수신 후 다음 턴에서 `mako` MCP 도구 호출 정상 동작 확인.
   - 도구 승인(`PermissionRequest`) 및 `AskUserQuestion` 카드 표시 중 `makod` 재기동 → 10초 `bootWatchGrace` 내 GUI 재연결 후 승인 카드 유지 및 허용 클릭 시 에이전트 정상 진행 확인.
2. **Windows 네이티브 실기 검증**:
   - `CREATE_SUSPENDED` → 비-상속 Job Object 할당 → `ResumeThread` 스폰 확인(`.cmd` npm 에이전트 포함).
   - 자식 종료 시 최대 1초 파이프 drain 후 `ClosePseudoConsole` 호출로 마지막 출력 줄 유실 0건 확인.
   - 다른 로컬 사용자 계정에서 Named Pipe(`\\.\pipe\mako-core-...`) 접근 거부(SDDL DACL) 확인.
   - 에이전트 세션 실행 중 `makod.exe` 및 원본 `mako-core.exe` 덮어쓰기(무잠금 업그레이드) 성공 확인.
3. **Linux `systemd` 서비스 검증**:
   - 사용자/시스템 `makod.service` 유닛에서 `KillMode=process`(기본 `control-group` 대신) 설정 시 `systemctl --user restart makod` 후 `mako-core` 심과 에이전트가 종료되지 않고 재부착됨을 확인하고 `docs/usage.md`에 안내 추가.

---

### Track P3-E: 최종 통합 E2E 및 전체 회귀 마감 (Wave 2)

1. **`e2e/daemon_stop_kill_sessions_test.go` 작성**:
   - 시나리오 1: 세션 실행 중 `mako daemon stop` → 데몬 종료, 심 생존 → `mako daemon start` → 세션 `StateRunning` 자동 복구.
   - 시나리오 2: 세션 실행 중 `mako daemon stop --kill-sessions` → 데몬과 모든 심·자식 프로세스 완전 종료, 재기동 시 `StateStopped`(또는 정리 완료).
   - 시나리오 3: 데몬에 `SIGKILL` 전송(데몬 부재 상태) 후 `mako daemon stop --kill-sessions` 실행 → `daemonctl`이 직접 `DirLock` + `corewire.CloseAllInDir`로 살아 있는 코어들을 모두 종료.
   - 시나리오 4: IVNP 피어 연결에서 `ShutdownDaemon` 전송 시 로컬 전용 가드(`!fromPeer`)가 거부하는지 확인.

---

## 4. Phase 3 및 전체 프로젝트 최종 완료 게이트

- [ ] `make fmt && make vet && make build && make test` 전체 통과
- [ ] 모바일 모듈 호환성 확인:
  ```sh
  (cd app/mobile && GOWORK=off go vet ./... && GOWORK=off go test -count=1 ./...)
  ```
- [ ] 정적 분석 및 Proto 린트 통과:
  ```sh
  staticcheck ./...
  buf lint
  ```
- [ ] 3 OS 무-CGO 최종 크로스 빌드 통과:
  ```sh
  CGO_ENABLED=0 GOOS=darwin go build ./cmd/makod ./cmd/mako-core ./cmd/mako
  CGO_ENABLED=0 GOOS=linux go build ./cmd/makod ./cmd/mako-core ./cmd/mako
  CGO_ENABLED=0 GOOS=windows go build ./cmd/makod ./cmd/mako-core ./cmd/mako
  ```
