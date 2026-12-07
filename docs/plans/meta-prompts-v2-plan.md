# Prompt Templates → Meta Prompts (v2) 전환 및 마이그레이션 구현 계획서 (#74)

작성 기준일: 2026년 12월 7일. 분석 기준 커밋: `main` @ `df42666d` (`v0.17.0`, `protocol.Revision = 78`). 관련 이슈: [#74](https://github.com/ironpark/mako/issues/74) (선행 완료: [#71](https://github.com/ironpark/mako/issues/71), [#73](https://github.com/ironpark/mako/issues/73), [#76](https://github.com/ironpark/mako/issues/76), [#83](https://github.com/ironpark/mako/issues/83)). 상태: **확정 · 단계별 실행 문서 분리 완료**.

Mako의 `//name` 기능을 정적 템플릿 명칭(**Prompt Templates**)에서 실제 역할에 부합하는 **Meta Prompts (v2)** 로 전면 개편한다. 구형 스키마(`prompttmpl`, `RunTemplate`, `allow_template`, `save_template`, `choice`, 이원화된 로컬 `templates/` 폴더)를 `AGENTS.md` 원칙에 따라 기술 부채 없이 청산하고, **결정론적 무손실 자동 마이그레이터(`metaprompt/migrate`)** 와 **에이전트 기반 통합 마이그레이션 헬퍼(`//migrate`, v1 메타 프롬프트 및 `api = 1` 플러그인 겸용)** 를 함께 도입한다.

---

## 1. 해결하는 핵심 구조 문제

1. **JS 블록 스코프 단절 해소 (`spec/compile.go`)**:
   - 기존 `js run` 블록은 `(0, eval)("(async () => { ... })()")`로 격리되어 `const x = await mako.ask(...)`를 후속 `{{x}}`·제어문·다음 스크립트 블록에서 참조할 수 없었다.
   - v2는 단일 외곽 `async () => { let __where = ""; try { ... } catch (__e) { ... } }` 본문 안에 `js run` 최상위 문장을 직접 배치하여 `const`/`let`/`function`/`class` 선언이 후속 태그·표현식·블록 전체에서 자연스럽게 공유되도록 컴파일한다.
   - 실행 블록(`js run`) 내 최상위 `return`은 전체 메타 프롬프트 조기 종료를 유발하므로 컴파일 타임에 명시적 안내와 함께 거부하고, 값 반환 블록(일반 `js`)만 내부 `async` IIFE로 감싸 `return` 값을 출력에 삽입한다. 블록 간 최상위 `const`/`let`/`class` 중복 선언도 정적으로 차단한다.
2. **데몬 단일 소유 스토리지 & 3계층 해석 (`project > user > builtin`)**:
   - GUI와 데몬이 각자 로컬 `config.TemplatesDir()`를 읽던 이원화 구조를 폐기하고 데몬(`internal/app/daemon/metaprompts.go`)으로 단일화한다.
   - 해석 우선순위는 `<repo>/.mako/meta-prompts/*.md` (`project`) > `~/.mako/meta-prompts/*.md` (`user`) > 내장(`builtin`: `//meta`, `//migrate`, `//plugin`)이다.
   - 사용자 스코프(`user`) 파일은 `agentConfigSync`(`AgentSyncState.meta_prompts`)를 통해 상호 신뢰 피어 간 CRDT로 동기화한다.
3. **프로젝트 스크립트 신뢰 모델 단일화 (`internal/sys/repotrust` 재사용)**:
   - 별도의 `meta-trust.json` 중복 스토어를 만들지 않고, 이미 SHA-256 해시·심볼릭 링크·FIFO·TOCTOU 방어 및 워크트리 루트 해석이 완비된 기존 `internal/sys/repotrust` (`repo-trust.json`, `protocol.RepoTrust`, `mako repo-trust`)로 일원화한다.
   - 순수 정적 마크업만 있는 프로젝트 메타 프롬프트는 즉시 실행 가능하며, 스크립트(`js` / `js run`)·JS 표현식·`{@use}` 합성 호출을 포함한 `<repo>/.mako/meta-prompts/<name>.md`는 `d.repoTrust.Trusted(repoRoot, relPath, rawBytes)`가 통과된 경우에만 실행한다(미신뢰 시 GUI 신뢰 모달 또는 `mako repo-trust allow` 안내 반환).
4. **확장 Host API (`mako.*`), `{@use}` 합성, `mode: workflow`, 스트리밍 & Dry-Run**:
   - `mako.git` (`status`, `diff`, `log`), `mako.fs` (프로젝트 루트 샌드박스 `read`, `glob`), `mako.session` (`info`, `recent`), `mako.use` (`maxUseDepth = 4` 및 순환 감지), `mako.status` (실시간 진행률 스트리밍), `mako.tool` (#73 Plugin API v2 기여 MCP 도구 호출), `DryRunHost` (읽기 전용 실호출 + 부수효과 스텁 및 `Trace` 기록)를 추가한다.
   - `RunMetaPrompt` RPC는 `MetaPromptEvent` 스트림을 반환하여 실시간 상태 표시와 `Esc`/`Ctrl+C` 스트림 Hangup 기반 즉시 취소를 지원한다.
   - 실행 완료/실패 시 #73 Plugin API v2 이벤트 버스로 `meta.completed` / `meta.failed` 토픽을 발행한다.
5. **무창(Headless) 친화적 MCP 도구 & 에이전트 마이그레이션**:
   - `save_template`을 대체하는 `save_meta_prompt`(`scope: "user" | "project"`, `replace`)와 조회용 `list_meta_prompts`를 제공한다. 승인(`Approval`) 수락 시 GUI 창이 로컬 디스크에 쓰는 대신 **데몬이 직접 원자적으로 저장**하므로 데스크톱·모바일·원격 세션 어디서든 동일하게 동작한다.

---

## 2. 패키지 경계 불변식 (`depgraph_test.go`)

- `internal/agent/metaprompt/spec` 및 `internal/agent/metaprompt/migrate`는 **순수 Go(Zero-QuickJS, Zero-Wasmtime)** 패키지로 유지한다 (`github.com/ironpark/qngg`, `github.com/ironpark/wasmtime-pure-go` 임포트 금지).
- `cmd/mako`, `cmd/mako-gui`, `internal/app/mobiled`는 `github.com/ironpark/qngg` 및 `github.com/ironpark/mako/internal/agent/metaprompt`를 임포트하지 않는다(정적 문법/인자 처리는 `metaprompt/spec`, QuickJS 구문 검증·실행·마이그레이션은 `makod` RPC 경유).
- `internal/wire/config`는 `TestWireLayerBoundary`를 준수하여 `agentspec/spec`과 표준/내부 wire·sys 패키지만 참조한다.

---

## 3. 단계별 실행 계획 (Sequential Clean Wave)

각 Step은 독립 워크트리에서 `/swarm` 병렬 워커 + 검증기로 구현한 뒤 `codex:reviewer`(`astra`) + `claude:fable`(`fable`) 이중 격리 리뷰 및 `agy:reviewer` 최종 게이트를 거쳐 `main`에 순차 머지한다. 모든 Step 종료 시점에 `go build ./...`, `go vet ./...`, `go test ./...`가 100% 통과해야 한다.

| Step | 문서 | 핵심 범위 |
| :--- | :--- | :--- |
| **Step A** | [step-a-engine-and-migrator.md](meta-prompts/step-a-engine-and-migrator.md) | `internal/agent/metaprompt` 엔진(`spec` 공유 스코프 컴파일러, 신규 도메인 인자 `file`/`files`/`branch`/`agent`/`list`, `tags`, `mode: prompt\|workflow`, `{@use}`, 확장 `Host` & `DryRunHost`), 내장 `meta.md`·`migrate.md`·`plugin.md`, 결정론적 마이그레이터(`metaprompt/migrate`), 퍼즈/단위 테스트 및 `depgraph_test.go` 경계 등록 |
| **Step B** | [step-b-daemon-protocol-and-builtins.md](meta-prompts/step-b-daemon-protocol-and-builtins.md) | `RevisionMetaPrompts = 79` (`proto/mako/v2/{metaprompts,envelope,mesh,sync,session}.proto` + `proto/mako/plugin/v2/events.proto`, `make proto`), `agentspec/spec` & `config.Document` `allow_meta_prompt` 자동 승격/3-way 병합, `mesh/client`, 데몬 3계층 스토리지·`repotrust` 게이트·확장 `daemonMetaPromptHost`·`agentConfigSync`·MCP `save_meta_prompt`/`list_meta_prompts`·이벤트 버스 연동, 최소 와이어 결합부 전환 |
| **Step C** | [step-c-clients-cli-and-cleanup.md](meta-prompts/step-c-clients-cli-and-cleanup.md) | GUI `metaprompts*.go` (`//` 도메인 자동완성·배지·태그, 스트리밍 진행바/취소, `workflow` 모드, 프로젝트 `repotrust` 모달, Settings ▸ Meta Prompts Dry-Run 프리뷰 및 Settings ▸ Meta Prompts / Plugins 1-클릭 `Migrate with Agent`), `cmd/mako/meta.go` & `mako plugins migrate`, 내장 스킬(`meta-prompts/`)/문서 갱신, E2E 테스트, 레거시 `internal/agent/prompttmpl` 완전 제거 |
