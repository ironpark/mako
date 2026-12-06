# Step A — 제어면 통합 · 종단 간 멱등 전달 · 동적 Cap(`Changed`+`OnChange`) · GUI/Android 동기화 · `codex` 경계 분리

상위 문서: [provider-parity-plan.md](../provider-parity-plan.md) · 관련 이슈: [#83](https://github.com/ironpark/mako/issues/83) · 프로토콜 리비전: `RevisionProviderParity = 77`

---

## 1. 문제 정의 (Root Cause)

1. **전송 계층 분기 및 불확실한 RPC 실패 시 이중 제출 위험**:
   - `sendToSession`(`handlers.go:483`), AHP `act`(`host.go:1083-1204`), `headlessTurns`(`handlers.go:304-354`), `agent_delivery.go:88-152`가 연결되어 있으나, 네이티브 전달이 전송 후 ACK 유실/타임아웃으로 실패했을 때 상위 큐(`host.go` / `ahp/bridge.go`)나 `agent_delivery.go`가 재시도 또는 PTY 폴백을 수행하면 프롬프트가 중복 제출될 수 있다.
2. **동적 Cap 전파 누락 및 ACP 팁 포크 인덱스 불일치**:
   - `OnChange`만 호출하면 `SubscribeSession`(`Session.Changed()` 채널 대기, `host.go:849-869`) 구독자가 깨어나지 않는다.
   - ACP `rewindACPSession`(`acp_bridge_clients.go:1160-1200`)은 `userTurnIndex == 0`(초기화)과 `userTurnIndex == totalTurns`(최신 응답 포함 전체 팁 복제)만 허용하는데, GUI(`chat.go:844-846`)의 사용자 메시지 인덱스는 `0 .. totalTurns-1`이므로 메시지 버블 클릭으로는 팁 포크를 호출할 수 없다. 또한 `gui/rewind.go:364-385`는 대화 RPC 전에 코드 체크포인트를 먼저 복원해 RPC 거절 시 파일만 바뀌는 부분 실패가 발생하고, Android `RewindDialog.kt:146-157,329`는 코드 전용 복원만 가능한 세션(`agy` 등)에서도 대화 되감기 선택지를 노출한다.
3. **Codex 외부 `--remote` 프로비넌스 소실 및 직접 Import**:
   - 관리형 Codex TUI도 런치 시 `--remote`가 주입되므로(`codex_appserver_lifecycle.go:286-304`), 정지/재로드 후 `Info.Command`만으로는 사용자가 직접 지정한 외부 `--remote`와 로컬 관리형 스레드를 구분할 수 없다. 또한 데몬 파일 10곳이 `internal/agent/codex`를 직접 import한다.

---

## 2. 상세 설계

### 2.1 소형 제어 인터페이스 및 종단 간 4상태 전달 의미론 (`internal/app/daemon/session_control.go`)

기존 `headlessTurns`(`handlers.go:304`)를 흡수하고 `sendToSession`(`handlers.go:483`), `host.go`(`act`), `agent_delivery.go`가 공통으로 소비하는 4상태 전달 결과를 정의한다:

```go
type DeliveryStatus int

const (
    DeliveryUnsupported  DeliveryStatus = iota // 네이티브 경로 없음 → 안전하게 PTY 폴백 가능
    DeliveryAccepted                           // 네이티브 수락 확인 완료 → client_seq/배치 확정, PTY 폴백 금지
    DeliveryUnsentError                        // 전송 전 거절(소켓 미연결 등) → 미전송 확정, PTY 폴백 금지(헤드리스) 또는 상위 정책에 따라 처리
    DeliveryUncertain                          // 요청 바이트 전송 후 응답 유실/타임아웃 → 이중 제출 방지를 위해 PTY 폴백 및 자동 재전송 금지, client_seq/배치 워터마크를 '확정 불명(settled error)'으로 기록하고 사용자에게 상태 확인 안내
)
```

- **사용자 턴 & AHP 큐 연동 (`handlers.go`, `host.go`, `ahp/bridge.go`)**:
  - `turnSubmitter.SubmitUserTurn`이 `DeliveryUncertain`을 반환하면 `host.go`는 해당 `client_seq`를 중복 방지 테이블에 기록해 AHP 재전송이 같은 프롬프트를 두 번 넣지 못하게 막고 명시적 에러를 돌려준다.
- **에이전트 간 메시지 전달 (`agent_delivery.go:43-152`)**:
  - `agentMsgDeliverer.DeliverAgentMessages`도 동일한 `DeliveryStatus`를 반환한다.
  - **샌드박스 격리 우선**: `d.sandboxed(peer.id)` 검사를 `agy` 사이드카 및 `MessageDeliverer` 호출보다 **항상 앞단에 유지**한다(`agent_delivery.go:112`).
  - `DeliveryUncertain` 발생 시 즉시 PTY로 타이핑하지 않고 해당 배치 ID에 대해 턴/트랜스크립트 반영 여부를 확인하거나 중복 방지 헤더(`[Mako message <id> ...]`) 기준 단일 전달만 허용한다.
- **`SideQuestion` 체인 보존 (`side_question.go:183-299`)**:
  - OMP RPC `btw`(`RecordId` 유지) → Codex `app-server` 포크 스레드 → Live Mod `askSideQuestionFork` → `len(history) > 0`(`[]*protocol.SideChatTurn`) 무도구 폴백 → 네이티브 터미널 `/btw` 오버레이 → 트랜스크립트 폴백 순서를 그대로 유지한다.

### 2.2 원자적 동적 Cap 관리 (`SetDynamicCaps`) 및 로컬/외부 프로비넌스 영속화

1. **배타적 비트 소유 및 이중 알림 (`internal/agent/session/session.go`)**:
   - `const DynamicSessionCapMask = protocol.CapRewind | protocol.CapRewindByMessageID | protocol.CapRewindFresh | protocol.CapForkTip` (bits 8..11).
   - `s.spec.Caps`(`CapACP`, `CapOMPRPC` 등) 및 `registry.Caps`는 bits 0..7만 소유하고, `s.dynCaps`는 bits 8..11만 소유한다(`infoLocked()`에서 합산 후 `s.spec.Remote`면 `CapChat|CapHooks|CapSubAgents|DynamicSessionCapMask`를 일괄 마스킹).
   - `SetDynamicCaps(next uint32)`는 `next &= DynamicSessionCapMask`로 마스킹 후 기존 `s.dynCaps`와 다를 때만 갱신하고 **`s.changedLocked()`를 호출해 `s.changed` 채널 클로즈(`SubscribeSession` 즉시 기상)와 `OnChange` 메쉬 콜백을 모두 트리거**한다.
2. **Codex 외부 `--remote` 프로비넌스 보존 (`saved_sessions.go`, `rewind.go`)**:
   - `savedSession`에 `ExternalRemote bool` 필드를 추가하여 **데몬이 관리형 `--remote`를 주입하기 전 원본 사용자 런치 인자/설정**(`SplitRemoteLaunch` 결과)에서 외부 원격 서버 지정 여부를 기록한다.
   - `rewindCodexSession`(`rewind.go:295`)에서도 `saved.ExternalRemote`이면 명시적으로 거절해 리졸버의 `CapRewind` 판정과 데몬 실행 규칙을 100% 일치시킨다.
   - `saved.ExternalRemote == false`이고 로컬 `conversationID != ""` + 네이티브 `codex` CLI가 있으면 실행 중·정지·비관리 세션 모두 `CapRewind | CapRewindFresh`를 유지한다(`RewindThreadStdio` 보존).
3. **ACP 및 기타 백엔드 동적 Cap 규칙 (`d.refreshSessionDynamicCaps`)**:
   - 데드락 방지를 위해 `sessionMu`를 잡지 않은 상태(또는 이미 확보한 브리지 상태 값)로 순수 계산 후 `s.SetDynamicCaps`를 호출한다:
     - **OMP 네이티브 RPC**: `0` (일반 `RewindSession` 미지원; 고유 `tree.fork`만 별도 유지).
     - **ACP (`omp` ACP, `agy acp` 포함)**: 로컬 세션이면 0번 턴 재시작(`CapRewindFresh`) 부여; 실행 중 `acpBridge`가 `fork` + `resume` 지원을 협상 완료한 동안에만 **`CapForkTip`** 추가(정지 시 `CapForkTip` 자동 제거).
     - **`TranscriptForker` (`claude`)**: 로컬 + `conversationID != ""`이면 `CapRewind | CapRewindByMessageID | CapRewindFresh`.
     - **PTY `agy`**: `0` (코드 체크포인트 복원은 별도 체크포인트 존재 여부로 동작).

### 2.3 Tip Fork 분리 · 복합 Rewind 원자성 · 데스크톱 GUI & Android 동기화

1. **프로토콜 (`proto/mako/v2/session.proto`, `RevisionProviderParity = 77`)**:
   - `RewindSession`에 `bool fork_tip = 5;`, `string expected_conversation_id = 6;` 추가:
     - `fork_tip == true`: 소유 노드가 `expected_conversation_id` 일치 및 트랜스크립트 읽기/복사 성공(`copyACPTranscriptBody` 에러 반드시 반환, 무시 금지!)을 검증한 뒤 현재 팁 전체를 복제한 새 세션을 연다.
     - `fork_tip == false`: 기존대로 `user_turn_index` 직전으로 되감기(`ACP`에서는 `user_turn_index == 0` 초기화만 허용하고 `> 0`은 명확히 거절).
   - `GoalStatus`에 `bool can_pause = 11;`, `bool can_drop = 12;` 추가(`protocol.SameGoal` 갱신) 및 `GoalAction`에 `"pause"`, `"resume"`, `"drop"` + `string target_revision = 5;`(`GetSourceRevision()` 전달) 추가. Rev 77 이상에서는 OMP 목표 제어도 `GoalAction`으로 일원화하고, GUI는 `nodeSupportsRevision(nodeID, 77)` 미달 피어에 대해서만 레거시 `ompAction` 폴백을 유지한다.
2. **복합(코드 + 대화) Rewind 순서 교정 (`internal/app/gui/rewind.go:364-385`, Android `RewindDialog.kt`)**:
   - "코드와 대화 모두 되감기" 선택 시 **대화 되감기 가능 여부 검증 및 `RewindSession` RPC 성공을 먼저 확인한 뒤** 코드 체크포인트 복원을 수행(또는 실패 시 파일 무변경 보장)하여, 거절된 대화 RPC가 워킹트리 파일만 되돌려 놓는 사고를 막는다.
3. **데스크톱 GUI (`chat.go`, `goal.go`) 및 Android (`Common.kt`, `Mesh.kt`, `SessionScreen.kt`, `RewindDialog.kt`, `GoalViews.kt`)**:
   - 기존 `nodeSupportsRevision(nodeID, protocol.RevisionProviderParity)`(`gui/resume.go:32-45` 패턴)를 재사용한다.
   - 메시지 버블의 `canRewindConversation`:
     - `CapRewind` 보유 시: `CapRewindByMessageID && msg.Id != ""`이거나 `fullHistory`(데스크톱 `offset == 0`, Android `chatComplete == true` / 첫 페이지 끝 도달 플래그 명시)일 때 허용.
     - `CapRewind` 미보유 + `CapRewindFresh` 보유 시: `fullHistory && userTurnIndex == 0`인 첫 사용자 메시지에만 허용.
   - `CapForkTip` 보유 시: 메시지 버블이 아닌 **세션 헤더/커맨드 팔레트에 "대화 팁 복제(Fork conversation)"** 액션을 노출(`RewindSession{ForkTip: true, ExpectedConversationId: info.GetConversationId()}`).
   - `RewindDialog.kt:146-157,329`: 데스크톱과 동일하게 `canRewindConversation`과 `canRewindCode`를 독립 불리언으로 받아 `agy` 등 코드 체크포인트만 있는 세션에서 "코드만 복원" 액션이 정확히 동작하도록 수정한다(Android `SideQuestionViews.kt:53-62`의 슬래시 명령 표시 문자열 매핑은 기능 게이팅이 아니므로 유지).

### 2.4 `codex/appserver` 단방향 분리 및 I1 AST 가드 추가

1. **`internal/agent/codex` → `internal/agent/codex/appserver` 분리**:
   - 데몬 파일 10곳이 사용하는 심볼(JSON-RPC 클라이언트/WS·stdio 전송, `RemoteLaunchSplit`/`SplitRemoteLaunch`, 중첩용 `WithoutOwnSandbox` 및 최상위용 `WithoutOwnSandboxTopLevel`, `FullAccess`, `MapThreadGoal`/`MapGoalUpdated`/`MapGoalCleared`, `ClassifyTurnError`)을 `internal/agent/codex/appserver`로 이동하고, `reattach.go:636`은 `agentreg.As[agent.Servers]("codex")`로 교체한다.
   - `depgraph_test.go`의 `TestDaemonDirectDriverImports`에 `internal/agent/codex`를 추가하고 Unix/Windows 양쪽 빌드 태그를 모두 검사한다.
2. **I1 정적 가드 (`TestRuntimeProviderSwitchAllowlist` in `internal/sys/makoenv/depgraph_test.go`)**:
   - `internal/app/daemon` 및 `internal/app/gui`의 비테스트 `.go` 파일에서 `"claude"`, `"codex"`, `"agy"`, `"omp"` 문자열 리터럴 비교가 허용된 런치/마이그레이션 파일 목록 밖(`handlers.go`, `host.go`, `agent_delivery.go`, `goal.go`, `side_question.go`, `rewind.go`, `gui/chat.go`, `gui/goal.go`, `gui/rewind.go`)에 재등장하면 즉시 실패하는 AST 테스트를 추가한다.

---

## 3. 변경 대상 파일 목록

- `proto/mako/v2/session.proto`, `internal/wire/protocol/agent.go` + Go/Java 생성물 (`make proto`)
- `internal/agent/agent.go`, `internal/agent/session/session.go`
- `internal/agent/codex/`, `internal/agent/codex/appserver/` (신규)
- `internal/app/daemon/`: `session_control.go` (신규), `handlers.go`, `host.go`, `ahp.go`, `agent_delivery.go`, `goal.go`, `omp_rpc_work.go`, `side_question.go`, `rewind.go`, `saved_sessions.go`, `reattach.go`, `handoff.go`, `acp_bridge.go`, `acp_bridge_clients.go`, `codex_appserver*.go`, `codex_auth_error.go`
- `internal/app/gui/`: `chat.go`, `goal.go`, `rewind.go`, `resume.go` (공통 리비전 헬퍼 활용)
- `app/android/app/src/main/java/dev/ironpark/mako/`: `Mesh.kt`, `ui/Common.kt`, `ui/SessionScreen.kt`, `ui/RewindDialog.kt`, `ui/GoalViews.kt`
- `internal/sys/makoenv/depgraph_test.go` (`TestDaemonDirectDriverImports` 확장 + `TestRuntimeProviderSwitchAllowlist` 추가)

---

## 4. 검증 계획 (Verification)

1. `make proto` 제로 드리프트, `buf lint`, `go test ./internal/sys/makoenv/...` (Unix/Windows import 경계 + I1 allowlist 가드 통과), Android 단위 테스트 통과.
2. **ACP Tip Fork & Turn-0 테스트 (`N=1`, `N>1`, 스테일 팁, 복사 실패)**:
   - 1턴 대화와 2턴 이상 대화 모두에서 첫 메시지(index 0)는 새 세션 초기화를, 세션 헤더 "Fork conversation"(`fork_tip: true`)은 전체 대화 복제를 수행하며, 트랜스크립트 복사 실패나 `expected_conversation_id` 불일치 시 에러가 정확히 반환되는지 검증.
   - 복합 Rewind에서 대화 RPC가 거절될 때 워킹트리 파일이 변경되지 않음을 검증.
3. **동적 Cap 기상 및 프로비넌스 테스트**:
   - 유휴 상태의 `SubscribeSession` 스트림이 `SetDynamicCaps` 단독 변경(예: ACP `initialize` 완료, 브리지 종료) 시 즉시 새 `SessionInfo`를 수신하는지 검증.
   - 정지 후 재로드된 로컬 관리형 Codex 세션(`ExternalRemote == false`)은 `CapRewind`를 유지하고, 사용자가 명시한 외부 `--remote` 세션(`ExternalRemote == true`)은 Cap과 데몬 양쪽에서 거절되는지 검증.
4. **전송 후 ACK 유실(`DeliveryUncertain`) 테스트**:
   - 즉시 전송·큐 전송(`host.go`/AHP)·에이전트 간 메시지(`agent_delivery.go`)에서 `DeliveryUncertain` 발생 시 PTY 이중 타이핑이나 자동 중복 재전송이 일어나지 않음을 검증.
