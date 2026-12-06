# Step D — 레이어 준수 퍼즈 스위트 · 코어 재부착/실행 차단 매트릭스 · `DriverProber` 통합

상위 문서: [provider-parity-plan.md](../provider-parity-plan.md) · 관련 이슈: [#83](https://github.com/ironpark/mako/issues/83), [#78](https://github.com/ironpark/mako/issues/78) · 선행: Step A ~ C

---

## 1. 설계 방향 (패키지 경계 준수 및 실제 행동 검증)

`TestAgentLayerBoundary` 및 `TestCoreMinimalTCB`를 위반하지 않도록 각 퍼즈·통합 테스트를 **소유 패키지에 정확히 배치**하고, 단순 출력 문자열 확인이 아니라 **실제 도구가 실행되지 않았음·부모 세션 상태가 오염되지 않았음·메모리가 유계(bounded)임**을 불변식으로 검증한다. 모든 퍼즈 타깃은 시드 코퍼스(`testdata/fuzz/`)를 함께 커밋한다.

---

## 2. 상세 설계

### 2.1 소유 패키지별 퍼즈 테스트 5종 (`go test -fuzz` + 커밋 시드)

1. **순수 정책 결정 & 도구 정규화 차분 퍼징 (`internal/agent/policy_agy_fuzz_test.go`, `package agent_test`)**:
   - **호출 대상 (모두 공개 API — 데몬 비의존)**: `agy.New().Tool(name, rawArgs)` → `policy.EvaluateRules(rules, call)` → `policy.DecidePreTool(dec, simErr, interactive)`.
   - **불변식**:
     - 매칭되는 활성 `ActionDeny` 규칙이 있으면 `simErr` 유무와 무관하게 결과는 항상 `VerdictDeny`다.
     - `simErr != nil`이고 `ActionDeny`가 매칭되지 않으면 결과는 항상 `VerdictFallback`(절대 `VerdictAllow`나 `VerdictPass` 아님)이다.
     - `ask_question` 등 `interactive` 종류는 절대 `VerdictAllow`가 되지 않는다.
     - 대응하는 `CORTEX_STEP_TYPE_*` 훅 이름과 모델 도구 이름이 동일한 `kind`/`canon` 및 동일한 `PreToolVerdict`를 생성한다.
2. **데몬 훅 소켓 & 파일 에러 주입 퍼징 (`internal/app/daemon/pretool_fuzz_test.go`, `package daemon`)**:
   - **호출 대상**: 실제 `serveHook` 핸들러 + 읽기 불가 권한/손상된 `.mako/policy.toml` 및 서브에이전트/포그라운드 트랜스크립트 조합.
   - **불변식**: 인증된 모든 `PreTool` 메시지에 대해 데몬이 빈 EOF 없이 유효한 `HookReply`를 반환하며, 자식(서브에이전트) 호출에 대해 정책 판정은 정상 반환되면서 부모 `Session.Info()`의 상태·승인 카드·턴 카운트는 변하지 않는다.
3. **`agy` 훅 페이로드 & 유계 파일 리더 퍼징 (`internal/agent/agy/hooks_fuzz_test.go`, `package agy`)**:
   - **호출 대상**: `Agent.Event(input)`, `Agent.Reply("deny", msg)`, 임시 파일을 통한 `classifyFirstRecord(path)`.
   - **불변식**: `Reply("deny", msg)`는 임의 문자열에서도 유효한 JSON(`decision == "deny"`)이며, 개행 없는 초대형 파일에서도 `maxClassifyRead` 바이트 상한과 제로 패닉을 지킨다.
4. **Codex 런치·샌드박스 인자 변환 퍼징 (`internal/agent/codex/appserver/launch_fuzz_test.go`, `package appserver`)**:
   - **호출 대상**: `SplitRemoteLaunch`, `WithoutOwnSandbox`, `WithoutOwnSandboxTopLevel`.
   - **불변식**: Mako 샌드박스 적용 시 내부 샌드박스 비활성화가 보장되고 사용자 지정 플래그/프롬프트 손실이나 외부 `--remote` 오판이 발생하지 않는다.
5. **유계 태스크 누적기 모델 퍼징 (`internal/agent/transcript/tasks_fuzz_test.go`, `package transcript`)**:
   - **호출 대상**: `transcript.backgroundTasks` (고아/미종료 `TaskCalled` 엔트리 최대 보유 상한 퇴거 규칙 추가 후 검증).
   - **불변식**: 무작위 중복·역순·누락·리셋 시퀀스에서 내부 맵 크기가 상한을 넘지 않고 반환 완료 항목은 최대 5개로 유지되며 참조 상태 모델과 일치한다.
   *(교차 드라이버 `FuzzAuthErrorClassifiers` 역시 `internal/agent/auth_error_fuzz_test.go`(`package agent_test`)에 배치하여 사용자/도구/`GENERIC` 레코드 오탐 0건과 실제 OAuth 만료/복구 시드를 함께 검증한다.)*

### 2.2 샌드박스 · 자격증명 · `mako-core` 재부착/장애 통합 매트릭스 (`internal/app/daemon/`)

1. **실제 도구 비실행 기반 `PreToolUse` 내구성 검증**:
   - 사이드이펙트 마커 파일을 생성하려는 가짜 도구 러너 + `mako-core hook` 파이프라인에서:
     - `ActionDeny` 매칭 시 마커 파일 미생성 확인.
     - `makod` 다운/응답 지연(>8s) 시 8초 데드라인 내 Fail-Closed 폴백 출력 및 하네스상 실행 보류/차단 확인.
     - `PreToolUse` 도중 `makod` `Detach` → 재기동 `Reattach` 시 `Retry`를 거쳐 새 데몬의 `ActionDeny` 판정이 적용됨을 확인.
2. **샌드박스 · 공유/명시적 `HOME` · 자격증명 격리 검증**:
   - `workspace` 및 `workspace-ssh` 샌드박스된 `agy` 세션에서 에이전트 간 메시지 전달 시 호스트 `agentapi` 및 사이드카가 **절대 호출되지 않고(`agent_delivery.go:112`)** 안전하게 PTY 경로로만 전달되는지 검증.
   - 공유 `HOME` 및 명시적 커스텀 `HOME`, 지원/미지원 플랫폼 케이스에서: 내장 MCP 토큰 파일(`0600`) 격리, 외부 MCP 세션 리스 충돌 선차단, 데몬 재부착 후 생존 `agy` 리스 보존 및 종료 후 클린업 검증.
3. **백엔드별 재부착 및 강등 전이 검증**:
   - ACP `initialize` 완료 시 `CapForkTip` 즉시 Push(`Session.Changed()` 기상 확인) 및 코어 재부착 후 복원.
   - 관리형 Codex 브리지 크래시 시 라이브 목표/Fast 컨트롤만 강등되고 오프라인 `RewindThreadStdio` 되감기는 성공.
   - 코어 생존형(ACP/PTY)과 프로세스 종속형(OMP 네이티브 RPC → 정지 후 `ResumeSession`) 각각의 재시작 전후 `Caps` 정합성 검증.

### 2.3 드라이버 선언형 `DriverProber` 통합 (`internal/agent/probe.go`)

기존 `HookGate`(`codex/hooks.go:76`), `LiveReplies.LiveCheck`(`claude/live.go:55`), `supportsCodexAppServer`(`daemon/codex_appserver_lifecycle.go:102`)를 단일 `DriverProber` 인터페이스(`SupportedTrue | SupportedFalse | SupportedUnknown`)로 통합하고, `agy`의 `force_ask` 보장 최소 버전 및 `--settings`/`acp` 지원 프로브를 포함해 데몬 런타임 게이팅과 향후 `#78` `mako doctor`가 동일 구현을 재사용하도록 한다.

---

## 3. 변경 대상 파일 목록

- `internal/agent/policy_agy_fuzz_test.go`, `internal/agent/auth_error_fuzz_test.go` (`package agent_test`)
- `internal/app/daemon/pretool_fuzz_test.go`, `internal/app/daemon/provider_parity_reattach_test.go` (`package daemon`)
- `internal/agent/agy/hooks_fuzz_test.go` (`package agy`)
- `internal/agent/codex/appserver/launch_fuzz_test.go` (`package appserver`)
- `internal/agent/transcript/tasks.go`, `internal/agent/transcript/tasks_fuzz_test.go` (`package transcript`)
- `internal/agent/probe.go` 및 드라이버별 프로브 연결

---

## 4. 검증 계획 (Verification)

1. 전 패키지 레이스·시드 재생 테스트: `go test -race ./internal/agent/... ./internal/app/daemon/... ./internal/app/gui/...`
2. 퍼즈 타깃별 충분한 로컬 탐색 실행 후 코퍼스 커밋, `make vet`, `staticcheck ./...`, `go test ./internal/sys/makoenv/...`, Android 단위 테스트 통과 확인.
