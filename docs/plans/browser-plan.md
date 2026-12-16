# OS 네이티브 WebView 기반 인앱 브라우저 설계 및 구현 계획 (v2)

조사 기준일: 2026년 12월 7일. 2026년 12월 17일 `main` 기준(`mako v0.28.0`, `ggui v0.31.0`, `ggwd v0.9.1`, `ggfx v0.13.0` Zig 백엔드 포함)으로 전면 재검증·개정. 상태: 구현 전 설계안(Phase 0 스파이크 대기).

Mako 데스크톱 앱(`mako-gui`)에 각 OS의 네이티브 웹 엔진(`WKWebView`, `WebView2` DirectComposition, Linux `WPE WebKit` DMA-BUF→Vulkan)을 이용한 인앱 브라우저 탭과 레이아웃 블록(`mako.browser`)을 추가한다. 코딩 에이전트가 로컬 또는 원격 노드에서 띄운 개발 서버, 문서, 로컬 HTML 프리뷰를 외부 브라우저로 전환하지 않고 Mako 워크스페이스 안에서 바로 확인·검증하는 것이 1차 목표다.

핵심 설계 원칙은 세 가지다.
1. **`CGO_ENABLED=0` 유지**: Mako와 하위 UI 스택(`ggui`, `ggfx`, `ggwd`)의 순수 Go 크로스 컴파일 원칙을 깨지 않는다.
2. **임시 우회 없이 최종 합성 경로로 직행**: 플랫폼별 중간 임시 구현(Windows 구식 HWND 호스팅, Linux X11 XEmbed/보조 창, SHM CPU 복사)을 쌓지 않고, 처음부터 각 OS의 최종 컴포지터/GPU 경로(macOS Underlay 우선 평가 + present 트랜잭션 동기화, Windows DirectComposition, Linux WPE WebKit DMA-BUF→Vulkan 제로카피 텍스처 임포트)로 설계한다.
3. **요청 단위 보안·Origin 격리**: 무인증 루프백 TCP 스플라이스나 내비게이션 콜백(`CheckNavigate`)에만 의존하지 않고, **노드별 데이터 스토어 분리 + 인프로세스 인증 프록시**로 Origin 안정성, RFC 6265 쿠키 격리, 에이전트/아티팩트 이그레스 차단을 한 번에 해결한다.

---

## 1. 최신 코드베이스(`ggfx` · `ggwd` · `ggui` · `mako`) 검증 요약

설계 전제 조건을 현재 저장소 및 핀된 의존성 소스와 대조한 결과는 다음과 같다.

| 계층 / 모듈 | 확인된 현재 구현 | 브라우저 설계에 미치는 영향 |
| --- | --- | --- |
| 빌드 제약 (`mako`, `ggui`, `ggwd`, `ggfx`) | 전 플랫폼 `CGO_ENABLED=0` 빌드. 네이티브 호출은 `ebitengine/purego`(`objc` 포함)와 `syscall`만 사용 ([DEVELOP.md](../../DEVELOP.md)). [ggui.toml](../../ggui.toml)은 `renderer = "zig"` 사용 | C/C++/ObjC 정적 링크(`webview/webview`, `wails` cgo 등) 불가. OS 바인딩은 `purego` / COM vtable / 격리 helper 프로세스로 구성하며, GPU 합성 확장은 **`ggfx` Zig 백엔드 + `ggwd` + `ggui` 3개 저장소** 범위로 계획해야 함 |
| `ggfx` Zig macOS (`v0.13.0`) | 기본 표면은 `CAMetalLayer`가 아니라 **2-버퍼 IOSurface 체인 + `CALayer.contents`**(`zig/src/metal/surface.zig`, `swapchain.zig`). `CAMetalLayer`는 폴백(`GGFX_METAL_SWAPCHAIN=0`). `contentView`는 layer-hosting(`metal/ca.zig`). `MotionWithFrame`은 렌더 스레드의 `finishShow` 트랜잭션 안에서 `CALayer`만 갱신(`backend.zig:2896-2899`); 메인 스레드 동기 커밋은 `live_resizing`에만 국한(`backend.zig:2892-2894`) | `WKWebView`는 메인 스레드 전용이므로 기존 `MotionWithFrame`을 그대로 쓸 수 없다. **Underlay(Hole-punch)**를 1순위로 검증하되, Snapshot-and-Hide 폴백을 택할 경우 `ggfx`에 **메인 스레드 present 콜백 훅** 추가가 필수 |
| `ggfx` Zig Windows (`v0.13.0`) | DirectComposition 프로브 통과 시 `ggui`가 `WS_EX_NOREDIRECTIONBITMAP`을 요청(`ggui/wdfx/renderer.go:56`, `ggwd/.../win32_window_windows.go:66,1728`)하고, `ggfx`가 비공개 DComp 디바이스에 `CreateTargetForHwnd(hwnd, topmost=true)` + 불투명 스왑체인을 루트로 설정(`zig/src/dx12/swapchain.zig:92,119,133`) | `topmost=true` DComp 타깃은 자식 `HWND` 위에 합성되므로 **구식 HWND WebView2 호스팅은 `ggui` 불투명 비주얼 아래에 깔려 실패**할 수 있다. 처음부터 `ggfx`가 루트 DComp 컨테이너 비주얼과 순서 제어를 노출하고 **`ICoreWebView2CompositionController`**를 연결하는 최종 경로로 가야 함 |
| `ggfx` / `ggwd` Linux (`v0.13.0`, `v0.9.1`) | `GGWD_PLATFORM=auto`는 하이브리드 세션에서도 **네이티브 Wayland**를 선택(`waylandDefaultInHybrid = true`, `ggwd/internal/glfw/platform_linbsd.go:27`). `ggfx` Linux 렌더러는 **Vulkan** 기반. Wayland `wl_subcompositor`는 동일 `wl_display` 연결의 서브서피스만 허용 | X11 XEmbed나 Wayland 보조 창은 인앱 탭을 채우지 못한다. 처음부터 **WPE WebKit DMA-BUF 익스포트 → `ggfx` Vulkan 외부 메모리 임포트(`VK_EXT_external_memory_dma_buf`)**로 가면 X11/Wayland/HiDPI/Airspace 문제를 동시에 근본 해결 |
| `ggui` 프레임·가림 (`v0.31.0`) | `drawWhole`, `containedDamage`(`drawWhole(subimage)`), `drawPartial`, `skipFrame` 동작(`window_draw.go`). `Canvas.noteCover`는 fill/image/gradient/filled-path/backdrop-blur만 감지하고 **텍스트(`DrawText*`), stroke, `Shadow`, `Canvas.Image` 직접 그리기(`backdrop_overlay.go`, `termview`, `mdview/anim.go`)는 감지하지 못함**. `Canvas.Shortcut`으로 매 프레임 활성 단축키 수집 | `noteCover` 개별 프리미티브 훅이나 `in.regions`만으로는 Airspace 가림을 완전히 막을 수 없다. Underlay 또는 DMA-BUF 텍스처 합성이 근본 해법이며, 스냅샷 폴백 시에는 위젯 스코프 단위 가림 추적과 전체 데미지 강제가 필수. 단축키 가로채기는 `Canvas.Shortcut` 스냅샷 공유로 일원화 |
| Mako 배경 오버레이 (`v0.28.0`) | `Overlay.Enabled` 활성 시 창/세션 배경 이미지·컬러가 전체 UI 위에 매 프레임 블렌딩됨([backdrop.go](../../internal/app/gui/backdrop.go), [backdrop_overlay.go](../../internal/app/gui/backdrop_overlay.go)) | Snapshot-and-Hide 방식에서는 상시 오버레이가 매 프레임 `occluded = true`를 유발해 브라우저가 영구 프리징됨. Underlay/DMA-BUF 텍스처 합성에서는 자연스럽게 공존하며, 스냅샷 폴백 시에는 네이티브 뷰포트 영역을 오버레이 클립에서 제외하는 명시적 규칙이 필수 |
| Mako 탭·창·CRDT | `isSessionTab`([difftab.go](../../internal/app/gui/difftab.go))은 배제 방식이며 32곳에서 호출됨. 보조 스페이스 창 닫기는 탭을 닫지 않고 메인 창으로 도킹 복귀([multiwindow.go](../../internal/app/gui/multiwindow.go) `returnPane`/`dockOwnedPanes`). `set_layout`/`patch_layout`은 `agent:` 블록을 거부하고([agent_layout.go](../../internal/app/daemon/agent_layout.go)) `WindowLayouts`를 모든 피어로 CRDT 복제 | `web\x00` 추가 전 **단일 `tabKind` 속성 테이블 리팩터링 선행** 필수. 컨트롤러 소유권은 창이 아니라 **논리 탭(`webTab`)**에 귀속. `mako.browser`는 CRDT 오염 방지를 위해 `NoProps()` 로컬 상태 바인딩으로 설계하고 `agent:<session>/browser` 개념은 폐기 |
| Mako 터널 & 보안 | [tunnel.go](../../internal/app/gui/tunnel.go)는 무인증 `127.0.0.1` TCP 스플라이스이며 포트 충돌 시 임의 로컬 포트로 폴백, 원격 전송 불가 시 `openExternal`로 폴백. 쿠키는 포트 비구분(RFC 6265 §8.5). [artifacts-plan.md](artifacts-plan.md)는 기본 네트워크 차단 요구 | URL 리라이팅 + `CheckNavigate` 조합으로는 쿠키 오염·DNS rebinding·`fetch`/WebSocket 우회를 막지 못한다. **노드별 데이터 스토어 분리 + 인프로세스 인증 프록시(요청 단위 이그레스 제어)**를 1차 아키텍처로 채택 |

---

## 2. 아키텍처 및 저장소 경계

브라우저 크롬(탭 바, 주소창, 뒤로/앞으로/새로고침, 노드/터널 배지)은 모두 `ggui` 위젯으로 그려 Mako 테마(`skin`)·다국어(`i18n`)·단축키 체계를 100% 따르고, **순수 웹 문서 뷰포트 영역만 OS 네이티브 웹 엔진에 위임**한다.

본 작업은 4개 계층(`mako`, `ggui`, `ggwd`, `ggfx`)에 걸치며 `ggui` 엔진 경계 테스트(`TestEnginePackagesStayBelowTheUI`)를 준수한다.

```mermaid
flowchart TD
    subgraph Mako["mako (internal/app/gui, internal/wire/layoutdoc)"]
        M1["tabKind 테이블 & web\\x00id 탭 + mako.browser (NoProps)"]
        M2["브라우저 크롬 UI / 주소창 / DevTools 액션"]
        M3["노드별 인증 인프로세스 프록시 & 이그레스 정책 (일반/에이전트/아티팩트)"]
    end

    subgraph GGUI["ggui (Window & widget)"]
        G1["widget.WebView (선언적 위젯, Underlay/텍스처/스냅샷 폴백, 포커스·IME)"]
        G2["Window nativeHost 동기화기 (슬롯 라이프사이클, Canvas.Shortcut 스냅샷, 포커스/포인터)"]
        G3["WindowProbe용 Mock 드라이버 (헤드리스 상태 전이 테스트)"]
    end

    subgraph Platform["ggui/internal/platform/webview (순수 Go 드라이버)"]
        P1["darwin: WKWebView (purego/objc, per-node DataStore & Proxy)"]
        P2["windows: WebView2 DirectComposition (SDK WebView2Loader.dll via purego)"]
        P3["linux: mako-gui --webview-helper (WPE WebKit DMA-BUF → Vulkan 텍스처)"]
        P4["unsupported / remote 폴백 (외부 브라우저 열기)"]
    end

    subgraph LowLevel["ggfx (Zig 백엔드) & ggwd"]
        L1["ggfx macOS: Underlay 투명 IOSurface 또는 메인 스레드 present 콜백 훅"]
        L2["ggfx Windows: 루트 DirectComposition 컨테이너 비주얼 & 순서/커밋 API"]
        L3["ggfx Linux Vulkan: DMA-BUF 외부 메모리 텍스처 임포트 & 릴리즈 펜스 API"]
        L4["ggwd: CurrentPlatform / Handle / RunOnMainThread / 컨테이너 뷰"]
    end

    M1 --> M2 --> G1
    M3 --> G1
    G1 --> G2 --> Platform --> LowLevel
    G3 -.-> G2
```

---

## 3. `ggui` · `ggfx` · `ggwd` 네이티브 뷰 호스팅 및 합성 설계

### 3.1 컨트롤러 및 드라이버 인터페이스

`ggui/internal/platform/webview`는 위젯·리액티브 런타임에 의존하지 않는 저수준 드라이버 계약만 정의하고, `ggui` 루트 패키지가 반응형 상태를 얹은 `WebViewController`를 제공한다.

```go
// ggui/webview.go (개념 인터페이스)
type WebViewConfig struct {
    // ProfileKey는 영속 데이터 스토어를 분리하는 결정적 키(예: "node:<nodeID>").
    // ""이면 비영속(ephemeral) 프로필을 사용한다(macOS nonPersistentDataStore,
    // Windows 종료 시 삭제되는 임시 UserDataFolder + InPrivate, WPE ephemeral context).
    ProfileKey    string
    DataDir       string // 영속 프로필일 때 루트 저장 경로
    InitialURL    string
    UserAgent     string
    DevTools      bool   // 우클릭 Inspect / DevTools 단축키 허용 여부
    AllowFileURLs bool   // 기본 false; OS 파일 드롭 내비게이션은 항상 차단

    // ProxyURL은 모든 HTTP/HTTPS/WS/서브리소스 요청을 라우팅할 로컬 인증 프록시 주소.
    // 프록시 기반 이그레스 강제가 필요한 제한 프로필(Restricted=true)에서 백엔드가
    // per-view 프록시를 지원하지 않으면 컨트롤러 생성을 fail-closed로 거부한다.
    ProxyURL   string
    ProxyAuth  string // 컨트롤러 전용 일회성 인증 토큰
    Restricted bool   // 에이전트 검증·아티팩트 격리 프로필: 이그레스 강제 불가 시 비활성화

    // CustomSchemes는 환경 초기화 시 등록되는 스킴 핸들러(WebView2는 환경 단위 제약).
    CustomSchemes map[string]http.Handler
    CheckNavigate func(NavigationRequest) bool // 비웹 외부 스킴(mailto: 등) 확인·차단용
}

type WebViewController struct {
    // 반응형 상태 (ggui.Readable)
    URL()       Readable[string]
    Title()     Readable[string]
    Loading()   Readable[bool]
    Progress()  Readable[float64]
    CanGoBack() Readable[bool]
    CanGoFwd()  Readable[bool]
    LastError() Readable[string]
    Available() Readable[bool] // 백엔드·DMA-BUF·프록시 요건 충족 여부

    // 명령 메서드
    LoadURL(rawURL string)
    LoadHTML(html, baseURL string)
    Reload()
    Stop()
    Back()
    Forward()
    SetZoom(factor float64)
    EvalJS(ctx context.Context, script string) (string, error)
    OpenDevTools()
    Suspend() // 네이티브 리소스 일시 해제(URL·스냅샷만 보존, opener/팝업 탭은 제외)
    Close()   // 논리 탭 영구 삭제 시 네이티브 리소스 최종 해제
}
```

> **단축키 계약 변경**: 앱이 하드코딩된 `InterceptKey` 콜백을 따로 유지하면 `ggui` 단축키 맵과 어긋난다. 대신 `ggui.Window`가 매 프레임 `Canvas.Shortcut`으로 수집한 활성 단축키 집합을 **불변 스냅샷(`atomic.Pointer[shortcutSnapshot]`)**으로 게시하고, 각 백엔드의 메인 스레드 키 훅이 이 스냅샷을 직접 조회해 `ggui`로 비동기 1회 디스패치한다.

### 3.2 합성 모델: 제로-Airspace 경로 우선 + Present 트랜잭션 동기화

플랫폼별로 Airspace를 우회하지 않고 **OS 컴포지터 또는 GPU 텍스처 합성으로 근본 해결**한다.

| 플랫폼 | 1순위(기본) 합성 방식 | Airspace · 오버레이 처리 |
| --- | --- | --- |
| **Linux (Wayland & X11)** | **WPE WebKit DMA-BUF → `ggfx` Vulkan 외부 텍스처 임포트** | 일반 `*ggfx.Image`로 `ggui` 캔버스에 직접 그림. **Airspace 0**. 툴팁, 그림자, 라운딩 클립, 모달, `backdrop_overlay.go` 블렌드 오버레이가 100% 네이티브하게 동작 |
| **Windows (10/11)** | **`ICoreWebView2CompositionController` + `ggfx` DirectComposition 비주얼 트리 (Underlay)** | `ggfx` DX12 스왑체인(`ALPHA_MODE_PREMULTIPLIED`) 아래에 WebView2 DComp 비주얼을 배치하고 뷰포트 사각형만 투명하게 뚫음(Hole-punch). 모든 `ggui` 오버레이가 DComp에서 WebView2 위로 자동 합성 |
| **macOS (13+)** | **Phase 0 스파이크로 Underlay(Hole-punch) 우선 검증** → 불가 시 **Present 동기화 Snapshot-and-Hide** | Underlay 채택 시 IOSurface 레이어(`setOpaque(false)`) 아래에 `WKWebView`를 배치해 Airspace 0 달성. Underlay가 macOS 입력/레이어 제약으로 불가한 경우에만 Snapshot-and-Hide로 폴백 |

#### macOS Underlay(Hole-punch) 1일 스파이크 검증 기준 (Phase 0)
- `ggfx/zig/src/metal/ca.zig:12-17`의 layer-hosting `contentView` 제약을 피하기 위해 `ggwd`에 컨테이너 `NSView`를 두고, 하위 서브뷰로 `WKWebView`를, 상위 레이어로 투명 배경(`setOpaque(false)`) IOSurface 레이어를 배치한다.
- 뷰포트 사각형에 알파 `0` 클리어(`BlendCopy` transparent)를 그려 아래의 `WKWebView`를 노출하고, 포인터 히트 테스트(`hitTest:`)는 해당 사각형 위에서 상위 `ggui` 히트 영역이 없을 때만 `WKWebView`로 통과시킨다.
- **통과 기준**: ① Retina/1x 외장 모니터 이동 시 깨짐 없음, ② 팝오버·툴팁·그림자·`backdrop_overlay`가 0프레임 지연으로 위에 그려짐, ③ 클릭·스크롤·핀치·드래그·IME가 `WKWebView`와 `ggui` 양쪽에서 정상 동작.

#### macOS Snapshot-and-Hide 폴백 설계 (Underlay 불가 시에만 적용)
Underlay 스파이크가 실패할 경우 아래 4가지 엄격한 조건을 모두 충족해야만 Snapshot-and-Hide를 채택한다.
1. **Present 트랜잭션 동기화 (`ggfx` Zig 확장)**: `metal/backend.zig:2892-2899`의 `live_resizing` 전용 메인 스레드 경로(`dispatchSyncMain` → `finishShow`)를 일반화해, 네이티브 슬롯의 가시성·경계가 바뀐 프레임에 한해 **`CATransaction` 안에서 `setContents(IOSurface)`와 `WKWebView.setHidden:`/`setFrame:`을 원자적으로 커밋**한다.
2. **위젯 스코프 단위 가림 감지**: `Canvas.noteCover`의 누락(`DrawText*`, stroke, `Shadow`, `Canvas.Image` 직접 그리기)을 피하기 위해, 슬롯 이후 페인트되는 **모든 위젯 스코프의 바운딩 박스**를 기준으로 교차 여부를 판별하고, 가림 상태 변경 또는 슬롯 이동 프레임에서는 `containedDamage`/`drawPartial` 대신 **전체 데미지(`drawWhole`)를 강제**해 스크롤 아웃된 네이티브 뷰 잔류를 원천 차단한다.
3. **상시 배경 오버레이 정책([backdrop.go](../../internal/app/gui/backdrop.go))**: `Overlay.Enabled` 활성 시 브라우저가 영구 스냅샷으로 얼지 않도록, 창/세션 오버레이는 **네이티브 WebView 슬롯 사각형을 클립에서 제외**(또는 WebView 활성 팬에서 오버레이 자동 일시 제외)한다.
4. **스냅샷 정합성**: 콜드·만료·크기/스케일/내비게이션 세대 불일치 스냅샷은 그대로 그리지 않고 불투명 플레이스홀더(`Surface1`)를 표시하며, 가림 해제 시 즉시 네이티브 뷰를 복귀한다("깜빡임 0"을 과장하지 않고 세대 기반 열화 모드를 명시).

### 3.3 포커스 · IME · 포인터 · 드롭 · 단축키 라우팅

1. **양방향 포커스 및 IME**:
   - `ggui` → WebView: 뷰포트 클릭/포커스 요청 시 `ggui` 내부 포커스를 `Blur`하고(진행 중인 IME preedit 확정/취소, 눌린 modifier 상태 리셋), 네이티브 포커스 전달(macOS `makeFirstResponder:`, Windows `ICoreWebView2Controller.MoveFocus`, Linux WPE 포커스 이벤트).
   - WebView → `ggui`: 네이티브 자식은 부모 `ggwd` 클릭을 우회하므로, `ggui` 영역 클릭 또는 네이티브 포커스 이탈 콜백 시 루트 뷰로 OS 포커스를 회수하고 `Tab`/`Shift+Tab` 포커스 순환과 IME preedit 상태를 동기화한다.
2. **포인터 호버 고착 방지**:
   - 네이티브 뷰(macOS/Windows)가 마우스 이동을 가져갈 때 `ggui`는 exit 이벤트를 받지 못해 직전 버튼의 호버가 고착된다. 포인터가 네이티브 슬롯 사각형 안으로 진입할 때 `ggui`에 **합성 `PointerLeave`**를 발행한다.
3. **단축키 가로채기**:
   - `ggui`의 프레임별 `Canvas.Shortcut` 스냅샷과 대조해 창/전역 단축키(`Cmd/Ctrl+K`, `P`, `T`, `W`, `1..9`, `L` 등)는 OS 기본 동작을 막고 `ggui`로 비동기 1회 전달한다(멀티윈도우에서는 해당 창 소유 단축키 맵 사용, [multiwindow.go](../../internal/app/gui/multiwindow.go)).
   - 표준 편집·검색 단축키(`Cmd/Ctrl+C/V/X/A/Z/F/R`)는 웹 콘텐츠로 통과시킨다.
   - **macOS 주의**: `performKeyEquivalent:`는 Cmd 조합만 전달받으므로 `Escape`, F-키(`F12`), `Ctrl+Tab` 등 비-Cmd 단축키는 `WKWebView` 서브클래스의 `keyDown:`에서도 함께 처리한다.
4. **OS 파일 드롭 차단**:
   - `WKWebView`와 `WebView2`는 기본적으로 외부 파일 드롭을 받아 `file://`로 즉시 이동해 `AllowFileURLs: false`와 Mako 드롭 타깃을 우회한다. macOS `unregisterDraggedTypes`, Windows `put_AllowExternalDrop(FALSE)`, Linux WPE 드롭 무시로 외부 파일 드롭 내비게이션을 원천 차단한다.

### 3.4 멀티윈도우 리페어런팅 · 소유권 · `PlatformRemote`

- **논리 탭 소유권 (창 닫힘 모순 해소)**:
  - Mako에서 보조 스페이스 창을 닫으면 탭이 삭제되지 않고 `returnPane`/`dockOwnedPanes`([multiwindow.go](../../internal/app/gui/multiwindow.go))로 메인 창에 도킹 복귀된다.
  - 따라서 `WebViewController`의 소유권은 창이 아니라 **논리 `webTab`**에 둔다. 보조 창이 닫히거나 숨겨질 때(숨겨진 창은 프레임 이벤트를 받지 않음, `ggwd/event.go:426-429`) `Ctrl.Close()`를 절대 호출하지 않고, **이전 부모 핸들에서 즉시 detach·suspend(또는 메인 창으로 리페어런팅)**하며, 오직 사용자가 탭을 논리적으로 닫을 때만 `Ctrl.Close()`를 호출한다.
- **리페어런팅 순서**:
  - 새 창으로 탭을 분리/도킹할 때 이전 부모 창의 `firstResponder`/포커스를 먼저 해제하고 리스(lease)를 새 창으로 이전한 뒤, 이전 부모 창에서 온 지연 콜백은 세대(generation) 비교로 무시한다.
- **리모트 뷰어 (`PlatformRemote`)**:
  - macOS/Windows 네이티브 서브뷰를 붙일 수 없는 `PlatformRemote`에서는 `Available() == false`를 보고하고 외부 브라우저 열기 안내 카드를 표시한다. (반면 Linux WPE DMA-BUF→텍스처 경로는 GPU 텍스처로 그려지므로 일반 캔버스 스트리밍과도 호환 가능.)

---

## 4. OS별 네이티브 웹 엔진 백엔드 상세 설계 (`CGO_ENABLED=0`)

### 4.1 macOS (`PlatformCocoa` — `WKWebView`)

macOS 기본 `/System/Library/Frameworks/WebKit.framework/WebKit`을 `purego.Dlopen` + `ebitengine/purego/objc`로 호출한다.

- **뷰 계층 & 좌표**:
  - `ggwd` 컨테이너 `NSView` 아래에 배치(Underlay 채택 시 투명 IOSurface 레이어 아래, 폴백 시 `clipsToBounds = YES` 클리핑 컨테이너 위). AppKit 하단 원점(`nsY = H - (dipY + dipH)`) 또는 `isFlipped = YES` 적용.
  - `TitlebarHidden: true` 환경에서 워크스페이스 헤더(`headerHeight = 38`) 아래에만 뷰포트가 배치되도록 레이아웃 수준에서 보장.
- **노드별 데이터 격리 & per-view 프록시**:
  - macOS 14+: `WKWebsiteDataStore.dataStoreForIdentifier:`(UUIDv5(`ProfileKey`))로 **노드별 영속 저장소**를 분리하고, `WKWebsiteDataStore.proxyConfigurations`(`nw_proxy_config_create_http_connect` / HTTP 프록시)로 **컨트롤러 단위 인증 프록시**를 강제한다.
  - 비영속(에이전트 검증·아티팩트): `WKWebsiteDataStore.nonPersistentDataStore` + 요청 단위 차단 프록시.
  - macOS 13 이하(per-view 프록시 미지원): 일반 탭만 제한적 폴백을 허용하고, 요청 단위 이그레스 강제가 필수인 제한 프로필(`Restricted: true`)은 fail-closed로 비활성화한다.
- **델리게이트 & 팝업(`opener`) & 단축키**:
  - `WKNavigationDelegate`: KVO(`estimatedProgress`, `title`, `URL`, `canGoBack`, `canGoForward`), 에러, `decidePolicyForNavigationAction:`(외부 비웹 스킴 확인).
  - `WKUIDelegate`:
    - `createWebViewWithConfiguration:`: `target="_blank"` / `window.open` 요청 시 **전달받은 `WKWebViewConfiguration`을 그대로 사용해 새 `WKWebView`를 생성·반환**함으로써 OAuth 로그인 팝업의 `window.opener.postMessage`를 보존한다(`noopener`/COOP 존중, 동일 보안 정책·프록시 상속).
    - JS `alert`/`confirm`/`prompt` → `ggui` 다이얼로그, `<input type="file">` → `platform.Dialogs`.
  - 단축키: `WKWebView` 서브클래스에서 `performKeyEquivalent:`(Cmd 조합)와 `keyDown:`(`Escape`/F키/`Ctrl+Tab`)을 모두 후킹해 `Canvas.Shortcut` 스냅샷과 대조.
  - 외부 파일 드롭 차단: `unregisterDraggedTypes`.
- **DevTools & ATS (`ggui.toml`)**:
  - macOS 13.3+: `[webView setInspectable:YES]`(`respondsToSelector:` 가드) + `WKPreferences.developerExtrasEnabled`.
  - [ggui.toml](../../ggui.toml)의 `[macos.plist]`는 `ggui` CLI에서 중첩 딕셔너리(`map[string]any` → `zapp/pkg/plist`) 직렬화를 지원함이 확인되었다. LAN/Tailscale 개발 서버 HTTP 접속을 허용하기 위해 아래 설정을 추가하되, 이 설정이 **웹 콘텐츠 전역 예외**임을 인지하고 실제 네트워크 이그레스 통제는 인프로세스 프록시가 담당한다.
    ```toml
    [macos.plist.NSAppTransportSecurity]
    NSAllowsArbitraryLoadsInWebContent = true
    ```

### 4.2 Windows (`PlatformWin32` — Edge `WebView2` DirectComposition)

구식 `HWND` 호스팅은 `ggui`/`ggfx`의 `WS_EX_NOREDIRECTIONBITMAP` + `topmost=true` DComp 타깃 구조와 충돌하므로, **처음부터 `ICoreWebView2CompositionController` + DirectComposition 경로**로 구현한다.

- **로더 전략 (안정적 공식 ABI)**:
  - 비공개 내부 함수(`CreateWebViewEnvironmentWithOptionsInternal`) 직접 호출은 Edge 업데이트 시 깨질 위험이 크다. 대신 아키텍처별 공식 SDK **`WebView2Loader.dll`**(`amd64`/`arm64`)을 번들(macOS `macos-libs.go` 패턴과 동일)하고 `purego` / `golang.org/x/sys/windows`로 `CreateCoreWebView2EnvironmentWithOptions`를 호출한다.
  - Evergreen WebView2 런타임 미설치 환경에서는 `Available() == false`를 보고하고 부트스트래퍼 안내 + 외부 브라우저 폴백을 제공한다.
- **`ggfx` DX12 DirectComposition 통합**:
  - `ggfx/zig/src/dx12/swapchain.zig`가 현재 비공개로 생성하는 `IDCompositionDevice` / `IDCompositionTarget`을 감싸는 **루트 컨테이너 `IDCompositionVisual`**과 스왑체인 비주얼 아래(Underlay) 또는 위에 외부 비주얼을 삽입·정렬·커밋하는 최소 ABI를 노출한다.
  - 스왑체인은 Underlay를 위해 `DXGI_ALPHA_MODE_PREMULTIPLIED`를 지원하고, `ICoreWebView2CompositionController.put_RootVisualTarget(webVisual)`로 연결해 `Present`와 같은 DComp 커밋으로 동기화한다.
- **입력 · 포커스 · 프로파일 · 팝업**:
  - Composition 모드는 OS가 마우스/터치 이벤트를 WebView2에 직접 전달하지 않으므로 `SendMouseInput` / `SendPointerInput`(mouse move/leave/capture, wheel, touch/pen), 커서 동기화(`add_CursorChanged`), `MoveFocus`, `NotifyParentWindowPositionChanged`, IME/포커스 라우팅을 드라이버 계층에서 완결한다.
  - 외부 파일 드롭 차단: `put_AllowExternalDrop(FALSE)`.
  - 프로필·스킴 제약: `CustomSchemes`는 환경 생성 시(`ICoreWebView2EnvironmentOptions4`) 등록. WebView2는 순수 메모리 전용 스토어가 없으므로 `ProfileKey == ""`일 때 프로세스 종료·`Close()` 시 삭제되는 **임시 `UserDataFolder` + `IsInPrivateModeEnabled(TRUE)`**를 사용한다.
  - 프록시: 환경 추가 브라우저 인자(`--proxy-server=http://127.0.0.1:<port> --proxy-bypass-list=<-loopback>`)로 모든 요청(루프백 포함)을 Mako 인증 프록시로 강제 라우팅.
  - 팝업(`add_NewWindowRequested`): `get_Deferral`을 얻어 동일 환경·동일 프로필의 미탐색(unnavigated) 새 WebView2를 생성해 `put_NewWindow`로 연결하고, 취소/닫힘 시에도 deferral을 반드시 완료한다.
  - 단축키: `add_AcceleratorKeyPressed`에서 `Canvas.Shortcut` 스냅샷 매칭 시 `put_Handled(TRUE)`.

### 4.3 Linux (`PlatformWayland` & `PlatformX11` — 처음부터 WPE WebKit DMA-BUF → Vulkan)

X11 XEmbed나 Wayland 보조 창 같은 임시 경로는 만들지 않고, **처음부터 WPE WebKit 오프스크린 DMA-BUF → `ggfx` Vulkan 제로카피 외부 텍스처 임포트**로 구현한다.

- **프로세스 격리 (`mako-gui --webview-helper`)**:
  - 별도 바이너리를 늘리지 않고 [cmd/mako-gui/main.go](../../cmd/mako-gui/main.go) 진입 초기에 `--webview-helper` 플래그를 분기해(일반 GUI 초기화 전) helper 모드로 실행한다.
  - helper 프로세스는 `runtime.LockOSThread()` 후 `purego.Dlopen`으로 `libWPEWebKit-2.0.so.1`, `libwpe-1.0.so.1`, `libWPEBackend-fdo-1.0.so.1`, `libEGL.so.1`, `libglib-2.0.so.0` 심볼을 프로빙하고 독립 GLib 메인 루프를 구동한다.
  - `mako-gui`와 상속된 비공개 Unix `socketpair`(JSON-RPC 제어 + `SCM_RIGHTS` FD 전달)로 통신하며, 부모 종료(EOF) 시 helper가 즉시 정리 종료한다.
- **제로카피 DMA-BUF → Vulkan 파이프라인**:
  1. **익스포트(Helper)**: `wpe_fdo_initialize_for_egl_display` + `wpe_view_backend_exportable_fdo_create`(`export_dmabuf_resource` 콜백)로 각 커밋 프레임을 `wpe_view_backend_exportable_fdo_dmabuf_resource` (`fd`, `width`, `height`, `fourcc`, `n_planes`, `strides`, `offsets`, `modifier`)로 받아 `SCM_RIGHTS`로 `mako-gui`에 전달한다.
  2. **임포트(`ggfx` Vulkan 백엔드)**: `ggfx/zig/src/vulkan/`에 외부 DMA-BUF 이미지 임포트 API를 추가한다.
     - 필수 확장: `VK_KHR_external_memory_fd`, `VK_EXT_external_memory_dma_buf`, `VK_EXT_image_drm_format_modifier` (선형/타일드 모디파이어 검증 및 포맷 협상).
     - **명시적 동기화 및 버퍼 반환**: 임포트된 `VkImage`가 현재 프레임의 커맨드 버퍼에서 샘플링 완료된 뒤(Vulkan 펜스/타임라인 세마포어 완료 시점), `mako-gui`가 IPC로 release 메시지를 보내 helper가 `wpe_view_backend_exportable_fdo_dispatch_release_exported_image`를 호출하도록 해 프레임 티어링과 DMA-BUF FD 누수를 방지한다.
  3. **합성(`ggui`)**: 임포트된 텍스처를 일반 `*ggfx.Image`로 `widget.WebView.Paint`에서 그린다. **Wayland, X11, HiDPI, 라운딩, 스크롤, `backdrop_overlay.go` 블렌드, 툴팁·그림자·모달 모두 Airspace 문제 없이 100% 동일하게 동작한다.**
- **입력 · IME · 프록시 · 폴백 · 패키징**:
  - `ggui` 포인터(이동/클릭/휠/터치), 키보드, 커서, 클립보드, IME(`preedit`/commit) 이벤트를 helper IPC를 통해 WPE `wpe_view_backend_dispatch_*`로 전달한다.
  - 네트워크 격리: `WebKitNetworkSession`의 `webkit_network_session_set_proxy_settings` + `webkit_network_session_new_ephemeral` / 노드별 데이터 디렉터리로 macOS/Windows와 동일한 요청 단위 프록시 경계를 강제한다.
  - **우아한 폴백**: 호스트에 WPE 라이브러리나 `VK_EXT_external_memory_dma_buf`가 없으면 `Available() == false`를 보고하고 외부 브라우저(`OpenURI`)로 안전하게 폴백한다.
  - 패키징: `ggui` CLI의 기본 Wayland `Recommends`(`ggui/cmd/ggui/internal/config/config.go:402-405,461-462`)를 유지하면서, `libwpewebkit-2.0-1` / `libwpebackend-fdo-1.0-1` 등을 `Recommends`로만 추가해 미설치·헤드리스 환경 실행을 보장한다.

### 4.4 Android (`app/android`)

모바일 앱은 Kotlin 네이티브 UI를 사용하므로 본 `ggui`/`ggfx` 계층의 대상이 아니다. 원격 개발 서버 프리뷰가 필요할 경우 동일한 인증 프록시/터널 모델 위에 Kotlin `android.webkit.WebView` 화면을 별도 연결한다.

---

## 5. Mako 애플리케이션 통합 설계

### 5.1 선행 리팩터링(`tabKind` 테이블) 및 워크스페이스 탭 (`web\x00<id>`)

- **선행 구조 개선 (`tabKind` 테이블)**:
  - 현재 [difftab.go](../../internal/app/gui/difftab.go#L40-L42)의 `isSessionTab`은 배제 방식이며 [view.go](../../internal/app/gui/view.go), [lifecycle.go](../../internal/app/gui/lifecycle.go), [layoutview.go](../../internal/app/gui/layoutview.go), [multiwindow.go](../../internal/app/gui/multiwindow.go) 등 32곳에서 호출된다.
  - `web\x00`을 추가하기 전에 모든 탭 접두사(`""` 세션, `file\x00`, `diff\x00`, `ptab\x00`, `new\x00`, `web\x00`)의 속성(`persisted`, `transient`, `session`, `confirmOnClose`, `tidyable`)을 한 곳에 선언하는 `tabKind` 테이블로 리팩터링한다.
- **탭 상태 구조 (`webTab`)**:
  - `ID`(`web\x00<nanoid>`), `Kind`(일반 / 에이전트 검증 / 아티팩트), `OriginNode`(로컬이면 `""`), `RawURL`, `ProjectKey`/`Root`, `OwnerSession`(에이전트 탭 전용), `HasOpener`/`Children`(팝업 관계), `Ctrl *ggui.WebViewController`.
- **CRDT 동기화 제외 및 로컬 복원**:
  - `web\x00`은 `tabKind` 속성에 따라 `keptTab`, `isOpenTransient`, `bringBack`에서 자동 처리되어 **메시 CRDT(`WorkspaceState.Layouts`)에 절대 기록되지 않는다.**
  - 일반 사용자 탭만 로컬 파일(`$MAKO_HOME/browser-tabs.json`)에 `(SpaceID, Context, OriginNode, RedactedURL)`로 저장한다. 저장 전 URL의 **자격증명(`userinfo`)과 민감 쿼리 파라미터를 제거**하며, **에이전트 검증·아티팩트(비영속) 탭은 절대 복원하지 않는다.**
- **메모리 관리 (Tab Discard)**:
  - 활성 네이티브 인스턴스 상한(기본 6개) 및 유휴 시간(15분) 초과 시 `Ctrl.Suspend()`로 해제하되, **`window.opener`가 연결되어 있거나 자식 팝업이 열려 있는 탭은 Discard 대상에서 제외**한다.

### 5.2 레이아웃 블록 (`mako.browser`)과 CRDT 비오염 규칙

- `set_layout` / `patch_layout`([agent_layout.go](../../internal/app/daemon/agent_layout.go))은 `agent:` 블록을 거부하며, `WindowLayouts`를 모든 피어로 CRDT 복제한다. 또한 `agent:<session>/*`은 `show_ui` UI 문서이지 브라우저 호스트가 아니다.
- 따라서 **`agent:<session>/browser` 블록 개념은 도입하지 않는다.**
- [internal/wire/layoutdoc/blocks.go](../../internal/wire/layoutdoc/blocks.go)의 `BlockBrowser = "mako.browser"`는 **`NoProps()`**로 선언해 `WindowLayouts`에 어떤 URL이나 노드 정보도 쓰지 않도록 한다.
- [internal/app/gui/makoblocks.go](../../internal/app/gui/makoblocks.go)에서 `mako.browser`(`Chrome: chromePanel`, `Icon: "globe"`)는 현재 프로젝트 스코프의 로컬 브라우저 상태에 바인딩된다. 에이전트가 특정 개발 서버 프리뷰를 띄울 때는 레이아웃 문서를 수정하지 않고 전용 MCP 도구(`open_browser`)로 로컬 `web\x00` 탭을 연다.

### 5.3 노드별 인증 인프로세스 프록시 · Origin 안정성 · `openWeb` 연동

기존 [tunnel.go](../../internal/app/gui/tunnel.go)의 무인증 `127.0.0.1` TCP 스플라이스와 포트 리라이팅 방식은 ① RFC 6265 쿠키 포트 비구분으로 인한 노드 간 쿠키 오염, ② 포트 폴백 시 `localStorage`/OAuth 깨짐, ③ DNS rebinding 노출, ④ 원격 실패 시 `openExternal` 폴백 문제를 가진다.

이를 구조적으로 해결하기 위해 **인앱 브라우저의 모든 네트워크 요청을 인프로세스 인증 프록시로 라우팅**한다.

1. **노드별 데이터 스토어 + 인프로세스 인증 프록시**:
   - 각 원격 노드(`OriginNode`)는 독립된 영속 프로필(`ProfileKey = "node:" + nodeID`)과 **해당 노드 전용 프록시 인증 토큰**을 가진다.
   - WebView가 `http://localhost:3000`을 요청하면, Mako 인프로세스 프록시(`127.0.0.1:<proxyPort>`, `Proxy-Authorization` 검증)가 해당 토큰에 바인딩된 `OriginNode`의 인가된 IVNP 터널로 업스트림을 직접 연결한다.
   - **효과**:
     - 웹페이지는 원격 노드 기준의 **원본 Origin(`http://localhost:3000`)을 영구히 유지**(포트 폴백 없음, `localStorage`/HMR WebSocket/OAuth redirect URI 보존).
     - 노드 A와 노드 B, 로컬 머신의 `localhost` 쿠키가 서로 다른 데이터 스토어로 완벽히 격리됨.
     - 외부 브라우저나 타 프로세스가 프록시 포트에 접속해도 인증 토큰 없이는 즉시 거부(407/403).
     - 업스트림 라우팅은 DNS나 임의 `Host` 헤더가 아닌 토큰에 핀된 노드·인가 경로만 사용하며, **원격 노드 연결이 끊어지면 `openExternal`이나 로컬 주소로 폴백하지 않고 즉시 fail-closed 에러 페이지를 반환**한다.
2. **브라우저 크롬 UI**:
   - 뒤로/앞으로/새로고침(중지), 주소창(`widget.TextInput`), 노드/터널 배지(`[Ultra · localhost:3000]`), 줌 리셋, DevTools(`F12` / `Cmd+Opt+I`), 외부 브라우저 열기, 하단 2px 진행률 바.
3. **`openWeb(node, raw)` ([tunnel.go](../../internal/app/gui/tunnel.go)) 확장**:
   - 설정 `OpenLinksIn: "in-app" | "loopback-only" | "external"` (기본값 `"loopback-only"`).
   - 로컬 노드의 루프백 URL도 인앱 분기를 추가하고, 원격 노드의 루프백 URL은 연결 불가 시 로컬 외부 브라우저로 떨어지지 않도록 fail-closed 처리한다.
   - 외부 비웹 스킴(`mailto:`, `vscode:`, `cursor:` 등)은 [open_targets.go](../../internal/app/gui/open_targets.go)와 [internal/mesh/openforward/forward.go](../../internal/mesh/openforward/forward.go)의 스킴 허용 정책을 일원화해 확인 다이얼로그를 거친다.

### 5.4 3단계 보안 · 프로필 경계 ([artifacts-plan.md](artifacts-plan.md) 정합성)

| 구분 | 일반 개발 브라우저 (`web\x00`, `mako.browser`) | 에이전트 검증 탭 (MCP `open_browser` / `capture_browser`) | 격리 아티팩트 뷰어 ([artifacts-plan.md](artifacts-plan.md)) |
| --- | --- | --- | --- |
| 데이터 스토어 | **노드별 영속 프로필** (`ProfileKey: "node:<id>"`) | **세션별 비영속 프로필** (`ProfileKey: ""`, 영속 로그인 세션과 완전 분리) | **세션별 비영속 프로필** (`ProfileKey: ""`) |
| 요청 단위 이그레스 제어 (프록시) | 해당 노드 터널 + 일반 HTTP/HTTPS 허용 (리다이렉트·WS·서브리소스 포함 검증) | **해당 에이전트 소속 노드의 인가된 개발 포트만 허용** (GUI 로컬 `makod` 포트·타 노드·임의 인터넷 기본 차단; 외부 URL은 사용자 명시 승인 필요) | **기본 전면 차단(default-deny)** — `mako-artifact://` 커스텀 스킴만 허용, 서브리소스·리다이렉트·WS·Worker 포함 모든 외부 네트워크는 아티팩트 capability 선언 시에만 허용 |
| `file://` 및 외부 드롭 | `AllowFileURLs: false` 기본, 외부 드롭 전면 차단 | 전면 차단 | 전면 차단 |
| 외부 스킴 실행 | `CheckNavigate` + 확인 다이얼로그 | 전면 차단 | 전면 차단 |
| 권한·다운로드·브리지 | 기본 사용자 프롬프트 | 기본 전면 거부 | 기본 전면 거부 (선언된 capability만) |
| `EvalJS` / 스크린샷 | 기본 **차단** (소유자+현재 문서 Origin에 바인딩된 일회성 사용자 승인 시만 허용) | 해당 에이전트가 직접 연 탭에 한해 허용 | 아티팩트 계약이 선언한 제한된 브리지 외 차단 |
| 복원 정책 | 자격증명·민감 쿼리 제거 후 로컬 복원 | 복원 금지 | 아티팩트 버전 스토어에서 재마운트 |

> **Fail-closed 원칙**: 호스트 OS/백엔드에서 요청 단위 프록시 이그레스 강제가 불가능한 경우(예: macOS 13 이하), 에이전트 자동화 탭과 격리 아티팩트 WebView는 조용히 약화 실행하지 않고 **비활성화(`Available() == false`)**한다.

---

## 6. 단계별 구현 로드맵

1. **Phase 0 — 핵심 합성 3종 기술 스파이크 (각 1~2일, 구현 착수 게이트)**
   - **macOS Underlay 스파이크**: `ggwd` 컨테이너 뷰 + 투명 IOSurface 레이어 + 하위 `WKWebView` 히트 패스스루 검증 (실패 시 `ggfx` `metal/backend.zig` 메인 스레드 present 콜백 훅으로 확정).
   - **Windows DComp 스파이크**: `ggfx/zig/src/dx12/swapchain.zig` 루트 DComp 비주얼 노출 + `ALPHA_MODE_PREMULTIPLIED` + `ICoreWebView2CompositionController` 합성 검증.
   - **Linux DMA-BUF→Vulkan 스파이크**: `wpebackend-fdo` `export_dmabuf_resource` → `SCM_RIGHTS` → `ggfx/zig/src/vulkan/` `VK_EXT_external_memory_dma_buf` 임포트 및 릴리즈 펜스 왕복 검증.
2. **Phase 1 — `ggfx` · `ggwd` · `ggui` 호스팅 코어 (`ggfx`, `ggwd`, `ggui` 저장소)**
   - Phase 0에서 확정된 3개 OS 합성 ABI 구현 (`ggfx` Metal/DX12/Vulkan, `ggwd` 컨테이너/핸들).
   - `ggui/internal/platform/webview` 드라이버 계약 및 `MockDriver` 작성.
   - `ggui.Window`의 `nativeSlots` 라이프사이클, `Canvas.Shortcut` 불변 스냅샷, 양방향 포커스/IME/합성 `PointerLeave`, 창 간 리페어런팅·숨김/닫힘 소유권, `WindowProbe` 통합 구현.
3. **Phase 2 — macOS `WKWebView` 백엔드 (`ggui` 저장소)**
   - `purego/objc` 기반 `WKWebView`, macOS 14+ 노드별 `WKWebsiteDataStore` 및 `proxyConfigurations`, `WKUIDelegate`(`opener` 보존), `performKeyEquivalent:` + `keyDown:`, `unregisterDraggedTypes`, `setInspectable:YES` 구현.
4. **Phase 3 — Mako 코어 통합 (`mako` 저장소)**
   - `tabKind` 속성 테이블 리팩터링(`isSessionTab` 32곳 정리), `web\x00` 탭 및 논리 탭 소유권, `NoProps()` `mako.browser`, 노드별 인증 인프로세스 프록시(이그레스 정책·fail-closed 포함), `openWeb` 연동, `ggui.toml` ATS, 자격증명 제거 로컬 복원 구현.
5. **Phase 4 — Windows `WebView2` DirectComposition 백엔드 (`ggfx` · `ggui` 저장소)**
   - 아키텍처별 SDK `WebView2Loader.dll` purego 로더, `ICoreWebView2CompositionController` + `ggfx` DComp 트리 통합, 마우스/휠/터치/커서/IME/드래그 입력 라우팅, `put_AllowExternalDrop(FALSE)`, `NewWindowRequested` deferral·`opener` 유지, 프록시 및 임시 InPrivate 프로필 구현.
6. **Phase 5 — Linux `WPE WebKit` DMA-BUF → Vulkan 백엔드 (`ggfx` · `ggui` · `mako` 저장소)**
   - `mako-gui --webview-helper` 서브커맨드(`purego` WPE 프로빙, `SCM_RIGHTS` DMA-BUF 익스포트, EOF 종료), `ggfx` Vulkan DMA-BUF 임포트 및 펜스 기반 버퍼 반환, WPE 입력/IME/클립보드/프록시 연동, `.deb`/`.rpm` `Recommends` 패키징 및 미지원 환경 외부 브라우저 폴백.

---

## 7. 리스크 및 검증(테스트 · 퍼징) 전략

1. **`WindowProbe` 합성 · 라이프사이클 상태 전이 테스트 (`ggui`)**:
   - `MockDriver`로 ① 팝오버/모달/비대화형 툴팁/그림자/`backdrop_overlay` 블렌드 겹침, ② 스크롤 아웃(`containedDamage`) 및 `drawPartial`, ③ 보조 창 닫힘 시 `Close()`가 아닌 detach/reparent 보장, ④ 논리 탭 닫힘 시에만 `Close()` 호출, ⑤ `opener`/팝업 보유 탭의 Discard 보호, ⑥ `PointerLeave` 합성 발행 여부를 프레임 단위로 단정한다.
2. **입력 · 포커스 · IME 경합 테스트 (`ggui` & `mako/internal/e2e`)**:
   - WebView 포커스 중 `Cmd/Ctrl+K`(팔레트 열기) → `Escape`(WebView 복귀), `F12`/`Ctrl+Tab` 비-Cmd 단축키, IME 조합 중 포커스 전환(preedit 커밋/취소), WebView 클릭 직후 채팅 `composer` 첫 글자 누락 여부 검증.
3. **프록시 · Origin · CRDT · URL 정책 퍼징 (`homun` & `testing.F`)**:
   - 인프로세스 프록시의 `Proxy-Authorization` 누락/위조 거부, DNS rebinding·`Host` 헤더 조작 차단, 원격 노드 단절 시 fail-closed 보장, 에이전트/아티팩트 프로필의 `fetch`/WebSocket/리다이렉트/GUI 로컬 `makod` 포트 차단, `WindowLayouts` CRDT에 로컬 브라우저 URL이 절대 유입되지 않는 불변식, 로컬 복원 시 `userinfo`/민감 쿼리 제거를 `homun` 속성 테스트 및 `testing.F` 퍼징으로 검증한다.
4. **플랫폼 실기기 스모크 매트릭스**:
   - **macOS**: Retina + 1x 외장 모니터 이동, `TitlebarHidden`, `backdrop_overlay` 활성 상태 입력·렌더링, `window.open` OAuth `opener` 유지, OS 파일 드롭 차단, ATS HTTP 개발 서버 통과.
   - **Windows 11**: DirectComposition `125%`/`150%` DPI 모니터 이동, 마우스/휠/터치/IME/커서, WebView2 미설치 폴백, `NewWindowRequested` 팝업/취소 deferral.
   - **Linux**: GNOME/KDE 기본 Wayland 세션(`GGWD_PLATFORM=auto`)과 X11 세션 양쪽에서 WPE DMA-BUF→Vulkan 제로카피 렌더링·펜스 반환·메모리/FD 누수 없음 확인, WPE/DMA-BUF 미지원 환경 외부 브라우저 폴백 확인.
