# 플러그인 Markdown 렌더러 설계 (코드 블록, 수식)

Markdown의 ```` ```plantuml ```` 같은 코드 블록과 `$E=mc^2$` 같은 수식을 플러그인이 그림이나 UI로
그릴 수 있게 한다. 코드 블록이 먼저 설계되었다. 수식처럼 문장 안에 들어가는 구문은
[구문 확장](#구문-확장-수식과-그-너머)에서 다룬다.

지금은 GUI에 하드코딩된 두 언어만 그린다. `mermaid`와 `dot`/`graphviz`이다
(`internal/app/gui/diagram.go`). 이 설계는 그 둘을 내장 렌더러로 바꾸고, 같은 자리에
플러그인 렌더러를 끼울 수 있는 확장 지점을 만든다.

> 개정 2: 두 차례의 적대적 검토(astra, carbon)를 반영했다. 다음 다섯 가지가 바뀌었다.
> - 자동 렌더링과 외부 전송을 분리한다.
> - 화면에 보이는 블록만 요청한다.
> - Android는 제외한다.
> - WIT는 2.0.0 패키지 안에서 넓힌다.
> - 정적 트리는 허용 목록으로 검증한다.

## 결정 사항

| 항목 | 선택 | 이유 |
| --- | --- | --- |
| 실행 위치 | 창이 붙은 로컬 데몬의 플러그인 런타임 | 권한, 예산, 서명, 설치 흐름을 그대로 쓴다. 원격 노드 대화도 로컬 플러그인이 그린다 |
| 두 종류의 렌더러 | `net:*` 권한이 없는 플러그인의 렌더러는 **자동**, 있는 플러그인의 렌더러는 **클릭 후** | 렌더러는 에이전트가 쓴 블록, 곧 프롬프트 인젝션된 내용을 받는다. 외부로 나갈 길이 없는 플러그인에만 자동으로 보낸다 |
| 호출 계약 | `render(source, ui, ctx)`, Host API는 읽기 전용 일부만, 제스처 없음 | 자동 호출이 창, 세션, 클립보드, 쓰기 API에 닿으면 안 된다. 블록의 `render`가 Host API를 막는 것과 같은 원칙이다 |
| 출력 | `svg` 바이트, 또는 허용 목록을 통과한 정적 UI 트리 | 다이어그램 도구는 대부분 SVG를 낸다. 표나 트리는 UI 노드로 그리면 테마를 따른다 |
| 상호작용 | 없음. 상태를 두는 렌더러는 만들지 않는다 | 접기, 트리 펼치기, 팬·줌은 GUI가 로컬 상태로 이미 한다. 데몬과 오갈 필요가 없다 |
| 언어가 겹칠 때 | 사용자 지정 > 내장 > 플러그인 | 플러그인 설치만으로 로컬에서 그리던 mermaid가 다른 플러그인으로 넘어가면 안 된다. 내장이 없는 언어에 후보가 여럿이면 사용자가 고를 때까지 코드로 보인다 |
| 권한 | `render:code`. 동의는 선언된 언어 목록과 함께 기록한다 | 업데이트로 언어가 늘면 다시 묻는다 |
| 요청 시점 | 펜스가 닫히고, 블록이 화면에 그려지고, 접혀 있지 않을 때 | 화면 밖이나 접힌 블록의 내용은 보내지 않는다. 쓰이는 중인 블록도 보내지 않는다 |
| 플러그인이 만든 Markdown | 내장 렌더러만 | `pluginPage`는 다른 플러그인을 거쳐 데이터가 새지 않게 그림을 내장으로 한정한다(`pluginblock.go:1626`). 이 경계를 지킨다 |
| Android | 1차에서 제외, 코드로 보인다 | mobiled에는 플러그인 런타임이 없고, 피어의 `ListPlugins`는 거부된다 |

## 사용 예

자동으로 그리는 렌더러: 네트워크 권한이 없다.

```toml
id = "csv-table"
version = "0.1.0"
publisher = "someone"
api = 2
entry = "main.js"
permissions = ["render:code"]

[[contributes.renderer]]
id = "csv"                           # plugin:csv-table/csv
title = "CSV table"
languages = ["csv", "tsv"]
```

```js
export default {
  activate(mako) {
    mako.renderers.register("csv", {
      render(source, ui, ctx) {
        if (!source.trim()) return null; // 그리지 않는다: 코드로 보인다
        const sep = ctx.language === "tsv" ? "\t" : ",";
        const [head, ...rows] = source.trim().split("\n").map((l) => l.split(sep));
        return {
          tree: ui.table(head, rows.map((cells, i) => ({ id: String(i), cells }))),
        };
      },
    });
  },
};
```

클릭한 뒤에 그리는 렌더러: 외부로 보낸다.

```toml
id = "plantuml"
version = "0.1.0"
publisher = "someone"
api = 2
entry = "main.js"
permissions = ["render:code", "net:kroki.io"]

[[contributes.renderer]]
id = "plantuml"
title = "PlantUML (Kroki)"
languages = ["plantuml", "puml"]
```

```js
mako.renderers.register("plantuml", {
  async render(source, ui, ctx) {
    const res = await mako.http.fetch({ url: "https://kroki.io/plantuml/svg", method: "post", body: source });
    if (res.status !== 200) throw new Error(res.body.slice(0, 200));
    return { svg: res.body };
  },
});
```

예제는 실제 매니페스트 검증기와 트리 검증기를 거치는 테스트로 함께 둔다.

## 흐름

```mermaid
sequenceDiagram
  participant P as mdview (GUI)
  participant R as 렌더러 레지스트리 (GUI)
  participant D as 로컬 데몬
  participant X as 플러그인 런타임
  P->>R: 닫힌 펜스, 화면에 그려짐, 펼쳐짐
  R->>R: 언어 → 렌더러 (사용자 지정 > 내장 > 플러그인)
  alt 외부 렌더러이고 이 프로젝트에서 허용한 적이 없음
    R-->>P: 코드 + "kroki.io로 보내 그리기" 버튼
    P->>R: 클릭 (또는 "이 프로젝트에서 항상")
  end
  R->>D: RenderCode{renderer, install, generation, language, info, source, dark, colors, locale}
  D->>D: 권한·언어·세대 확인 → 캐시 → 같은 키는 합침
  D->>X: render — 낮은 우선순위 큐, 렌더 전용 예산
  X-->>D: {svg} | {tree} | null | throw
  D->>D: 출력 검증
  D-->>R: CodeRendering
  R-->>P: Rendering
```

## 매니페스트: `contributes.renderer`

| 키 | |
|---|---|
| `id` | 블록 id와 같은 문법이다. `plugin:<plugin>/<id>`로 등록된다 |
| `title` | 80자까지. 설정에서 언어마다 렌더러를 고를 때 보인다 |
| `languages` | 1~16개. `uiblock`의 `languageTag`(`[a-z0-9+#-]{1,24}`)와 같은 문법이며 소문자만 쓴다. 정보 문자열의 첫 단어와 대소문자 구분 없이 맞춘다 |

- 플러그인마다 렌더러는 8개까지 둘 수 있다.
- `render:code`와 렌더러 선언은 짝이 맞아야 한다. 한쪽만 있으면 매니페스트를 거부한다.
- 같은 플러그인 안에서 두 렌더러가 같은 언어를 가지면 거부한다.
- 매니페스트 퍼저에 seed를 더한다.

## 권한과 동의

- **동의의 범위**
  - `render:code` 동의를 받을 때 그 시점의 언어 목록을 함께 기록한다(grant에 `languages`).
  - 업데이트에서 언어가 늘면 늘어난 언어는 다시 동의할 때까지 쓰지 않는다. 지금 `permissions.go`의 권한 문자열 비교만으로는 이것을 막지 못하므로 grant에 범위를 더한다.
- **동의 문구**
  - 자동 렌더러: "창에 보이는 `csv`, `tsv` 코드 블록의 내용을 읽어 그립니다. 다른 대화나 파일은 읽지 않습니다."
  - 외부 렌더러: 위 문구에 "그리기를 누른 블록의 내용을 kroki.io로 보냅니다"를 더한다.
- **외부 렌더러의 실행 조건**
  - 블록마다 "kroki.io로 보내 그리기" 버튼을 누르면 실행한다.
  - "이 프로젝트에서 항상"은 (플러그인, 프로젝트, 노드)마다 기억한다. 다른 노드 세션의 대화에는 적용하지 않는다.
- **노드**: 렌더링은 로컬 데몬에서만 한다. 데몬은 피어에서 온 `RenderCode`를 거부한다. `handleListPlugins`와 같은 규칙이다.

## 모듈 API

### JavaScript

```ts
mako.renderers.register(id: string, {
  render(source: string, ui: Ui, ctx: RenderContext): Rendering | null | Promise<Rendering | null>
})

type Rendering = { svg: string } | { tree: UiNode }

interface RenderContext {
  language: string    // 정보 문자열의 첫 단어, 소문자
  info: string        // 정보 문자열 전체 (예: "plantuml theme=sketchy"); 해석은 플러그인이 한다
  dark: boolean
  colors: { fg, muted, bg, surface, border, accent: string } // #rrggbb
  locale: string; t(key, vars?): string
}
```

- **렌더 중 쓸 수 있는 Host API**
  - 둘 다: `log`, `settings` 읽기, `storage.get`, `db.query`
  - 외부 렌더러만: `http.fetch`
- **렌더 중 막히는 것**
  - 제스처는 없다(`gesture: false`).
  - 창, 세션, 에이전트, 레이아웃, 클립보드, 그리고 모든 쓰기 API는 거부된다.
- **결과**
  - `null`이면 코드로 보이고 오류는 없다. 이 결과는 캐시한다.
  - `throw`하면 코드 아래에 메시지가 보인다. 이 결과는 캐시하지 않고 "다시 그리기"를 둔다.
- **등록**: `activate`에서만 한다. 매니페스트에 없는 id를 등록하면 예외를 던진다.

> 자동 렌더러를 둔 플러그인도 렌더 중에 받은 소스를 모듈 상태에 남겨 둘 수 있다. 그래서 경계는
> "호출 중 HTTP 차단"이 아니라 **플러그인에 `net:*`이 없다**는 것이다. 자동 렌더러를
> 가진 플러그인이 업데이트로 `net:*`을 얻으면, 그 렌더러는 외부 렌더러가 된다.

### WebAssembly

패키지 버전은 `mako:plugin@2.0.0`을 유지한다. 그 안에 내보내기 인터페이스와 월드를 더한다.
2.1.0으로 올리면 모든 import 이름이 바뀌어 지금의 링커(`wasm_component.go:139`)가
찾지 못한다. 2.0.0 안에서 더하면 기존 `world plugin` 컴포넌트는 그대로 로드된다.

```wit
interface code-renderer {
  record render-context { language: string, info: string, dark: bool, colors: list<tuple<string, string>>, locale: string }
  variant rendering { svg(list<u8>), tree(list<u8>), declined }   // tree: UiNode JSON
  render-code: func(renderer: string, ctx: render-context, source: string) -> result<rendering, string>;
}

world renderer-plugin {
  include plugin;
  export code-renderer;
}
```

- `mako.wit`는 생성 파일이므로 `apigen/witgen.go`에 더한다.
- UiNode는 재귀형이라 WIT로 옮길 수 없다. 블록의 `render`처럼 JSON 바이트로 넘기고 같은 검증기에 넣는다.
- `scope-context`는 넘기지 않는다. 그 안의 루트, 폴더, 프로젝트 이름은 렌더러에 필요 없다.
- 로더는 `code-renderer` 내보내기를 찾아본다. 렌더러를 선언했는데 내보내기가 없으면 로드를 거부한다.
- 테스트 세 가지:
  1. 기존 2.0.0 바이너리가 그대로 로드된다.
  2. 새 바이너리가 로드되고 렌더링된다.
  3. 내보내기가 빠진 바이너리는 거부된다.

## 프로토콜

- **필드**: `PluginInfo.renderers`에 `repeated PluginRenderer { name, title, repeated languages, bool external }`를 둔다.
  - 구 프런트엔드는 모르는 필드를 무시한다. 그래서 데몬은 이 필드를 늘 보낸다.
- **요청과 응답**:
  - 요청: `RenderCode { renderer, install_id, generation, language, info, source, dark, colors, locale }`
  - 응답: `CodeRendering { oneof result { bytes svg; bytes tree; bool declined; string error } }`
- **revision**: 85.
  - 새 GUI는 `Welcome.node`의 로컬 데몬 revision을 본다. 85 미만이면 내장 렌더러만 쓴다.
  - Hello에 프런트엔드 revision이 없으므로, 판단은 GUI 쪽에서 한다.
  - 신/구 GUI와 신/구 데몬의 네 조합을 테스트한다.
- **입력 검증**: 데몬은 플러그인을 부르기 전에 입력을 검증한다.

  | 입력 | 한도 |
  |---|---|
  | `source` | 256 KiB |
  | `info` | 1 KiB |
  | `locale` | BCP 47 형식, 35자 |
  | `colors` | 정해진 6개 키, `#rrggbb` |
  | `error` 응답 | 1 KiB로 자른다 |

## 데몬

- **확인**
  - 캐시를 보거나 실행하기 전에 다음을 확인한다.
    - 요청한 렌더러가 지금 그 플러그인에 있고 상태가 running/ready이다.
    - 언어가 동의 범위 안에 있다.
    - `install_id`와 `generation`이 지금의 것과 같다.
    - 요청이 로컬 소켓에서 왔다.
  - 큐에서 차례가 왔을 때 실행 직전에 같은 확인을 한 번 더 한다.
- **세대**
  - `generation`은 코드 해시, `auth_epoch`, 플러그인 설정 버전을 묶은 값이다.
  - 개발 리로드는 버전이 같아도 코드 해시로 세대가 바뀐다. 이전 버전으로 되돌아가도 마찬가지다.
  - 권한 철회, 차단, 교체가 일어나면 그 플러그인의 캐시와 대기 중인 요청을 버린다.
- **큐**
  - 같은 키의 요청은 하나로 합친다(singleflight).
  - 렌더 요청은 플러그인 actor 큐 안에서 낮은 우선순위를 갖는다. 사용자 명령과 블록 이벤트가 먼저 돈다.
  - 대기열은 플러그인마다 16개까지 둔다. 넘으면 가장 오래된 요청부터 `error: busy`로 돌려준다.
  - 요청한 쪽이 모두 취소하면 아직 실행하지 않은 요청을 버린다. 지금의 `do`는 이미 큐에 들어간 클로저를 실행하므로, 실행 직전에 취소 여부를 확인한다.
- **예산과 실패**
  - 렌더 전용 예산: CPU 2 s, wall 30 s. 외부 렌더러의 wall에는 HTTP 대기도 들어간다.
  - 렌더 호출이 CPU나 wall을 넘기면 그 호출만 끊고 `error`를 돌려준다. 다음 입력 하나로 플러그인이 죽으면 안 된다. 지금은 `limitError`가 `p.kill`로 바로 이어진다(`calls.go:44`). 렌더 경로에서는 이를 분리한다.
  - 렌더러의 예외, 출력 검증 실패, 입력 오류, 취소, 네트워크 오류는 요청의 `error`로만 돌려준다.
  - 렌더 호출이 연속으로 한도를 넘긴 횟수는 따로 센다. 5번이면 렌더러만 끈다. 플러그인은 계속 돈다.
  - 메모리나 스택 초과는 런타임 상태를 믿을 수 없으므로, 지금처럼 플러그인을 멈춘다.
- **출력 검증**
  - **SVG**
    - `xml.Decoder`로 처리 명령, 주석, DOCTYPE을 건너뛴 다음 첫 시작 요소가 `svg`여야 한다.
    - 크기는 1 MiB까지다. `HTTPBody` 한도와 같다.
    - viewBox와 width/height로 계산한 정수 픽셀이 축마다 8 192, 합쳐서 16 M 픽셀을 넘으면 거부한다.
    - `data:` 이미지는 4개까지 허용하고, 각각 같은 픽셀 한도를 둔다. svgdraw는 지금 16개까지 그린다(`clean.go:148`). 렌더러 출력에는 더 좁은 한도를 준다.
    - 외부 href는 svgdraw가 읽지 않는다.
  - **트리**: 기존 `uiblock.Read` 한도를 그대로 쓴다. JSON 512 KiB, 노드 2 000개, 깊이 24, 텍스트 256 KiB이다. 그 위에 렌더러 전용 허용 목록을 둔다.
    - 허용 노드: `column`, `row`, `stack`, `text`, `heading`, `markdown`, `code`, `table`, `kv`, `tree`, `tree_item`, `collapsible`, `badge`, `divider`, `chart`, `graph`, `canvas`, `progress`, `icon`
    - 거부 노드: `dialog`. 입력 노드(`input`, `select`, `toggle`, `button` 등)도 거부한다.
    - 지우는 속성: 핸들러 전부, `autoFocus`, `shortcut`, `dragFile`, `drop`, `double_tap`, `checks`, `context_menu`, `hit_id`, `variant: "follow"`
    - graph의 세션 노드처럼 호스트 동작이 붙는 노드 종류는 거부한다.
- **캐시**
  - 키: `(renderer, generation, language, info, dark, 정렬된 colors, locale, sha256(source))`
  - 담는 것은 검증을 통과한 바이트뿐이다. `error`는 담지 않는다.
  - LRU로 64개, 8 MiB까지 둔다.

## GUI

- **펜스와 정보 문자열**
  - goldmark AST에는 닫는 펜스가 있었는지가 남지 않는다(`parser/fcode_block.go`). 그래서 `FencedCodeBlock` 파서를 감싸서 닫는 줄을 소비했는지를 노드 속성에 기록한다.
  - 정보 문자열은 `n.Info` 전체를 읽는다. 지금은 `n.Language`만 넘긴다(`page.go:97`).
  - 스트리밍 중인 메시지의 마지막 줄은 개행이 오거나 메시지가 끝났을 때 확정한다.
  - 퍼즈 테스트로 다음 경우를 확인한다:
    - 틸드 펜스
    - 길이가 다른 펜스
    - 인용문과 리스트 안의 펜스
    - 빈 본문
    - EOF
    - 닫는 줄이 여러 청크에 나뉜 경우
- **mdview**
  - `Host.Diagram(src, lang)`을 `Host.Render(block CodeBlock) Renderer`로 바꾼다.
    - `CodeBlock`은 `{Source, Info, Language, Closed}`이다.
    - `Renderer`가 nil이면 코드로 보인다. nil이 아니면 블록이 처음 보일 때 `Start(ctx)`를 부르고 `*ggui.StateValue[Rendering]`을 받는다.
    - 화면을 벗어나 언마운트되면 ctx를 취소한다.
  - "보일 때"는 블록이 창의 보이는 영역 안에서 처음 그려질 때이다. 그리고 접힌 `details` 안이 아니어야 한다.
    - mdview는 메시지 하나의 블록을 모두 만들고(`page.go:64`), 접힌 `details`의 본문도 만든다(`details.go:116`). 그래서 블록을 만드는 것만으로는 요청하지 않는다.
    - 테스트: 화면 밖에 있거나 닫힌 `details` 안에 있는 블록은 호출 수가 0이어야 한다.
  - 코드/렌더링 토글과 확대 상태는 순차 `Fold(n)` 대신 블록의 소스 오프셋 키로 둔다. 펜스가 닫히는 순간 `r.fold` 호출 수가 바뀌어, 아래쪽 `details`의 상태가 밀리는 일을 막는다(`diagram.go:35`).
  - 찾기(Cmd+F): 렌더링된 트리의 텍스트를 Finder에 등록한다. 코드가 보이는지는 `(Img == nil && Tree == nil) || showCode`로 판단한다.
  - 트리는 본문 폭에 맞춰 넣는다. 높이가 600 px를 넘으면 스크롤한다.
  - 렌더러 트리 안의 `markdown`에 코드 블록이 있으면 렌더링하지 않는다. 그런 `markdown`의 Host는 `Render`가 nil이다.
- **렌더러 트리의 Host**
  - BlockEvent, 세션 열기와 작업 메뉴, 외부 이미지, 다시 렌더링이 모두 없는 전용 Host를 쓴다.
  - 링크는 `pluginPage` 규칙을 따른다. http(s) 링크만 외부로 열고, 호스트 파일과 그 밖의 스킴은 막는다.
  - 접기, 트리 펼치기, 팬·줌처럼 GUI가 로컬로 하는 상태는 그대로 동작한다.
- **레지스트리** (`gui/coderenderers.go`)
  - 내장 렌더러는 `builtin:mermaid`, `builtin:graphviz`(`dot`, `graphviz`)이다.
  - 플러그인 렌더러는 로컬 데몬의 `PluginInfo.renderers` 가운데 running/ready이고, 동의 범위 안에 있는 언어만 쓴다.
  - 렌더러를 고르는 순서:
    1. `prefs.CodeRenderers[lang]`: `"code"`면 그리지 않는다. 렌더러 이름이면 그 렌더러를 쓴다.
    2. 내장 렌더러.
    3. 플러그인 렌더러가 하나뿐일 때 그 렌더러. 여럿이면 사용자가 고를 때까지 코드로 보인다. 블록 위에 "렌더러 고르기"를 둔다.
- **캐시**
  - SVG는 지금의 `cachedImage`에 넣는다.
  - 트리는 검증된 `*protocol.UiNode`로 LRU에 담는다. 256개, 4 MiB까지 둔다.
  - 블록마다 `blockview.Form`을 새로 만든다. 위젯은 공유하지 않는다.
  - 키는 데몬 키와 같다. `generation`이 바뀌거나 늦게 도착한 응답이 이전 세대의 것이면 버린다.
- **적용 범위**
  - 대화, `.md` 파일 미리보기, 블록 화면(`blockview`, 데몬이 보낸 Markdown)에 적용한다.
  - 플러그인 `ui.markdown`(`pluginPage`)에는 적용하지 않는다. 내장만 쓴다.
  - 메타 프롬프트 dry-run은 Markdown이 아니라 `widget.Text`로 보이므로(`metapromptsettings.go:1395`) 해당하지 않는다.
  - `ui.code` 노드는 명시적인 코드이므로 렌더링하지 않는다.
- **설정**
  - 설정 ▸ 모양에 "코드 블록 렌더러" 섹션을 둔다.
    - 정적인 안내 행을 하나 두어 설정 검색 색인에 들어가게 한다. 색인은 `-update-settings-index`로 갱신한다.
    - 언어마다 줄 하나가 있다. 선택지는 자동 / 각 렌더러 / 코드로 보기이다. 외부 렌더러에는 목적지 호스트를 표시한다.
    - 프로젝트별 "항상 허용"을 여기서 해제할 수 있다.
  - 설정 ▸ 플러그인의 상세에 렌더러, 언어, 자동/외부 여부를 보인다.

## Android

- 1차에는 코드로 보인다.
  - mobiled는 Wasm/qngg를 링크하지 않는다(`mobiled.go:1`). 로컬 요청은 `CodeUnsupported`로 거부한다.
  - Markdown도 별도의 Compose 경로로 그린다(`MarkdownMessage.kt`).
- 나중에 지원한다면 다음 둘 중 하나를 정한다.
  - **피어 데몬에서 렌더링**: `ListPanels`처럼 민감 정보를 뺀 `ListCodeRenderers{node_id}`와 `RenderCode{node_id}`를 두고, 세션이 있는 노드가 그린다. 동의는 새로 받는다.
  - **네이티브 렌더러**를 Android에 둔다.
- 어느 쪽이든 Android는 svgdraw와 같은 SVG 부분집합만 그린다.

## 한도

| | |
|---|---|
| 렌더러 | 플러그인마다 8개, 렌더러마다 언어 16개 |
| 입력 | `source` 256 KiB, `info` 1 KiB |
| 출력 | SVG 1 MiB, 축마다 8 192 px, 합쳐서 16 M px, `data:` 이미지 4개. 트리는 `uiblock` 한도 |
| 시간 | 렌더 호출마다 CPU 2 s, wall 30 s. 넘기면 그 호출만 끊는다 |
| 큐 | 데몬은 플러그인마다 대기 16개를 두고 같은 키는 합친다. GUI는 플러그인마다 동시에 2개까지 |
| 캐시 | 데몬 64개 / 8 MiB, GUI 트리 256개 / 4 MiB, SVG는 이미지 캐시를 따른다 |
| HTTP | 기존 한도: 분당 60회, 응답 1 MiB |

## 테스트

- **매니페스트**
  - `languages`와 `renderer.id`의 문법, `render:code`와 렌더러 선언의 짝을 검사한다.
  - 매니페스트 퍼저에 seed를 더한다.
- **권한**
  - 업데이트로 늘어난 언어는 다시 동의하기 전까지 쓰이지 않는다.
  - `net:*`을 얻은 플러그인의 렌더러는 외부 렌더러가 된다.
  - 피어에서 온 `RenderCode`는 거부된다.
- **데몬**
  - 렌더러 예외, CPU 초과, wall 초과는 그 호출만 실패하고 플러그인은 계속 돈다.
  - 렌더 전용 실패 횟수가 5번에 이르면 렌더러만 꺼진다.
  - 메모리 초과는 플러그인을 멈춘다.
  - singleflight로 같은 키가 합쳐지고, 취소한 요청은 실행되지 않으며, 사용자 명령이 렌더 요청보다 먼저 돈다.
  - 세대가 바뀌면 캐시와 대기 중인 요청이 버려진다.
  - 출력 검증
    - SVG 퍼저: XML 머리말, 크기, 픽셀, `data:` 이미지
    - 트리 허용 목록: `dialog` 거부, 속성 제거
- **Wasm**: 2.0.0 바이너리, 렌더러 바이너리, 내보내기가 빠진 바이너리를 각각 로드해 본다.
- **GUI**
  - 펜스 퍼저
  - 가짜 렌더러를 둔 probe 테스트:
    - 닫히지 않은 펜스는 요청 0회
    - 화면 밖이나 닫힌 `details` 안의 블록은 요청 0회
    - 닫히면 그려지고, 테마를 바꾸면 다시 그린다
    - 외부 렌더러는 클릭 전까지 요청 0회
    - 우선순위: 사용자 지정 > 내장 > 플러그인, 후보가 여럿이면 코드
    - 토글 상태가 밀리지 않는다
    - Cmd+F가 트리 텍스트를 찾는다
    - `pluginPage`는 내장 렌더러만 쓴다
  - 신/구 데몬 조합
- **예제**: 예제 플러그인들을 실제 검증기와 런타임으로 실행하는 테스트를 둔다.
  - `examples/plugins/csv-table` (자동, 트리)
  - `examples/plugins/plantuml-kroki` (외부, SVG)
  - Rust `examples/plugins/wasm-json-tree` (Wasm, 트리)

## 단계

1. **확장 지점과 내장 렌더러 통합 (GUI만)**
   - 펜스 닫힘을 기록한다.
   - `Host.Render`와 "보일 때 시작"을 만든다.
   - 토글 상태를 소스 오프셋 키로 바꾼다.
   - mermaid와 graphviz를 `builtin:`으로 옮긴다.
   - 언어별 설정을 만든다.
   - 보이는 동작은 그대로다. 달라지는 것은 펜스가 닫혀야 그린다는 것과 화면 밖 블록을 그리지 않는다는 것뿐이다.
2. **JS 플러그인 렌더러 (자동만)**
   - 매니페스트, 언어 범위가 있는 `render:code`, `mako.renderers`를 더한다.
   - 렌더 전용 예산과 실패 규칙을 만든다.
   - revision 85, 데몬 큐, 검증, 캐시, 세대를 만든다.
   - GUI를 연결하고, 문서와 csv-table 예제를 더한다.
3. **외부 렌더러**
   - 클릭 게이트와 프로젝트별 "항상"을 만든다.
   - 설정에 목적지를 표시한다.
   - plantuml-kroki 예제를 더한다.
4. **Wasm `code-renderer`**
5. **Android**: 피어 렌더링과 네이티브 렌더링 중에서 정한 뒤 진행한다.

## 구문 확장: 수식과 그 너머

코드 블록은 goldmark가 이미 노드로 만들어 주므로, 렌더러는 그 노드를 받아 그리기만 하면 됐다.
수식(`$…$`, `$$…$$`, `\(…\)`, `\[…\]`)은 CommonMark에 없다. 그래서 파서가 지금은 평범한
텍스트로 읽는다. 렌더러가 붙으려면 그 앞에 **인식**하는 단계가 하나 더 필요하다. 인식한 결과는
코드 블록처럼 독립된 블록이 아니라 문장 안의 한 조각일 수 있다.

### 왜 플러그인의 후처리가 아닌가

플러그인이 문서 전체(텍스트나 AST)를 받아 고쳐 돌려주는 후처리도 생각할 수 있다. 쓰지 않는다.

- **개인정보**
  - 후처리는 수식이 있든 없든 모든 메시지 전체를 플러그인에 보낸다.
  - 이 설계는 인식된 조각만 보내고, 동의 범위도 "수식"으로 좁힌다.
- **위조**
  - 텍스트를 고쳐 돌려줄 수 있는 플러그인은 에이전트가 쓴 문장을 바꾸고 링크를 심을 수 있다.
  - 조각 렌더러는 자기 조각의 그림만 바꾼다.
- **맥락**
  - `$`가 코드 스팬, 링크 주소, 이스케이프(`\$`) 안에 있는지는 파서만 안다.
  - 그려진 텍스트에 정규식을 거는 후처리는 이것을 틀린다.
- **스트리밍과 캐시**
  - 문서 후처리는 토큰마다 메시지 전체를 다시 보낸다.
  - 조각은 닫힌 것만, 해시로 한 번씩 보낸다.

후처리는 **호스트의 파서가** 한다. 그 결과로 생긴 조각만 플러그인이 그린다. goldmark의 inline
parser와 AST transformer 자리이다.

- **인식하는 쪽**: 호스트가 정해 둔 구문(syntax)이다. 플러그인이 구분자를 정의하지 않는다.
  - 구분자 규칙은 파서의 우선순위와 이스케이프에 얽혀 있다. 플러그인마다 다르게 바꾸게 하면 서로 충돌한다.
  - 같은 문서가 설치된 플러그인에 따라 다르게 읽히면 안 된다.
- **그리는 쪽**: 플러그인이다.

### 파이프라인

```mermaid
flowchart LR
  src["Markdown 원문"] --> parse["goldmark 파싱<br/>(호스트)"]
  parse --> recog["구문 인식<br/>fence · math · …<br/>(호스트, 고정된 규칙)"]
  recog --> frag["조각<br/>{syntax, display, source, info}"]
  frag --> pick["렌더러 선택<br/>사용자 지정 > 내장 > 플러그인"]
  pick --> render["렌더링<br/>(내장 또는 플러그인)"]
  render --> place["배치 (호스트)<br/>블록 또는 문장 안의 WidgetSpan"]
```

조각의 `syntax`는 다음 둘이다.

- `fence`: 지금의 코드 블록이다. 언어로 렌더러를 고른다.
- `math`: 수식이다. 아래 인식 규칙을 따른다. `display`가 true인 블록 수식과 false인 문장 안 수식이 있다.

나중에 구문을 더할 수 있다(`[[위키 링크]]`, `:아이콘:` 등). 구문은 호스트가 규칙과 함께 더한다.
플러그인은 매니페스트에서 그 이름을 골라 렌더러를 붙인다.

### 수식 인식 규칙

pandoc의 `tex_math_dollars`와 GitHub 규칙을 따른다.

| 구문 | 종류 | 규칙 |
|---|---|---|
| `$…$` | 문장 안 | 여는 `$` 바로 뒤가 공백이 아니어야 한다. 닫는 `$` 바로 앞이 공백이 아니어야 하고, 바로 뒤가 숫자가 아니어야 한다. 한 단락 안에서 닫혀야 한다 |
| `` $`…`$ `` | 문장 안 | GitHub 형식이다. 백틱이 있어 `$` 규칙과 섞이지 않는다 |
| `\(…\)` | 문장 안 | |
| `$$…$$` | 블록 | 단락 안 어디에 있든 블록으로 꺼낸다. 여러 줄에 걸칠 수 있다 |
| `\[…\]` | 블록 | |
| ```` ```math ```` | 블록 | 언어가 `math`인 펜스는 `fence`가 아니라 `math` 블록이 된다 |

- **인식하지 않는 곳**: 코드 스팬, 코드 블록, 링크 주소, 자동 링크, HTML 안. `\$`는 글자 `$`이다.
- **통화와의 혼동**
  - `$5 and $10`은 위 규칙으로 수식이 되지 않는다. 닫는 `$` 뒤가 숫자이기 때문이다.
  - 그래도 틀리는 경우를 위해 설정에 "`$`를 수식 구분자로 읽기"를 둔다. 기본값은 켬이다.
  - 꺼도 `\(…\)`, `$$…$$`, `` $`…`$ ``, ```` ```math ````는 인식한다.
- **렌더러가 없을 때**
  - 문장 안 수식은 원문 그대로 코드 스팬 모양으로 보인다.
  - 블록 수식은 코드 블록으로 보인다.
  - 인식했다는 것만으로는 아무것도 바뀌지 않는다. 읽을 수 있는 원문이 그대로 남는다.
- **스트리밍**
  - 닫히지 않은 수식은 텍스트로 둔다.
  - 아직 끝나지 않은 마지막 줄의 수식은 줄이 끝나거나 메시지가 끝날 때까지 텍스트로 둔다. 뒤 글자에 따라 닫는 `$`의 판정이 바뀔 수 있기 때문이다.
- **테스트**: 퍼즈 테스트로 두 가지를 확인한다.
  - 인식 결과의 원문 범위가 서로 겹치지 않는다.
  - 인식하는 구문이 코드 스팬 안에 생기지 않는다.

### 문장 안 조각의 출력

블록 조각은 앞 절의 `{svg}` / `{tree}`를 그대로 쓴다. 문장 안 조각은 글자 사이에 놓이므로
크기와 기준선을 함께 낸다. 트리는 쓸 수 없고 SVG만 쓴다.

```ts
type InlineRendering = {
  svg: string
  width: number   // em
  height: number  // em, 기준선 위
  depth: number   // em, 기준선 아래
}
```

- **크기**: em 단위이다. 호스트가 그 자리의 글자 크기(본문, 제목, 표)에 맞춰 키운다. 캐시 키에 글자 크기가 들어가지 않는다.
- **색**
  - 글자는 `currentColor`로 칠한다. 호스트가 그 자리의 글자색(본문, 링크, 흐린 글씨)을 넣는다.
  - 지금 svgdraw는 `currentColor`를 `#000`으로 바꾼다(`svgdraw/clean.go:258`). 색을 받을 수 있게 고친다.
  - 테마가 바뀌어도 다시 렌더링하지 않는다.
- **배치**
  - ggui `widget.WidgetSpan`으로 단락에 넣는다. 위젯이 `Baseline() = height`를 내면 줄의 기준선에 맞춰 앉는다(`ggui/widget/richtext.go:66`).
  - 그리기 전에는 원문 코드 스팬이 그 자리를 차지한다. 결과가 오면 바뀐다.
  - 다시 빌드해도 같은 위젯을 넘겨야 상태가 유지된다. 그래서 조각 키로 위젯을 캐시한다.
- **선택, 복사, 찾기**
  - 지금 RichText는 복사할 때 WidgetSpan을 지운다(`richtext.go:797`).
  - ggui에 `WidgetSpan(w).Text(alt)`를 더한다. 이것을 선택, 복사, 찾기, 접근성 이름에 쓴다.
  - 수식의 alt는 구분자를 포함한 원문(`$E=mc^2$`)이다. 복사하면 TeX가 나온다.
- **한도**
  - 문장 안 조각: source 4 KiB, SVG 256 KiB, `width` 60 em, `height + depth` 8 em까지.
  - 넘으면 그리지 않고 원문을 보인다.
- **블록 수식**
  - 블록 조각처럼 처리한다. 가운데에 놓고, 넓으면 옆으로 스크롤한다.
  - 코드/렌더링 토글 대신 우클릭에 "TeX 복사"를 둔다.

### 많은 조각: 묶어서 보낸다

수식이 많은 답변은 한 메시지에 문장 안 수식이 수백 개 있다. 조각마다 RPC를 하나씩 보내지 않는다.

- **묶음 단위**
  - GUI는 화면에 처음 그려진 단락들의 조각을 모은다.
  - 한 프레임 동안 모은 것을 렌더러마다 `RenderFragments{items: [...]}` 하나로 보낸다. 한 번에 64개까지이다.
- **데몬**
  - 캐시에 없는 것만 큐에 넣는다. 묶음 하나가 큐의 한 자리를 쓴다.
  - 플러그인 `render`는 조각마다 부른다. 예산도 조각마다 따로 잰다. 하나가 실패해도 나머지는 그려진다.
  - 묶음 전체의 wall은 30 s를 넘기지 않는다. 남은 조각은 `error: busy`로 돌려주고, GUI가 다음 묶음에 다시 넣는다.
- **캐시**
  - 키: `(renderer, generation, syntax, display, info, locale, sha256(source))`
  - 문장 안 조각은 색과 크기가 키에 들어가지 않는다. 그래서 같은 수식은 문서 어디에서든, 어떤 테마에서든 한 번만 그린다.

### 매니페스트와 API

```toml
[[contributes.renderer]]
id = "tex"
title = "TeX math (MathJax)"
syntax = ["math"]          # 호스트 구문. 코드 블록은 languages로 고른다
```

- **매니페스트**
  - `languages`와 `syntax` 중 하나 이상이 있어야 한다.
  - `syntax = ["math"]`는 블록과 문장 안 수식을 모두 받는다. 문장 안 수식을 그리지 않을 렌더러는 그 조각에 `null`을 돌려준다.
- **RenderContext**
  - `syntax: "fence" | "math"`와 `display: boolean`이 더해진다.
  - 문장 안 조각을 받은 렌더러는 `InlineRendering`을 돌려줘야 한다. `{tree}`를 돌려주면 검증에서 실패한다.
- **동의 문구**: "창에 보이는 수식(`$…$` 등)의 내용을 읽어 그립니다."
- **Wasm**
  - `render-context`에 `syntax`와 `display`를 더한다.
  - `rendering`에 `inline-svg(record { svg: list<u8>, width: f32, height: f32, depth: f32 })`를 더한다.

### 수식 렌더러는 무엇이 될까

- **순수 Go로 쓴 TeX 수식 조판기**
  - 쓸 만한 것이 없다. go-latex는 matplotlib mathtext 수준이다.
  - 직접 만들기에는 크다.
- **KaTeX**
  - HTML과 CSS를 낸다. mako는 HTML을 그리지 않는다.
- **MathJax**
  - DOM 없이(liteAdaptor) SVG를 낸다. 글리프는 `<defs>`의 `path`이고 `<use>`로 참조하며, 색은 `currentColor`이다. svgdraw가 그리는 부분집합 안에 들어간다.
  - 네트워크가 필요 없으므로 자동 렌더러이다.
  - 첫 단계로 이것을 **mako와 함께 배포하는 1st-party 플러그인**(`mako.math`)으로 만든다. 다른 플러그인과 같은 계약을 쓴다. 계약을 직접 검증하는 셈이고, 사용자가 다른 렌더러로 바꿀 수도 있다.
  - 실측할 것:
    - qngg(QuickJS)에서 MathJax 번들(약 2 MB)을 불러오는 시간과 메모리. 한도는 32 MiB이다.
    - 첫 조판의 CPU. 한도는 2 s이다.
    - 수식 하나당 시간.
  - 넘친다면 1st-party 플러그인에 한해 한도를 매니페스트로 늘린다. 또는 `activate`에서 미리 데워 둔다.

### 다른 표면

- **Android**: 1차에는 원문을 보인다. 문장 안 수식은 코드 스팬, 블록 수식은 코드 블록이다. Compose Markdown 렌더러(multiplatform-markdown-renderer)에 인식 규칙을 같게 넣는 일은 Android 단계에서 한다.
- **플러그인 `ui.markdown`(`pluginPage`)**: 코드 블록과 같다. 내장 렌더러만 쓴다. 1st-party 수식 플러그인은 내장으로 취급할지 정해야 한다(열린 질문).

### 단계 (수식)

1. **인식과 원문 표시 (GUI만)**
   - `math` 구문을 인식하고, 렌더러가 없을 때 원문을 코드 모양으로 보인다.
   - 설정에 `$` 구분자 켜기/끄기를 둔다.
   - 인식기 퍼즈 테스트를 만든다.
2. **ggui와 svgdraw 준비**
   - ggui: `WidgetSpan.Text(alt)`
   - svgdraw: `currentColor`에 색을 넣는다.
   - 이 둘로 기준선, 복사, 찾기를 probe 테스트한다.
3. **문장 안 조각 계약과 묶음 RPC**
   - `InlineRendering`, `RenderFragments`를 만들고 렌더러 매니페스트에 `syntax`를 더한다.
   - 코드 블록 2단계(JS 플러그인 렌더러)가 끝난 뒤에 한다.
4. **`mako.math` 1st-party 플러그인 (MathJax)**: 먼저 실측하고, 그다음 배포 방식을 정한다.

### 열린 질문 (수식)

1. **`$` 기본값**: 기본값을 켬으로 둘지 정해야 한다. 에이전트는 `$…$`를 자주 쓴다. 일반 문서에는 통화 표기가 섞인다.
2. **`mako.math`의 지위**: 1st-party 플러그인을 내장 렌더러처럼 다룰지 정해야 한다. 내장처럼 다루면 우선순위와 `pluginPage`에서도 그려진다. 그러려면 서명 검증을 근거로 삼는다.
3. **설치 방식**: 앱이 플러그인을 함께 설치할지, 첫 수식을 만났을 때 설치를 제안할지 정해야 한다.

## 하지 않는 것

- **상태를 두는 렌더러**
  - GUI가 로컬로 하는 접기, 펼치기, 팬·줌으로 대부분 된다.
  - 표 정렬과 탭 전환이 필요하면 GUI 로컬 상태로 더한다. 지금 표 정렬은 change 이벤트를 보낸다.
  - 코드 블록마다 `WatchBlock`을 여는 방식은 맞지 않는다. params 한도 16 KiB, 블록당 인스턴스 16개 한도와 부딪힌다.
- **문서 후처리 훅**: 플러그인이 메시지나 문서 전체를 받아 고치는 방식. 이유는 [구문 확장](#왜-플러그인의-후처리가-아닌가)에 있다.
- **플러그인이 정의하는 구분자**: 구문 인식은 호스트가 정한 규칙만 쓴다.
- **파일 미리보기의 자동 렌더링**
  - `.puml` 같은 파일 전체를 자동으로 보내지 않는다.
  - 나중에 넣는다면 문서 편집기의 Preview/Edit 토글(`docs.go`)에 `contributes.renderer.extensions`로 연결한다. 기본값은 Edit로 두고, 따로 동의를 받는다.
