# Phase 2 세부 실행 계획서: ACP Stdio 코어(`--mode stdio`) 및 전송별 연속성

상위 문서: [`../session-core-plan.md`](../session-core-plan.md) · 인덱스: [`README.md`](README.md)
선행 조건: [Phase 1](phase-1-core-pty-codex.md) 머지 완료 · 목표 PR 단위: **ACP 전 전송(`stdio`, `acphttp`, Unix 소켓) 무중단 생존 완성 PR**

---

## 1. 단계 목표 및 범위

`acp-go` 라이브러리는 `makod`에만 유지한 채(불변식 I8), **`cmd/mako-core --mode stdio` JSON-RPC 프레이밍·체크포인트·코얼레싱 호스트**와 **`acpBridge` 재부착·비파괴 `Detach()` 계층**을 구현한다.

1. **로컬 `stdio` ACP 에이전트 (`--mode stdio`)**: `wire_id` 단조 재매핑, 무데드락 `ACK_RECV`, 단절 중 최대 8 MiB 알림 버퍼(4 MiB 임계치 델타 코얼레싱), 역방향 RPC 분류(`pendingAgentReq`), v1/v2 분기 `ORPHAN_RPC_RESULT`, `ACP_CHECKPOINT` 기반 협상·제어·진행 턴 무손실 복원.
2. **로컬 `acphttp` / Unix 소켓 ACP 에이전트 (`--mode exec`) 및 외부 `acphttp` 서버**: Phase 1의 `--mode exec` 코어를 재사용하되 `Detach()` 시 `Acp-Connection-Id` `DELETE` 요청 전송을 억제하고 재기동 시 직접 재연결한다.

---

## 2. Phase 2 내부 병렬 실행 분류 (Pre-Gate + 2 Waves)

`stdio_host` 프로토콜 프레임 구조체만 먼저 확정하면(**Pre-Gate `P2-0`**), **심 측 `stdio_host`(`P2-A`), 데몬 측 상태 스냅샷·전송 추상화(`P2-B`), 모의 ACP v1/v2 에이전트 하네스(`P2-C`) 3개 트랙을 파일 충돌 0%로 완전 병렬 진행**할 수 있다.

```mermaid
flowchart TD
    P20["Pre-Gate P2-0 (선행 고정)<br/>corewire ACP 프레임 페이로드 스키마 확정<br/>(0x20 RPC_SEND ~ 0x25 ORPHAN_RPC_RESULT)"]

    subgraph W1["Wave 1: 3개 트랙 완전 병렬 진행 (파일 중복 0%)"]
        P2A["Track P2-A<br/>internal/agent/core<br/>stdio_host.go + acp_coalesce.go + stdio_client.go<br/>+ cmd/mako-core (--mode stdio 연결)"]
        P2B["Track P2-B<br/>internal/app/daemon<br/>acp_checkpoint.go + acp_transport.go + acp_fs.go<br/>(상태 스냅샷·복원 파서, acphttp Detach, 구 터미널 에러)"]
        P2C["Track P2-C<br/>테스트 인프라<br/>모의 ACP v1/v2/auto 에이전트 하네스 구축<br/>(10k 델타, 역방향 RPC, 단절 중 턴 완료)"]
    end

    subgraph W2["Wave 2: 직렬 통합 및 E2E"]
        P2D["Track P2-D<br/>acp_bridge.go + acp_bridge_clients.go + reattach.go<br/>auto 버전 재스폰, Stage 3 ACP 재부착, 통합/E2E 검증"]
    end

    P20 --> P2A
    P20 --> P2B
    P20 --> P2C

    P2A --> P2D
    P2B --> P2D
    P2C --> P2D
```

### Wave별 파일 소유권 매트릭스

| 단계 | 트랙 | 병렬 여부 | 독점 소유(신규·수정) 파일 경로 | 비고 (충돌 방지 경계) |
|---|---|---|---|---|
| **Pre-Gate** | **P2-0** | 선행 고정 | `internal/wire/corewire/acp_frames.go` | `0x20`~`0x25` JSON 페이로드 타입 및 `core.StdioStream` 인터페이스 고정 |
| **Wave 1** | **P2-A** (`stdio_host`) | 병렬 가능 | `internal/agent/core/{stdio_host.go,acp_coalesce.go,stdio_client.go,stdio_host_test.go}`<br/>`cmd/mako-core/main.go` | `internal/app/daemon/*` 미수정 |
| **Wave 1** | **P2-B** (ACP 스냅샷·전송·FS) | 병렬 가능 | `internal/app/daemon/{acp_checkpoint.go,acp_checkpoint_test.go,acp_transport.go,acp_transport_test.go,acp_fs.go}` | `acp_bridge.go`·`acp_bridge_clients.go` 본체는 Wave 2에서 결합 |
| **Wave 1** | **P2-C** (모의 에이전트) | 병렬 가능 *(Phase 1 후반 선행 착수 가능)* | `internal/app/daemon/testdata/mockacp/**` *(또는 `acp_mock_agent_test.go`)* | 독립 프로세스로 실행 가능한 v1/v2 ACP 테스트 에이전트 |
| **Wave 2** | **P2-D** (`acp_bridge` 통합) | Wave 1 완료 후 | `internal/app/daemon/{acp_bridge.go,acp_bridge_clients.go,reattach.go,acp_core_reattach_test.go}`<br/>`e2e/acp_core_e2e_test.go` | 브리지 수명·재부착 통합 및 전체 검증 |

---

## 3. Pre-Gate 및 트랙별 세부 작업 명세

### Pre-Gate P2-0: ACP 프레임 페이로드 스키마 고정 (`internal/wire/corewire/acp_frames.go`)

- `0x20 RPC_SEND`: raw NDJSON 1줄 (`\n` 미포함 또는 단일 개행 정규화).
- `0x21 RPC_RECV`: `[u64be seq]` + raw NDJSON 1줄.
- `0x22 ACK_RECV`: `AckRecvPayload{Seq uint64}`.
- `0x23 ACP_CHECKPOINT` / `0x24 ACP_CHECKPOINT_DATA`:
  ```go
  type ACPCheckpointPayload struct {
      Seq           uint64          `json:"seq"`
      ProtocolVer   string          `json:"protocol_version"` // "v1" | "v2"
      AgentSessID   string          `json:"agent_session_id"`
      InitRaw       json.RawMessage `json:"init_raw"`
      ControlState  json.RawMessage `json:"control_state"`
      OpenTurnState json.RawMessage `json:"open_turn_state,omitempty"`
  }
  ```
- `0x25 ORPHAN_RPC_RESULT`: `OrphanRPCResultPayload{Method string, Result json.RawMessage, Error json.RawMessage}`.

---

### Track P2-A: `internal/agent/core/stdio_host.go` 및 코얼레싱 버퍼 (Wave 1)

1. **NDJSON 리더/라이터 및 자식 프로세스 관리**:
   - Unix `Setpgid: true` / Windows `procscope.FormatWindowsCommandLine` + `CREATE_SUSPENDED` + Job Object 적용.
   - `stderr`는 16~64 KiB tail 링으로 상시 drain해 파이프 블로킹 방지.
   - `stdout` NDJSON 스캐너: 대형 도구 응답/프롬프트를 위해 최대 프레임 크기(4 MiB) 버퍼 허용.
2. **정규화 JSON-RPC `id` 및 단조 `wire_id` 재매핑**:
   - 최소 JSON-RPC 엔벨로프 파서(`jsonrpc`, `id`, `method`, `params`, `result`, `error` — `acp-go` import 금지!).
   - **`makod → agent` 요청**: 로컬 `id`를 심 단조 증가 정수 `wire_id`로 치환해 에이전트 `stdin`에 기록하고 `pendingDaemonReq[wire_id] = {controlGen, localIDRaw, method}` 보관.
     - 에이전트 응답 도착 시 `controlGen == currentGen`이면 원래 `localIDRaw`로 복원해 `RPC_RECV` 전송.
     - `controlGen < currentGen`(재부착 후 지연 응답)이면 `ORPHAN_RPC_RESULT {method, result, error}` 프레임으로 전달(컨트롤러 미연결 시 버퍼에 보관 후 `ATTACH` 직후 전달).
   - **`agent → makod` 역방향 요청 (`pendingAgentReq`)**:
     - 문자열 UUID, 정수 `0` 등을 그대로 보존하는 정규화 `string(bytes.TrimSpace(rawID))` 키로 추적.
     - 미전달 요청(`deliveredGen == 0`): 버퍼 보관 후 새 컨트롤러 `ATTACH` 시 즉시 전달.
     - 전달 후 데몬 크래시(`0 < deliveredGen < currentGen`):
       - 멱등·대화형 메서드(`session/request_permission`, `fs/read_text_file`): 새 `currentGen` 컨트롤러에 재전달(승인 카드 복구).
       - 비멱등 부수효과 메서드(`fs/write_text_file`, `terminal/create`, `terminal/kill`, `terminal/release` 등): 코어가 즉시 에이전트 `stdin`으로 `{"jsonrpc":"2.0","id":<rawID>,"error":{"code":-32000,"message":"daemon restarted during host tool execution"}}` 반환 후 `pendingAgentReq`에서 제거.
3. **무데드락 흐름제어(`ACK_RECV`) & 8 MiB 오프라인 코얼레싱 (`acp_coalesce.go`)**:
   - 컨트롤러 연결 중: `makod`는 프레임 수신 즉시 비동기 `ACK_RECV {seq}`를 전송해 코어 전송 큐를 즉시 비운다(`.acp.jsonl` 디스크 플러시 완료를 기다리지 않음 → 양방향 파이프 데드락 0%).
   - 컨트롤러 단절 중:
     - 알림/응답을 **8 MiB 바이트 상한 버퍼**(프레임 개수 제한 없음)에 적재.
     - 버퍼 사용량이 **4 MiB 도달 시** `acp_coalesce.go`가 인접한 동일 메시지/타입의 `session/update`(연속 assistant text chunk, 연속 thought/reasoning chunk)를 인플레이스 병합해 메모리 사용량을 압축하고 각 병합 항목의 최종 `seq`를 유지한다.
     - 8 MiB 상한 도달 시에만 에이전트 `stdout` 읽기를 일시 중지(OS 파이프 백프레셔)해 무손실을 보장한다.
4. **검증**: `go test -race -count=1 ./internal/agent/core/... -run TestStdio` (10,000+ 연속 델타, 4 MiB 코얼레싱 정확성, `wire_id` 재매핑, 비멱등 `-32000` 반환 단위 테스트).

---

### Track P2-B: `acpBridge` 상태 스냅샷·복원 파서 및 `acphttp`/Unix `Detach` 계층 (Wave 1)

1. **`ACP_CHECKPOINT` 직렬화·복원 모듈 (`acp_checkpoint.go`)**:
   - `captureACPCheckpoint()` / `restoreACPCheckpoint()`:
     - `InitRaw`: 최초 `Initialize` 응답 원문(`agentCapabilities`, `authMethods` 등).
     - `ControlState`: `Modes`, `CurrentMode`, `ConfigOptions`, `AvailableCommands`, 모델/effort 선택지.
     - `OpenTurnState`: 현재 진행 중인 턴의 미플러시 메시지 버퍼, 진행 중 `acpToolState` 맵(진행 중 도구 카드 상태), 활성 스텝 정보.
   - 기존 `applyV1*` / `applyV2*` 파서에 재주입해 `supportsFork`, `supportsRes`, `supportsCls`, `supportsDel`, 동적 모델/모드/effort/슬래시 명령을 `Initialize` 재호출 없이 100% 복원하는 순수 헬퍼 작성.
2. **전송별 `Detach()` vs `Close()` 추상화 (`acp_transport.go`)**:
   - `stdio` 코어 전송(`core.StdioClient` 어댑터): `Detach()` 시 최종 `ACP_CHECKPOINT` 전송 후 코어 소켓만 닫음; `Close()` 시 심 `CLOSE` 전송.
   - `acphttp` (Streamable HTTP / WS) 전송:
     - `acp-go/acphttp.ClientTransport.Close()`는 서버로 HTTP `DELETE` (`Acp-Connection-Id`)를 전송해 세션을 파괴하므로, **`Detach()`는 내부 컨텍스트/로컬 SSE·WS 리더만 취소하고 `DELETE`를 전송하지 않도록 래핑**한다.
     - Unix 소켓 위 `acphttp`용 `DialContext` 및 원시 Unix NDJSON용 `acpgo.NewStdioTransport(conn, conn)` 빌더 제공.
3. **구 v1 호스트 터미널 ID 명시적 에러 처리 (`acp_fs.go`)**:
   - 비목표 명세(§1.2)에 따라 재부착된 세션에서 이전 데몬 메모리에만 존재하던 v1 호스트 터미널 ID(`terminal/output`, `terminal/wait_for_exit` 등) 조회 시 패닉이나 무한 대기 대신 명확한 JSON-RPC 에러(`terminal lost across daemon restart`)를 반환한다.
4. **검증**: `go test -race -count=1 ./internal/app/daemon -run "TestACPCheckpoint|TestACPTransport"`

---

### Track P2-C: 모의 ACP v1/v2/`auto` 에이전트 테스트 하네스 (Wave 1)

- Go 테스트 헬퍼 서브프로세스(`TestMain` 또는 `testdata/mockacp`)로 동작하는 제어 가능한 ACP 에이전트 작성:
  - 지원 시나리오 플래그: `v1-only`(v2 `Initialize` 거부), `v2`, `stream-10k-deltas`, `mid-turn-disconnect`, `ask-permission`, `call-fs-read`, `call-fs-write`, `slow-prompt-orphan`.
- `acp_bridge.go` 통합 전에도 독립 단위 테스트로 v1/v2 JSON-RPC 와이어 동작을 검증한다.

---

### Track P2-D: `acp_bridge` 통합, `auto` 버전 협상, Stage 3 재부착 및 E2E (Wave 2)

1. **`startACPBridge` 심 연동 및 `auto` 단일 자식 협상 (`acp_bridge_clients.go`, `acp_bridge.go`)**:
   - `verPref == "auto"`이고 `acpVersionCache` 미스일 때:
     1. `v2` 심 스폰(`run_id_1`) → `Initialize` 시도.
     2. 버전 미지원 실패 시 해당 코어에 즉시 `CLOSE` 전송 후 **새 `run_id_2`(Write-Ahead 갱신)**로 `v1` 코어를 스폰해 단일 자식 불변식(I3)을 엄수한다.
   - 협상 및 `session/new`(`session/load`) 완료 시 `UPDATE_META`로 `ACPMeta{Transport, ProtocolVersion, AgentSessionID, Endpoint, ConnectionID}` 저장 + 최초 `ACP_CHECKPOINT` 전송.
   - 제어 상태 변경 시 및 활성 턴 중 주기적(15초 또는 128 KiB 델타 누적)·`Detach()` 직전에 `ACP_CHECKPOINT` 전송.
   - 데몬 종료 `defer`의 `closeAllACPBridges()` → `detachAllACPBridges()` 전환.
2. **Stage 3 ACP 재부착 및 `ORPHAN_RPC_RESULT` 처리 (`reattach.go`, `acp_bridge.go`)**:
   - `--mode stdio` 심 재부착 시:
     - 디스크 `.acp.jsonl` 기존 확정 턴 로드 → `ACP_CHECKPOINT_DATA`로 `InitRaw`·`ControlState`·`OpenTurnState` 복원 → `ProtocolVersion == "v1"`이면 `b.v1Sess = conn.Session(agentSessionID)` 직결 → `checkpoint.Seq` 이후 심 버퍼 프레임 리플레이(`.acp.jsonl` 중복 기록 방지 시퀀스 가드).
     - `ORPHAN_RPC_RESULT` 수신 분기:
       - `v1` `session/prompt`: 정상·에러 모두 `flushOpenMessage` + `finishLiveStep` + `ReportTurnEnd`로 턴 마감.
       - `v2` `session/prompt`: 에러일 때만 `handlePromptError` 호출, 정상 응답은 무시(`state_update: idle` 알림이 실제 턴 종료를 처리).
   - 로컬 `--mode exec` (`acphttp`/Unix) 및 원격 `acphttp`: 엔드포인트 재연결 + (v1 HTTP/WS인 경우 `initialize` + `session/load`로 확정 상태 복원).

---

## 4. Phase 2 완료 게이트 (Acceptance Criteria)

- [ ] ACP v1 / v2 / `auto` 모의 에이전트 통합·E2E 테스트 전 항목 통과:
  - [ ] 단일 턴 10,000+ 연속 델타 스트리밍 무데드락 완료
  - [ ] `makod` `SIGKILL` 단절 중 4 MiB 초과 델타 코얼레싱 + 재기동 후 진행 중 턴 텍스트 무손실 완주 및 `.acp.jsonl` 중복 0건
  - [ ] 단절 중 또는 단절 직전 발행된 `session/request_permission` 승인 카드 재부착 즉시 복구 및 사용자 승인 후 턴 재개
  - [ ] 단절 시점 in-flight `fs/write_text_file`에 `-32000` 반환 확인
  - [ ] 재부착 직후 `Initialize` 재실행 없이 모델/모드/effort 전환 및 슬래시 명령 정상 동작(`b.v1Sess` 포함)
  - [ ] `acphttp` `Detach()` 시 서버 측 `DELETE` 미수신 및 재접속 성공 확인
- [ ] `TestCoreMinimalTCB` 통과 (`internal/agent/core`에 `acp-go` 유입 0 확인)
- [ ] `go test -race -count=1 ./internal/agent/core/... ./internal/app/daemon/... ./e2e/...` 통과
