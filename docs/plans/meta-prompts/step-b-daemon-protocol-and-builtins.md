# Step B — 프로토콜(`Revision = 79`), 데몬 3계층 스토리지, `repotrust` 게이트, 확장 Host & MCP 도구

상위 계획: [meta-prompts-v2-plan.md](../meta-prompts-v2-plan.md) · 선행 단계: [Step A](step-a-engine-and-migrator.md) · 관련 이슈: [#74](https://github.com/ironpark/mako/issues/74)

## 목표

와이어 프로토콜을 Clean v2(`MetaPrompt*`, `allow_meta_prompt`, `RevisionMetaPrompts = 79`)로 전환하고, `config.Document` 3-way 병합 및 자동 마이그레이션, 데몬 단일 소유 3계층 스토리지(`project > user > builtin`), `repotrust` 기반 프로젝트 스크립트 보안 게이트, 확장 `daemonMetaPromptHost`, P2P `AgentSyncState` 동기화, MCP 도구(`save_meta_prompt`, `list_meta_prompts`), Plugin API v2 이벤트(`meta.completed`, `meta.failed`)를 완결한다.

---

## 수정 / 생성 대상 파일 경계

- 프로토콜 및 코드 생성 (`make proto`):
  - 신규 `proto/mako/v2/metaprompts.proto`
  - 수정 `proto/mako/v2/envelope.proto` (`191, 192` reserved 처리 및 `219..228` 추가)
  - 수정 `proto/mako/v2/session.proto` (`RunTemplate` / `TemplateResult` 제거)
  - 수정 `proto/mako/v2/mesh.proto` (`AgentInfo.allow_meta_prompt = 9`, `AgentProfileInfo.allow_meta_prompt = 8`)
  - 수정 `proto/mako/v2/sync.proto` (`AgentSyncState.meta_prompts = 4`)
  - 수정 `proto/mako/plugin/v2/events.proto` (`meta.completed`, `meta.failed` 토픽 추가)
  - 자동 생성 반영: `internal/wire/protocol/*.pb.go`, `internal/plugin/hostapi/*`, `app/android/app/src/gen/...`
- 설정 · 와이어 · 클라이언트:
  - `internal/agent/agentspec/spec/spec.go` (`AllowMetaPrompt`, `MetaPromptAllowed()`, 구형 JSON `allow_template` 로드 시 자동 흡수 및 직렬화 시 `allow_meta_prompt` 단일 출력)
  - `internal/wire/config/{config.go,doc.go,merge.go}` (+ 관련 테스트): `MetaPromptsDir()` (`~/.mako/meta-prompts`), `config.Document` 로드/3-way 병합 시 `allow_template` → `allow_meta_prompt` 무손실 승격 및 구형 키 정리(`TemplatesLegacyDir()` 읽기 전용 경로 헬퍼는 마이그레이터용으로만 제공)
  - `internal/wire/syncstate/syncstate.go` (+ 테스트): `AllowMetaPrompt` 및 `MetaPrompts` CRDT 레지스트리 전환
  - `internal/wire/protocol/{protocol.go,agent.go,wire_test.go}` (구 `templates.go` → `metaprompts.go` 또는 통합, `RevisionMetaPrompts = 79`, `Revision = RevisionMetaPrompts`)
  - `internal/mesh/client/client.go`: `ListMetaPrompts`, `SaveMetaPrompt`, `DeleteMetaPrompt`, 스트리밍 `RunMetaPrompt(ctx, req, onEvent)`, `MigrateMetaPrompts`
- 플러그인 · 데몬:
  - `internal/plugin/{eventbus.go,assist_test.go,example_okf_ask_test.go}`: `meta.completed` / `meta.failed` 버스 토픽 지원 및 `allow_meta_prompt` 메시지 갱신
  - 신규 `internal/app/daemon/metaprompts.go` & `metaprompts_host.go` & `metaprompts_test.go` (구 `templates_rpc.go` 및 `templates_rpc_test.go` 대체)
  - 신규 `internal/app/daemon/agent_metaprompts.go` & `agent_metaprompts_test.go` (구 `agent_templates.go` 및 `agent_templates_test.go` 대체)
  - 수정 `internal/app/daemon/{daemon.go,agents.go,agent_sync.go,config_sync_test.go,hook.go,oneshot.go,oneshot_test.go,plugin_asks.go,plugin_assist_test.go,plugins.go,ahp_test.go}`
- 전체 빌드 유지를 위한 최소 와이어 결합부 전환 (전면 UI 개편은 Step C에서 수행):
  - `internal/app/gui/{agents.go,agents_test.go,templates.go,templates_test.go,templateapproval.go,templateapproval_test.go}`
  - `internal/app/ahp/mirror_test.go`, `app/mobile/mobile_test.go`, `e2e/{prompttmpl_e2e_test.go,workflow_e2e_test.go}`
- **금지**: `docs/plans/browser-plan.md` 수정 금지.

---

## 상세 설계 명세

### 1. 프로토콜 스키마 (`proto/mako/v2/metaprompts.proto` & `events.proto`)

1. **`Envelope` (`envelope.proto`)**:
   - `reserved 191, 192; reserved "run_template", "template_result";`로 구형 필드를 영구 예약한다.
   - 필드 `219..228`:
     - `ListMetaPrompts list_meta_prompts = 219;` / `MetaPrompts meta_prompts = 220;`
     - `SaveMetaPrompt save_meta_prompt = 221;` / `MetaPromptSaved meta_prompt_saved = 222;`
     - `DeleteMetaPrompt delete_meta_prompt = 223;` / `MetaPromptDeleted meta_prompt_deleted = 224;`
     - `RunMetaPrompt run_meta_prompt = 225;` / `MetaPromptEvent meta_prompt_event = 226;`
     - `MigrateMetaPrompts migrate_meta_prompts = 227;` / `MetaPromptMigrationResult meta_prompt_migration_result = 228;`
2. **메시지 정의 (`metaprompts.proto`)**:
   - `MetaPromptArg`: `name`, `type`, `description`, `required`, `optional string default_value`, `repeated string options`, `rest`
   - `MetaPromptInfo`:
     - `name`, `scope` (`"project"` | `"user"` | `"builtin"`), `description`, `repeated string agents`, `repeated string tags`, `mode` (`"prompt"` | `"workflow"`), `repeated MetaPromptArg args`
     - `content` (`ListMetaPrompts.include_content = true`일 때 원문 포함), `path`, `sha256`
     - `needs_trust` (프로젝트 스코프 동적 파일 여부), `trusted` (`d.repoTrust` 통과 여부), `repo_root`, `rel_path` (`mako repo-trust` / `RepoTrustAllow` 직접 호출용)
     - `overrides_builtin`, `shadowed_by` (상위 스코프에 가려진 항목 표시용), `parse_error` (깨진 파일 진단용)
   - `MigrationItemInfo`: `kind` (`"meta-prompt"` | `"plugin"`), `name`, `path`, `status` (`"migrated"` | `"needs_agent"` | `"skipped"`), `original`, `repeated string diagnostics`
   - `ListMetaPrompts`: `node_id`, `session_id`, `project_dir`, `include_content`, `include_shadowed`, `include_migration`
   - `MetaPrompts`: `repeated MetaPromptInfo items`, `repeated MigrationItemInfo migration_items`
   - `SaveMetaPrompt`: `node_id`, `project_dir`, `scope` (`"user"` 기본 | `"project"`), `name`, `bytes content`, `replace`, `check_only` (`true`면 디스크 기록 없이 `metaprompt.Parse` + QuickJS 검증만 수행)
   - `DeleteMetaPrompt`: `node_id`, `project_dir`, `scope` (`"user"` | `"project"`), `name`
   - `RunMetaPrompt`: `node_id`, `session_id`, `project_dir`, `name`, `bytes source` (미저장 프리뷰용), `args`, `map<string, string> builtins`, `dry_run`, `complete_arg` (도메인 인자 후보 조회가 필요하면 별도 필드 또는 `ListMetaPrompts`/기존 파일·브랜치 RPC 활용 — 아래 §3 참조)
   - `MetaPromptTrace`: `method`, `summary`, `stubbed`, `int64 duration_ms`
   - `MetaPromptEvent`:
     - `done` (`bool`: 스트림 최종 프레임이면 `true`), `message` (`mako.status` 진행 메시지)
     - 완료 시: `output`, `mode` (`"prompt"` | `"workflow"`), `repeated SessionInfo spawned`, `repeated MetaPromptTrace trace`
     - 프로젝트 미신뢰 차단 시: `TrustedFile untrusted_file` (클라이언트가 즉시 `RepoTrustAllow` 모달/안내를 띄울 수 있도록 기존 `TrustedFile` 재사용)
   - `MigrateMetaPrompts`: `node_id`, `dry_run`, `force` → `MetaPromptMigrationResult { repeated MigrationItemInfo items }`
3. **Plugin API v2 이벤트 (`proto/mako/plugin/v2/events.proto`)**:
   - `MetaPromptCompleted` (`name`, `scope`, `mode`, `int64 duration_ms`, `uint32 spawned_count`) 및 `MetaPromptFailed` (`name`, `scope`, `error`) 메시지를 정의하고 `PluginEvent.payload` oneof에:
     - `meta_completed = 23` (`(topic_name) = "meta.completed"`, `(topic_permission) = "none"`, `(delivery_class) = DELIVERY_ORDERED`, `(wake_allowed) = true`, `(entity_key) = "session"`)
     - `meta_failed = 24` (`(topic_name) = "meta.failed"`, `(topic_permission) = "none"`, `(delivery_class) = DELIVERY_ORDERED`, `(wake_allowed) = true`, `(entity_key) = "session"`)
     를 추가한 뒤 `make proto`로 `internal/plugin/hostapi/` 및 Android 바인딩을 무드리프트 재생성한다.

### 2. `agentspec/spec`, `config.Document` & P2P `agentConfigSync`

1. **`allow_template` → `allow_meta_prompt` 무손실 자동 흡수**:
   - `agentspec/spec`: `Agent.AllowMetaPrompt *bool` (`json:"allow_meta_prompt,omitempty"`), `Profile.AllowMetaPrompt *bool` (`json:"allow_meta_prompt,omitempty"`), `MetaPromptAllowed() bool`. 커스텀 `UnmarshalJSON`에서 `allow_meta_prompt`가 없고 구형 `allow_template`이 있으면 그 값을 `AllowMetaPrompt`로 흡수한다. 직렬화 시에는 항상 `allow_meta_prompt`만 출력한다.
   - `internal/wire/config/{doc.go,merge.go}`: 3-way 병합 스칼라 키를 `.allow_meta_prompt`로 전환하고, 디스크 raw JSON 문서 로드/저장 시 구형 `allow_template` 키가 남아 있으면 `allow_meta_prompt`로 정규화·삭제하여 중복 키가 남지 않게 한다.
2. **데몬 기동 시 1회 자동 마이그레이션 & P2P 동기화**:
   - `makod` 기동 시(및 `ListMetaPrompts`/`MigrateMetaPrompts` 최초 접근 시) `metaprompt/migrate.MigrateUserDir`를 `metaprompt.Validate`(QuickJS 검증 포함)와 함께 실행하여 `~/.mako/templates/*.md` 중 결정론적 변환이 가능한 파일을 `~/.mako/meta-prompts/*.md`로 이관한다.
   - `agent_sync.go`: `meta_prompts` 레지스트리(`~/.mako/meta-prompts/*.md`)를 동기화 대상으로 삼는다. 기존 `agent-sync.pb`의 4번 필드(`meta_prompts = 4`)에 구형 v1 컨텐츠가 들어 있는 경우 `migrate.MigrateContent` + `metaprompt.Validate` 통과분만 반영해 v1 오염을 막는다.

### 3. 데몬 스토리지, `repotrust` 게이트, 원격 포워딩 & 확장 Host

1. **3계층 해석 및 프로젝트 루트 결정 (`internal/app/daemon/metaprompts.go`)**:
   - `session_id`가 주어지면 해당 세션의 `Project` 디렉터리를 기본 `project_dir`로 삼고, Git 저장소(워크트리 포함) 루트를 해석하여 `<repo>/.mako/meta-prompts/*.md`를 스캔한다(심볼릭 링크가 저장소 밖을 가리키는 파일은 거부).
   - 동일 `name` 충돌 시 `project > user > builtin`이 우선하며, `include_shadowed = true`면 가려진 하위 계층 항목도 `shadowed_by`와 함께 반환한다.
   - **원격 노드 지원**: `node_id != ""`이고 `!d.local(node_id)`이면 상호 신뢰 피어 스트림으로 `ListMetaPrompts`, `SaveMetaPrompt`, `DeleteMetaPrompt`, `RunMetaPrompt`(스트리밍 중계!), `MigrateMetaPrompts`를 포워딩한다(외부 비신뢰 피어의 무단 실행은 기존처럼 차단하되, 사용자가 붙은 클라이언트 또는 상호 신뢰 피어 포워딩만 허용 — `d.peerAllowed` 검증).
2. **`repotrust` 보안 게이트**:
   - `ScopeProject` 메타 프롬프트 실행 시(`dry_run == false` 및 `source` 미지정 디스크 실행 시, 또한 `{@use}`/`mako.use`로 프로젝트 스코프 파일을 하위 호출할 때도 동일하게 적용!), `mp.NeedsTrust()`가 `true`이면 `d.repoTrust.Trusted(repoRoot, relPath, rawBytes)`를 검사한다.
   - 미신뢰 상태이면 스크립트를 절대 실행하지 않고 `MetaPromptEvent{Done: true, UntrustedFile: trustedFileProto}`를 반환하여 GUI/CLI가 즉시 `RepoTrust` 승인 흐름을 탈 수 있게 한다.
3. **확장 `daemonMetaPromptHost` (`metaprompts_host.go`)**:
   - `GitStatus`, `GitDiff`, `GitLog`: 세션/프로젝트 루트에서 `git` 서브프로세스(`GIT_OPTIONAL_LOCKS=0`, 타임아웃 및 출력 바이트 상한 적용)로 안전하게 읽기 전용 조회.
   - `FSRead`, `FSGlob`: `metaprompt.ReadSandboxedFile` / `GlobSandboxed`로 프로젝트 루트 내부만 읽기 허용.
   - `SessionInfo`, `SessionRecent`: 대상 `session_id`가 로컬 세션일 때 메타데이터 및 최근 대화 턴 요약(`transcript` 기반) 반환.
   - `Use`: 동일 3계층 해석 + `repotrust` 게이트 + `metaprompt.WithUseFrame` (`MaxUseDepth = 4` 및 순환 차단) 적용.
   - `Status`: 스트림 송신 뮤텍스(`sendMu`) 하에서 `Done: false, Message: msg` 프레임 전송.
   - `Tool`: #73 플러그인 런타임의 기여 도구 호출 경로와 연결(`session`/`project` 스코프 바인딩 준수).
   - `dry_run == true`: `metaprompt.NewDryRunHost(liveReadOnlyHost)`로 감싸 부수효과 없이 실행하고 `Trace`를 `MetaPromptEvent.Trace`로 반환하며 이벤트 버스는 발행하지 않는다.
   - 실실행 완료/실패 시: `d.plugins` 이벤트 버스에 `meta.completed` 또는 `meta.failed` 발행.
4. **MCP 도구 (`agent_metaprompts.go`)**:
   - `save_meta_prompt` (`name`, `content`, `scope`: `"user"` 기본 | `"project"`, `replace`):
     - `metaprompt.Parse`로 정적 + QuickJS 구문까지 선검증(에러 시 즉시 에이전트에 상세 수정 지침 반환).
     - 표준 세션 `Approval`(`Kind: "meta_prompt"`)을 발행하여 사용자가 승인(`DecisionAllow`)하면 **데몬이 직접** 대상 경로(`~/.mako/meta-prompts/<name>.md` 또는 세션 프로젝트의 `.mako/meta-prompts/<name>.md`)에 원자적으로 기록한다(프로젝트 스코프에 저장된 경우 사용자가 명시적으로 승인한 저장이므로 해당 바이트 해시를 `d.repoTrust.Trust`에도 함께 등록).
   - `list_meta_prompts` (`include_migration` 옵션): 현재 세션에서 사용 가능한 `project`/`user`/`builtin` 메타 프롬프트 요약과 `NeedsAgent` 마이그레이션 대상 목록을 반환하여 `//migrate` 에이전트가 정확한 원본과 에러 진단을 읽을 수 있게 한다.

---

## 검증 기준

1. `make proto` 실행 후 `git status` 기준 생성 코드 드리프트 0건, `buf lint` 및 `go test ./internal/plugin/apigen/...` (`TestDrift`) 통과.
2. `go test -race -count=1 ./internal/wire/... ./internal/mesh/client/... ./internal/plugin/... ./internal/app/daemon/...` 통과:
   - `allow_template` → `allow_meta_prompt` 로드 승격 및 3-way 병합 테스트
   - 3계층 우선순위(`project > user > builtin`), `repotrust` 미신뢰 차단 및 승인 후 통과(파일 변조 시 재차단), `{@use}` 하위 프로젝트 프롬프트 미신뢰 차단 테스트
   - 스트리밍 `mako.status` 수신 및 클라이언트 `ctx` 취소 시 즉시 중단 테스트
   - `DryRunHost` 스텁/트레이스 검증, `meta.completed`/`meta.failed` 이벤트 버스 수신 테스트
   - `save_meta_prompt` 데몬 직접 저장(GUI 로컬 쓰기 불필요) 및 P2P `agentConfigSync` 전파 테스트
3. `go build ./...`, `go vet ./...`, `go test ./internal/sys/makoenv/...`, Android `./gradlew testDebugUnitTest` 통과.
