# 주요 에이전트 프로바이더 통합·추상화·안정화 구현 계획서 (#83)

작성 기준일: 2026년 12월 7일. 분석 기준 커밋: `main` @ `68352c78` (`v0.17.0`, `protocol.Revision = 76`). 관련 이슈: [#83](https://github.com/ironpark/mako/issues/83). 상태: **v3 최종 확정 (`claude:fable` · `codex:reviewer(astra)` 1·2차 코드 대조 리뷰 완결)**.

Mako의 4대 주력 에이전트 프로바이더(**Claude Code `claude`**, **Codex `codex`**, **Antigravity `agy`**, **Oh-My-Pi `omp`**) 및 공용 **ACP** 백엔드 전반에 걸쳐 누적된 제어면(Control Plane) 분기 불일치를 해소하고, 업스트림 스펙 진화(`agy` `PreToolUse`·`Stop` 훅, `agy acp` 등)를 보안·정합성 누수 없이 반영해 기능 격차와 회귀 위험을 근본적으로 제거한다.

---

## 1. 아키텍처 원칙 및 불변식 (Invariants)

1. **I1 (런타임 액션·UI 디스패치의 Capability 일원화 및 AST 가드)**:
   - 런타임 세션 제어 경로(`handlers.go`, `host.go`, `agent_delivery.go`, `goal.go`, `side_question.go`, `rewind.go`)와 프론트엔드 액션 게이팅(`internal/app/gui/{chat.go,goal.go,agents.go,rewind.go}`, `app/android/.../{SessionScreen.kt,RewindDialog.kt,GoalViews.kt}`)은 에이전트 이름 문자열로 런타임 기능 가용성을 판단하지 않는다.
   - 프로바이더 고유 설정 스키마/런치 해석(`omp` 3모드 선택, `migrate/`, Android `SideQuestionViews.kt`의 슬래시 명령 표시 라벨 등)만 명시적 허용 목록으로 두고 `internal/sys/makoenv/depgraph_test.go`의 `TestRuntimeProviderSwitchAllowlist`로 신규 하드코딩 유입을 차단한다.
2. **I2 (정적 드라이버 Cap과 동적 세션 Cap의 완전 분리 및 원자적 알림)**:
   - `session.infoLocked()`(`internal/agent/session/session.go:502`)가 `registry.Caps`를 OR 합산하므로, **세션 상태·백엔드·원격 여부에 따라 변하는 비트는 절대 정적 `agent.Caps(d)`에 넣지 않는다.**
   - 세션 동적 능력 비트(bits 8..11: `CapRewind`, `CapRewindByMessageID`, `CapRewindFresh`, `CapForkTip`)만 `Session.SetDynamicCaps(mask)`가 배타적으로 소유하며, 변경 시 `s.mu` 하에서 **`s.changedLocked()`를 호출해 `Session.Changed()` 채널(`SubscribeSession` 대기용)과 `OnChange` 메쉬 콜백을 동시에 깨운다**.
   - 실행 중 Fast 모드 토글은 기존 `SessionInfo.Controls.FastMode` 필드를 단일 소스로 사용하며 중복 Cap 비트를 추가하지 않는다.
   - 노드별 런치·설정 능력(bits 12..16: `CapLaunchFastFlag`, `CapCommitSignature`, `CapAgentsMDFallback`, `CapAutoMemory`, `CapNoToolsOneShot`)은 `AgentInfo.Caps` 전용으로 분리한다.
3. **I3 (`PreTool` 정책 게이트의 Fail-Closed 보안 불변식)**:
   - `agy` `PreToolUse`는 현행 Mako 정책(`ActionAllow` / `ActionDeny`)만 평가한다.
   - **캐시된 허용 우회 방지 (`force_ask` / `deny` 통일)**: 업스트림 `agy`에서 `{"decision":"ask"}`는 기존 "Always Allow" 캐시를 존중하므로 정책 불능 시 안전 폴백이 될 수 없다. 따라서 (a) 정책 파일 읽기/검증 에러(`err != nil`) 및 (b) `makod` 연결 불가/타임아웃 시 모두 드라이버가 선언한 단일 Fail-Closed 페이로드(`PreToolFallbackReply`: 대화형 세션은 버전 검증된 `{"decision":"force_ask","reason":...}`, 비대화형/미검증 버전은 `{"decision":"deny","reason":...}`)를 반환한다(단, 데몬 재시작 중 규칙 없는 YOLO 세션에서도 확인 창이 뜨는 트레이드오프를 명시적으로 감수하고 보안을 우선한다).
   - **단일 절대 데드라인 및 설치 실패 차단**: `mako-core hook`은 `agy` 등록 타임아웃(`15s`)보다 짧은 단일 절대 데드라인(`8s`) 내에 다이얼·백오프·응답 대기를 마치고 초과 시 반드시 폴백 바이트를 출력한다. 활성 `deny` 정책이 존재하는데 `WithHooks` 설치가 실패하면 세션 시작 자체를 거부한다.
   - **전 경로 명시적 응답**: 인증된 세션의 `PreTool` 요청은 서브에이전트·미플러시 첫 레코드·핀 불일치·파싱 불가 입력을 포함한 모든 경우에서 데몬이 명시적 `HookReply`를 반환하여 소켓 무응답 EOF로 인한 불필요한 폴백 발화를 막는다. 정책 탐색 루트는 페이로드 `cwd`가 아닌 세션의 신뢰된 `s.Info().GetProject()`를 사용한다.
4. **I4 (정직한 Rewind · Tip Fork · Branch 의미론 분리)**:
   - **메시지 단위 Rewind("이 사용자 턴 직전으로 되감기")** 와 **세션 레벨 Tip Fork("현재 마지막 응답까지 포함해 대화 복제")** 는 위치와 의미가 다르므로 엄격히 분리한다:
     - **OMP 네이티브 RPC**: 일반 `RewindSession` 미지원(`CapRewind` 없음); 고유 엔트리 ID 기반 `tree.fork`만 유지.
     - **Codex**: 원본 런치 설정이 외부 `--remote`가 아닌 로컬 스레드(`savedSession.ExternalRemote == false`)이고 네이티브 CLI가 있으면 실행 중·정지·비관리 세션 모두 `CapRewind | CapRewindFresh` 지원(`RewindThreadStdio` 보존, `fullHistory` 필수).
     - **Claude (`TranscriptForker`)**: 로컬 세션에서 `ConversationId != ""`이면 실행 중·정지 모두 `CapRewind | CapRewindByMessageID | CapRewindFresh` 지원.
     - **ACP (`omp` ACP 및 `agy acp` 포함)**: 0번 턴 초기화는 `CapRewindFresh`(`fullHistory && userTurnIndex == 0`에서만 허용); 실행 중 브리지가 `fork+resume`을 협상 완료한 경우에만 **세션 헤더/팔레트 액션용 `CapForkTip`** 부여(메시지 버블의 0-기반 인덱스와 절대 혼용하지 않음).
     - **PTY `agy` 및 공통 코드 복원**: 데스크톱(`gui/rewind.go`)과 Android(`RewindDialog.kt`) 모두 대화 Rewind 없이 **코드 체크포인트 단독 복원**을 지원하며, 복합 실행 시 대화 RPC 선검증/성공 전에는 워킹트리 파일을 먼저 덮어쓰지 않는다. 임의 과거 턴 대화 분기는 원본 보존형 `BranchSessionFromTurn`(Rev 78)으로 제공한다.
5. **I5 (`mako-core` 최소 TCB 및 단방향 패키지 경계)**:
   - `TestCoreMinimalTCB`(`depgraph_test.go:461`)를 100% 유지하며, `codex` → `codex/appserver` 단방향 의존 및 전 OS 태그 `TestDaemonDirectDriverImports` 차단을 강제한다.

---

## 2. 프로토콜 개정 명세 (단계별 독립 리비전 분리)

Step A와 Step C가 독립 PR로 순차 배포될 때 구버전/신버전 노드 간 기능 오판을 막기 위해 리비전을 명확히 분리하고, 모든 클라이언트에서 `nodeSupportsRevision(nodeID, rev)`(소유 노드 리비전 및 로컬 데몬 리비전 동시 확인)로 게이팅한다:

### 2.1 `RevisionProviderParity = 77` (Step A)

| 비트 | 상수명 | 대상 | 정확한 의미 |
|---|---|---|---|
| 0..7 | 기존 `CapChat` ~ `CapOMPRPC` | 공통 | 기존 의미 유지 (`spec.Caps` / `registry.Caps` 소유) |
| 8 | `CapRewind` | `SessionInfo` 동적 | 임의 사용자 턴 직전으로 대화 되감기 가능 (`fullHistory` 기본 요구) |
| 9 | `CapRewindByMessageID` | `SessionInfo` 동적 | 부분 히스토리에서도 `msg.Id != ""`로 해당 턴 직전 되감기 가능 |
| 10 | `CapRewindFresh` | `SessionInfo` 동적 | 0번 사용자 턴(`fullHistory && userTurnIndex == 0`)에서 새 빈 대화로 재시작 가능 |
| 11 | `CapForkTip` | `SessionInfo` 동적 | 현재 대화 팁 전체(최신 응답 포함)를 새 세션으로 복제 가능 (`RewindSession.fork_tip = true`) |
| 12 | `CapLaunchFastFlag` | `AgentInfo` 런치 | 시작 시 Fast 모드(`FastFlag`) 지원 |
| 13 | `CapCommitSignature` | `AgentInfo` 런치 | 커밋/PR 서명(`CommitSignatureFlag`) 지원 |
| 14 | `CapAgentsMDFallback` | `AgentInfo` 런치 | `AGENTS.md` 폴백(`AgentsMDFallbackFlag`) 지원 |
| 15 | `CapAutoMemory` | `AgentInfo` 런치 | 자동 메모리(`AutoMemoryFlag`) 지원 |
| 16 | `CapNoToolsOneShot` | `AgentInfo` 런치 | 무도구 단발 실행(`SupportsNoToolsOneShot()`) 보장 |

- `RewindSession` 확장 (`proto/mako/v2/session.proto`): `bool fork_tip = 5;`, `string expected_conversation_id = 6;` 추가.
- `GoalStatus` 확장: `bool can_pause = 11;`, `bool can_drop = 12;` 추가 (`protocol.SameGoal` 동등성 비교 동시 갱신).
- `GoalAction` 확장: `action`에 `"pause"`, `"resume"`, `"drop"` 추가 및 `string target_revision = 5;` 추가(구버전 `<77` 노드에 연결된 GUI는 기존 `ompAction` 폴백 유지, `>=77` 노드는 `GoalAction`으로 단일화).

### 2.2 `RevisionBranchSession = 78` (Step C)

- `BranchSessionFromTurn` / `BranchSessionResult` 신규 Envelope RPC 추가 (소유 노드 검증 가능한 `(conversation_id, segment_index, turn_ordinal, message_id_or_prompt_sha256)` 앵커 필수; 데스크톱 GUI·Android·피어 포워딩 일괄 배선).

---

## 3. 실행 순서 및 의존성

```mermaid
flowchart LR
    S["사전 스파이크 (Step B 진입 조건)<br/>1. agy force_ask / 패스스루 실측 (실제 도구 차단 확인)<br/>2. agy PreToolUse/Stop 픽스처 캡처"] --> B["Step B: mako-core hook 트레일링 플래그·절대 데드라인<br/>+ agy PreTool Fail-Closed 게이트/AuthError/MCP 리스"]
    A["Step A (Rev 77): 제어면 통합·멱등 전달<br/>+ 동적 Cap(Changed+OnChange) + GUI/Android 수정<br/>+ codex/appserver 분리 + I1 AST 가드"] --> C["Step C (Rev 78): codex 태스크 epoch 가드<br/>+ agy /goal 폴딩 트래커 + BranchSessionFromTurn<br/>+ 원격 노드 AgentInfo Cap UI"]
    B --> D["Step D: policy.DecidePreTool & 데몬 통합 퍼징<br/>+ 코어 재부착/장애 매트릭스 + DriverProber 통합"]
    C --> D
```

| 단계 | 상세 계획서 | 핵심 범위 |
|---|---|---|
| **Step A** | [step-a-control-plane.md](./provider-parity/step-a-control-plane.md) | 4상태 전달 결과(큐/AHP 멱등성 연계), `SetDynamicCaps`(`changedLocked`), `CapForkTip` 분리 및 복합 Rewind 순서 수정, GUI+Android 동기화, `codex/appserver` 분리, I1 AST 가드 |
| **Step B** | [step-b-agy-hooks-auth.md](./provider-parity/step-b-agy-hooks-auth.md) | `mako-core hook` 트레일링 `--reply`/`--fallback-b64`/절대 데드라인, `policy.DecidePreTool`(`force_ask` 통일·전 경로 응답·감사 병합), `agy` `Stop`/`AuthError`, 세션 리스 기반 `mcp_config.json` 관리 |
| **Step C** | [step-c-feature-gaps-ui.md](./provider-parity/step-c-feature-gaps-ui.md) | `(convID, epoch)` 태스크 권위 가드, `goalTracker` 종료 마커 폴딩 및 `agy` `/goal`, 무생략 검증 앵커 기반 `BranchSessionFromTurn`(Rev 78), 노드별 `AgentInfo.Caps` 설정 UI |
| **Step D** | [step-d-verification-suite.md](./provider-parity/step-d-verification-suite.md) | 패키지 경계 준수 퍼즈 타깃 5종, 실제 도구 비실행 검증 포함 코어 재부착·장애 매트릭스, `DriverProber` 통합 |

---

## 4. 리뷰 이력 (Review Log)

- **v1 초안 (2026-12-07)**: 초기 4단계 분리안 작성.
- **v2 개정 (`fable` · `astra` 1차 리뷰 반영)**: `mako-core hook` 응답 경로 추가, `ActionAsk` 제거, 정적/동적 Cap 분리, `GoalStatus` 태그 충돌 수정, 비파괴 분기 도입, `codex` 태스크 및 `agy` `/goal` 전제 교정.
- **v3 최종 확정 (`fable` · `astra` 2차 리뷰 전수 반영)**:
  1. `ACP` 0-기반 메시지 인덱스와 팁 포크 불일치 해결(`CapForkTip` + `RewindSession.fork_tip` 세션 액션 분리, 복합 Rewind 시 코드 선복원 방지, Android `RewindDialog.kt` 코드 전용 복원 보존).
  2. `{"decision":"ask"}` 캐시 허용 우회 차단 → 버전 검증된 `force_ask`/`deny` 단일 폴백 + `mako-core hook` 트레일링 `--fallback-b64` + 단일 8초 절대 데드라인 + `deny` 정책 시 훅 설치 실패 차단 + `serveHook` 전 경로 명시적 응답 + `allow` 감사 로그 병합(coalescing).
  3. `DeliveryUncertain`을 `host.go` 큐/`client_seq`·AHP·`agent_delivery.go` 배치 워터마크까지 종단 간 연결해 ACK 유실 시 이중 제출 원천 차단.
  4. `SetDynamicCaps`가 `s.changedLocked()`로 `Session.Changed()`와 `OnChange`를 모두 깨우도록 수정하고, 원본 런치 기준 `savedSession.ExternalRemote` 영속화로 Codex 로컬/외부 스레드 정확히 판별.
  5. `agy` `mcp_config.json`을 세션 리스(lease) 모델로 전환해 리프레시 멱등성·`makod` 재부착 복원·호환 불가 서버 설정 시 런치 전 차단을 보장.
  6. Step C를 `RevisionBranchSession = 78`로 분리하고, 무생략 순차 스캔 검증 앵커 및 컷오프 이전 목표/요약 스코핑 확정; `goalTracker` 종료 마커 폴딩 및 `ReportBridgeTasks` `(convID, epoch)` 원자적 검증 추가.
