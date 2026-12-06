# Step B — `mako-core hook` 절대 데드라인·폴백 프로토콜 · `agy` `PreToolUse` Fail-Closed 게이트 · `AuthError` · MCP 리스 관리

상위 문서: [provider-parity-plan.md](../provider-parity-plan.md) · 관련 이슈: [#83](https://github.com/ironpark/mako/issues/83)

---

## 1. 사전 필수 검증 스파이크 (Entry Criteria — 코드 작성 전 실증)

설치된 `agy` 바이너리(`1.5.25+`)와 무해한 로컬 픽스처 명령을 사용해 **출력 문자열이 아니라 실제 도구 실행/차단/프롬프트 발생 여부**를 측정하여 확정한다:

1. **Spike 1 — `agy` `PreToolUse` 판정값별 실제 실행/차단 행동 검증**:
   - `default`, `accept-edits`, `auto`, `--dangerously-skip-permissions` 4가지 모드 및 **사전에 "Always Allow" 캐시된 명령** 조건에서:
     - `{"decision":"deny","reason":"..."}` → 모든 모드에서 도구 미실행(차단) 확인.
     - `{"decision":"force_ask","reason":"..."}` → 캐시된 허용이 있어도 실제로 실행이 보류되고 프롬프트가 뜨는지(프롬프터가 없는 비대화형 `-p` 모드에서는 차단되는지) 확인. 만약 특정 구버전이나 비대화형 환경에서 `force_ask`가 실행을 허용한다면 Fail-Closed 폴백을 **`{"decision":"deny","reason":...}`** 로 확정하고 `DriverProber`로 최소 지원 버전을 게이팅한다.
     - 미매칭 패스스루 페이로드(`{"decision":"allow"}`가 후속 기본 모드 체크로 위임하는지 vs 빈 출력/`{}`)와 매칭된 `ActionAllow` 페이로드를 구분해 어느 모드도 의도치 않은 YOLO로 강등되지 않음을 실증한다.
2. **Spike 2 — 실제 `PreToolUse` / `Stop` 페이로드 캡처**:
   - 읽기/편집/쓰기/이동/디렉터리 삭제/셸/검색/서브에이전트/MCP(eager & lazy)/질문 도구 호출 시 `PreToolUse` stdin JSON을 캡처해 `internal/agent/agy/testdata/hooks/`에 커밋한다.

---

## 2. 상세 설계

### 2.1 `mako-core hook` 트레일링 플래그 · 단일 절대 데드라인 · 전 실패 경로 보장 (`internal/agent/helper/hook_client.go`)

데몬 `hook.go:292`는 드라이버의 `WithHooks`에 이미 조립된 문자열 `"<hookBinary> hook <socket>"`을 넘기고 `agy/hooks.go:212-219`가 뒤에 이벤트명을 덧붙인다. 또한 Windows `cmd /c` 환경에서 인라인 JSON 따옴표 이스케이프가 깨지지 않아야 한다.

1. **실제 생성 가능한 트레일링 CLI 문법**:
   ```text
   <hookBinary> hook <socket> [event] [--reply] [--timeout-ms <ms>] [--fallback-b64 <base64url>] [--non-mako-b64 <base64url>]
   ```
   - 위치 인자 1~2개(`<socket>`, 선택 `[event]`) 뒤에 트레일링 플래그를 파싱하므로 기존 `WithHooks` 시그니처와 100% 호환되고 셸 따옴표 문제도 없다(`TestCoreMinimalTCB` 준수 — 표준 라이브러리 `encoding/base64`만 사용).
   - 세션 ID 조회 시 `MAKO_SESSION`뿐 아니라 `AGENT_MAKO_SESSION`도 확인한다(`hook_client.go:55`). 세션 환경변수가 둘 다 없는 비-Mako 외부 `agy` 실행에서는 `--non-mako-b64`(Spike 1에서 검증된 비개입 응답 또는 빈 출력)만 쓰고 즉시 `exit 0`한다.
2. **단일 절대 데드라인 (`--timeout-ms 8000` < `agy` 등록 `timeout: 15`)**:
   - 기존 `PermissionRequest`의 무제한 대기 및 8초 리셋 백오프와 분리하여, `--timeout-ms`가 지정된 `--reply` 호출은 **프로세스 시작 시점 기준 단일 절대 `deadline = start.Add(timeout)`** 을 다이얼·stdin 읽기·소켓 읽기·재시도 백오프 전체에 공유한다(백오프 리셋이 절대 `deadline`을 넘지 못함).
   - **모든 인스코프 실패 경로에서 폴백 출력 보장**: 데몬 소켓 연결 불가, 데드라인 초과, 잘못된 토큰/미등록 세션으로 인한 즉시 EOF, 초대형/손상 입력 등 정상 `HookReply`를 받지 못한 모든 경우에서 종료 직전 반드시 `--fallback-b64` 디코딩 바이트를 `stdout`에 기록한다.
   - 정상 `HookReply` 수신 시: `reply.Retry`면 남은 `deadline` 예산 내에서만 재시도하고, 아니면 `len(reply.Output) > 0`일 때(`Decision == ""` 포함) 그대로 `stdout`에 출력한다(Claude `permissionReply` 합성은 `ev.Event == "PermissionRequest" && len(reply.Output) == 0 && reply.Decision != ""`에만 한정).

### 2.2 순수 정책 결정 함수 · 전 경로 명시적 응답 · 감사 로그 병합 (`internal/agent/policy/`, `daemon/hook.go`)

1. **순수 결정 함수 분리 (`internal/agent/policy/pretool.go`)**:
   - `TestAgentLayerBoundary`를 지키며 에이전트·정책 계층에서 직접 퍼징할 수 있도록 순수 판정 함수를 `policy` 패키지에 둔다:
     ```go
     type PreToolVerdict int
     const (
         VerdictPass     PreToolVerdict = iota // 미매칭(정상) 또는 interactive 도구 → 에이전트 기본 모드로 위임
         VerdictAllow                          // 명시적 allow 규칙 매칭 (에러 없음)
         VerdictDeny                           // 명시적 deny 규칙 매칭 (최우선)
         VerdictFallback                       // 규칙 파일 읽기/검증 에러로 안전 판정 불가 → Fail-Closed (force_ask 또는 deny)
     )

     func DecidePreTool(dec Decision, evalErr error, isInteractive bool) PreToolVerdict
     ```
2. **데몬 `serveHook` 전 경로 명시적 응답 및 스코프 고정 (`internal/app/daemon/hook.go`)**:
   - `--reply` 클라이언트가 무응답 EOF를 전송 장애로 오인해 불필요한 폴백을 띄우지 않도록, 토큰 인증 이후 `PreTool` 요청은 **어떤 조기 종료 경로(`pinnedElsewhere`, 미파싱 이벤트, 서브에이전트, `ConversationUnknown`)에서도 반드시 명시적 `HookReply{Output: ...}`를 인코딩해 반환**한다:
     - 미지원/비도구 이벤트: `PreToolPassReply()`.
     - 파싱 실패한 기형적 도구 호출: 부분 이해된 호출을 자동 허용하지 않도록 `PreToolFallbackReply("malformed tool payload")`.
     - 포그라운드·서브에이전트·`ConversationUnknown` 도구 호출: 모두 동일하게 `policy.Evaluate` → `DecidePreTool` 수행 후 판정 바이트 반환(서브에이전트/미확정 대화는 부모 `ReportToolStatus` 등 UI 상태만 변경하지 않음).
   - **탐색 루트 vs 실행 `cwd` 분리 (`policy/match.go`, `daemon/hook.go`)**:
     - 정책 파일 탐색 루트(`.mako/policy.toml` 및 Git/워크트리 루트 검증)는 항상 세션의 신뢰된 프로젝트 경로 `s.Info().GetProject()`로 고정한다(페이로드의 임의 `cwd`로 다른 디렉터리 정책을 로드하지 않음).
     - 도구 인자의 실행 기준 경로(`Call.WorkDir` / `canon["cwd"]`)에만 페이로드 `cwd`(없으면 세션 프로젝트)를 전달해 상대 경로/셸 패턴 매칭 정확도를 높이고, `move`/`delete_directory` 등 다중/파괴적 파일 도구는 원본·대상 경로 전부를 매칭 대상에 포함하며 알 수 없는 도구는 raw 도구 이름 글로브로만 매칭한다.
   - **훅 설치 실패 시 Fail-Closed (`saved_sessions.go:1598-1610`)**:
     - 해당 노드/프로젝트에 `agy`에 적용되는 활성 `ActionDeny` 정책 규칙이 존재하는데 `WithHooks`가 실패하면 경고 로그만 남기고 세션을 띄우지 않고 명시적 런치 에러로 차단한다.
3. **안전한 규칙 읽기 및 감사 로그 쓰기 병합 (`internal/agent/policy/`)**:
   - 부정확한 `(mtime, size)` 캐시 대신 기존 `LoadRules` / `LoadProjectDenyRules`(프로젝트·워크트리·메인 워크트리 파일 타입/크기/에러 검증 그대로 수행)를 유지하되, 벤치마크상 필요한 경우에만 **디스크에서 읽은 정확한 바이트의 SHA-256 해시 → 파싱된 `[]Rule` 슬라이스** 변환 캐시만 두어 파일 교체·신규 `.mako/policy.toml` 생성 누락을 원천 배제한다.
   - **감사 로그 핫패스 보호**: `ActionDeny`는 매번 `policy.AppendAudit`로 즉시 기록하고, `PreTool`에서 고빈도로 발생하는 `ActionAllow`는 `(sessionID, ruleID)` 단위로 메모리에서 병합(첫 매칭 시 기록 + 세션 내 카운트/주기적 요약)하여 광범위한 `Read` 허용 규칙이 전체 세션의 훅을 디스크 재작성 뮤텍스로 직렬화하거나 중요 승인 기록을 밀어내지 않게 한다.

### 2.3 `agy` `Stop` / `AuthError` 및 `mcp_config.json` 세션 리스(Lease) 관리

1. **`Stop` 에러 분기 및 `AuthError` (`internal/agent/agy/auth_error.go`, `hooks.go`, `oneshot.go`)**:
   - `Stop`의 `terminationReason == "ERROR"` → `Event{Kind: agent.Idle, AuthError: ...}`, `"USER_CANCELED"` → `Event{Kind: agent.Idle}`로 매핑해 `daemon/hook.go:564-576`이 `ReportAuthError`를 처리하고 가짜 `turnDoneHooks` 발화를 막는다.
   - `LogAuthErrors` 및 exit-0 `{"is_error":true}`를 포함한 `OneShotErrorClassifier`를 구현하고 데몬 호출부에서 세션 해석 `env`로 `SignInDiagnoser` 안내를 결합한다.
2. **세션 리스(Lease) 기반 `agy` `mcp_config.json` 관리 (`daemon/mcp.go`, `reattach.go`, `saved_sessions.go`, `agy/servers.go`)**:
   - 단순 호출별 `refCount`(시크릿 리프레시 시 누수, 런치 시 에러 무시 후 실행 문제) 대신 **데몬 소유 세션 리스 매니저**를 둔다:
     - 각 활성 `agy` 세션 `sessionID`는 `(configPath, map[serverID]serverSpec)` 리스를 1개 보유하며, 시크릿 리프레시(`mcp.go:150-196`)는 같은 `sessionID`의 리스를 **멱등 교체(idempotent replace)** 한다.
     - **런치 전 비호환 세트 차단**: 동일 `configPath`를 공유하는 다른 활성 `agy` 세션 리스와 서버 ID 정의가 충돌하거나 활성 서버 집합이 분리 불가능할 때, 경고만 찍고 오염된 공유 설정으로 `agy`를 실행하지 않고 **프로세스 스폰 전에 명시적 설정 충돌 에러를 반환**한다(서로 다른 외부 MCP 세트가 필요한 프로필은 별도 `HOME` 환경변수로 격리하도록 안내).
     - **데몬 재부착 복원 및 안전한 정리**: `makod` 재시작 시 부팅 Step 3(`reattach.go:497-508`)에서 살아남은 `agy` 코어 세션들의 리스를 먼저 복원한 뒤, Step 4 GC에서 미참조 리스만 정리한다. 정리 시에는 Mako가 기록한 스펙 해시와 현재 파일 엔트리가 일치하는 항목만 삭제해 **사용자가 직접 추가했거나 수동 편집한 엔트리는 절대 건드리지 않는다**.
     - **정직한 자격증명 문서화**: 내장 `"mako"` 서버 토큰은 파일에 쓰지 않고 프로세스 `Env` + 토큰 파일로 전달되지만, 외부 HTTP MCP 서버의 명시적 `BearerToken` 헤더는 `agy` 스펙상 `mcp_config.json`(`0600`)에 리스 유지 기간 동안 기록되었다가 리스 해제 시 삭제됨을 정확히 명시한다.

---

## 3. 변경 대상 파일 목록

- `internal/agent/helper/hook_client.go`, `internal/agent/helper/hook_client_test.go`
- `internal/agent/hooks.go`, `internal/agent/policy/{pretool.go,policy.go,match.go}`
- `internal/app/daemon/{hook.go,oneshot.go,mcp.go,reattach.go,saved_sessions.go,core_gc.go,policy_hook_test.go}`
- `internal/agent/agy/`: `agy.go`, `hooks.go` (`timeout: 15`, 트레일링 플래그, 주석 갱신), `tools.go`, `auth_error.go` (신규), `servers.go`, `oneshot.go`, `testdata/hooks/*.json`, `agy_test.go`, `auth_error_test.go`

---

## 4. 검증 계획 (Verification)

1. **실제 실행 차단 및 데드라인 검증**:
   - 가짜 `agy` 실행 하네스에서 `deny` 규칙, 규칙 파일 파싱 에러(`VerdictFallback`), 데몬 다운/지연(>8s), 잘못된 토큰 EOF, 초대형 입력 각각에 대해 8초 이내에 Fail-Closed 응답이 반환되고 **실제 테스트 대상 도구가 실행되지 않음을 검증**(단순 stdout 문자열 검사 금지).
   - 비-Mako 세션 실행 시 훅이 즉시 무해 종료되고, 활성 `deny` 규칙 하에서 `WithHooks` 실패 시 세션 런치가 거부됨을 검증.
2. **서브에이전트 · 상대 경로 · 다중 대상 도구 매칭 검증**:
   - 서브에이전트 및 미플러시 첫 호출의 `PreToolUse`가 세션 프로젝트 루트 정책으로 차단/허용되면서 부모 세션 UI 상태를 바꾸지 않음을 검증.
   - `move`/`delete_directory` 및 서브디렉터리 `cwd` 호출에서 소스·타깃 경로 모두에 `deny` 규칙이 정확히 걸리는지 검증.
   - 고빈도 `ActionAllow` 반복 시 감사 로그 병합이 동작하고 `ActionDeny`는 누락 없이 매번 기록되는지 검증.
3. **세션 리스 기반 `mcp_config.json` 수명 테스트**:
   - 리프레시 반복 시 리스 누수 없음, `makod` 디태치→재부착 후 생존 세션의 MCP 엔트리 보존 및 종료 후 삭제, 상충 서버 세트 스폰 전 에러 반환, 사용자 수동 편집 엔트리 보존 검증.
