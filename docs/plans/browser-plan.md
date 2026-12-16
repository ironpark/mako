# OS 네이티브 WebView 기반 인앱 브라우저 설계 및 구현 계획 (v3)

조사 기준일: 2026년 12월 7일. 2026년 12월 17일 `main` 기준(`mako v0.28.0`, `ggui v0.31.0`, `ggwd v0.9.1`, `ggfx v0.13.0` Zig 백엔드 포함)과 macOS 27.3 `WKWebView` 프록시 실측 결과를 반영해 개정. 상태: **Phase 0 검증 게이트 대기 (Phase 1+ 착수 전 실증 필수)**.

Mako 데스크톱 앱(`mako-gui`)에 각 OS의 네이티브 웹 엔진(`WKWebView`, `WebView2` DirectComposition, Linux `WPEPlatform` DMA-BUF→Vulkan)을 이용한 인앱 브라우저 탭과 레이아웃 블록(`mako.browser`)을 추가한다. 코딩 에이전트가 로컬 또는 원격 노드에서 띄운 개발 서버, 문서, 로컬 HTML 프리뷰를 외부 브라우저로 전환하지 않고 Mako 워크스페이스 안에서 확인·검증하는 것이 1차 목표다.

핵심 설계 원칙은 세 가지다.
1. **`CGO_ENABLED=0` 유지**: Mako와 하위 UI 스택(`ggui`, `ggfx`, `ggwd`)의 순수 Go 크로스 컴파일 원칙을 깨지 않는다.
2. **임시 우회 없이 최종 컴포지터/DMA 경로로 직행**: 구식 Windows HWND 호스팅이나 Linux X11 XEmbed/GTK 보조 창을 만들지 않고, 처음부터 각 OS의 최종 경로(macOS Underlay 우선 검증 + `ggfx_present_on_main_thread` 동기화, Windows DirectComposition, Linux `WPEPlatform` 2.0 DMA-BUF→Vulkan 제로카피 임포트)로 설계한다.
3. **다층 요청 단위 보안·격리 및 Fail-Closed**: `CheckNavigate`나 무인증 루프백 TCP 스플라이스에 의존하지 않고, **노드별 데이터 스토어 + 합성 서브도메인(`n-<node>.localhost`) + 인증 인프로세스 프록시 + 콘텐츠 차단/CSP/WebRTC 제한**의 다층 방어로 격리하며, 강제할 수 없는 환경에서는 제한 프로필을 비활성화한다.

---

## 1. 최신 코드베이스(`ggfx` · `ggwd` · `ggui` · `mako`) 및 실측 검증 요약

| 계층 / 모듈 | 확인된 현재 구현 및 실측 사실 | 브라우저 설계에 미치는 영향 |
| --- | --- | --- |
| 빌드 제약 (`mako`, `ggui`, `ggwd`, `ggfx`) | 전 플랫폼 `CGO_ENABLED=0` 빌드(`purego` + `syscall`, [DEVELOP.md](../../DEVELOP.md)). [ggui.toml](../../ggui.toml)은 `renderer = "zig"` 사용 | C/C++/ObjC 정적 링크 불가. GPU 합성 확장은 **`ggfx` Zig 백엔드(ABI v4) + `ggwd` + `ggui` 3개 저장소** 범위로 계획해야 함 |
| `ggfx` Zig macOS (`v0.13.0`) | 기본 표면은 2-버퍼 `IOSurface` + `CALayer.contents`(`zig/src/metal/surface.zig`, `swapchain.zig`; `CAMetalLayer`는 `GGFX_METAL_SWAPCHAIN=0` 폴백). `contentView`는 `ggwd` 뷰(`cocoa_window_darwin.go:1237`)이자 layer-hosting(`metal/ca.zig:12-22`). 메인 스레드 동기 present(`ggfx_present_on_main_thread`, `ggfx_driver.h:19-25,884`, `metal/backend.zig:2876-2894`)가 `live_resizing`에만 활성화됨. `cocoa_window_darwin.go:1237,1649,1799`가 `firstResponder`를 리셋함 | Underlay(Hole-punch)는 새 컨테이너 `contentView`와 `SwapChain.setOpaque` 동적 전환이 필요하며, Underlay에서도 구멍과 `WKWebView.setFrame:` 정렬을 위해 **`ggfx_present_on_main_thread` 일반화가 필수** |
| `ggfx` Zig Windows (`v0.13.0`) | DComp 프로브 통과 시 `WS_EX_NOREDIRECTIONBITMAP` + `CreateTargetForHwnd(hwnd, topmost=true)` + `DXGI_ALPHA_MODE_IGNORE`(`zig/src/dx12/swapchain.zig:92,119,133`). 현재 `dx12/backend.zig:2137-2138`은 투명 표면을 거부하고 `dcomp.zig:28-41`은 `SetContent`까지만 바인딩됨 | 구식 HWND 호스팅은 `topmost=true` DComp 아래에 깔려 실패 위험. `dx12` 투명 표면(`PREMULTIPLIED`) + `dcomp.zig` 형제 비주얼/클립/오프셋 확장 + `ICoreWebView2CompositionController`가 필수 |
| `ggfx` / `ggwd` Linux (`v0.13.0`, `v0.9.1`) | `GGWD_PLATFORM=auto`는 하이브리드 세션에서도 네이티브 Wayland 선택(`waylandDefaultInHybrid = true`). `ggfx` Linux Zig 백엔드는 Vulkan 1.0/1.1(`zig/src/vulkan/device.zig:12`, 현재 `VK_KHR_swapchain`만 활성, 외장 GPU 우선 선택 `device.zig:30-37`). 실패·`GGFX_DRIVER=go`·비-amd64/arm64에서는 Go OpenGL 폴백(`internal/render/graphics.go:98-124`). `PlatformRemote`는 GPU 디바이스를 열지 않음(`remote/remote.go:18-19`) | 업스트림 WPE WebKit 2.54(2026-09)는 `libwpe`/`WPEBackend-fdo`를 **공식 deprecated** 처리하고 **`WPEPlatform`(`wpe-platform-2.0`)**을 기본 API로 승격. 처음부터 `WPEPlatform` headless DMA-BUF → Vulkan 임포트(양방향 펜스·동일 DRM 렌더 노드 협상)를 주 경로로 삼되, GL 폴백/VM/미지원 GPU용 SHM `WritePixels` 경로와 외부 브라우저 폴백을 함께 정의해야 함 |
| `WKWebView` 프록시 실측 (macOS 27.3) | `WKWebsiteDataStore.proxyConfigurations` 실측 결과 **`localhost`, `127.0.0.1`, `[::1]`은 모든 옵션에서도 100% DIRECT 연결(프록시 우회)**. 반면 **`n-<node>.localhost:<port>`는 프록시(`CONNECT`)를 정상 경유하며 `isSecureContext == true`**. `applyCredential(username:password:)`는 `407 + Proxy-Authenticate: Basic`으로 무팝업 자동 인증되며 평문 HTTP도 `CONNECT`로 터널링됨 | **"원본 `http://localhost:3000` Origin 유지" 전제는 macOS에서 불가능.** 원격/제한 루프백 접근은 합성 서브도메인(`n-<node>.localhost:<port>`) + 리터럴 루프백 직행 차단(`WKContentRuleList` + `decidePolicy`)으로 전환해야 함 |
| `ggui` 프레임·가림·오버레이 (`v0.31.0`) | `Canvas.noteCover`는 텍스트·stroke·`Shadow`·`Canvas.Image` 직접 그리기([backdrop_overlay.go](../../internal/app/gui/backdrop_overlay.go))를 감지하지 못함. `backdrop_overlay.go`의 비-normal 블렌드(`multiply`/`screen` 등)와 `backdrop blur`는 `target.Image`를 샘플링함 | Underlay에서 프레임버퍼 샘플링 기능(비-normal 블렌드, blur, `ReadPixels`, `capture_browser`)은 OS 형제 뷰가 아닌 투명 구멍을 읽는다. source-over 오버레이만 자동 합성되며, 비-normal 블렌드·캡처는 엔진 스냅샷 API를 써야 함 |
| Mako 탭·창·CRDT·터널 | `isSessionTab`([difftab.go](../../internal/app/gui/difftab.go#L40-L42))은 배제 방식으로 32곳 호출. 보조 스페이스 창 닫기는 `dockOwnedPanes`/`returnPane`([multiwindow.go](../../internal/app/gui/multiwindow.go))으로 메인 창 도킹. `set_layout`/`patch_layout`([agent_layout.go](../../internal/app/daemon/agent_layout.go))은 `agent:` 블록 거부. [tunnel.go](../../internal/app/gui/tunnel.go#L108-L118)는 원격 전송 불가 시 `openExternal`로 폴백하며, 데몬 터널 RPC([internal/app/daemon/tunnel.go](../../internal/app/daemon/tunnel.go))는 노드 루프백만 다이얼 | `tabKind` 속성 테이블 리팩터링 선행, 논리 탭 소유권, `NoProps()` `mako.browser`, 원격 실패 시 fail-closed(외부 폴백 제거) 필수 |

---

## 2. 아키텍처 및 저장소 경계

브라우저 크롬(탭 바, 주소창, 뒤로/앞으로/새로고침, 노드 배지)은 모두 `ggui` 위젯으로 그려 Mako 테마(`skin`)·다국어(`i18n`)·단축키 체계를 따르고, **순수 웹 문서 뷰포트 영역만 OS 네이티브 웹 엔진에 위임**한다.

```mermaid
flowchart TD
    subgraph Mako["mako (internal/app/gui, internal/wire/layoutdoc)"]
        M1["tabKind 테이블 & web\\x00id 탭 + mako.browser (NoProps)"]
        M2["브라우저 크롬 UI / 주소창 / DevTools 액션"]
        M3["노드·정책별 인증 인프로세스 프록시 & 다층 이그레스 제어"]
    end

    subgraph GGUI["ggui (Window & widget)"]
        G1["widget.WebView (Underlay / 텍스처 / 스냅샷 폴백, 포커스·IME)"]
        G2["Window nativeHost 동기화기 (슬롯 라이프사이클, 단축키 스냅샷, 히트 스냅샷)"]
        G3["WindowProbe용 Mock 드라이버 (헤드리스 상태 전이 테스트)"]
    end

    subgraph Platform["ggui/internal/platform/webview (순수 Go 드라이버)"]
        P1["darwin: WKWebView (purego/objc, per-node DataStore & Proxy + ContentRuleList)"]
        P2["windows: WebView2 DirectComposition (공식 SDK WebView2Loader.dll via purego)"]
        P3["linux: mako-gui --webview-helper (WPEPlatform 2.0 DMA-BUF → Vulkan, SHM 폴백)"]
        P4["unsupported / remote 폴백 (로컬 일반 URL만 외부 브라우저 열기)"]
    end

    subgraph LowLevel["ggfx (Zig 백엔드 ABI v4) & ggwd"]
        L1["ggfx macOS: Underlay 투명 IOSurface + ggfx_present_on_main_thread 일반화"]
        L2["ggfx Windows: DX12 PREMULTIPLIED 스왑체인 + DComp 루트 비주얼/클립/오프셋"]
        L3["ggfx Linux Vulkan: DMA-BUF 외부 메모리/세마포어 임포트 + 버퍼별 VkImage 캐시"]
        L4["ggwd: 컨테이너 NSView / Handle / RunOnMainThread / responder 감사"]
    end

    M1 --> M2 --> G1
    M3 --> G1
    G1 --> G2 --> Platform --> LowLevel
    G3 -.-> G2
```

---

## 3. `ggui` · `ggfx` · `ggwd` 네이티브 뷰 호스팅 및 합성 설계

### 3.1 컨트롤러 및 드라이버 인터페이스

```go
// ggui/webview.go (개념 인터페이스)
type WebViewConfig struct {
    // StoreID는 (node, policy, session) 불변 조합에 1:1 매핑되는 고유 식별자.
    // 비영속 프로필(Ephemeral=true)이라도 세션/탭마다 고유 StoreID를 부여해
    // 서로 다른 제한 세션이 저장소·프록시 자격증명·프로세스 플래그를 공유하지 않게 한다.
    StoreID       string
    Ephemeral     bool
    DataDir       string // Ephemeral=false일 때 영속 저장소 루트
    InitialURL    string
    UserAgent     string
    DevTools      bool
    AllowFileURLs bool // 기본 false; 외부 OS 파일 드롭 내비게이션은 항상 차단

    // 인증 프록시 계약: 리스너/프로필 수명 주기 랜덤 자격증명(일회성 아님).
    // WebKit/Chromium은 연결마다 407 + Proxy-Authenticate: Basic 재시도로 동일 자격증명을 사용한다.
    ProxyURL   string
    ProxyUser  string
    ProxyPass  string
    Restricted bool // 에이전트 검증·아티팩트 격리 프로필: 요청 단위 이그레스 강제 불가 시 fail-closed 거부

    // BlockDirectLoopback: true면 리터럴 localhost/127.0.0.1/[::1] 직행 요청을
    // 엔진 레벨(WKContentRuleList + decidePolicy / WebView2 / WPE)에서 차단한다.
    BlockDirectLoopback bool
    DisableWebRTC       bool // Restricted=true 시 non-proxied UDP / WebRTC 우회 차단

    // CustomSchemes: 환경 초기화 시 등록. Linux helper 경계는 JSON/바이너리 IPC 브리지로 중계하며,
    // WebView2는 환경(UDF) 단위로 스킴이 등록된다.
    CustomSchemes map[string]http.Handler
    CheckNavigate func(NavigationRequest) bool // 비웹 외부 스킴 확인·차단용
}

type WebViewController struct {
    URL()       Readable[string]
    Title()     Readable[string]
    Loading()   Readable[bool]
    Progress()  Readable[float64]
    CanGoBack() Readable[bool]
    CanGoFwd()  Readable[bool]
    LastError() Readable[string]
    Available() Readable[bool]

    LoadURL(rawURL string)
    LoadHTML(html, baseURL string)
    Reload()
    Stop()
    Back()
    Forward()
    SetZoom(factor float64)
    EvalJS(ctx context.Context, script string) (string, error)
    Snapshot(ctx context.Context) (*image.RGBA, error) // capture_browser / 비-normal 블렌드용
    OpenDevTools()
    Suspend() // 네이티브 인스턴스 일시 해제(URL만 보존; opener/팝업 보유 탭 제외)
    Close()   // 논리 탭 영구 삭제 시 최종 해제
}
```

> **단축키 계약 (`Canvas.Shortcut` 스냅샷과 bare-key 보호)**: `ggui.Window`는 매 프레임 `Canvas.Shortcut`으로 등록된 단축키를 불변 스냅샷으로 게시하되, `ggui/canvas_input.go:221-227`의 **focus-trap 및 bare-key 규칙**을 그대로 유지한다. 단순 평탄 chord 목록으로 가로채면 웹페이지의 `Escape`(드롭다운/모달 닫기)까지 앱이 훔쳐가므로, 수식키가 없는 단축키는 `ggui` 측 활성 모달·포커스 트랩이 있을 때만 가로챈다.

### 3.2 플랫폼별 합성 모델과 현실적 경계

| 플랫폼 | 1순위 합성 방식 | source-over 오버레이 (모달·팝오버·툴팁·그림자) | 프레임버퍼 샘플링 (`backdrop_overlay` 비-normal 블렌드, blur, `ReadPixels`, `capture_browser`) |
| --- | --- | --- | --- |
| **Linux (Vulkan + WPE)** | **WPEPlatform 2.0 DMA-BUF → `ggfx` Vulkan 외부 텍스처** (미지원 GPU/GL 폴백 시 SHM `WritePixels`) | `ggui` 캔버스 내부 직접 페인트 — **완전한 Airspace 0** | 일반 `*ggfx.Image`이므로 **100% 네이티브 동작** |
| **macOS** | **Underlay (Hole-punch)** (`ggwd` 컨테이너 뷰 + `SwapChain.setOpaque(false)` + `ggfx_present_on_main_thread`) | OS 컴포지터가 투명 구멍 위로 자동 합성 (스냅샷 불필요) | 프레임버퍼에 투명 구멍만 있으므로 **비-normal 블렌드는 source-over로 제한하거나 스냅샷 API 사용**; `capture_browser`는 `WKWebView` 스냅샷 API 사용 |
| **Windows (10/11)** | **DirectComposition Underlay** (`ggfx` DX12 `PREMULTIPLIED` 스왑체인 + `ICoreWebView2CompositionController`) | DComp가 투명 구멍 위로 자동 합성 | macOS Underlay와 동일 (비-normal 블렌드/캡처는 스냅샷 API; `Present`와 `DComp.Commit`은 별도 트랜잭션이므로 0-프레임 보장 과장 금지) |

#### macOS Underlay 세부 설계 및 통과 조건 (Phase 0 스파이크)
- **뷰 계층 재편**: 현재 `ggwd`가 자체 뷰를 `NSWindow.contentView`로 직접 설치하고(`cocoa_window_darwin.go:1237`) `ggfx`가 layer-hosting으로 설정한다(`metal/ca.zig:12-22`). Underlay에서는 layer-backed 컨테이너 `NSView`를 `contentView`로 두고, 형제 서브뷰로 `WKWebView`(하위)와 layer-hosting `ggfx` 뷰(상위)를 배치한다. `contentView == ggwd view`를 가정하는 호출처(`exp/textinput/textinput_darwin.go:141-142`, `native_window_darwin.go:237`, `cocoa_window_darwin.go:1238`)와 `firstResponder` 리셋 지점(`cocoa_window_darwin.go:1237,1649,1799`)을 일괄 감사·수정한다.
- **투명도 동적 전환**: 창 전체를 상시 투명하게 두는 비용을 피하기 위해, 창 자체는 불투명을 유지하되 **WebView 슬롯이 마운트된 동안에만 `SwapChain.setOpaque(false)`**(`metal/swapchain.zig:70-72`)로 전환한다(전체 창 투명 블렌딩 비용은 Phase 0에서 실측).
- **Present 동기화 (Underlay에서도 필수)**: 구멍(렌더 스레드)과 `WKWebView.setFrame:`(메인 스레드)이 어긋나면 스플리터 드래그·탭 전환 시 1프레임 이상 틈이 생긴다. `ggfx`에 이미 있는 **`ggfx_present_on_main_thread`**(`ggfx_driver.h:19-25,884`, `metal/backend.zig:2876-2894`)를 `live_resizing` 외 슬롯 경계/가시성 변경 프레임에도 일반화해 같은 `CATransaction`으로 묶는다.
- **히트 테스트 및 `NSTrackingArea` 호버 누수 차단**: 상위 `ggfx` 뷰의 `hitTest:`는 UI 고루틴이 게시한 불변 가림/히트 영역 스냅샷을 메인 스레드에서 읽어, 가려지지 않은 WebView 구멍 위에서만 `nil`을 반환한다. `hitTest:`만으로는 `NSTrackingArea`의 `mouseMoved`/커서 변경을 막지 못하므로, 팝오버가 WebView 위를 덮을 때 **호버·커서 누수가 없는지**를 Phase 0 필수 통과 기준으로 둔다.
- **Snapshot-and-Hide 폴백 (Underlay 불가 시에만)**: 위젯 스코프 단위 가림 감지 + 슬롯/가림 변경 프레임 `drawWhole` 강제(`containedDamage`/`drawPartial`로 스크롤 아웃 슬롯 잔류 금지) + `ggfx_present_on_main_thread` 동기화 + 콜드/세대 불일치 시 불투명 플레이스홀더 + 상시 `backdrop_overlay` 클립 제외. (0-프레임 무결성 과장 금지.)

### 3.3 포커스 · IME · 포인터 · 드롭 · 단축키

1. **양방향 포커스 및 IME**: `ggui` ↔ 네이티브 뷰 전환 시 `firstResponder`(macOS) / `MoveFocus`(Windows) / WPE 포커스 이벤트 동기화, IME preedit commit/cancel, 눌린 modifier/key-up 상태 리셋, `Tab`/`Shift+Tab` 순환, 창별 단축키 맵([multiwindow.go](../../internal/app/gui/multiwindow.go#L914-L946)) 적용.
2. **호버/포인터 정합성**: 포인터가 네이티브 슬롯으로 진입할 때 `ggui`에 합성 `PointerLeave` 발행(버튼 호버 고착 방지).
3. **단축키**: `performKeyEquivalent:`(Cmd) + `keyDown:`(비-Cmd: `F12`, `Ctrl+Tab`, 모달 활성 시 `Escape`) 모두 처리.
4. **OS 파일 드롭 차단**: macOS `unregisterDraggedTypes`, Windows Composition은 호스트가 포워딩하지 않는 한 드롭이 전달되지 않음, Linux WPE 드롭 무시.

### 3.4 멀티윈도우 리페어런팅 · 논리 탭 소유권 · `PlatformRemote`

- **논리 탭 소유권**: 보조 스페이스 창 닫기는 탭을 닫지 않고 `returnPane`/`dockOwnedPanes`([multiwindow.go](../../internal/app/gui/multiwindow.go))로 메인 창에 도킹한다. 따라서 `WebViewController`는 **논리 `webTab`**이 소유한다. 창 닫힘·숨김(숨겨진 창은 프레임 이벤트를 받지 않음, `ggwd/internal/ui/event.go`) 시에는 절대 `Ctrl.Close()`를 부르지 않고 리스(lease) 해제·detach/suspend만 수행하며, 논리 탭이 삭제될 때만 `Ctrl.Close()`한다. 리페어런팅 시 이전 부모 창에서 온 지연 콜백은 세대 비교로 폐기한다.
- **`PlatformRemote`**: `ggfx` 리모트 드라이버는 GPU 디바이스를 열지 않고 리드백도 하지 않으므로(`remote/remote.go:18-19`), Linux DMA-BUF를 포함한 **모든 OS의 `PlatformRemote`에서 `Available() == false`**를 보고한다(로컬 일반 URL만 외부 브라우저 열기 안내).

---

## 4. OS별 네이티브 웹 엔진 백엔드 상세 설계 (`CGO_ENABLED=0`)

### 4.1 macOS (`PlatformCocoa` — `WKWebView`)

- **호출**: `/System/Library/Frameworks/WebKit.framework/WebKit`을 `purego.Dlopen` + `purego/objc`로 바인딩.
- **노드별 데이터 스토어 & 프록시 (macOS 14+)**:
  - `WKWebsiteDataStore.dataStoreForIdentifier:`(UUIDv5(`StoreID`))로 노드·정책별 저장소 분리. 비영속은 `nonPersistentDataStore`.
  - `WKWebsiteDataStore.proxyConfigurations`: `nw_proxy_config_create_http_connect` + `nw_proxy_config_set_username_and_password`(프로필 수명 주기 랜덤 자격증명, 실측 확인: `407 + Proxy-Authenticate: Basic` 무팝업 자동 인증) + `set_failover_allowed(false)` + `clear_excluded_domains`.
  - **리터럴 루프백 직행 차단 (실측 대응)**: `localhost`/`127.0.0.1`/`[::1]`은 `proxyConfigurations`를 우회해 직행하므로, 원격 노드·제한 프로필에서는 **`WKContentRuleList` + `decidePolicyForNavigationAction:`으로 리터럴 루프백 요청을 전면 차단**하고 §5.3의 `n-<node>.localhost:<port>` 합성 Authority만 프록시로 통과시킨다.
  - macOS 13 이하(per-view 프록시 미지원): 제한 프로필(`Restricted: true`) 및 원격 노드 인앱 탭은 fail-closed로 비활성화.
- **델리게이트 & 팝업**:
  - `WKUIDelegate.createWebViewWithConfiguration:`: 전달받은 `WKWebViewConfiguration`을 그대로 사용해 새 `WKWebView`를 생성·반환해 OAuth `window.opener.postMessage`를 유지(`noopener`/COOP 존중, 동일 프록시·차단 규칙 상속).
  - `setInspectable:YES` + `developerExtrasEnabled`.
  - [ggui.toml](../../ggui.toml)의 `[macos.plist]` 중첩 딕셔너리 지원 확인됨:
    ```toml
    [macos.plist.NSAppTransportSecurity]
    NSAllowsArbitraryLoadsInWebContent = true
    ```
    (ATS 예외는 웹 콘텐츠 전역이므로 실제 이그레스 제어는 프록시 + `WKContentRuleList`가 담당.)

### 4.2 Windows (`PlatformWin32` — Edge `WebView2` DirectComposition)

- **공식 SDK `WebView2Loader.dll` 번들 및 검증**:
  - 비공개 내부 ABI 대신 아키텍처별(`amd64`/`arm64`) 공식 SDK `WebView2Loader.dll`을 `repro-build.sh`에 SHA-256 해시 핀으로 번들(Microsoft Authenticode 서명 유지, `zigdriver/extract.go` 패턴으로 보호된 절대 경로 로드, `.github/workflows/release.yml:378-388,561-564`의 ZIP/setup/업데이트 패키징 포함).
- **`ggfx` DX12 DirectComposition 확장**:
  - `dx12/backend.zig:2137-2138`의 투명 표면 거부 해제, WebView 슬롯이 마운트된 동안에만 `DXGI_ALPHA_MODE_PREMULTIPLIED`로 스왑체인 재생성(구멍 외 모든 `ggui` 픽셀의 `alpha == 1` 보장 검증; `ProcessFailed`/Suspend/첫 프레임 전에는 즉시 구멍을 닫아 바탕화면 투과 방지).
  - `dx12/dcomp.zig:28-41`을 확장해 루트 컨테이너 `IDCompositionVisual` 아래 형제 비주얼(`AddVisual`, 오프셋, 클립)을 배치하고 `ICoreWebView2CompositionController.put_RootVisualTarget` 연결. `Present`와 `DComp.Commit`은 별도 트랜잭션이므로 커밋 소유 스레드를 단일화하고 0-프레임 원자성 과장은 배제. DComp 프로브 실패 시(`dx12/swapchain.zig:92,158-185`) `Available() == false` 보고.
- **입력 · 접근성 · 환경/프로필 · 프록시**:
  - Composition 입력 포워딩: `SendMouseInput`/`SendPointerInput`(move/leave/capture/wheel/touch/pen), `add_CursorChanged`, `MoveFocus`, `NotifyParentWindowPositionChanged`, IME 라우팅, 그리고 `ICoreWebView2CompositionController` UIA 자동화 공급자를 `ggui/internal/platform/a11ybridge/windows.go`에 연결.
  - **환경(UDF) 격리 및 프록시 인증**: `--proxy-server=http://127.0.0.1:<port> --proxy-bypass-list=<-loopback>`는 브라우저 프로세스(UDF) 단위이므로 **서로 다른 `(node, policy)`마다 별도 UDF**를 할당한다. 비영속 프로필은 `IsInPrivateModeEnabled(TRUE)` + 고유 임시 UDF를 사용하고, **`BrowserProcessExited` 이벤트 수신 후 삭제** + 앱 시작 시 크래시 잔여 임시 UDF 청소(sweep)를 수행한다.
  - **`BasicAuthenticationRequested` 핸들러**: 탐색 전(팝업 포함) 등록하며, 요청 `Uri`가 **정확히 해당 프로필의 프록시 URI와 일치할 때만** `ProxyUser`/`ProxyPass`를 응답한다(원본 서버 `401`에 프록시 토큰 절대 전송 금지, 재시도 횟수 제한 및 OS 로그인 팝업 취소). WebView 없이 발생하는 브라우저 프로세스 백그라운드 트래픽(업데이터 등)은 프록시에서 안전하게 차단(407/403)한다.
  - 팝업(`add_NewWindowRequested`): `get_Deferral` 획득 후 동일 환경·프로필의 미탐색(unnavigated) 새 WebView2를 `put_NewWindow`로 연결, 취소·닫힘 시에도 deferral 반드시 완료.

### 4.3 Linux (`PlatformWayland` & `PlatformX11` — `WPEPlatform` 2.0 DMA-BUF → Vulkan)

X11 XEmbed나 GTK 보조 창은 도입하지 않고, 업스트림 기본 API인 **`WPEPlatform` (`wpe-platform-2.0`, WPE WebKit 2.54+) headless DMA-BUF → `ggfx` Vulkan 외부 메모리 임포트**로 직행한다.

- **프로세스 격리 (`mako-gui --webview-helper`)**:
  - [cmd/mako-gui/main.go](../../cmd/mako-gui/main.go#L25-L31)에서 kitty/일반 GUI 초기화보다 **먼저** `--webview-helper`를 분기해 `runtime.LockOSThread()` 후 독립 GLib 메인 루프를 구동한다.
  - `purego.Dlopen`으로 `libWPEWebKit-2.0.so.1` + `libWPEPlatform-2.0.so.0` 심볼을 프로빙한다(GObject 생성은 varargs를 피해 `g_object_new_with_properties` 사용, 콜백 테이블/핸들은 GC 이동 방지 고정, 모든 WPE/GLib 호출은 메인 루프 스레드로 직렬화). Debian 13(WPE 2.48) 등 레거시 배포판 호환이 필요할 때만 `WPEBackend-fdo` 런타임 폴백을 추가하되 정확한 심볼(`wpe_view_backend_exportable_fdo_dispatch_release_buffer` + 매 프레임 필수 `wpe_view_backend_exportable_fdo_dispatch_frame_complete`)을 사용한다.
  - 상속된 비공개 Unix `socketpair`(JSON-RPC 제어 + `SCM_RIGHTS` FD 전달 + 커스텀 스킴 IPC 중계)로 통신하며 부모 종료(EOF) 시 helper가 즉시 종료한다.
- **제로카피 DMA-BUF → Vulkan 임포트 및 양방향 동기화**:
  1. **동일 GPU 디바이스 & 모디파이어 협상**: `ggfx` Vulkan(`zig/src/vulkan/device.zig:30-37`)이 선택한 물리 디바이스의 DRM 렌더 노드(`VK_EXT_physical_device_drm`)와 지원 포맷·DRM 모디파이어 목록을 helper에 전달한다. helper는 **동일 DRM 렌더 노드**로 `wpe_display_headless_new()`(또는 매칭 GBM `EGLDisplay`)를 초기화해 하이브리드 노트북의 교차 GPU 임포트 실패를 막는다.
  2. **익스포트 및 Producer→Consumer 동기화**: helper는 콜백 메타데이터(fds, width, height, fourcc, planes, strides, offsets, modifiers)를 복사하고 리소스를 세대(generation) 키로 보유하며, 비동기 `SCM_RIGHTS` 전송을 위해 빌린 FD를 `dup`한다(전송·임포트 실패 시 즉시 `close`). Vulkan은 dma-buf 암묵적 펜스를 자동 대기하지 않으므로, **`DMA_BUF_IOCTL_EXPORT_SYNC_FILE` → `VK_KHR_external_semaphore_fd`**(미지원 커널은 dma-buf `poll` 폴백)로 프로듀서 쓰기 완료를 대기한 뒤 샘플링한다.
  3. **Vulkan 확장 및 ABI v4 (`ggfx`)**: `zig/src/vulkan/device.zig`에 `VK_KHR_external_memory_fd`, `VK_EXT_external_memory_dma_buf`, `VK_EXT_image_drm_format_modifier`, `VK_KHR_external_semaphore_fd`, `VK_EXT_queue_family_foreign`, `VK_EXT_physical_device_drm`을 조건부 활성화하고, `ggfx_driver.h` ABI v4 + Go 측 외부 비관리 이미지 타입(아틀라스 제외, **프레임별이 아닌 버퍼별 `VkImage` 캐시**) 및 foreign queue ownership/layout 전이를 추가한다.
  4. **안전한 Consumer→Producer 버퍼 반환**: `ggui`의 `skipFrame`/`drawPartial`에서 동일 버퍼가 여러 프레임 재사용될 수 있으므로 단일 프레임 펜스 직후 해제하지 않는다. **새 버퍼로 교체되고 이전 버퍼를 참조한 마지막 GPU 커맨드 버퍼가 완료된 시점**(또는 소유 텍스처로 복사 직후)에만 release IPC를 보내 helper가 버퍼를 해제하게 한다.
- **GL 폴백 / 미지원 GPU 처리 및 패키징**:
  - `ggfx` Go OpenGL 폴백(`GGFX_DRIVER=go`, 비-amd64/arm64), VM, 또는 DMA-BUF 모디파이어 임포트 미지원 드라이버(예: NVIDIA 독점 드라이버 일부 구성)에서는 동일 helper + `WPEBuffer` SHM(`WritePixels` → 일반 `ggfx.Image`) 폴백을 두고, WPE 라이브러리 자체가 없으면 로컬 일반 URL에 한해 외부 브라우저(`OpenURI`)로 폴백한다.
  - 네트워크 격리: `WebKitNetworkSession`의 `CUSTOM` 프록시 설정(빈 ignore list, 로드 전 적용) + `webkit_network_session_new_ephemeral` / 노드별 데이터 디렉터리 + 프록시 전용 인증 챌린지 처리.
  - 패키징: `ggui` CLI의 기본 Wayland `Recommends`(`ggui/cmd/ggui/internal/config/config.go:402-405,461-462`)를 보존하면서 WPE 런타임 패키지를 `Recommends`로만 추가.

### 4.4 Android (`app/android`)

모바일 앱은 Kotlin 네이티브 UI이므로 본 데스크톱 계층의 대상이 아니며, 필요 시 동일한 인증 프록시 정책 위에 Kotlin `android.webkit.WebView` 화면을 별도 연결한다.

---

## 5. Mako 애플리케이션 통합 설계

### 5.1 선행 리팩터링(`tabKind` 테이블) 및 워크스페이스 탭 (`web\x00<id>`)

- **선행 리팩터링**: [difftab.go](../../internal/app/gui/difftab.go#L40-L42)의 배제식 `isSessionTab`(32곳) 및 `keptTab`/`isOpenTransient`/`bringBack`·[view.go](../../internal/app/gui/view.go)·[lifecycle.go](../../internal/app/gui/lifecycle.go)·[multiwindow.go](../../internal/app/gui/multiwindow.go)의 접두사 분기를 단일 `tabKind` 속성 테이블(`persisted`, `transient`, `session`, `confirmOnClose`, `tidyable`)로 통합한 뒤 `web\x00` 행을 추가한다.
- **`webTab` 상태 및 로컬 복원**:
  - `ID`(`web\x00<nanoid>`), `Kind`(일반 / 에이전트 검증 / 아티팩트), `OriginNode`, `RawURL`, `ProjectKey`/`Root`, `OwnerSession`, `HasOpener`/`Children`, `Ctrl *ggui.WebViewController`.
  - CRDT(`WorkspaceState.Layouts`)에는 절대 기록하지 않는다. 일반 사용자 탭만 `$MAKO_HOME/browser-tabs.json`에 저장하되 **`userinfo` 자격증명과 민감 쿼리 파라미터를 제거**하며, **에이전트 검증·아티팩트 탭은 절대 복원하지 않는다.**
  - **Tab Discard (상한 6개, 유휴 15분)**: `window.opener`가 연결되거나 자식 팝업이 열려 있는 탭은 Discard 대상에서 제외한다.

### 5.2 레이아웃 블록 (`mako.browser`) — CRDT 비오염

- `agent:<session>/browser` 블록 개념은 폐기한다([agent_layout.go](../../internal/app/daemon/agent_layout.go)가 `agent:`를 거부하며 `show_ui`는 Android 포함 전체 프론트엔드로 스트리밍됨).
- [internal/wire/layoutdoc/blocks.go](../../internal/wire/layoutdoc/blocks.go)에 `BlockBrowser = "mako.browser"`를 **`NoProps()`**로 선언해 `WindowLayouts` CRDT에 어떤 URL·노드 정보도 쓰지 않도록 하고, [internal/app/gui/makoblocks.go](../../internal/app/gui/makoblocks.go)에서 현재 프로젝트 스코프의 로컬 브라우저 뷰를 바인딩한다.

### 5.3 합성 루프백 Authority(`n-<node>.localhost`) + 인증 인프로세스 프록시

macOS 실측에서 `WKWebsiteDataStore.proxyConfigurations`가 리터럴 `localhost`/`127.0.0.1`/`[::1]`을 우회함이 확인되었으므로, 모든 플랫폼에서 일관된 **합성 노드 Authority + 요청 단위 인증 프록시** 모델을 채택한다.

1. **원격·로컬 루프백 매핑**:
   - 원격 노드 `nodeID`의 개발 서버 `http://localhost:3000`은 인앱 브라우저에서 **`http://n-<nodeSlug>.localhost:3000`**(실측: `WKWebView` 프록시 경유 + `isSecureContext == true` + Origin 단위 노드별 쿠키 자동 격리)으로 연다.
   - **트레이드오프 명시**: Origin이 리터럴 `localhost:3000`과 다르므로, 리터럴 `localhost`만 허용하는 엄격한 CORS allowlist나 외부 OAuth redirect URI가 필요한 경우 사용자가 툴바의 "외부 브라우저로 열기"로 전환할 수 있게 한다.
2. **인프로세스 인증 프록시 계약**:
   - 각 `(node, policy, session)` 불변 조합은 **고유 리스너(또는 고유 프로필 수명 주기 랜덤 `ProxyUser`/`ProxyPass`)**에 바인딩된다(일회성 토큰 아님).
   - 프로토콜 지원: 평문 절대 URI HTTP, WebSocket `101` 양방향 업그레이드, `CONNECT`(HTTPS 및 macOS 평문 HTTP/WS/WSS 터널링). **단, `CONNECT`는 authority(`host:port`)만 보이므로 HTTP 경로·헤더 단위 검사는 평문 비-CONNECT 요청에만 적용됨을 명시**한다.
   - 인증 흐름: 미인증 요청에는 반드시 **`407 Proxy Authentication Required` + `Proxy-Authenticate: Basic`**을 반환하고(403 금지), 업스트림 전달 전 `Proxy-Authorization` 헤더를 제거한다.
   - 업스트림 핀닝 & Fail-Closed: `n-<nodeSlug>.localhost:<port>` 요청은 DNS 조회나 `Host` 헤더 조작과 무관하게 **해당 토큰에 바인딩된 활성 인가 IVNP 노드 터널**로만 다이얼한다. 원격 노드가 끊기면 진행 중 터널을 즉시 닫고 fail-closed 에러를 반환하며, [tunnel.go](../../internal/app/gui/tunnel.go#L108-L118)의 원격 실패 → `openExternal` 폴백을 제거한다.
   - 자가서명 HTTPS 개발 서버: 로컬/노드 개발 서버의 자가서명 인증서 오류에 대해 3대 엔진 공통의 명시적 1회 예외/경고 UX를 제공한다.
   - 비루프백 요청 이그레스 정의: 일반 개발 브라우저 프로필의 비루프백 호스트(예: 외부 CDN/문서)는 GUI 머신의 일반 네트워크로 이그레스한다(데몬 터널 RPC [internal/app/daemon/tunnel.go](../../internal/app/daemon/tunnel.go)는 노드 루프백만 다이얼).
3. **크롬 UI 및 `openWeb` 정책**:
   - `OpenLinksIn: "in-app" | "loopback-only" | "external"` (기본값 `"loopback-only"`).
   - 외부 비웹 스킴(`mailto:`, `vscode:`, `cursor:` 등)은 [open_targets.go](../../internal/app/gui/open_targets.go)와 [internal/mesh/openforward/forward.go](../../internal/mesh/openforward/forward.go)의 거부/허용 규칙을 일원화해 확인 다이얼로그를 거친다.

### 5.4 3단계 다층 보안 · 프로필 경계 ([artifacts-plan.md](artifacts-plan.md) 정합성)

프록시 단독으로는 WebKit DNS prefetch, macOS/Windows WebRTC UDP, WebTransport/QUIC 우회를 막지 못하므로 제한 프로필은 **4중 다층 방어**를 적용한다.

| 구분 | 일반 개발 브라우저 (`web\x00`, `mako.browser`) | 에이전트 검증 탭 (MCP `open_browser` / `capture_browser`) | 격리 아티팩트 뷰어 ([artifacts-plan.md](artifacts-plan.md)) |
| --- | --- | --- | --- |
| 저장소 (`StoreID`) | 노드별 영속 프로필 | 세션별 고유 비영속 프로필 | 세션별 고유 비영속 프로필 |
| 1차: 인증 프록시 (authority 단위) | 해당 노드 `n-<node>.localhost:<port>` + 일반 외부 HTTP/HTTPS 허용 | **해당 에이전트 소속 노드의 인가 포트만 허용** (GUI 로컬 `makod`·타 노드·외부 인터넷 기본 차단) | **기본 전면 차단(default-deny)** — 아티팩트 capability 선언 시에만 허용 |
| 2차: 리터럴 루프백 차단 | 원격 노드 프로필에서 `localhost`/`127.0.0.1`/`[::1]` 직행 차단(`WKContentRuleList` + `decidePolicy`) | 리터럴 루프백 전면 차단 | 리터럴 루프백 전면 차단 |
| 3차: CSP & 스킴 | `AllowFileURLs: false`, 외부 드롭 차단 | `AllowFileURLs: false`, 외부 드롭·외부 스킴 전면 차단 | `mako-artifact://` 핸들러가 엄격한 `Content-Security-Policy` 헤더 주입, `file://`·외부 스킴 차단 |
| 4차: 비프록시 우회 차단 | 기본 유지 | **WebRTC non-proxied UDP 비활성화 / WebRTC 차단**, 권한·다운로드·브리지 기본 거부 | **WebRTC·권한·다운로드·브리지 전면 거부** (선언된 capability 제외). 잔여 우회(예: OS DNS prefetch) 위험은 문서화하고 차단 불가 백엔드는 비활성화 |
| `EvalJS` / 스크린샷 | 기본 차단 (소유자+현재 문서 Origin 바인딩 일회성 사용자 승인 시만) | 해당 에이전트 소유 검증 탭에 한해 허용 | 아티팩트 계약이 선언한 제한된 브리지 외 차단 |
| 복원 & 폴백 | 자격증명/민감 쿼리 제거 후 복원; 로컬 일반 URL만 외부 브라우저 폴백 | 복원 금지; 강제 불가 시 비활성화(외부 폴백 금지) | 아티팩트 스토어 재마운트; 강제 불가 시 비활성화(외부 폴백 금지) |

---

## 6. 단계별 구현 로드맵

1. **Phase 0 — 핵심 검증 게이트 (Phase 1+ 착수 전 모두 통과 필수)**
   - **Gate 0A — 3대 엔진 루프백·프록시 라우팅 매트릭스**: macOS(`WKWebView`), Windows(`WebView2`), Linux(`WPEPlatform` 2.0)에서 `localhost` / `127.0.0.1` / `[::1]` / `n-<node>.localhost` × HTTP / HTTPS / WS / `fetch` / Worker, 콜드·웜 `407` 자동 인증, 원본 `401` 토큰 비유출, 동일 포트 동시 카나리 서버(노드 A / 노드 B / 로컬), 프록시 다운 시 0건 직행·0건 팝업 검증.
     - **macOS 실측 통과 (2026-12-17, macOS 27.3 arm64)**: `n-nodea.localhost` HTTP/자가서명 HTTPS/`fetch`/WS/WSS/Worker 전부 `CONNECT` 경유 + `isSecureContext == true`, 동일 포트 Node A/B 쿠키·프록시 완전 격리, 콜드·웜 `407` 무팝업 자동 인증(연결마다 407→200 재시도 확인 → 프로필 수명 주기 자격 증명 필수), 원본 `401` 토큰 비유출, 프록시 다운 0건 직행, 영속 `WKWebsiteDataStore(forIdentifier:)` 및 `purego`용 `nw_proxy_config_*` C API 동작 확인. 대조군(규칙 없음) 11건 로컬 카나리 직행 벡터(`localhost`, `127.1`, `0177.0.0.1`, `[0:0:0:0:0:0:0:1]`, `HTTP://LOCALHOST`, `ws://`, `sendBeacon`, `EventSource`, `<iframe>`, `Worker fetch/WS`) 및 `2130706433`/`0x7f000001`/`[::ffff:127.0.0.1]`/`0.0.0.0`/`localhost.`/`302` 리다이렉트 전부 `WKContentRuleList` + `decidePolicy`로 로컬 카나리 0건 차단. WebRTC STUN UDP 우회(3패킷) 실측 및 `WKUserScript(atDocumentStart, allFrames)`(`about:blank`/`srcdoc` iframe 포함) + `peerConnectionEnabled=false`로 0패킷 차단 확인. **구현 시 유의 실측 제약**: ① `WKContentRuleList` 정규식은 `|` 분기 및 `{m,n}` 반복 미지원(구분자/끝 규칙 분리·자릿수 전개 필수), ② `decidePolicyFor`에서 직접 `load()`를 `.cancel`하면 `didFailProvisionalNavigation`이 호출되지 않으므로(리다이렉트 취소는 `WKErrorDomain 102` 호출) `.cancel` 시점에 탐색 상태 머신을 즉시 종결해야 함.
     - Windows(`WebView2`), Linux(`WPEPlatform` 2.0): 미실측 (각 OS 환경에서 수행 예정).
   - **Gate 0B — macOS Underlay + `ggfx_present_on_main_thread` 스파이크 (3~5일)**: 컨테이너 `contentView` 리팩터링, `SwapChain.setOpaque` 토글, `firstResponder` 리셋 감사, `NSTrackingArea` 호버 누수 없음, 전체 창 투명 블렌딩 비용 실측. (실패 시 Snapshot-and-Hide 폴백 확정.)
     - **macOS 실측 통과 — Underlay 확정 (2026-12-17, macOS 27.3 arm64, Apple M5 Ultra, Retina 2x)**:
       - **합성 실픽셀 검증**: `NSWindow.isOpaque = true`를 유지한 채 `ContainerView(wantsLayer=true)` 아래 `WKWebView`(하단) + `GgfxLeafView`(상단, layer-hosting `CALayer.isOpaque=false`) 배치 시 구멍으로 라이브 `WKWebView`가 투과되고 반투명 `ggfx` 팝오버가 위로 알파 블렌딩됨(`screencapture -l` 픽셀 검증 완료), `TitlebarHidden` 트래픽 라이트(`NSTitlebarView`) 정상 유지.
       - **동기 `CATransaction` & 동적 `isOpaque`**: 60회 연속 리사이즈/이동 단일 `CATransaction` 커밋 `p50=6.97ms / p95=7.62ms`, `CALayer.isOpaque` `false↔true` 재생성 없이 동적 전환 확인. `ggfx/zig/src/metal/backend.zig`의 기존 `MainThreadMode.deferred` + `presentOnMainThread` 경로를 일반화해 연결 가능.
       - **호버 누수 & 포커스**: `WKWebView`가 `firstResponder`여도 팝오버 위에서 `GgfxLeafView.hitTest:`가 `self`를 반환하면 `WKWebView`로의 `mousemove` 누수 **0건** 확인. 팝오버 클릭 시 즉시 `makeFirstResponder(leaf)` + `WKWebView` `blur` + 직후 첫 `keyDown` 0글자 누락 확인. **구현 시 유의 실측 제약**: `GgfxLeafView`의 전체 영역 `NSTrackingArea`는 `hitTest == nil`인 구멍 내부에서도 `mouseMoved:`/`cursorUpdate:`를 수신할 수 있으므로 `ggwd` `GLFWContentView`에서 구멍 영역 필터링 + 진입 시 합성 `PointerLeave` 발행 필수, `cocoa_window_darwin.go:1649,1799`의 `makeFirstResponder`는 자식 뷰가 이미 포커스 중일 때 덮어쓰지 않도록 가드 필수.
       - **2560×1600 Retina 전체 창 투명 블렌딩 비용 (180프레임)**: Opaque 베이스라인 `142.5 fps (gpu p50=0.05ms, present p50=0.04ms)` vs Transparent+라이브 `WKWebView` `144.0 fps (gpu p50=0.05ms, present p50=0.04ms)` vs Transparent+동기 `CATransaction` `143.2 fps (gpu p50=0.05ms, present p50=0.04ms)` — 측정 오버헤드 0ms.
   - **Gate 0C — Windows DX12 DComp 스파이크 (3~5일)**: `dx12/backend.zig` 투명 표면 + `PREMULTIPLIED` 스왑체인 + `dcomp.zig` 형제 비주얼/클립 + `ICoreWebView2CompositionController` 입력·커서 검증.
   - **Gate 0D — Linux `WPEPlatform` 2.0 DMA-BUF → Vulkan 스파이크 (4~6일)**: `purego`로 `wpe_display_headless_new()` + GObject 서브클래싱/버퍼 수신, `VK_EXT_physical_device_drm` 동일 렌더 노드 매칭, `DMA_BUF_IOCTL_EXPORT_SYNC_FILE` → `VK_KHR_external_semaphore_fd` → `ggfx` Vulkan 임포트 및 버퍼 교체 후 릴리즈 왕복 검증.
2. **Phase 1 — `ggfx`(ABI v4) · `ggwd` · `ggui` 호스팅 코어 (`ggfx`, `ggwd`, `ggui` 저장소)**
   - Phase 0에서 확정된 3개 OS 합성 ABI 구현 (`ggfx` Metal/DX12/Vulkan, `ggwd` 컨테이너/responder 수정).
   - `ggui/internal/platform/webview` 드라이버 계약, `MockDriver`, `Canvas.Shortcut`(bare-key 보호) 및 히트 영역 불변 스냅샷, 양방향 포커스/IME/합성 `PointerLeave`, 논리 탭 리페어런팅·소유권, `WindowProbe` 통합 구현.
3. **Phase 2 — macOS `WKWebView` 백엔드 (`ggui` 저장소)**
   - `purego/objc`, macOS 14+ 노드별 `WKWebsiteDataStore`·`proxyConfigurations`·`WKContentRuleList`, `WKUIDelegate`(`opener` 보존), `performKeyEquivalent:` + `keyDown:`, `unregisterDraggedTypes`, `setInspectable:YES` 구현.
4. **Phase 3 — Mako 코어 통합 (`mako` 저장소)**
   - `tabKind` 테이블 리팩터링(`isSessionTab` 32곳 정리), `web\x00` 탭 및 논리 탭 소유권, `NoProps()` `mako.browser`, `n-<node>.localhost` 합성 매핑 + 인증 인프로세스 프록시(이그레스 4중 방어·fail-closed·자가서명 인증서 UX), `openWeb` 연동(원격 외부 폴백 제거), `ggui.toml` ATS, 자격증명 제거 로컬 복원 구현.
5. **Phase 4 — Windows `WebView2` DirectComposition 백엔드 (`ggfx` · `ggui` 저장소)**
   - 해시 핀·서명 검증된 아키텍처별 SDK `WebView2Loader.dll` purego 로더 및 릴리즈 패키징, `ICoreWebView2CompositionController` + `ggfx` DComp 트리, 입력/커서/IME/UIA(`a11ybridge/windows.go`), UDF 격리 + `BasicAuthenticationRequested`(프록시 URI 일치 검증) + `BrowserProcessExited` 임시 UDF 청소, `NewWindowRequested` deferral·`opener` 유지.
6. **Phase 5 — Linux `WPEPlatform` 2.0 DMA-BUF → Vulkan 백엔드 (`ggfx` · `ggui` · `mako` 저장소)**
   - `cmd/mako-gui/main.go` 조기 `--webview-helper` 분기(`SCM_RIGHTS` DMA-BUF + `DMA_BUF_IOCTL_EXPORT_SYNC_FILE` + 커스텀 스킴 IPC + EOF 종료), `ggfx` Vulkan DMA-BUF 임포트·버퍼별 `VkImage` 캐시·안전한 릴리즈 펜스, WPE 입력/IME/클립보드/프록시 연동, GL 폴백/미지원 GPU용 SHM `WritePixels` 경로, `Recommends` 패키징.

---

## 7. 리스크 및 검증(테스트 · 퍼징) 전략

1. **`WindowProbe` 합성 · 라이프사이클 상태 전이 테스트 (`ggui`)**:
   - `MockDriver`로 ① 모달/팝오버/툴팁/그림자/source-over 오버레이 교차, ② 비-normal `backdrop_overlay` 블렌드 시 스냅샷/제외 규칙 적용, ③ 스크롤 아웃(`containedDamage`)·`drawPartial` 시 슬롯 잔류 없음, ④ 보조 창 닫힘(`dockOwnedPanes`) 시 `Close()` 금지 및 논리 탭 삭제 시에만 `Close()` 호출, ⑤ `opener`/팝업 보유 탭 Discard 보호, ⑥ 합성 `PointerLeave` 발행 검증.
2. **입력 · 포커스 · IME 경합 테스트 (`ggui` & `mako/internal/e2e`)**:
   - `Cmd/Ctrl+K` → `Escape`, 웹페이지 내부 `Escape`(앱이 훔치지 않음), `F12`/`Ctrl+Tab`, IME preedit 중 포커스 전환, WebView 클릭 직후 채팅 `composer` 첫 글자 누락 여부 검증.
3. **프록시 · 이그레스 · CRDT · URL 정책 퍼징 (`homun` & `testing.F`)**:
   - `407` 인증 누락/위조 거부, 원본 `401`에 프록시 토큰 비유출, DNS rebinding·`Host` 조작 차단, 원격 단절 시 fail-closed(0건 로컬 폴백), 동일 포트 A/B/로컬 카나리 서버 교차 격리, 에이전트/아티팩트 탭의 리터럴 `localhost`/`makod` 포트/WebRTC 차단, `WindowLayouts` CRDT 비오염, 로컬 복원 시 `userinfo`/민감 쿼리 제거를 `homun` 및 `testing.F`로 검증.
4. **플랫폼 실기기 스모크 매트릭스**:
   - **macOS**: Retina + 1x 외장 모니터 이동, `TitlebarHidden`, 팝오버 아래 `NSTrackingArea` 호버 누수 없음, `window.open` OAuth `opener` 유지, OS 파일 드롭 차단, `n-<node>.localhost` 프록시 경유 및 리터럴 `localhost` 차단 확인.
   - **Windows 11**: DirectComposition `125%`/`150%` DPI 이동, 마우스/휠/터치/IME/커서/UIA 스크린리더, WebView2 미설치 폴백, `BasicAuthenticationRequested` 무팝업 인증, `BrowserProcessExited` 후 임시 UDF 삭제 확인.
   - **Linux**: GNOME/KDE 기본 Wayland(`GGWD_PLATFORM=auto`) 및 X11에서 `WPEPlatform` 2.0 DMA-BUF→Vulkan 제로카피 렌더링·동기화 아티팩트 없음·버퍼/FD 누수 없음, `GGFX_DRIVER=go` SHM 폴백, WPE 미지원 환경 외부 브라우저 폴백 확인.
