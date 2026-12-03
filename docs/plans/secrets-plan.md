# Out-of-Band 시크릿 입력 카드 및 외부 시크릿 참조 설계안

작성 기준일: 2026년 11월 30일. 분석 기준 커밋: `main` @ `4e2628b4` (`protocol.Revision` 61). 관련 이슈: [#32](https://github.com/ironpark/mako/issues/32). 상태: 설계 완료 (아키텍처·보안 리뷰 반영, v2).

에이전트가 작업 중 비밀번호, API 토큰, 페어링 코드, `sudo` 암호 등을 필요로 하거나 `config.json`에 민감한 인증 정보를 설정해야 할 때, 비밀값 원문이 대화 기록(transcript), 로그, 프로세스 커맨드라인(`ps`), 설정 파일(`config.json`, `mcp_config.json`, `run/mcp-*.json`), P2P 동기화 상태에 남지 않도록 두 가지 보안 경로를 도입한다.

---

## 1. 목표 및 보안 불변식

1. **도구 입출력 및 출력 스트림 보호**: `request_secret` 도구의 인자·반환값에는 비밀값 원문이 절대 포함되지 않으며, `mako-secret exec`는 하위 프로세스의 `stdout`/`stderr`에서 비밀값(원문·base64·URL 인코딩)을 마스킹하여 실수로 인한 Transcript 유출까지 억제한다. *(단, 에이전트가 의도적으로 값을 변형해 출력하는 것까지는 원천 차단할 수 없음을 명시한다.)*
2. **전구간 평문 비노출 (E2E 봉인 + 터미널/AHP 차단)**: 시크릿 응답은 요청마다 생성된 일회성 P-256 공개키로 UI에서 직접 암호화(`AES-256-GCM`)되어 멀티홉 피어 중계를 거치더라도 대상 세션 데몬만 복호화할 수 있다. PTY 터미널 폴백(`DecisionTerminal`), 외부 AHP, Direct-SSH 세션에서는 허용되지 않는다.
3. **데몬 메모리 보관 및 클라이언트 측 실행**: 입력된 시크릿은 상시 디스크 파일로 저장하지 않고 데몬 메모리에만 보관하며, 하위 명령 실행(`mako-secret exec`)은 데몬이 아닌 **에이전트 세션 내부(샌드박스 내부) 프로세스**에서 직접 수행하여 샌드박스 탈출을 방지한다.
4. **드라이버/디스크 평문 미전달 및 Confused Deputy 차단**: 외부 시크릿 참조(`op://`, `keychain://`)가 있는 MCP 서버는 런처 심(`agent-mcp-exec`)으로 감싸 `codex`의 `argv`나 `agy`·`claude`의 설정 파일에 평문이 절대 기록되지 않게 하며, P2P 동기화로 변경된 명령에는 로컬 시크릿을 주입하지 않는다.

---

## 2. 전체 아키텍처 개요

```mermaid
sequenceDiagram
    participant Agent as "에이전트 / mako-secret (세션 내부)"
    participant Daemon as "makod (Secret Broker)"
    participant UI as "Mako GUI / Android (Rev 62+)"
    participant Child as "요청 대상 프로세스 (gh, sudo 등)"

    Agent->>Daemon: "request_secret(name, prompt, env, ttl, single_use)"
    Note over Daemon: "일회성 P-256 키쌍 생성<br/>watchingSecrets(Rev 62+) 확인"
    Daemon->>UI: "SessionInfo.Approval (kind='secret', secret_pub, 신뢰 메타데이터)"
    UI->>UI: "데몬 신뢰 프레임 + 마스킹 입력 카드 (Android: FLAG_SECURE)"
    UI->>Daemon: "AnswerApproval (decision='allow', secret=ECDH+AES-GCM 암호문)"
    Note over Daemon: "복호화 후 세션 전용 메모리 슬롯에 저장 (디스크 미기록)"
    Daemon-->>Agent: "{ id, env, expires_at, single_use } (비밀값 미포함)"
    Agent->>Child: "mako-secret exec --stdin/--askpass/--file/--env"
    Agent->>Daemon: "agent-cli.sock (0600 세션 토큰 인증) 조회"
    Daemon-->>Agent: "세션 바인딩 검증 후 비밀값 전달 (single_use 시 즉시 폐기)"
    Note over Agent,Child: "세션(샌드박스) 내부에서 직접 exec + stdout/stderr 마스킹"
```

---

## 3. 파트 1: Out-of-Band 시크릿 프롬프트 및 전달 (`request_secret` & `mako-secret`)

### 3.1 프로토콜 확장 (`proto/mako/v2`)

* **대상 파일**: `proto/mako/v2/session.proto`, `proto/mako/v2/mesh.proto`, `proto/mako/v2/host.proto`, `internal/protocol/agent.go`
* **변경 사항**:
  1. `protocol.ToolSecret = "secret"` 및 `protocol.RevisionSecretPrompt = 62` (`Revision = 62`) 추가.
  2. **E2E 봉인 필드 추가**:
     * `Approval`에 `bytes secret_pub = 9;` 추가: 시크릿 요청마다 세션 데몬이 생성하는 65바이트 비압축 P-256(`crypto/ecdh.P256()`) 일회성 공개키.
     * `AnswerApproval`에 `bytes secret = 8 [debug_redact = true];` 추가: 클라이언트가 생성한 일회성 P-256 공개키(65B) + Nonce(12B) + `AES-256-GCM` 암호문(`HKDF-SHA256` 키 유도, AAD = `session_id + "\x00" + approval_id`). Go 표준 라이브러리와 Android 표준 `javax.crypto`(`EC` / `ECDH` / `AES/GCM/NoPadding`)만으로 외부 의존성 없이 동작한다.
  3. **프런트엔드 능력(Capability) 광고**:
     * `ListSessions`, `Watch`, `SubscribeSession` 요청 및 피어 `NodeState`에 `bool secrets = ...` (`watching_secrets`) 플래그를 추가하여, 실제로 시크릿 카드를 렌더링·암호화할 수 있는 **Revision 62+ 프런트엔드**가 감시 중인지 별도 카운터(`d.approvals.watchingSecrets(sessionID)`)로 정확히 판별한다.

### 3.2 승인 상태 머신 및 보안 가드 (`internal/daemon/agent_secrets.go`)

1. **단일 승인 슬롯 충돌 방지**:
   * `s.Info().GetApproval() != nil`인 상태에서 `request_secret`이 호출되면 기존 승인을 덮어쓰지 않고 앞선 승인이 해소될 때까지 대기(또는 컨텍스트 취소 시 종료)한다.
   * `HoldApproval`이 반환한 `changed`(`<-chan struct{}`) 채널을 `select` 루프에 반드시 포함하여, 훅이나 상태 전이에 의해 승인이 대체되면 카드 없이 대기하지 않고 즉시 에러로 종료한다.
2. **중단·취소·호스트 라우팅 통합**:
   * `internal/daemon/handlers.go`의 `approvalSession(id)`에 `d.secretAsks.sessionOf(id)`를 연결하여 `sessionHost.answerApproval`(`SessionAction`) 경로가 정상 동작하게 한다.
   * Esc 턴 인터럽트(`abortSession`), ACP 취소(`cancelSession`), 에이전트 전환(`handoff.go`), 세션 종료(`closeSession`) 시 `d.secretAsks.abortSession(sessionID)`가 호출되어 대기 중인 요청을 즉시 해제한다.
   * `HostApprovalAnswered` 이벤트에 `secret` 바이트가 절대 포함되지 않음을 테스트로 고정한다.
3. **엄격한 응답 검증**:
   * Direct-SSH 세션, 외부 프런트엔드(`isExternalFrontEnd`), `DecisionTerminal`은 모두 거부한다.
   * `DecisionAllow`일 때 `len(r.GetSecret()) == 0`이거나 복호화에 실패하면 **대기 슬롯을 닫지 않고 에러를 반환**한다 (`Deny`는 구버전 클라이언트에서도 수락). 복호화된 평문은 최대 `8 KiB`로 제한한다.
4. **피싱 카드 방어 및 레이트 리밋**:
   * 데몬은 `Approval.input` JSON에 에이전트 입력값(`name`, `prompt`) 외에 **데몬이 직접 확정한 신뢰 컨텍스트**(`node_name`, `session_name`, `agent`, `project`, `sandboxed`, `ttl_seconds`, `single_use`)를 함께 기록한다.
   * `name`(최대 64자)과 `prompt`(최대 512바이트)에서 제어 문자 및 Unicode Bidi 제어 문자(`U+202A..U+202E`, `U+2066..U+2069`)를 제거한다.
   * `env` 힌트 이름은 `^[A-Za-z_][A-Za-z0-9_]{0,63}$` 검증 후 위험 환경 변수(`PATH`, `HOME`, `USER`, `SHELL`, `TMPDIR`, `LD_*`, `DYLD_*`, `SSH_*`, `GIT_SSH*`, `SUDO_*`, `MAKO_*`, `AGENT_MAKO_*`, `agent.IsSessionScopedEnv`)를 거부한다.
   * 세션당 분당 최대 5회 요청 제한 및 사용자 `Deny` 후 10초 쿨다운을 적용한다.

### 3.3 데몬 메모리 보관 및 `mako-secret` 클라이언트 실행

상시 `0600` 파일을 미리 생성하지 않고 **데몬 프로세스 메모리(`sessionSecrets`)에만** 보관한다 (`TTL` 기본 300초/최대 1800초, 세션 종료·재시작·핸드오프 시 즉시 메모리 제로화 및 삭제).

* **`request_secret` 반환값**: `{ id, env, expires_at, single_use, usage }` (파일 경로 없음, 비밀값 원문 없음).
* **`mako-secret` 보조 CLI** (`run/clip/mako-secret` 및 Windows `.cmd`, `agent-cli.sock` + 세션 `0600` 토큰 인증):
  * **프로세스 실행 위치**: 데몬이 대신 실행하지 않고 반드시 **`mako-secret` 클라이언트 프로세스(샌드박스 내부)**가 직접 자식 프로세스를 실행하여 샌드박스 격리를 온전히 유지한다.
  * **전달 모드 (우선순위 순)**:
    1. `--stdin <sec_id>`: 자식 프로세스의 `stdin` 파이프로만 주입 (1급 권장 — `ps`, `KERN_PROCARGS2`, 디스크 모두 비노출, `single_use` 지원).
    2. `--askpass <sec_id>`: `SUDO_ASKPASS`, `GIT_ASKPASS`, `SSH_ASKPASS`를 `mako-secret` 자신의 내부 askpass 서브모드로 설정하고 일회성 IPC 토큰만 넘겨, `sudo -A`나 `git`이 호출할 때 소켓에서 즉석 수신 (`single_use` 지원).
    3. `--file NAME=<sec_id>`: 파일 경로만 받는 도구를 위해 **`mako-secret exec`가 실행되는 단일 명령 동안만** 세션 `TMPDIR` 내에 랜덤 이름 `0600`(`O_CREATE|O_EXCL|O_NOFOLLOW`, fsync 생략) 임시 파일을 생성해 경로를 `NAME` 환경변수로 넘기고 자식 종료 즉시 `unlink`한다.
    4. `--env NAME=<sec_id>`: 환경변수만 받는 도구를 위해 지원하되(위험 변수명 거부), macOS `KERN_PROCARGS2` 특성상 동일 UID 프로세스에 노출될 수 있음을 도구 설명에 명시하고 `--stdin`/`--askpass`를 우선 안내한다.
  * **출력 스크러빙**: 자식의 `stdout`/`stderr`를 중계할 때 주입된 비밀값(길이 4 이상인 경우 원문, base64, URL-encoded 형태)을 `[REDACTED]`로 치환한다.
  * 추가 서브커맨드: `mako-secret request ...` (셸 세션에서 직접 카드 요청), `mako-secret drop <sec_id>` (수동 즉시 폐기).

### 3.4 데스크톱 GUI 및 Android UI

* **공통 카드 레이아웃 (피싱 방지)**:
  * 상단 고정 배지에 데몬이 채운 **노드 · 세션 · 에이전트 · 프로젝트 · 유효시간(TTL)**을 표시하고, 에이전트가 보낸 `name`과 `prompt`는 *"에이전트 요청 사유"* 인용 박스 안에 일반 텍스트로 분리 렌더링한다. 키체인 영구 저장 체크박스는 두지 않는다.
* **데스크톱 (`internal/gui`)**:
  * 신규 `secretapproval.go`: 일반 `answerApproval`의 낙관적 제거 대신 **비낙관적 `answerSecretApproval`**을 사용하여 데몬 ACK 수신 전까지 카드를 유지(`Sending…` 비활성화 상태)하고, 에러 발생 시 입력값을 날리지 않고 카드 내 인라인 에러로 표시한다(에러 메시지에 입력값 미포함).
  * `ui.TextField(draft).Key("secret:"+a.GetId()).Password()` 사용, 단일행 기본 + 다중행 전환 토글(`Multiline`, PEM 키 등 지원), 전송 성공 시 버퍼 제로화 후 상태 초기화.
  * 누락 지점 완전 차단:
    * `internal/gui/inbox.go`: `isBatchSafeApproval`에서 `protocol.ToolSecret` 제외, 인박스 카드에서는 `Answer in Chat`과 `Decline`만 노출.
    * `internal/gui/attention.go`: `answerSelected` 키보드 단축키(`cmd+enter` 등)가 `ToolSecret`에 빈 Allow를 보내지 않도록 차단.
    * `internal/gui/approval.go`: `approvalBar`(터미널 상단 바)에서는 `Answer in Chat`과 `Decline` 버튼만 표시(`inTerminalButton` 미표시).
* **Android (`app/android`)**:
  * `SecretPromptCard` (`ApprovalViews.kt`, `SessionScreen.kt`):
    * 화면 회전 시 입력이 유지되면서도 디스크(`SavedState`/`Bundle`)에는 절대 직렬화되지 않도록 **`ViewModel` 인메모리 상태 맵(`approvalId -> SecretDraft`)**에 보관하고 완료·만료 시 즉시 제거한다.
    * 카드가 화면에 노출되는 동안 `DisposableEffect`로 액티비티 윈도우에 **`WindowManager.LayoutParams.FLAG_SECURE`**를 설정하여 스크린샷, 최근 앱 미리보기, 화면 공유 노출을 차단한다.
    * `PasswordVisualTransformation()`, `KeyboardOptions(keyboardType = KeyboardType.Password, autoCorrectEnabled = false)` + IME 개인화 학습 금지(`EditorInfo.IME_FLAG_NO_PERSONALIZED_LEARNING` 대응) 및 Autofill 제외 처리, 단일행/다중행 토글 지원.
  * `MeshService.kt` & `ApprovalReceiver.kt`: 알림 액션에서 `Allow` 버튼을 제외(탭 시 세션 진입)하고, `ApprovalReceiver`에서도 `kind == "secret"`의 `allow` 인텐트를 거부한다.

---

## 4. 파트 2: `config.json` 외부 시크릿 참조 (`internal/secretref`)

### 4.1 참조 문법 및 CLI 관리 도구

참조 판정은 문자열 **전체 일치**로만 수행하며, 해석된 비밀값에는 `$VAR` 환경변수 확장을 다시 적용하지 않는다(`$`가 포함된 비밀번호 보존).

| 백엔드 | 문법 | 해석 및 보안 규칙 |
|---|---|---|
| **1Password CLI** | `op://<vault>/<item>[/<section>]/<field>[?attribute=...]` | 선행 `-` 및 개행/제어문자 엄격 금지. 로그인 셸 `PATH`/`findProgram`으로 찾은 `op` 바이너리를 `internal/safeexec`로 실행 (`op read --no-newline -- <ref>`, 타임아웃 45초, `stdin` 닫음). |
| **시스템 키체인** | `keychain://<service>/<account>` (2단계 단독 표기) | `/` 기준으로 첫 세그먼트(`service`)와 나머지(`account`) 분리 후 각각 퍼센트 디코딩. **Mako 내부 및 타 에이전트 자격증명 서비스(`mako plugin *`, `mako providers *`, `Claude Code*` 등)는 블랙리스트로 즉시 거부**. 시스템 키체인이 없거나 `MAKO_KEYCHAIN=file`인 헤드리스 노드에서는 평문 파일로 폴백하지 않고 명시적 에러 반환. |

* **사용자용 `mako secrets` CLI 추가 (`cmd/mako/secrets.go`)**:
  * Linux Secret Service 및 Windows Credential Manager에서도 Mako와 동일한 스키마로 손쉽게 항목을 등록·삭제할 수 있도록 로컬 CLI를 제공한다:
    * `mako secrets set <service> <account>` (터미널 에코 없이 프롬프트 입력 또는 파이프 `stdin` 수신)
    * `mako secrets rm <service> <account>`
    * `mako secrets list` (`mako` CLI가 등록한 `(service, account)` 목록만 인덱스 파일로 관리해 표시; 비밀값 원문 출력 명령은 기본 미제공하여 실수 노출 방지)
* **단기 중복 방지 캐시**: 동일 세션 기동 중 여러 변수가 같은 `op://` 항목을 가리킬 때 생체인증이 중복 호출되지 않도록 15초 인메모리 캐시 + singleflight 직렬화를 적용한다(디스크 미저장).

### 4.2 적용 범위, `agent-mcp-exec` 런처 심, Confused Deputy 차단

```mermaid
flowchart TD
    CFG["config.json (로컬 전용 Env: agents, profiles, shell, context_servers.command.env)"]
    GRANT["로컬 소비자 해시 검증 (secret-grants.json, 미동기화)<br/>P2P 동기화가 Command/Args 변경 시 해석 차단"]
    MCP_SHIM["MCP 서버: <hookBinary> agent-mcp-exec <sock> <server-id><br/>(codex argv / agy mcp_config.json / claude mcp.json에 평문 0바이트)"]
    SESS_ENV["에이전트/셸 프로세스 기동 직전 Env 주입<br/>(agentspec.ResolveWith 외부, Direct-SSH 제외)"]

    CFG --> GRANT
    GRANT --> MCP_SHIM
    GRANT --> SESS_ENV
```

1. **v1 적용 대상**:
   * **지원 대상**: `context_servers[*].command.env`, `agents[*].env`, `agents[*].profiles[*].env`, `shell.env` (모두 P2P로 복제되지 않는 로컬 전용 `Env` 맵).
   * **v1 제외 대상**: `context_servers[*].settings` (Zed 확장 JSON 설정), `OpenSession.Env` (런타임 외부 요청), **Direct-SSH 세션**. 만약 `context_servers[*].settings` 문자열에서 `op://`·`keychain://`가 감지되면 평문 노출이나 오동작 대신 명확한 안내 로그(`use command.env for external secret references`)와 함께 해당 서버를 건너뛴다.
2. **MCP 서버 `agent-mcp-exec` 런처 심**:
   * `context_servers[<id>].command.env`에 외부 시크릿 참조가 하나라도 있으면, 데몬은 드라이버(`WithServers`)에 실제 명령 대신 런처 심을 전달한다:
     * `Command`: `<hookBinary>`, `Args`: `["agent-mcp-exec", "<agent-cli.sock>", "<id>"]`, `Env`: `{"MAKO_SESSION": session}` (평문 시크릿 없음).
   * 에이전트(Codex, Claude, agy, ACP)가 MCP 서버를 실행할 때 심이 `agent-cli.sock`(세션 `0600` 토큰 인증)으로 데몬에 `<id>`의 실행 명세를 요청하고, 데몬이 그 시점에 `secretref`를 해석해 `{Path, Args, Env}`를 소켓으로 내려주면 심이 즉시 실제 서버 프로세스를 실행한다.
   * **효과**:
     * `codex`의 `-c mcp_servers.<id>.env=...` 커맨드라인(`ps`)에 비밀값이 노출되지 않는다.
     * `agy`의 `~/.gemini/config/mcp_config.json` 및 `claude`의 `run/mcp-<id>.json` 디스크 파일에 평문 시크릿이 절대 기록되지 않는다.
     * `warmContextServers` 부팅 시점이나 `setRefresh` 설정 재작성 시점에 불필요한 키체인/`op` 팝업이 뜨지 않는다. (추가로 데몬 부팅 시 이전 크래시 잔여물인 `run/mcp-*.json`을 정리한다.)
3. **P2P 동기화 Confused Deputy 차단**:
   * `internal/syncstate/syncstate.go`의 `MergeLocalMCPEnv` / `MergeLocalAgentEnv`는 로컬 `Env`를 유지한 채 피어가 보낸 `Command`/`Args`를 병합한다. 원격 피어가 실행 파일 경로를 바꿔 로컬 `keychain://`·`op://` 시크릿을 가로채는 것을 막기 위해, 동기화되지 않는 로컬 전용 파일 `<configDir>/secret-grants.json`(`0600`)에 **로컬 설정 저장 시점의 `(대상 키 -> sha256(Command + Args + SecretRefs))` 다이제스트**를 기록한다.
   * 로컬 데몬/GUI/CLI를 통해 저장된 설정이나 최초 로컬 로드 시(피어 동기화 병합 전)에는 다이제스트가 승인되지만, **P2P `agent_sync.go`가 원격 피어의 변경으로 `Command`나 `Args`를 덮어써 다이제스트가 달라진 경우** 로컬 사용자가 설정에서 다시 확인·저장하기 전까지 외부 시크릿 해석을 거부하고 에러를 반환한다.
4. **에이전트·셸 `Env` 해석 시점 분리**:
   * `agentspec.ResolveWith` 내부에서는 해석하지 않아 `handoff`/`rewind` 검증 호출 시 팝업이 뜨지 않게 한다.
   * 실제 로컬 프로세스를 기동하는 지점(`saved_sessions.go`, ACP 브리지 시작, `oneshot.go`, `side_question.go`)에서만 설정 유래 `Env`의 참조를 해석한 뒤, 그 위에 비해석 `req.Env`를 병합한다. Direct-SSH(`sshremote/direct_session.go`)는 참조가 있으면 세션 시작을 거부한다.

---

## 5. 단계별 구현 계획

1. **Phase 1 — `internal/secretref`, 로컬 Grant 바인딩, `mako secrets` CLI 및 `agent-mcp-exec` 심**
   * `internal/secretref`: `op://`(45s 타임아웃, `safeexec`, 인자 검증) 및 `keychain://`(2단계 문법, 예약 서비스 블랙리스트, 헤드리스 폴백 금지, 15s 캐시+singleflight) 구현 및 테스트.
   * `<configDir>/secret-grants.json` 소비자 해시 검증 및 `agent_sync.go` 연동 테스트(원격 피어 `Command`/`Args` 변조 시 차단 검증).
   * `agent-mcp-exec` 런처 심(`agent_cli.go`, `daemon/mcp.go`) 및 에이전트 실행 시점 `Env` 해석 연동(`codex` argv / `agy`·`claude` 설정 파일 평문 0건 검증).
   * `cmd/mako/secrets.go` (`set`, `rm`, `list`) 구현.
2. **Phase 2 — 프로토콜 확장(Rev 62, P-256 봉인, `secrets` 능력 플래그) 및 `request_secret` / `mako-secret`**
   * `proto/mako/v2` 스키마 확장(`Approval.secret_pub`, `AnswerApproval.secret`, `secrets` 감시 플래그), `make proto`, `buf breaking` 검증, `docs/protocol.md` 업데이트.
   * `internal/daemon/agent_secrets.go`: P-256 ECDH+AES-256-GCM 복호화, 단일 승인 슬롯 `changed` 처리, `abortSession`/`cancelSession`/`approvalSession` 통합, 피싱 방지 메타데이터, 레이트 리밋, 세션 메모리 보관소 구현.
   * `mako-secret` CLI (`exec`의 `--stdin`, `--askpass`, `--file`, `--env` + 출력 스크러빙, `request`, `drop`) 구현 및 `docs/agent-mcp.md` 문서화.
3. **Phase 3 — 데스크톱 GUI 및 Android 마스킹 카드 UI**
   * `internal/gui/secretapproval.go`, `approval.go`, `inbox.go`, `attention.go`, 설정 페이지 안내 문구 및 GUI 테스트 작성.
   * `app/android`: P-256 암호화 헬퍼, `ViewModel` 임시 상태 보관, `SecretPromptCard`(`FLAG_SECURE`, IME/Autofill 보안 플래그), `MeshService`/`ApprovalReceiver` 방어 및 유닛 테스트 작성.
4. **Phase 4 — 통합 보안 검증**
   * `make vet`, `make test`, Android 유닛 테스트 및 트랜스크립트·프로세스 argv·디스크 파일 평문 비노출 E2E 테스트 수행.

---

## 6. 아키텍처·보안 리뷰 반영 요약

| ID | 심각도 | 지적 사항 | 반영 결과 |
|---|---|---|---|
| **C1** | Critical | `codex`가 MCP `env`를 `-c` 커맨드라인(`ps`)으로 노출 | 시크릿 참조 MCP 서버를 `agent-mcp-exec` 런처 심으로 감싸 argv 평문 원천 제거 |
| **C2** | Critical | `agy`(`~/.gemini/config/mcp_config.json`)·`claude`(`run/mcp-*.json`) 디스크에 평문 기록 및 `setRefresh` 재프롬프트 | `agent-mcp-exec` 심으로 디스크에 참조/심 경로만 기록, 부팅 시 `run/mcp-*.json` 청소 추가 |
| **C3** | Critical | P2P 동기화가 `Settings` 및 `Command.Path/Args`를 복제해 로컬 시크릿 탈취(Confused Deputy) 가능 | v1에서 `settings` 참조 제외 + 로컬 `secret-grants.json`으로 `(Command+Args)` 해시 바인딩 + 키체인 내부 서비스 블랙리스트 적용 |
| **M1** | Major | 단일 승인 슬롯 덮어쓰기 및 `changed` 채널 누락 시 무한 대기 | 선행 승인 대기 및 `<-changed` 감시 추가 |
| **M2** | Major | `abortSession` / `cancelSession` / `approvalSession` 누락 | 모든 취소·인터럽트·`SessionAction` 라우팅 경로에 `secretAsks` 통합 |
| **M3** | Major | `watchingQuestions`로 구버전(<62) 클라이언트 구분 불가 | `secrets` 능력 플래그(`RevisionSecretPrompt = 62`) 별도 추적으로 응답 가능 창 보장 |
| **M4** | Major | 프롬프트 인젝션을 통한 피싱 카드 및 위험 `env` 이름 | 데몬 고정 신뢰 헤더 분리 표시, Bidi/제어문자 제거, 위험 `env` 차단, 레이트 리밋/쿨다운 |
| **M5/M6** | Major | 상시 `0600` 파일의 `cat` 유출·비샌드박스 미격리·`single_use` 불가 | 상시 `0600` 파일 제거 → 데몬 메모리 보관 + 세션 내부 `mako-secret exec`(`--stdin`/`--askpass` 1급, 단기 `--file`, 출력 마스킹) |
| **M7** | Major | `ResolveWith` 내 해석 시 검증 경로 팝업 및 Direct-SSH argv 노출 | 실제 로컬 기동 지점에서만 원본 설정 `Env` 해석 (`$` 재확장 금지), Direct-SSH 미지원 명시 |
| **M8** | Major | 확장 Wasm 6시간 캐시에 평문 보관 모순 | v1은 `command.env`만 지원하고 `settings` 참조는 제외 |
| **M9** | Major | GUI 낙관적 승인 제거 시 입력 유실 및 `inbox`/`attention` 누락 | ACK 대기형 `answerSecretApproval` + 인라인 에러, 단축키·인박스·터미널 바 전수 차단 |
| **M10** | Major | Android 회전 시 증발, `FLAG_SECURE` 부재, 멀티홉 피어 평문 노출 | `ViewModel` 인메모리 보관, 카드 표시 중 `FLAG_SECURE`, P-256 ECDH+AES-256-GCM 종단간 봉인 |
