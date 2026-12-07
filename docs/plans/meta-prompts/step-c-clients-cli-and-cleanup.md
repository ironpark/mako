# Step C — GUI 전면 전환, `mako meta` CLI, 내장 스킬·문서 갱신 및 레거시 `prompttmpl` 제거

상위 계획: [meta-prompts-v2-plan.md](../meta-prompts-v2-plan.md) · 선행 단계: [Step A](step-a-engine-and-migrator.md), [Step B](step-b-daemon-protocol-and-builtins.md) · 관련 이슈: [#74](https://github.com/ironpark/mako/issues/74)

## 목표

데스크톱 GUI(`internal/app/gui`), CLI(`cmd/mako`), 내장 스킬(`internal/agent/skills/builtin/mako`), 문서 및 E2E 테스트를 모두 Clean v2 **Meta Prompts** 로 전환하고, 구형 `internal/agent/prompttmpl` 패키지 및 레거시 심볼을 저장소에서 완전히 제거한다.

---

## 수정 / 생성 / 삭제 대상 파일 경계

- GUI 전환 (`internal/app/gui/`):
  - 구 `templates*.go` (`templates.go`, `templates_test.go`, `templatesettings.go`, `templatesettings_test.go`, `templatebody.go`, `templatebody_test.go`, `templatebuiltin.go`, `templatebuiltin_test.go`, `templateapproval.go`, `templateapproval_test.go`, `preview_template.go`) → `metaprompts*.go` (`metaprompts.go`, `metaprompts_test.go`, `metapromptsettings.go`, `metapromptsettings_test.go`, `metapromptbody.go`, `metapromptbody_test.go`, `metapromptbuiltin.go`, `metapromptbuiltin_test.go`, `metapromptapproval.go`, `metapromptapproval_test.go`, `preview_metaprompt.go`)로 전환 및 기능 확장
  - 연관 GUI 파일 갱신: `commands.go`, `settings.go`, `pluginsettings.go` (`api = 1` 로컬 플러그인 `Migrate with Agent` 1-클릭 액션 연동), `agents.go` UI 라벨(`Allow Meta Prompts`), i18n 카탈로그(`internal/app/gui/i18n/` 등 해당 시)
- CLI 추가 (`cmd/mako/`):
  - 신규 `cmd/mako/meta.go` & `cmd/mako/meta_test.go`
  - 수정 `cmd/mako/main.go` (`meta` 서브커맨드 등록 및 도움말), `cmd/mako/completion.go` (`meta` 자동완성), `cmd/mako/plugins.go` (`mako plugins migrate` 서브커맨드 추가)
- 내장 스킬 · 문서 · E2E · 레거시 삭제:
  - 삭제: `internal/agent/prompttmpl/` 전체 디렉터리, `internal/agent/skills/builtin/mako/templates/` 디렉터리, `e2e/prompttmpl_e2e_test.go`
  - 신규: `internal/agent/skills/builtin/mako/meta-prompts/{syntax.md,scripting.md,migration.md}`, `e2e/metaprompt_e2e_test.go`
  - 수정: `internal/agent/skills/builtin/mako/{SKILL.md,cli/projects-and-agents.md}`, `e2e/workflow_e2e_test.go`, `DEVELOP.md`, `docs/{agent-mcp.md,protocol.md,usage.md}`, `internal/sys/makoenv/depgraph_test.go` (삭제된 `prompttmpl` 참조 정리)
- **금지**: `docs/plans/browser-plan.md` 수정 금지.

---

## 상세 설계 명세

### 1. 데스크톱 GUI (`internal/app/gui/metaprompts*.go`)

1. **데몬 기반 `//` 메뉴 & 스코프/태그 표시**:
   - 로컬 `os.ReadDir(config.TemplatesDir())` 직접 읽기를 제거하고, 세션의 대상 노드/프로젝트 기준으로 데몬 `ListMetaPrompts`를 조회·캐싱한다(설정 저장, 승인 완료, 프로젝트/노드 전환 시 캐시 무효화).
   - `//` 자동완성 목록에 `project` / `user` / `builtin` 배지와 `tags`, `mode: workflow` 표시를 렌더링한다.
2. **도메인 인자 자동완성 (`file`, `files`, `branch`, `agent`, `list`)**:
   - `select` / `boolean` 외에:
     - `agent`: 현재 노드의 에이전트 및 `agent:profile` 목록 후보 제공
     - `branch`: 현재 세션 프로젝트의 Git 브랜치 목록 후보 제공(기존 데몬 Git/파일 조회 경로 활용)
     - `file` / `files`: 프로젝트 상대 파일 경로 접두사 자동완성 제공(`files`·`list`는 마지막 쉼표 뒤 토큰 기준으로 후보 제시)
3. **스트리밍 실행 진행바, 취소(`Esc`) & `workflow` 모드 처리**:
   - `Enter`로 메타 프롬프트 실행 시 `c.RunMetaPrompt(ctx, req, onEvent)`를 호출하며 컴포저 상단/인라인에 현재 `mako.status(...)` 진행 메시지와 취소(`Esc` / Cancel 버튼 → `cancel()`) 컨트롤을 표시한다.
   - **프로젝트 미신뢰 모달 (`UntrustedFile`)**: `MetaPromptEvent.UntrustedFile`이 반환되면 파일 경로·SHA-256·원문 미리보기를 보여주는 신뢰 확인 모달을 띄우고, 사용자가 `Trust & Run`을 누르면 `RepoTrust{Op: RepoTrustAllow, Path, Sha256}` 호출 후 즉시 재실행한다.
   - **실행 완료 분기**:
     - `mode == "prompt"` (기본): 기존과 동일하게 `output`을 채팅 사용자 메시지로 전송하고 스폰된 하위 세션들을 연결한다.
     - `mode == "workflow"`: 빈 채팅 턴을 강제 전송하지 않는다! 컴포저 초안을 비우고 스폰된 세션 또는 요약(`output`이 비어 있지 않으면 상태 알림/토스트로 표시)만 반영한다.
4. **Settings ▸ Meta Prompts (`metapromptsettings.go`) & 1-클릭 에이전트 마이그레이션**:
   - 네비게이션 및 섹션 명칭을 `Meta Prompts`로 전환한다.
   - 데몬 `ListMetaPrompts(include_content: true, include_shadowed: true, include_migration: true)` 및 `SaveMetaPrompt` / `DeleteMetaPrompt`로 원격/로컬 일관 CRUD를 수행한다.
   - **Dry-Run 라이브 프리뷰**: 에디터 우측/하단 미리보기가 `host == nil` 정적 확장에서 멈추지 않고, 스크립트가 있는 경우 디바운스된 `RunMetaPrompt(source, dry_run: true)`로 실행되어 렌더링 결과와 `MetaPromptTrace` (`[stubbed] mako.ask(...)` 등)를 함께 보여준다.
   - **1-클릭 `Migrate with Agent`**:
     - `migration_items` 중 `status == "needs_agent"`인 v1 메타 프롬프트가 있으면 상단 배너 및 개별 카드에 진단 에러와 `Migrate with Agent` 버튼을 표시한다.
     - 클릭 시 새 에이전트 세션을 열고 `//migrate kind=meta-prompt target=<name>`을 즉시 실행시켜 에이전트가 자동 수리 후 `save_meta_prompt(..., replace: true)` 승인을 요청하게 한다.
     - `pluginsettings.go`(Settings ▸ Plugins)에서도 로컬 `api = 1` 플러그인 카드(또는 `migration_items`의 `kind == "plugin"`)에 동일한 `Migrate with Agent` 버튼(`//migrate kind=plugin target=<id>`)을 제공한다.
5. **승인 카드 (`metapromptapproval.go`)**:
   - `Approval.Kind == "meta_prompt"`(구 `"template"`) 카드를 렌더링하여 이름, 대상 스코프(`user`/`project`), 교체 여부(`replace`), 프론트매터/본문 diff 또는 원문을 보여주고 `Allow` 시 `DecisionAllow`만 전송한다(저장은 Step B에서 데몬이 직접 수행).

### 2. CLI (`cmd/mako/meta.go` & `cmd/mako/plugins.go`)

- `depgraph_test.go` 준수: `cmd/mako`는 `metaprompt/spec`과 `mesh/client`만 사용한다(`qngg` 무의존).
- 서브커맨드:
  - `mako meta list [--project <dir>] [--all] [--json]`: `ListMetaPrompts` 결과를 테이블(NAME, SCOPE, MODE, ARGS, DESCRIPTION) 또는 JSON으로 출력.
  - `mako meta show <name> [--project <dir>]`: 해석된 메타 프롬프트의 스코프/경로/신뢰 상태 및 원문 출력.
  - `mako meta check [<name-or-file>...] [--project <dir>]`: 파일 경로면 로컬 파일을 읽어 `SaveMetaPrompt{CheckOnly: true}`로 정적 + QuickJS 구문까지 데몬 검증; 이름이면 해당 메타 프롬프트 검증; 인자 생략 시 전체 검증 및 `NeedsAgent` 항목 리포트.
  - `mako meta run <name> [args...] [--dry-run] [--project <dir>] [--session <id>] [--json]`: `RunMetaPrompt` 호출, 진행 상태(`mako.status`)는 `stderr`로 스트리밍하고 최종 프롬프트(또는 `--dry-run` 트레이스 포함 결과)를 `stdout`에 출력. 프로젝트 미신뢰 파일이면 `repotrust.AllowCommand` 안내를 정확히 출력하고 비-0 종료 코드 반환.
  - `mako meta migrate [--dry-run] [--force] [--with-agent <agent[:profile]>] [--yes]`:
    - 1차로 데몬 `MigrateMetaPrompts`를 호출해 결정론적 마이그레이션 결과를 출력한다.
    - `--with-agent`가 지정되고 `needs_agent` 항목이 남아 있으면 각 항목에 대해 데몬 원샷/세션 실행(또는 `//migrate`)으로 재작성 결과를 받아 `SaveMetaPrompt{CheckOnly: true}`로 검증(실패 시 에러 피드백 포함 최대 2회 재시도)한 뒤 `--dry-run`이 아니면 저장한다.
  - `mako plugins migrate [<id>] [--with-agent <agent[:profile]>]`: `MigrateMetaPrompts`가 감지한 `kind == "plugin"` 항목을 출력하거나 지정된 에이전트로 `//migrate kind=plugin target=<id>` 세션을 시작한다.

### 3. 내장 스킬, 문서 & 레거시 완전 청산

- `internal/agent/skills/builtin/mako/meta-prompts/`:
  - `syntax.md`: Clean v2 프론트매터(`tags`, `mode`, 신규 도메인 인자, `select` 단일화), `{@use}`, Svelte 블록 문법, `save_meta_prompt` / `list_meta_prompts`.
  - `scripting.md`: 공유 `js run` 스코프(`const`/`let` 직접 공유, 최상위 `return` 금지), 값 반환 `js` 블록, 확장 `mako.git` / `mako.fs` / `mako.session` / `mako.use` / `mako.status` / `mako.tool` / `mako.ask` / `mako.spawn` / `mako.decide`.
  - `migration.md`: Meta Prompt v1 → v2 및 Plugin API v1 → v2 핵심 변환 체크리스트.
- `internal/agent/prompttmpl` 디렉터리 전체 삭제 및 `git grep -i prompttmpl` (히스토리성 플랜 문서 제외) 0건 달성.

---

## 검증 기준

1. `go build ./...`, `go vet ./...`, `go vet -tags e2e ./internal/e2e` 클린 통과.
2. `go test -race -count=1 ./internal/agent/metaprompt/... ./internal/app/daemon/... ./internal/app/gui/... ./cmd/mako/... ./e2e/...` 통과.
3. `go test -count=1 ./internal/sys/makoenv/...` (`depgraph_test`: `cmd/mako`, `cmd/mako-gui`, `internal/app/mobiled`의 `qngg` 및 `internal/agent/metaprompt` 비의존 검증 통과).
4. `staticcheck ./...` (및 `app/mobile` `go test ./...` / Android `./gradlew testDebugUnitTest`) 통과.
5. `make i18n-check` 통과 (번역 키 누락/불일치 0건).
6. 레거시 청산 검증: `internal/agent/prompttmpl` 디렉터리 미존재, `RunTemplate` / `TemplateResult` / `save_template` / `config.TemplatesDir` 프로덕션 코드 잔존 0건.
