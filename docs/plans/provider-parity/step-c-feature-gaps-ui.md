# Step C — `codex` 태스크 Epoch 가드 · `agy` `/goal` 폴딩 트래커 · 검증 앵커 기반 `BranchSessionFromTurn` · 노드 `AgentInfo` UI

상위 문서: [provider-parity-plan.md](../provider-parity-plan.md) · 관련 이슈: [#83](https://github.com/ironpark/mako/issues/83) · 선행: [Step A](./step-a-control-plane.md) · 프로토콜 리비전: `RevisionBranchSession = 78`

---

## 1. 문제 정의 (Root Cause)

1. **`ReportBridgeTasks`와 `ReportTasks` 간 비원자적 커밋 경합**:
   - `codexBridge.runBackgroundRefresh`(`codex_appserver.go:743-774,828-843`)는 브리지 뮤텍스를 푼 뒤 `s.ReportBridgeTasks`를 호출하고, `session.go:577-615`의 `ReportBridgeTasks`는 대화 ID나 브리지 세대(epoch)를 확인하지도 않고 `s.changed` 채널도 닫지 않는다. 따라서 지연된 이전 브리지 스냅샷이 새 브리지나 로그 폴백 결과를 덮어쓸 수 있다.
2. **`transcript/goal.go`의 단건 레코드 전제와 `agy` 종료 마커 불일치**:
   - `goalTracker.take`(`internal/agent/transcript/goal.go:20-65`)는 종료 이벤트(`ev.Met == true`)에도 비어 있지 않은 `Condition`을 요구한다. 그러나 `agy`는 라인 단위로 파싱되며 완료/취소 마커(`<!-- GOAL_COMPLETE -->` / `<!-- GOAL_CANCELLED -->`)가 찍힌 `PLANNER_RESPONSE` 레코드에는 원래 목표 문구가 들어 있지 않다.
3. **`BranchSessionFromTurn`의 페이지네이션·핸드오프 세그먼트·후속 목표 오염 위험**:
   - GUI의 `UserTurnIndex`(`chat.go:824-851`)는 현재 로드된 페이지 기준이자 마지막 `handoff` 이후 재시작하는 번호인 반면, `sessionAllTurns`(`handoff.go:398-421,643-685`)는 전체 세그먼트를 순회하며 `ReadAllBound`는 긴 대화의 중간 턴을 생략(head+tail)할 수 있다. 또한 기존 핸드오프 빌더(`transcript/handoff.go:103-109,149-193`)는 현재 활성 `Goal`을 그대로 주입하므로 선택한 분기 시점 **이후에 설정된 목표**가 새 세션에 섞여 들어갈 수 있다.
4. **원격 노드 `AgentInfo.Caps` 설정 게이팅 부재**:
   - `gui/agents.go`가 로컬 프로세스 레지스트리만 보고 런치 토글을 표시해 원격 노드의 실제 드라이버 구성과 어긋날 수 있다.

---

## 2. 상세 설계

### 2.1 태스크 권위 소스 + `(convID, epoch)` 원자적 커밋 가드 (`internal/agent/session/session.go`, `daemon/`)

1. **`Session` 태스크 소스·세대 관리**:
   - `Session` 내부에 현재 태스크 권위 상태(`taskSource`: `taskSourceLog | taskSourceBridge`, `taskBridgeEpoch uint64`)를 둔다.
   - 브리지 연결/재시작 시 `s.BindTaskBridge(epoch)`로 세대를 올리고 이전 스테일 브리지 태스크를 정리하며, 브리지 종료 또는 `bgUnsupported` 판정 시 `s.ReleaseTaskBridge(epoch)`로 권위를 로그 측에 명시적으로 반환한다.
   - `s.ReportBridgeTasks(convID string, epoch uint64, tasks []*protocol.BackgroundTask)`: `s.mu` 하에서 `s.taskSource == taskSourceBridge && s.taskBridgeEpoch == epoch && (convID == "" || s.conversationID == convID)`일 때만 반영하고, 변경 시 `s.changedLocked()`(`Changed()` 채널 + `OnChange`)를 호출한다.
   - `s.ReportTasks(convID string, tasks []*protocol.BackgroundTask)`: `s.mu` 하에서 `s.taskSource == taskSourceLog && s.conversationID == convID`일 때만 반영한다. 이로써 브리지 언락 후 지연 도착한 스냅샷이 다른 대화나 전환된 소스를 덮어쓰는 레이스를 원천 차단한다.

### 2.2 `goalTracker` 종료 마커 폴딩 및 `agy` `/goal` 추적 (`internal/agent/transcript/goal.go`, `agy/goal.go`)

1. **진입 픽스처 확보**: 실제 `agy 1.5.25`에서 `/goal` 시작, 중간 진행, 새 `/goal` 교체, `<!-- GOAL_COMPLETE -->` 달성, `<!-- GOAL_CANCELLED -->` 취소 트랜스크립트를 `internal/agent/agy/testdata/goal/`에 버전 명시 픽스처로 먼저 커밋한다.
2. **인터페이스 분리 (`GoalSetter` / `GoalEditor` / `GoalClearer`)**:
   - `agent.GoalSetter`(`GoalCommandName`, `GoalSetCommand`)를 `GoalEditor`·`GoalClearer`와 분리한다.
   - `daemon/conversation.go:547-550`은 각각 `agentreg.As[agent.GoalEditor]` / `agentreg.As[agent.GoalClearer]` 구현 여부에 따라서만 `CanEdit` / `CanClear`를 켜며, `agy`는 `GoalSetter`만 구현(`CanEdit = false, CanClear = false`)한다.
3. **`goalTracker.take` 상태 폴딩 확장 (`internal/agent/transcript/goal.go`)**:
   - 폴더 기반 로그(`agy`)를 위해 `ev.SessionID == ""`일 때 상위 `activity.Read`가 검증한 `info.GetConversationId()`를 주입한다.
   - **종료 이벤트 폴딩**: `ev.Met == true`이고 `strings.TrimSpace(ev.Condition) == ""`일 때:
     - 현재 `g.status`가 활성(`g.status.Active()`)이 아니면(예: 이미 종료되었거나 목표 없이 본문에 마커만 인용된 경우) **무시**한다.
     - 활성 `g.status`가 존재하면 해당 활성 목표의 텍스트/세션을 마감 처리하여 `Status: protocol.GoalInactive`, `Reason: GoalReasonCompleted`(`ev.Sentinel == true`이면 `GoalReasonCleared`)로 전환한다.
   - **레코드 구조 검증 (`agy/goal.go`)**:
     - 오직 `type == "USER_INPUT"`의 구조화된 `<ADDITIONAL_METADATA>` `/goal` 블록만 목표 시작/교체로 인정하고(중복/누락 `step_index` 시 내용 해시 조합 리비전 사용), 오직 유효한 `type == "PLANNER_RESPONSE"`(`status == "DONE"`)의 비인용(코드 펜스 밖) 종료 마커만 완료/취소 전이로 인정한다(`GENERIC` 도구 출력이나 사용자 입력 내 마커 문자열은 절대 매칭하지 않음).

### 2.3 소유 노드 검증 앵커 기반 `BranchSessionFromTurn` (`RevisionBranchSession = 78`)

Step A(`Rev 77`)와 독립 배포 가능하도록 **`RevisionBranchSession = 78`** 을 부여하고Envelope/클라이언트/피어 포워딩/데스크톱 GUI/Android에 일괄 배선한다(`CapChat` 단독 게이팅 금지; 반드시 `nodeSupportsRevision(nodeID, 78) && info.GetCaps()&CapChat != 0`으로 게이팅):

1. **요청 스키마 (`BranchSessionFromTurn`)**:
   ```protobuf
   message BranchSessionFromTurn {
     string node_id = 1;
     string source_session_id = 2;
     string expected_conversation_id = 3; // 현재 세그먼트의 대화 ID 검증
     uint32 segment_index = 4;            // 다중 handoff 이력이 있을 때 대상 세그먼트 번호 (단일 대화면 마지막 세그먼트)
     uint32 segment_user_turn = 5;        // 해당 세그먼트 내 0-기반 사용자 턴 오디널
     string message_id = 6;               // 레코드 ID가 있는 드라이버용 앵커
     string prompt_sha256 = 7;            // 메시지 ID가 없는 드라이버(agy 등)용 정규화 사용자 프롬프트 해시 앵커
     string target_agent = 8;             // 비우면 원본 에이전트 유지
     string target_profile = 9;
   }
   ```
   *(GUI가 부분 페이지 상태여서 `segment_user_turn` 전체 오디널을 모를 경우, 분기 실행 전 전체 채팅 헤더/턴 목록을 먼저 로드하거나 고유 `(message_id, prompt_sha256)` 단일 매칭을 소유 노드가 전체 스캔으로 검증한다.)*
2. **소유 노드 무생략 스캔 및 엄격한 컷오프 불변식 (`daemon/handoff.go`)**:
   - **중간 생략 리더(`ReadAllBound`) 사용 금지**: 소유 노드는 대상 세그먼트(및 이전 세그먼트들)를 처음부터 순차 스캔하여 `(expected_conversation_id, segment_index, segment_user_turn, message_id / prompt_sha256)`가 정확히 일치하는 단일 지점을 찾는다. 대화가 전환되었거나 중복 텍스트로 모호하거나 일치하지 않으면 `protocol.CodeChanged` / 에러로 즉시 거부한다.
   - **확정된 컷오프 의미론 (단일 규칙)**:
     - 선택한 사용자 턴 `T` **직전(`0 .. T-1`)까지의 턴들만** 핸드오프 예산 계산기(`transcript/handoff.go`)에 입력한다(`>= T` 이후 턴은 단 한 줄도 포함되지 않음).
     - **후속 메타데이터 차단**: 현재 세션의 라이브 `SessionInfo.Goal`을 핸드오프 빌더에 주입하지 않고, 오직 `0 .. T-1` 구간 내에서 마지막으로 관측되어 그 시점에 활성이었던 목표만(없으면 생략) 포함하여 `T` 이후에 설정된 목표가 유출되지 않게 한다.
     - 선택한 사용자 턴 `T`의 프롬프트 텍스트는 자동 전송하지 않고 **새 세션의 공유 컴포저 초안(Draft)** 으로 채워 사용자가 수정 후 전송할 수 있게 한다(기존 `RewindSession` UX와 일관성 확보).
   - **원본 보존 및 보안 승계**: 원본 세션의 PID·실행 상태·트랜스크립트는 전혀 건드리지 않으며, 원본 `saved.Sandbox` 격리 수준을 새 세션의 `sandboxSeeds`에 그대로 승계한다.

### 2.4 원격 노드 `AgentInfo.Caps` 설정 UI 및 `noTools` 선택기 필터링

- `daemon/agents.go`가 각 노드의 설정된 `Command`/`Protocol` 기준으로 `CapLaunchFastFlag`, `CapCommitSignature`, `CapAgentsMDFallback`, `CapAutoMemory`, `CapNoToolsOneShot`을 `AgentInfo.Caps`에 채운다.
- `gui/agents.go`는 `nodeSupportsRevision(nodeID, 77)`인 노드에 대해 `AgentInfo.Caps`로 런치 설정 토글을 표시하고, `noTools == true` 단발 실행 피커에서만 `CapNoToolsOneShot` 필터를 적용한다.

---

## 3. 변경 대상 파일 목록

- `proto/mako/v2/session.proto`, `proto/mako/v2/envelope.proto`, `internal/wire/protocol/{agent.go,protocol.go}`, `internal/mesh/client/` (`RevisionBranchSession = 78`, `make proto`)
- `internal/agent/agent.go`, `internal/agent/session/session.go`
- `internal/agent/transcript/{goal.go,activity.go,handoff.go}`
- `internal/agent/agy/{goal.go,goal_test.go,testdata/goal/*.jsonl}`, `internal/agent/claude/goal.go`
- `internal/app/daemon/{daemon.go,routes.go,conversation.go,codex_appserver.go,goal.go,handoff.go,agents.go}`
- `internal/app/gui/{agents.go,chat.go,goal.go}`, `app/android/.../ui/SessionScreen.kt`

---

## 4. 검증 계획 (Verification)

1. **태스크 세대 전환 레이스 테스트**: 이전 브리지 스냅샷 발행을 일시 정지시킨 뒤 권위를 로그/새 브리지로 전환하고 스냅샷을 재개했을 때 스테일 태스크가 절대 커밋되지 않으며, 정상 반영 시 `Session.Changed()` 구독자가 즉시 깨어나는지 검증.
2. **`agy` `/goal` 폴딩 및 오탐 방지 테스트**:
   - 버전 명시 트랜스크립트 픽스처로 시작 → 진행 → 새 `/goal` 교체(이전 목표의 지연 마커 무시) → 완료(`GOAL_COMPLETE`) / 취소(`GOAL_CANCELLED`) / 로그 리플레이 재현성 검증.
   - 활성 목표가 없을 때 모델 응답이나 코드 블록, 도구 출력(`GENERIC`)에 적힌 `<!-- GOAL_COMPLETE -->` 문자열이 가짜 목표 상태를 만들지 않음을 검증.
3. **`BranchSessionFromTurn` 정밀 컷오프 테스트**:
   - 페이지네이션된 긴 대화(중간 턴 존재), 동일 문구 두 번 입력, 이전 `SwitchSessionAgent` 핸드오프 세그먼트 포함, 분기점 이후에 설정된 `/goal` 존재, 분기 도중 동시 세션 전환 시나리오 각각에서:
     - 이후 턴 및 이후 `/goal`이 새 프롬프트에 0바이트도 유입되지 않음,
     - 모호/스테일 앵커는 거절됨,
     - 원본 세션 PID·히스토리가 보존되고 새 세션 컴포저 초안에 선택 턴 텍스트가 설정되며 `Sandbox`가 승계됨을 검증.
   - 신버전 GUI → 구버전(`Rev < 78`) 로컬/원격 노드 연결 시 분기 버튼이 안전하게 비활성화됨을 검증.
