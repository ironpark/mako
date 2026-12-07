# Step A — `internal/agent/metaprompt` v2 엔진, 공유 스코프 컴파일러, 내장 프롬프트 & 마이그레이터

상위 계획: [meta-prompts-v2-plan.md](../meta-prompts-v2-plan.md) · 관련 이슈: [#74](https://github.com/ironpark/mako/issues/74)

## 목표

기존 호출부(`internal/agent/prompttmpl`)를 깨뜨리지 않고 Clean v2 패키지 트리(`internal/agent/metaprompt`, `metaprompt/spec`, `metaprompt/spec/builtin`, `metaprompt/migrate`)를 완결 구현하고 단위·레이스·퍼즈 테스트로 검증한다.

---

## 수정 / 생성 대상 파일 경계

- 신규 생성:
  - `internal/agent/metaprompt/spec/spec.go`
  - `internal/agent/metaprompt/spec/syntax.go`
  - `internal/agent/metaprompt/spec/compile.go`
  - `internal/agent/metaprompt/spec/builtin.go`
  - `internal/agent/metaprompt/spec/builtin/meta.md` (`//meta`)
  - `internal/agent/metaprompt/spec/builtin/migrate.md` (`//migrate`)
  - `internal/agent/metaprompt/spec/builtin/plugin.md` (`//plugin`, v2 기준 갱신)
  - `internal/agent/metaprompt/spec/*_test.go`
  - `internal/agent/metaprompt/metaprompt.go`
  - `internal/agent/metaprompt/run.go`
  - `internal/agent/metaprompt/host.go`
  - `internal/agent/metaprompt/dryrun.go`
  - `internal/agent/metaprompt/builtin.go`
  - `internal/agent/metaprompt/*_test.go` (퍼즈 타깃 포함)
  - `internal/agent/metaprompt/migrate/migrate.go`
  - `internal/agent/metaprompt/migrate/migrate_test.go`
- 수정:
  - `internal/sys/makoenv/depgraph_test.go`: `internal/agent/metaprompt/spec` 및 `internal/agent/metaprompt/migrate`에 `qngg` / `wasmtime-pure-go` 금지 규칙 추가, `cmd/mako`·`cmd/mako-gui`·`internal/app/mobiled`에 `internal/agent/metaprompt` 임포트 금지 추가(기존 `prompttmpl` 규칙은 Step C에서 패키지 삭제 시 제거).
- **금지**: `proto/`, `internal/app/`, `cmd/`, `internal/wire/`, `docs/plans/browser-plan.md` 및 기존 `internal/agent/prompttmpl/` 수정 금지.

---

## 상세 설계 명세

### 1. `internal/agent/metaprompt/spec` (Pure Go, Zero-QuickJS)

1. **타입 및 프론트매터 스키마 (`MetaPrompt`)**:
   - `Type`:
     - 스칼라: `string` (기본값), `text`, `integer`, `number`, `boolean`, `select`
     - 도메인: `file` (단일 파일 경로 문자열), `files` (문자열 슬라이스 `[]string`), `branch` (브랜치명 문자열), `agent` (`agent` 또는 `agent:profile` 문자열), `list` (문자열 슬라이스 `[]string`)
     - **`choice` 제거**: `type: choice`가 입력되면 `"arg %q: type \"choice\" was removed in Meta Prompts v2; use \"select\""` 에러를 반환한다.
   - 다중값 인자(`files`, `list`) 바인딩 규칙 (`BindArgs` / `Call`):
     - 호출 문자열에서 JSON 배열 리터럴(`["a.go","b.go"]`) 또는 쉼표 구분 토큰(`a.go,b.go`; 따옴표로 감싼 항목 내부의 쉼표는 보존)을 `[]string`으로 파싱한다. 마지막 인자에 `rest: true`가 지정된 경우 공백/쉼표 구분 토큰열을 슬라이스로 바인딩한다.
     - JS 런타임에서 `args[name]`과 지역 변수 `name`은 실제 JS 배열(`Array<string>`)이며, 순수 이름 홀 `{{files}}` 보간 시 `strings.Join(vals, ", ")`로 렌더링하고 `{#each files as f}`에서 곧바로 순회 가능해야 한다.
   - 프론트매터 필드 (`yaml.Decoder.KnownFields(true)` 엄격 검증):
     - `description string`
     - `agents []string`
     - `tags []string` (소문자/숫자/`-`/`_` 정규화 및 공백 트림, 최대 16개)
     - `mode Mode`: `ModePrompt = "prompt"` (기본값, 빈 문자열일 때 정규화) | `ModeWorkflow = "workflow"`
     - `args []Arg`
   - 런타임 메타 필드 (`yaml:"-"`):
     - `Name`, `Path`, `Scope` (`ScopeBuiltin = "builtin"`, `ScopeUser = "user"`, `ScopeProject = "project"`), `Builtin bool`, `Body string`
   - `NeedsTrust() bool` (또는 `IsDynamic() bool`):
     - 본문에 `script` 노드(`js` / `js run`), 비단순 JS 표현식 홀/제어문, `{@const}`, `{@render}`, 또는 `{@use}` 태그가 하나라도 있으면 `true`를 반환한다(순수 텍스트·단순 인자/빌트인 홀·리터럴 조건문만 있는지 판별하거나, 보수적으로 `script` 블록·`{@use}`·함수/멤버 호출 표현식이 있을 때 `true`). 프로젝트 스코프(`ScopeProject`) 파일의 `repotrust` 게이트 기준으로 사용한다.

2. **공유 `async` 스코프 컴파일러 (`spec/compile.go`)**:
   - 생성 프로그램 구조:
     ```js
     <prelude>
     await (async () => {
       let __o = "";
       let __where = "";
       try {
         let <arg> = args["<arg>"];
         ...
         // 컴파일된 본문 노드들
         return __o;
       } catch (__e) {
         if (__where && __e instanceof Error && !__e.message.startsWith(__where + ": ")) {
           __e.message = __where + ": " + __e.message;
         }
         throw __e;
       }
     })()
     ```
   - **`js run` 블록**:
     - `(0, eval)(...)` 및 내부 IIFE 래핑을 **완전히 제거**하고, `__where = "block N";\n` + `n.Text` + `\n__where = "";` 형태로 외곽 `try { ... }` 블록에 직접 방출한다.
     - 최상위 `return` 문이 감지되면(`NeedsTopLevelReturn(n.Text)`) 컴파일 에러를 반환한다: `"block N: 'js run' shares the meta prompt scope and cannot return at top level; use if/else or a value 'js' block"`.
     - 최상위 선언(`declarations(n.Text)`: `const`, `let`, `var`, `function`, `class`)을 현재 컴파일러 스코프에 등록하여 이후 모든 `{{name}}`, `{#if}`, `{#each}`, `{#match}`, `{@use}`, 후속 `js` / `js run` 블록에서 `c.local(name) == true`로 자연스럽게 참조되게 한다.
     - 동일 스코프(인자/빌트인 `let` 바인딩 및 선행 `js run` 선언)와 충돌하는 최상위 `const`/`let`/`class` 재선언은 정적 컴파일 에러로 명확히 잡아낸다.
     - `JSCheck`: 공유 스코프의 선행 바인딩 이름들을 파라미터로 선언한 `(async (<knownNames>) => {\n<n.Text>\n})` 형태로 QuickJS 구문 검사를 수행하여 `await`과 선행 식별자 참조가 모두 유효하게 검증되도록 한다.
   - **값 반환 `js` 블록 (non-`run`)**:
     - `__where = "block N"; __o += __val(await (async () => {\n` + `n.Text` + `\n})(), ` + nl + `); __where = "";`로 방출하여 내부 `return`이 그대로 동작하면서 외곽 `const`/`let` 변수도 클로저로 모두 읽을 수 있게 한다.

3. **`{@use ...}` 합성 태그 (`syntax.go` & `compile.go`)**:
   - 문법: `{@use <name>}` 또는 `{@use <name> key1=expr1 key2="literal" ...}`
     - `<name>`은 유효한 메타 프롬프트 이름(`ValidName`: 영문/숫자 시작, `._-` 허용, 최대 64자).
     - 각 `key=value`에서 `key`는 인자 식별자(`IsName`), `value`는 따옴표 문자열, 숫자/불리언 리터럴, 단순 식별자, 또는 괄호/브레이스 균형이 맞는 JS 표현식이다.
   - 컴파일: `TagUse` 노드로 파싱하고, 각 `value`의 미정의 식별자를 `c.reads`로 정적 검증한 뒤 `__where = "{@use <name>}"; __o += __s(await mako.use("<name>", { key1: (expr1), ... })); __where = "";`로 변환한다.
   - 에디터 자동완성(`Complete`): `{@` 태그 완성 목록에 `const`, `render`, `use`를 모두 포함한다.

### 2. `internal/agent/metaprompt` (QuickJS 런타임, 확장 `Host`, `DryRunHost`)

1. **확장 `Host` 인터페이스 (`host.go`)**:
   - 기존:
     - `Agents(ctx, agentName string, refresh bool) (AgentCatalog, error)` (`AgentEntry.AllowMetaPrompt`, `ProfileEntry.AllowMetaPrompt` JSON 키 `allowMetaPrompt`)
     - `Spawn(ctx, SpawnRequest) (SpawnResult, error)`
     - `Ask(ctx, AskRequest) (AskResult, error)`
     - `Decide(ctx, rawJSON []byte) ([]byte, error)`
   - 신규:
     - `GitStatus(ctx) (GitStatus, error)` → JS `mako.git.status()` (`{ branch, head, clean, files: [{ path, index, worktree }] }`)
     - `GitDiff(ctx, GitDiffRequest) (string, error)` → JS `mako.git.diff(opts?)` (`opts`: `{ staged?: boolean, base?: string, paths?: string[], maxBytes?: number }`, 기본 상한 128 KiB)
     - `GitLog(ctx, GitLogRequest) ([]GitCommit, error)` → JS `mako.git.log(opts?)` (`opts`: `{ limit?: number, base?: string, path?: string }`, 기본 10, 최대 100)
     - `FSRead(ctx, path string, maxBytes int) (string, error)` → JS `mako.fs.read(path, opts?)` (기본 상한 256 KiB)
     - `FSGlob(ctx, pattern string) ([]string, error)` → JS `mako.fs.glob(pattern)` (최대 500개 정렬 반환)
     - `SessionInfo(ctx) (SessionContext, error)` → JS `mako.session.info()` (`{ sessionId, nodeId, agent, profile, model, project, branch }`)
     - `SessionRecent(ctx, limit int) ([]SessionTurn, error)` → JS `mako.session.recent(limit?)` (`[{ role, text }]`, 기본 6, 최대 30)
     - `Use(ctx, name string, args map[string]any) (string, error)` → JS `mako.use(name, args?)` (`MaxUseDepth = 4` 및 호출 스택 순환 `a -> b -> a` 차단 헬퍼 `WithUseFrame(ctx, name)` 제공)
     - `Status(ctx, message string)` → JS `mako.status(message)` (진행 메시지 콜백; 동기/비동기 모두 안전)
     - `Tool(ctx, name string, args map[string]any) (any, error)` → JS `mako.tool(name, args?)` (플러그인 기여 MCP 도구 브리지)
   - 샌드박스 파일시스템 헬퍼 `ReadSandboxedFile(root, rel string, maxBytes int)` / `GlobSandboxed(root, pattern string)`를 `metaprompt`에 함께 제공하여 심볼릭 링크 탈출(`EvalSymlinks`), `..` 상위 경로, 비정규 파일(FIFO/디바이스) 읽기를 원천 차단한다.

2. **`DryRunHost` (`dryrun.go`)**:
   - 읽기 전용 호출(`Agents`, `GitStatus`, `GitDiff`, `GitLog`, `FSRead`, `FSGlob`, `SessionInfo`, `SessionRecent`, `Status`)은 내부 `Base Host`가 있으면 위임 실행하고(없으면 안전한 빈 기본값 반환), 부수효과 호출(`Spawn`, `Ask`, `Decide`, `Tool`)은 실제 실행하지 않고 결정론적 스텁 응답을 반환한다(`Use`는 내부 실행도 `DryRunHost`로 감싸 전파).
   - 모든 `mako.*` 호출을 순서대로 `[]TraceEntry{Method, Summary, Stubbed, DurationMs}`에 기록해 GUI 프리뷰와 `--dry-run`이 반환할 수 있게 한다.

### 3. 내장 메타 프롬프트 (`spec/builtin/{meta,migrate,plugin}.md`)

- `meta.md` (`//meta`): `save_meta_prompt` 기반 v2 메타 프롬프트 작성기. 공유 `js run` 스코프(`const`/`let` 직접 공유, `return` 금지), 도메인 인자(`file`/`files`/`branch`/`agent`/`list`), `tags`, `mode: workflow`, `{@use}`, 신규 `mako.git` / `mako.fs` / `mako.session` / `mako.status` / `mako.tool` API 규칙을 정확히 문서화한다.
- `migrate.md` (`//migrate`): 인자 `kind` (`select`: `[auto, meta-prompt, plugin]`, 기본 `auto`), `target` (`string`, `rest: true`, 선택). `list_meta_prompts` 및 입력 진단 정보를 바탕으로 v1 템플릿(`globalThis` 스코프 우회, `choice`, `mako.prompt`, 구형 front matter)은 Clean v2로 재작성해 `save_meta_prompt(..., replace: true)`로 저장하고, 로컬 `api = 1` 플러그인은 Plugin API v2(`api = 2` 매니페스트, `mako:plugin@2.0.0` / `mako.events` / `mako.jobs`)로 업그레이드하도록 안내한다.
- `plugin.md` (`//plugin`): Plugin API v2 기준으로 정리하고 내부에서 구형 템플릿 용어나 `choice`를 쓰지 않도록 v2 스펙(`Parse` 통과 필수)에 맞춘다.

### 4. 결정론적 마이그레이터 (`internal/agent/metaprompt/migrate`)

- **순수 Go 구현** (외부에서 선택적 `Validate func(name string, content []byte) error` 주입 가능; 미지정 시 `spec.ParseStatic` 사용):
  1. 프론트매터 YAML에서 인자 `type: choice` → `type: select` 치환.
  2. `{#raw}...{/raw}` 밖의 스크립트/표현식 코드 영역에서 토큰 경계 기준 `mako.prompt(` → `mako.ask(` 치환, 에이전트 카탈로그 필드 `.allowTemplate` → `.allowMetaPrompt` 치환.
  3. `js run` 블록 최상위의 명확한 `globalThis.<id> = <expr>` 패턴 변환:
     - `<id>`가 예약어·인자·빌트인과 충돌하지 않는 유효 식별자이고, 첫 등장 블록 최상위 대입일 때 `let <id> = <expr>`(단일 대입이면 `const <id> = <expr>`)로 치환하고 후속 코드/홀의 `globalThis.<id>` 참조를 `<id>`로 치환한다.
     - 동적 프로퍼티(`globalThis[k]`)나 조건문 내부 조건부 선언처럼 정적으로 모호한 경우는 억지 변환하지 않고 그대로 두어 `Validate`가 정확한 에러 위치와 함께 `NeedsAgent`로 분류하게 한다.
- **디렉터리 & 플러그인 스캔 (`MigrateUserDir`)**:
  - 입력: `legacyTemplatesDir` (`~/.mako/templates`), `targetMetaDir` (`~/.mako/meta-prompts`), `pluginsDir` (`~/.mako/plugins`), `opts Options{DryRun bool, Force bool, Validate ValidateFunc}`.
  - 멱등성: `targetMetaDir/.migrated-v2` 마커 파일이 있으면 자동 복사는 건너뛰되, 아직 해결되지 않은 `NeedsAgent` 항목(원본 `templates/*.md` 중 `targetMetaDir`에 유효한 대응본이 없는 항목 및 `plugins/*/plugin.toml` 중 `api = 1` 항목)은 언제든 스캔해 `Report`로 반환한다.
  - 원본 보존: `legacyTemplatesDir/*.md`는 절대 삭제·수정하지 않는다. `Validate`를 통과한 파일만 `targetMetaDir/<name>.md`에 기록(`StatusMigrated`)하고, 실패한 파일은 `StatusNeedsAgent` + `Diagnostics []string` + `Original string`으로 보고한다.

---

## 검증 기준

1. `go test -race -count=1 ./internal/agent/metaprompt/...` 통과 (내장 `meta`, `migrate`, `plugin` 모두 `metaprompt.Parse` 통과 검증 포함).
2. 퍼즈 테스트:
   - `FuzzParseAndCompileMetaPrompt`: 임의 마크업/프론트매터/`js`/`js run`/`{@use}` 입력에 대해 패닉 0건 및 컴파일 산출물의 QuickJS 구문 일관성 검증.
   - `FuzzMigrateMetaPrompt`: 임의 v1 마크다운 입력에 대해 패닉 0건 및 `StatusMigrated` 판정 시 `metaprompt.Parse` 100% 통과 불변식 검증.
3. `go test -count=1 ./internal/sys/makoenv/...` (`TestDependencyBoundaries`, `TestAgentLayerBoundary` 등 전수 통과).
4. `go vet ./...` 클린 통과.
