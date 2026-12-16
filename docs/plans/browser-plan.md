# OS 네이티브 WebView 기반 인앱 브라우저 설계 및 구현 계획

조사 기준일: 2026년 12월 7일. 버전 및 아키텍처 전제는 2026년 12월 17일 `main` 기준으로 정정·보완 (`mako v0.28.0`, `ggui v0.31.0`, `ggwd v0.9.1`, `ggfx v0.13.0`). 상태: 구현 전 설계안.

Mako 데스크톱 앱(`mako-gui`)에 각 OS의 기본 WebView(`WKWebView`, `WebView2`, `WebKitGTK` / `WPE WebKit`)를 이용한 인앱 브라우저 탭과 레이아웃 블록(`mako.browser`)을 추가한다. 코딩 에이전트가 로컬 또는 원격 노드에서 띄운 개발 서버, 문서, 로컬 HTML 프리뷰를 외부 브라우저로 전환하지 않고 Mako 워크스페이스 안에서 바로 확인·검증하는 것이 1차 목표다.

핵심 제약은 두 가지다. 첫째, Mako와 하위 UI 스택(`ggui`, `ggfx`, `ggwd`)의 **`CGO_ENABLED=0` 순수 Go 크로스 컴파일 원칙**을 깨지 않아야 한다. 둘째, GPU 스왑체인 위에 모든 모달·팔레트·팝오버를 직접 그리는 `ggui` 렌더링 구조에서 네이티브 자식 뷰가 UI를 가리는 **Airspace(Z-order) 문제와 포커스·단축키 탈취 문제를 임시방편이 아닌 프레임워크 수준(`ggui`)에서 근본적으로 해결**해야 한다.

---

## 1. 최신 코드베이스(`ggwd` · `ggui` · `mako`) 검증 요약

설계 전제 조건을 현재 저장소 코드와 대조한 결과는 다음과 같다.

| 계층 / 모듈 | 확인된 현재 구현 | 브라우저 설계에 미치는 영향 |
| --- | --- | --- |
| 빌드 제약 (`mako`, `ggui`, `ggwd`) | 전 플랫폼 `CGO_ENABLED=0` 빌드. 네이티브 호출은 `ebitengine/purego`(`objc` 포함)와 `syscall`만 사용 ([DEVELOP.md](../../DEVELOP.md)) | C/C++/ObjC 래퍼 정적 링크(`webview/webview`, `wails` cgo 등) 사용 불가. 모든 OS WebView 바인딩을 `purego` / COM vtable 직접 호출 또는 별도 helper 프로세스로 구성해야 함 |
| `ggwd/native` (`v0.9.1`) | `CurrentPlatform()`이 `cocoa`, `win32`, `x11`, `wayland`, `browser`, `remote` 구분. `Handle(w)`는 `NSWindow*` / `HWND` / `X11 Window` 반환(Wayland·Remote는 `0`). Wayland 전용 `WaylandDisplay()`, `WaylandSurface(w)`, `ExportWaylandHandle(w)` 제공 | 플랫폼별 백엔드 분기 기반은 이미 완비됨. 단, `PlatformWayland`(순수 Wayland)와 `PlatformRemote`(`ggui dev` 뷰어 등)에서는 `Handle(w) == 0`이므로 별도 경로가 필수 |
| 스레드 모델 (`ggwd`) | `RunOnMainThread(f)`가 OS 메인 스레드 실행을 보장하며 macOS에서는 `autoreleasepool`로 감쌈. 멀티스레드 모드에서 프레임 렌더링은 별도 렌더 스레드에서 수행 | 모든 OS WebView 생성·이동·제거·스냅샷 호출은 `ggwd.RunOnMainThread`를 통해 직렬화하고, 가시성 전환은 GPU 프레임 present와 트랜잭션 동기화해야 함 |
| macOS 백엔드 (`ggwd`) | `native_window_darwin.go`에서 `w.platform.view`(`contentView`) 위에 `GGWDAccessibilityView`를 `objc.RegisterClass` + `addSubview:`로 올리는 패턴이 이미 검증됨. `mako`는 `TitlebarHidden: true` 사용 | `WKWebView`를 동일하게 `contentView` 서브뷰로 부착 가능. AppKit 하단 원점(`y = H - rect.Y - rect.H`) 변환과 상단 신호등(Traffic Lights) 영역 비침범 보장 필요 |
| Windows 백엔드 (`ggwd` / `ggui`) | `win32_window_windows.go`가 `_WS_CLIPSIBLINGS \| _WS_CLIPCHILDREN` 스타일로 창 생성. 드래그 초기화 시 `OleInitialize(0)`(STA) 호출. `ggui/internal/platform/win32`에 순수 Go COM 패턴 존재 | 부모 `HWND` 클리핑이 이미 준비됨. WebView2 초기화 전 메인 스레드 STA 보장과 HiDPI 물리 픽셀 변환(`DIP * Scale`)이 필요하며, Airspace·클리핑·DPI 전환 품질을 위해 `ICoreWebView2CompositionController`(DirectComposition) 경로를 우선 검토해야 함 |
| Linux 백엔드 (`ggwd v0.9.1`) | `GGWD_PLATFORM=auto`(기본값)는 `WAYLAND_DISPLAY`(또는 `WAYLAND_SOCKET`)가 있으면 `DISPLAY`가 함께 있는 하이브리드 세션(XWayland 포함)에서도 **네이티브 Wayland**를 선택(`waylandDefaultInHybrid = true`, `internal/glfw/platform_linbsd.go`). **X11**은 Wayland가 없는 세션, Wayland 초기화 실패 시 폴백, `GGWD_PLATFORM=x11` 지정 시에만 선택 | X11 단일 가정 불가. 최신 GNOME/KDE 기본 세션 대부분은 `PlatformWayland`로 동작한다. 특히 인프로세스 GTK는 `ggwd` 이벤트 루프·Xlib 스레드·EGL 컨텍스트와 충돌 위험이 크므로 프로세스 격리 또는 오프스크린 전략을 우선 검토해야 함 |
| `ggui` 프레임·합성 (`v0.31.0`) | `drawWhole` 외에 스크롤 국소 렌더링(`containedDamage`), 애니메이션 부분 렌더링(`drawPartial`), 변경 없음 스킵(`skipFrame`) 동작. `Canvas.noteCover(r, col)`로 페인트 영역 기반 가림을 추적하고, 덮임 발생 시 `retryPaint`로 같은 프레임에서 1회 재페인트하며(`window_draw.go`), 오프로드 레이어는 `host.MotionWithFrame`으로 present 시점에 커밋됨 | Mako의 모달·팔레트·토스트([view.go](../../internal/app/gui/view.go)), 비대화형 툴팁, **창/세션 컬러·이미지 블렌드 오버레이**([backdrop_overlay.go](../../internal/app/gui/backdrop_overlay.go))가 모두 GPU 캔버스에 그려짐. `in.regions`만으로는 비대화형 오버레이를 놓치므로 **`noteCover` + `retryPaint` 기반 페인트 가림 감지를 네이티브 슬롯으로 일반화**해야 함 |
| Mako 워크스페이스 & 터널 | 탭은 세션 외에 `file\x00`(문서), `diff\x00`, `ptab\x00`, `new\x00`(실행 탭) 접두사로 구분. `keptTab`([difftab.go](../../internal/app/gui/difftab.go))이 윈도우 로컬 탭을 CRDT에 쓰는 레이아웃(`workspaceDocNow`)에서 제외하고, `isOpenTransient`([workspace.go](../../internal/app/gui/workspace.go))는 원격 레이아웃을 반영할 때 아직 열려 있는 로컬 탭을 유지(`restoreTransientTabs`). `openWeb(node, raw)`([tunnel.go](../../internal/app/gui/tunnel.go))는 원격 노드의 루프백 URL만 로컬 루프백으로 자동 포워딩하고, 이 기기(`onThisMachine`)의 URL, 비루프백 URL, 전송 불가 노드는 모두 `openExternal`로 OS 브라우저에 넘김 | 브라우저 탭(`web\x00`)은 `keptTab` / `isOpenTransient`로 분류해 동적 터널 포트·로컬 주소가 다른 기기 CRDT를 오염시키지 않게 하고, `openWeb`과 직결해 원격 개발 서버를 즉시 인앱 프리뷰로 연결 가능 |
| 아티팩트 계획과의 경계 | [artifacts-plan.md](artifacts-plan.md)에서 일반 개발 서버/파일 미리보기(Browser pane)와 버전 관리되는 Isolated artifact viewer를 구분함 | 본 계획의 WebView 인프라를 공유하되, **일반 브라우저 프로필(영속 세션)**과 **격리 뷰어 프로필(비영속·무권한 샌드박스)**을 컨트롤러 옵션 수준에서 분리 설계함 |

---

## 2. 아키텍처 및 패키지 경계

브라우저 크롬(탭 바, 주소창, 뒤로/앞으로/새로고침, 터널 배지, 컨텍스트 배지)은 모두 `ggui` 위젯으로 그려 Mako 테마(`skin`)·다국어(`i18n`)·단축키 체계를 100% 따르고, **순수 웹 문서 뷰포트 영역만 OS 네이티브 WebView에 위임**한다.

`ggui`의 엔진 경계 테스트(`TestEnginePackagesStayBelowTheUI`)와 `mako`의 의존성 규칙을 지키기 위해 다음과 같이 4계층으로 분리한다.

```mermaid
flowchart TD
    subgraph Mako["mako (internal/app/gui, internal/wire/layoutdoc)"]
        M1["webTab (web\\x00id) & mako.browser 블록"]
        M2["브라우저 툴바 / 주소창 / DevTools 액션 (ggui 위젯)"]
        M3["tunnel.go openWeb 연동 & 프로필/보안 정책"]
    end

    subgraph GGUI["ggui (코어 Window & widget 패키지)"]
        G1["widget.WebView (선언적 위젯, 스냅샷 폴백 페인트, 포커스/키 위임)"]
        G2["Window nativeHost 동기화기 (noteCover 가림·retryPaint·present 트랜잭션 커밋)"]
        G3["WindowProbe용 Mock 드라이버 (헤드리스 단위/E2E 테스트)"]
    end

    subgraph Platform["ggui/internal/platform/webview (순수 Go 드라이버, UI 무의존)"]
        P1["darwin: WKWebView (purego/objc)"]
        P2["windows: WebView2 (순수 Go COM + Direct Loader / DirectComposition)"]
        P3["linux: mako-gui --webview-helper (보조 창 / 선택적 XEmbed) → WPE 오프스크린 텍스처"]
        P4["unsupported / remote 폴백"]
    end

    subgraph GGWD["ggwd / ggwd/native"]
        W1["CurrentPlatform / Handle / WaylandSurface / ExportWaylandHandle / RunOnMainThread"]
    end

    M1 --> M2 --> G1
    M3 --> G1
    G1 --> G2 --> Platform --> W1
    G3 -.-> G2
```

### 왜 `mako` 내부가 아니라 `ggui`에 호스팅 계층을 두는가?

1. `ggui.Window`는 내부 `*ggwd.Window` 포인터(`w.window`)를 외부에 노출하지 않으며, 다이얼로그(`nativeDialogs`)·인증(`nativeAuthWindowHandle`)·파일 드래그(`filedrag`) 모두 `ggui` 내부에서 `native.Handle`을 연결하는 구조를 따른다.
2. **Airspace 가림 판별(`Canvas.noteCover` / `retryPaint`), present 트랜잭션 동기화, 포커스 트랩(`focusScope`), 부분 렌더링(`drawPartial`), 창 간 위젯 이동(reparenting), `WindowProbe` 테스트 대역**은 모두 `ggui.Window`의 프레임 루프 내부 상태에 접근해야만 정확하고 누수 없이 동작한다.

---

## 3. `ggui` 네이티브 뷰 호스팅 및 합성 설계

### 3.1 컨트롤러 및 드라이버 인터페이스

`ggui/internal/platform/webview`는 위젯·리액티브 런타임에 의존하지 않는 저수준 드라이버 계약만 정의하고, `ggui` 루트 패키지가 반응형 상태를 얹은 `WebViewController`를 제공한다.

```go
// ggui/webview.go (개념 인터페이스)
type WebViewConfig struct {
    DataDir       string            // ""이면 비영속(ephemeral) 메모리 스토어 사용
    InitialURL    string
    UserAgent     string
    DevTools      bool              // 우클릭 Inspect / DevTools 단축키 허용 여부
    AllowFileURLs bool              // 로컬 file:// 로드 허용 여부
    CustomSchemes map[string]http.Handler // 예: mako-artifact:// 등 인메모리/샌드박스 리소스 제공
    InterceptKey  func(Chord) bool  // true 반환 시 WebView 대신 ggui 앱 단축키로 라우팅
    CheckNavigate func(NavigationRequest) bool // 외부 스킴/범위 밖 이동 차단 훅
}

type WebViewController struct {
    // 반응형 상태 (ggui.Readable)
    URL()        Readable[string]
    Title()      Readable[string]
    Loading()    Readable[bool]
    Progress()   Readable[float64]
    CanGoBack()  Readable[bool]
    CanGoFwd()   Readable[bool]
    LastError()  Readable[string]
    Available()  Readable[bool] // 백엔드 사용 가능 여부 (미설치·Remote 등 구분)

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
    Close() // 네이티브 리소스 즉시 해제
}
```

### 3.2 프레임 동기화와 `drawWhole` / `drawPartial` / `skipFrame` 정합성

네이티브 뷰의 위치·크기·가시성을 `Paint` 도중에 즉시 OS에 호출하면 레이아웃 패스나 메인 스레드 대기로 프레임 지터가 발생한다. 따라서 **수집(Paint)과 커밋(Post-Frame)을 분리**한다.

1. **슬롯 수집 및 페인트 가림 워치 등록 (`widget.WebView.Paint(dst, r)`)**:
   - 현재 `Canvas`의 클립 영역과 교차한 가시 사각형 `clipped = dst.Visible(r)`, 논리 크기 `r`, 현재 `paintSpace`(아핀 변환/스케일 존재 여부)를 `Window`의 프레임별 `nativeSlots` 목록에 기록한다.
   - 동시에 `ggui`의 기존 `Canvas.noteCover(r, col)` 파이프라인(`canvas.go`, `paint.go`, `paint_effects.go`, `paint_gradient.go`, `paint_image.go`, `paint_path.go`)이 감시하는 워치 목록(`loopWatches`를 일반화한 `coverWatches`)에 슬롯의 윈도우 사각형을 등록한다.
   - 이미 직전 프레임 또는 이번 패스 재시도(`retryPaint`)에서 가림으로 판정된 슬롯은 이 시점에 GPU 캔버스에 Warm Snapshot을 직접 페인트한다.
2. **가림(Occlusion) 및 변환 자동 판별 (페인트 영역 기준)**:
   `in.regions`(입력 히트 영역)만 검사하면 `ui.Tooltip`, 비대화형 토스트, 모달 뒤 반투명 스크림, 드래그 고스트, 그리고 Mako의 **창/세션 컬러·이미지 블렌드 오버레이**([backdrop_overlay.go](../../internal/app/gui/backdrop_overlay.go))를 놓친다. 따라서 다음 조건 중 하나라도 참이면 **`occluded = true`**로 판정한다.
   - `Canvas.noteCover` 워치에 의해 슬롯의 `clipped` 사각형과 교차하는 가시적 페인트(fill, image, gradient, path, backdrop blur/blend overlay 등)가 슬롯 이후에 그려진 경우
   - `w.overlay != nil` (위젯 인스펙터 등 전체 창 오버레이 활성)
   - 활성 `focusScope`(모달 다이얼로그, 열려 있는 `PopupWidget`/`Popover`/`Select`/`Menu`)가 존재하고 해당 스코프가 WebView 자신이 아닌 경우
   - `slot.space != nil` (예: `crossfade` 전환 애니메이션 중이거나 스케일/트랜스폼이 걸린 상태)
   - `clipped != r`이면서 부분 클리핑이 네이티브 뷰로 표현 불가능한 경우(비직사각형/라운딩 마스크 등; 일반 직사각형 스크롤 클리핑은 컨테이너 뷰 클리핑으로 처리 가능)
   - **동일 프레임 재페인트(`retryPaint`)**: `LiveNative`로 간주해 스냅샷을 건너뛰었던 슬롯이 패스 후반에 처음 `occluded = true`가 된 경우, `NativeLoop`의 `recordNewlyCoveredLoops`(`ggui/window_draw.go`)와 동일하게 `retryPaint`가 같은 프레임에서 1회 재페인트를 실행해 스냅샷과 상위 오버레이를 함께 GPU 버퍼에 그린 뒤 출력한다(빈 프레임 0).
3. **`drawPartial` 및 `skipFrame` 처리**:
   - `drawPartial`은 시그널·레이아웃·입력 전달 변화가 없는 순수 타이머/모션 프레임에서만 실행된다(`window_draw.go`). 직전 `drawWhole`에서 기록된 슬롯 목록을 유지하되, `drawPartial`의 `noteCover` / `retryPaint`가 데미지 영역 안의 새로 덮인 슬롯을 감지하면 동일하게 스냅샷으로 폴백한다.
   - 스크롤이 담는 프레임(`containedDamage`, `window_draw.go`)도 같은 방식으로 다룬다. 이 경로에서는 스크롤 컨테이너 안의 WebView 위치가 `drawWhole` 없이 바뀌므로, 이 프레임에 다시 기록된 슬롯으로 커밋하고 기록되지 않은 슬롯은 직전 값을 유지한다.
   - 직전 프레임에는 마운트되어 있었으나 이번 `drawWhole`에서 마운트 해제된(탭 전환, 패널 접힘, 설정 페이지 진입) WebView는 즉시 `SetVisible(false)`로 전환한다(인스턴스는 파괴하지 않고 숨김 유지).
4. **Present 트랜잭션 동기화 및 배치 커밋 (`syncNativeViews`)**:
   - 렌더 스레드의 GPU present와 OS 메인 스레드의 `SetVisible`/`SetBounds`가 어긋나면 1프레임 깜빡임이나 모달 가림이 발생한다.
   - `ggui`의 컴포지터 오프로드가 `host.MotionWithFrame`으로 present 시점에 레이어를 커밋하는 것과 동일한 패턴으로, 이전 커밋 상태 `(parentWindow, rectPx, clipPx, visible)` 대비 **실제 변경이 있는 뷰만** 묶어 present 트랜잭션과 정렬해 반영한다(macOS는 `CATransaction` / present 직전 커밋 훅, Windows는 `DirectComposition` 커밋 또는 present 직전 동기화). 유휴 프레임에서는 메인 스레드 왕복이 0회다.

### 3.3 Airspace 근본 해결: Warm Snapshot-and-Hide

단순히 모달이 열릴 때 네이티브 뷰를 숨기면서 그때 비동기 스냅샷 캡처를 요청하면, 캡처 완료까지 1~2프레임 동안 빈 박스가 깜빡이거나 모달이 1프레임 가려진다. 이를 막기 위해 **Warm Snapshot Cache**를 운용한다.

```mermaid
stateDiagram-v2
    [*] --> LiveNative: 탭 활성 & 가림 없음
    LiveNative --> LiveNative: 로드 완료 / 스크롤·입력 유휴(300ms) 시 백그라운드 스냅샷 갱신
    LiveNative --> SnapshotFallback: 모달·팔레트·토스트 교차 / crossfade 시작 / 비활성 리사이즈
    note right of SnapshotFallback
        1. 같은 프레임에서 즉시 네이티브 뷰 Hidden 처리
        2. 보유 중인 Warm Snapshot(*ggfx.Image)을 GPU 캔버스에 즉시 페인트 (깜빡임 0)
        3. 스냅샷이 오래된 경우 비동기로 1회 최신 스냅샷 재캡처 후 RepaintRect
    end note
    SnapshotFallback --> LiveNative: 가림/트랜스폼 해소 시 네이티브 뷰 재표시
```

- GPU 메모리 절약을 위해 스냅샷 `*ggfx.Image`는 활성 탭 및 최근전환 탭 소수에 대해서만 유지하고, 탭이 백그라운드로 내려가 일정 시간이 지나면 해제하거나 저해상도 썸네일로 축소한다.

### 3.4 포커스 양방향 핸드오프 & 단축키 라우팅

네이티브 WebView는 자체 키보드 포커스(macOS `firstResponder`, Win32 `SetFocus`, X11 `XSetInputFocus`)를 가지므로 `ggui`의 포커스 트리와 반드시 동기화해야 한다.

1. **`ggui` → WebView**: 사용자가 `widget.WebView` 영역을 클릭하거나 탭 전환 직후 브라우저 포커스를 요청하면 `ggui` 내 기존 위젯 포커스를 해제(`Blur`)하고 네이티브 WebView로 OS 포커스를 넘긴다.
2. **WebView → `ggui`**: 사용자가 사이드바·탭 바·채팅 입력창 등 `ggui` 위젯을 클릭하면(`onMouseButtonEvent`), `ggui`가 네이티브 윈도우 루트 뷰(`w.platform.view` / 부모 `HWND`)로 OS 포커스를 즉시 회수한다. 이 처리가 없으면 웹페이지 내 `<input>`이 계속 키 입력을 가로채 `ggui`의 `TextInput`에 글자가 입력되지 않는다.
3. **앱 단축키 가로채기 (`InterceptKey`)**:
   - WebView에 포커스가 있을 때도 Mako의 전역/창 단축키(`Cmd/Ctrl+K` 팔레트, `Cmd/Ctrl+P` 빠른 열기, `Cmd/Ctrl+T` 새 탭, `Cmd/Ctrl+W` 탭 닫기, `Cmd/Ctrl+1..9` 탭 전환, `Cmd/Ctrl+L` 주소창 포커스 등)는 웹페이지보다 Mako가 먼저 처리해야 한다.
   - 반면 `Cmd/Ctrl+C/V/X/A/Z/F/R` 등 표준 편집·페이지 내 검색 단축키는 WebView가 직접 처리하도록 통과시킨다(단, `Cmd/Ctrl+R`은 브라우저 새로고침과 일치).
   - 각 백엔드의 키 가로채기 훅에서 `InterceptKey(chord)`가 `true`를 반환하면 OS 기본 동작을 막고 `ggui.Window`의 단축키 디스패처로 전달한다.

### 3.5 멀티윈도우 리페어런팅 및 리모트 뷰어(`PlatformRemote`) 대응

- **창 간 이동 및 창 닫힘 소유권 (`multiwindow.go`)**: Mako에서 브라우저 탭을 드래그해 새 창으로 분리(Detach)하거나 다른 스페이스 창으로 옮길 때, `WebViewController`는 파괴되지 않고 `syncNativeViews`가 부모 핸들 변경을 감지해 OS 수준 리페어런팅(macOS `removeFromSuperview` → 새 `contentView.addSubview:`, Windows `put_ParentWindow(newHWND)` 또는 Visual 재연결, X11 `XReparentWindow`)을 수행한다. 리페어런팅 직전 기존 창의 `firstResponder`/포커스를 정리하고, 보조 창이 닫힐 때는 해당 창에 남아 있던 `web\x00` 탭의 소유권을 **메인 창으로 회수하지 않고 창 닫기와 함께 `Ctrl.Close()`로 해제**(또는 탭이 다른 창에 마운트된 경우에만 유지)하여 고아 네이티브 뷰 누수를 방지한다.
- **리모트 뷰어 (`native.PlatformRemote`)**: `ggui dev`의 원격 뷰어나 `NativeHandle() == 0`인 환경에서는 네이티브 서브뷰를 붙일 수 없으므로 `Available() == false`를 보고하고, `ggui` 캔버스 위에 안내 카드("원격 뷰어 환경에서는 인앱 WebView를 표시할 수 없습니다 · 외부 브라우저로 열기")를 그린다.

---

## 4. OS별 Native WebView 백엔드 상세 설계 (`CGO_ENABLED=0`)

### 4.1 macOS (`PlatformCocoa` — `WKWebView`)

추가 런타임이나 번들 바이너리 없이 macOS 기본 `/System/Library/Frameworks/WebKit.framework/WebKit`을 `purego.Dlopen` + `ebitengine/purego/objc`로 호출한다.

- **뷰 계층 구성**:
  - `NSWindow`(`native.Handle(nw)`)의 `contentView` 아래에 클리핑 전용 컨테이너 `NSView`(`clipsToBounds = YES`)를 두고 그 안에 `WKWebView`를 넣는다.
  - 좌표 변환: AppKit 기본 `NSView`는 좌하단 원점이므로 `nsY = contentBounds.Height - (dipY + dipH)`로 변환한다(또는 컨테이너 뷰에서 `isFlipped`를 `YES`로 오버라이드).
  - `mako-gui`는 `TitlebarHidden: true`를 사용하므로 워크스페이스 헤더(`headerHeight = 38`) 아래에만 뷰포트가 배치되어 신호등 버튼과 충돌하지 않음을 레이아웃 수준에서 보장한다.
- **프로세스·데이터 격리**:
  - 일반 탭: `WKWebsiteDataStore`의 `dataStoreForIdentifier:`(macOS 14+, 구버전은 `defaultDataStore`)를 사용해 Mako 전용 영속 저장소를 분리한다.
  - 격리 뷰어(아티팩트용): `nonPersistentDataStore`를 사용한다.
  - 커스텀 스킴: `WKWebViewConfiguration.setURLSchemeHandler:forURLScheme:`로 로컬/샌드박스 리소스를 서빙한다.
- **델리게이트 및 단축키 (`objc.RegisterClass`)**:
  - `WKNavigationDelegate`: URL/타이틀/진행률(KVO `estimatedProgress`, `title`, `URL`, `canGoBack`, `canGoForward` 또는 네비게이션 콜백), 에러, `decidePolicyForNavigationAction:`(`CheckNavigate` 연동).
  - `WKUIDelegate`: `createWebViewWithConfiguration:`(`target="_blank"` / `window.open` 클릭 시 새 Mako 브라우저 탭으로 열되, OAuth 로그인 팝업의 `window.opener.postMessage`가 끊기지 않도록 **전달받은 `WKWebViewConfiguration`을 그대로 사용해 새 `WKWebView`를 생성·반환**), JS `alert`/`confirm`/`prompt`를 `ggui` 다이얼로그로 연결, 파일 업로드 `<input type="file">`(`runOpenPanelWithParameters:` → `platform.Dialogs`).
  - 단축키 가로채기: `WKWebView` 서브클래스에서 `performKeyEquivalent:`를 오버라이드하여 `InterceptKey`에 해당하는 키 조합이면 `ggui`로 넘기고 `YES`를 반환한다.
- **DevTools & ATS 설정 (필수 체크포인트)**:
  - macOS 13.3+에서는 `[webView setInspectable:YES]`(`respondsToSelector:` 가드 포함)와 `WKPreferences`의 `developerExtrasEnabled`를 함께 켜야 Web Inspector 연결 및 우클릭 요소 검사가 동작한다.
  - **App Transport Security (`ggui.toml`)**: 기본 ATS 정책은 LAN IP(`http://192.168.x.x:3000`)나 Tailscale(`http://100.x.x.x:8080`) 개발 서버의 평문 HTTP 접속을 차단한다. `ggui` CLI의 `[macos.plist]`는 임의 중첩 딕셔너리(`map[string]any` → `zapp/pkg/plist`) 직렬화를 지원하므로, Mako 프로세스 자체의 TLS 검증은 유지하면서 WebView 내부 웹 콘텐츠의 HTTP 개발 서버 접속만 허용하도록 [ggui.toml](../../ggui.toml)의 `[macos.plist]`에 다음 항목을 추가한다.
    ```toml
    [macos.plist.NSAppTransportSecurity]
    NSAllowsArbitraryLoadsInWebContent = true
    ```
- **스냅샷**: `[webView takeSnapshotWithConfiguration:completionHandler:]`로 `NSImage` → RGBA 픽셀 추출 후 `*ggfx.Image` 갱신.

### 4.2 Windows (`PlatformWin32` — Edge `WebView2`)

Windows 10/11에 기본 탑재된 Evergreen Edge WebView2 런타임을 순수 Go COM 바인딩으로 구동한다.

- **`WebView2Loader.dll` 없는 순수 Go Direct Loading**:
  - 외부 DLL 임베드·임시 폴더 추출(백신 오탐 및 서명 관리 부담)을 피하기 위해, 공식 로더와 동일하게 레지스트리(`HKLM\SOFTWARE\WOW6432Node\Microsoft\EdgeUpdate\Clients\{F3017226-FE2A-4295-8BDF-00C3A9A7E4C5}` 및 `HKCU` 대응 경로)에서 설치된 런타임의 `EBWebView\<arch>\EmbeddedBrowserWebView.dll` 경로를 찾아 `windows.LoadLibraryEx`로 직접 로드하고 `CreateWebViewEnvironmentWithOptionsInternal`을 호출한다.
  - 런타임이 삭제된 구형 Windows 10 환경을 위해 `Available() == false` 상태를 감지하고, 원클릭 Evergreen 부트스트래퍼 안내 및 외부 브라우저 열기 폴백을 제공한다.
- **호스팅 모드 선택 (`Composition` 우선 vs `HWND` 폴백) 및 스레드·좌표·클리핑**:
  - `ggwd.RunOnMainThread` 내부에서 `OleInitialize(0)`(STA)이 활성화된 상태임을 확인한 뒤 환경을 생성한다(`ggwd`의 `skipTaskbar`가 사용하는 일시적 MTA 호출과 스레드가 섞이지 않도록 메인 스레드 고정).
  - **DirectComposition 호스팅(`ICoreWebView2CompositionController`) 우선 평가**: 부모 `HWND`에 직접 붙이는 고전 HWND 호스팅은 Win32 Airspace, 라운딩 클리핑, 모니터 간 HiDPI 전환 시 검은 프레임 플래시에 취약하다. Windows 10/11에서는 `IDCompositionDevice` 비주얼 트리에 WebView2를 붙이는 `ICoreWebView2CompositionController`가 공식 권장 경로이며 `ggui`의 컴포지터 모션 방향과도 일치한다. 단, 포인터/마우스 입력 포워딩(`SendMouseInput`) 구현 비용이 크므로, 1단계 프로토타입을 `ICoreWebView2Controller`(HWND, `put_Bounds`에 물리 픽셀 `round(dip * scale)`)로 검증한 뒤 Composition 전환 여부를 확정한다.
- **COM 이벤트 핸들러 (`syscall.NewCallback`)**:
  - `add_NavigationStarting`, `add_NavigationCompleted`, `add_SourceChanged`, `add_DocumentTitleChanged`, `add_HistoryChanged`, `add_NewWindowRequested`(OAuth 팝업 시 `get_Deferral` + `put_NewWindow`로 `opener` 유지).
  - 단축키 가로채기: `ICoreWebView2Controller.add_AcceleratorKeyPressed`에서 `InterceptKey` 매칭 시 `put_Handled(TRUE)`로 막고 `ggui`로 라우팅한다.
  - 스냅샷 비용 관리: `ICoreWebView2.CapturePreview(COREWEBVIEW2_CAPTURE_PREVIEW_IMAGE_FORMAT_PNG, stream, handler)`는 PNG 인코딩 → Go 디코딩 왕복 비용이 크므로 매 스크롤마다 호출하지 않고 로드 완료 및 입력 유휴(500ms+) 시점으로 강하게 스로틀링한다.
  - 창 이동: `ICoreWebView2Controller.put_ParentWindow(newHWND)`(또는 Composition Visual 재연결)로 무손실 리페어런팅을 지원한다.

### 4.3 Linux (`PlatformX11` 및 `PlatformWayland`)

Linux는 `ggwd v0.2.2`부터 X11과 네이티브 Wayland 두 백엔드가 공존하며(`GGWD_PLATFORM`), GTK/WebKitGTK의 이벤트 루프·디스플레이 연결 특성이 macOS/Windows와 근본적으로 다르다.

#### 왜 인프로세스(In-Process) GTK 로드를 피해야 하는가?

`mako-gui` 프로세스 안에서 `purego.Dlopen("libwebkit2gtk-4.1.so.0")`으로 GTK를 직접 띄우면 세 가지 구조적 충돌이 발생한다.
1. **이벤트 루프 및 Xlib 충돌**: `ggwd`가 자체 X11 `Display*` 또는 `wl_display*` 큐를 직접 폴링하는 동안 `g_main_context_iteration`을 수동 펌핑하면 IME(XIM / Wayland `text-input-v3`), 드래그 앤 드롭, 모달 그랩에서 데드락·이벤트 유실이 빈번하다.
2. **EGL / OpenGL 전역 상태 오염**: `ggfx`의 공유 GL 컨텍스트/Mesa 드라이버와 WebKitGTK 내부 컴포지터 스레드가 같은 프로세스 내 GL 디스패치 상태를 건드려 드라이버별 크래시를 유발한다.
3. **순수 Wayland 서브서피스 제약**: Wayland의 `wl_subcompositor.get_subsurface`는 **동일한 `wl_display` 클라이언트 연결**에서 생성된 `wl_surface`끼리만 부모-자식 결합을 허용한다. 별도 `wl_display`를 여는 GdkWayland 위젯은 `ggwd` 창 내부 서브서피스로 바로 끼워 넣을 수 없다.

#### Linux 권장 아키텍처 (Wayland 기본 환경 반영 2단계 전략)

`ggwd`의 `auto` 기본값이 GNOME/KDE 하이브리드 세션에서도 Wayland를 선택하므로(`waylandDefaultInHybrid = true`), X11 전용 XEmbed 임베드에 큰 구현·유지보수 비용을 들이면 정작 대다수 Linux 사용자는 혜택을 보지 못한다. 또한 helper는 별도 배포 바이너리를 늘리지 않고 기존 `mako-gui --webview-helper` 서브커맨드 모드로 실행해 패키징(`ggui.toml`)을 단순화한다.

| 환경 / 단계 | 구현 방식 | 동작 및 트레이드오프 |
| --- | --- | --- |
| **1단계 (공통 실용 경로): `PlatformWayland` & `PlatformX11`** | **Out-of-Process Helper (`mako-gui --webview-helper`)** 보조 창(`ExportWaylandHandle` / `XSetTransientForHint`) + 외부 브라우저(`OpenURI`) 폴백 | 별도 프로세스에서 GTK3 + `libwebkit2gtk-4.1.so.0` 정식 메인 루프를 구동하고 JSON-RPC 파이프로 제어. **프로세스 크래시·이벤트 루프·EGL 충돌 완전 격리** 및 X11/Wayland 단일 경로 유지. (`PlatformX11` XEmbed 인라인 임베드는 `GGWD_PLATFORM=x11` 강제 시에만 필요한 선택적 확장으로 후순위 배치) |
| **2단계 (본질적 통합 — 우선순위 상향): X11 & Wayland 공통** | **WPE WebKit (`libwpe-1.0` + `wpebackend-fdo`) 오프스크린 DMA-BUF / SHM → `ggfx` 텍스처** | GTK 위젯 계층 없이 웹 프레임을 GPU 텍스처(또는 SHM 폴백)로 직접 가져와 `ggui` 캔버스에 합성. **Airspace 문제 0, X11/Wayland/Remote 완벽 통합**. Wayland 기본 환경에서 진정한 인라인 브라우저를 제공하는 유일한 근본 해법이므로, `ggfx/host` 외부 텍스처 임포트 API와 함께 우선 검토한다 |

Linux 패키지(`ggui.toml`의 `recommends_deb` / `recommends_rpm`)에는 `libwebkit2gtk-4.1-0` / `webkit2gtk4.1`을 하드 의존성(`Depends`)이 아닌 권장 의존성(`Recommends`)으로 추가하여, 헤드리스/미설치 환경에서도 `mako-gui` 실행 자체는 절대 실패하지 않도록 한다.

### 4.4 Android (`app/android`)

모바일 앱은 `ggui` 데스크톱 창이 아닌 Kotlin 네이티브 UI를 사용하므로 본 `ggui` WebView 계층의 대상이 아니다. 원격 세션의 개발 서버 프리뷰가 필요할 경우 기존 IVNP 터널 위에 Kotlin `android.webkit.WebView` 화면을 별도로 연결한다.

---

## 5. Mako 애플리케이션 통합 설계

### 5.1 워크스페이스 탭 (`web\x00<id>`)

[plugintab.go](../../internal/app/gui/plugintab.go)의 `ptab\x00` 패턴을 따라 일급 워크스페이스 탭으로 통합한다.

- **탭 식별자**: `const webTabPrefix = "web\x00"` (`web\x00<nanoid>`).
- **상태 구조 (`webTab`)**:
  - `ID`, `OriginNode`(터널 원본 노드 ID, 로컬이면 `""`), `RawURL`(터널 변환 전 원본 URL), `TunnelPort`(원격 포트), `ProjectKey` / `Root`(탭 그룹핑 기준), `Ctrl *ggui.WebViewController`.
- **CRDT 동기화 제외 (`keptTab` / `isOpenTransient`)**:
  - `diff\x00` / `ptab\x00` 탭과 같은 세 지점에 `isWebTab(id)`를 추가하여 **메시 CRDT(`WorkspaceState.Layouts`)에는 동기화하지 않는다.**
    - [difftab.go](../../internal/app/gui/difftab.go)의 `keptTab(id)`: `workspaceDocNow`가 CRDT에 쓰는 레이아웃에서 제외.
    - [workspace.go](../../internal/app/gui/workspace.go)의 `isOpenTransient(id)`: 원격 레이아웃 반영 시 열린 탭 유지. 접두사만이 아니라 `m.layout.diffInfo` / `pluginTabInfo`처럼 탭이 아직 열려 있는지 조회한다(예: `m.layout.webTabInfo(id)`).
    - [difftab.go](../../internal/app/gui/difftab.go)의 `bringBack(id)`: 되돌아온 레이아웃의 탭은 아직 열려 있을 때만 다시 표시.
  - 이유: 브라우저 탭은 노드 종속 루프백 주소(`http://localhost:5173`)나 동적 할당된 로컬 터널 포트를 가리키는 경우가 대부분이어서, 다른 기기/안드로이드로 탭 ID를 그대로 복제하면 깨진 페이지가 열린다.
  - 대신 로컬 창 상태 파일(`$MAKO_HOME/browser-tabs.json`)에 `(SpaceID, Context, OriginNode, RawURL)`을 저장해 같은 기기에서 재시작 시 탭과 필요 터널을 복원한다.
- **기존 탭 수명주기 연결**:
  - `tabgroups.go` (`tabPlace`): 터널/세션에서 열린 탭은 해당 세션의 프로젝트/폴더 섹션 색상 그룹에 배치한다.
  - `lifecycle.go` (`askKill`, `forceCloseTab`, `tidyable`): 탭 닫기 시 확인 창 없이 즉시 닫고 `Ctrl.Close()`로 네이티브 WebView를 해제한다. `Tidy tabs` 실행 시에는 열린 개발 프리뷰가 의도치 않게 닫히지 않도록 기본적으로 유지(또는 설정 가능)한다.
- **메모리 관리 (Tab Discard)**:
  - 동시에 열려 있는 네이티브 WebView 인스턴스 수 상한(기본 6개)을 두고, 비활성 탭이 유휴 시간(예: 15분) 또는 상한을 넘기면 마지막 URL과 스냅샷만 남기고 네이티브 인스턴스를 해제(`Suspend`)한다. 사용자가 다시 탭을 선택하면 즉시 재생성·복원한다.

### 5.2 레이아웃 블록 (`mako.browser`)과 CRDT 비오염 규칙

우측 사이드 패널에 문서를 띄워 두거나 레이아웃 프리셋에 브라우저 패널을 배치할 수 있도록 내장 블록을 추가한다. 단, `patch_layout` / `set_layout`([agent_layout.go](../../internal/app/daemon/agent_layout.go), [layoutchange.go](../../internal/app/daemon/layoutchange.go))은 **`WorkspaceState.WindowLayouts` CRDT를 통해 모든 피어 노드로 동기화**되므로, `web\x00` 탭과 마찬가지로 **노드 종속 루프백 주소나 임시 터널 포트가 `WindowLayouts`에 기록되지 않도록 경계를 강제**해야 한다.

- [internal/wire/layoutdoc/blocks.go](../../internal/wire/layoutdoc/blocks.go):
  - `BlockBrowser = "mako.browser"` 추가.
  - **CRDT 안전한 `Props` 설계**: `mako.browser`는 `NoProps()`(현재 열린 프로젝트/세션의 로컬 브라우저 상태를 표시) 또는 노드 중립적 props(`url` + 선택적 `origin_node` — `origin_node`가 있으면 각 피어가 자신의 로컬 터널로 자동 변환; `origin_node` 없는 루프백 URL은 CRDT 저장 전 차단)만 허용한다.
  - 에이전트가 특정 세션의 일회성 개발 서버 프리뷰를 띄울 때는 `WindowLayouts` CRDT를 오염시키는 `mako.browser` props 수정 대신, 데몬이 CRDT에서 자동 제외하는 **`agent:<session>/browser` 블록**([peer_visibility_test.go](../../internal/app/daemon/peer_visibility_test.go)) 또는 로컬 **`web\x00` 탭**(`open_browser` 도구)을 사용한다.
- [internal/app/gui/makoblocks.go](../../internal/app/gui/makoblocks.go):
  - `Chrome: chromePanel`, `Icon: "globe"`, 프로젝트 스코프별 로컬 브라우저 인스턴스 연결.

### 5.3 브라우저 크롬 UI, 원격 터널(`tunnel.go`) 연동 및 Origin 안정성

- **상단 네비게이션 바 (`ggui` 위젯)**:
  - 뒤로 / 앞으로 / 새로고침(로딩 중 정지) 아이콘 버튼
  - 주소창(`widget.TextInput`): 포커스 시 전체 선택, `https://` 생략/자물쇠 표시, 원격 터널 연결 시 `[Ultra :3000 → localhost:54120]` 형태의 터널 칩(클릭 시 터널 관리 메뉴) 표시
  - 우측 액션: 확대/축소 리셋, DevTools 열기(`F12` / `Cmd+Opt+I`), 외부 기본 브라우저로 열기 버튼
  - 하단 2px 로딩 진행률 바(`Progress()`)
- **`openWeb(node, raw)` ([tunnel.go](../../internal/app/gui/tunnel.go)) 확장**:
  - 터미널 링크([termlinks.go](../../internal/app/gui/termlinks.go))나 채팅·문서 마크다운 링크([mdhost.go](../../internal/app/gui/mdhost.go)) 클릭 시 호출되는 `openWeb`에 환경설정 `OpenLinksIn: "in-app" | "loopback-only" | "external"`을 도입한다.
  - 기본값 추천은 **`"loopback-only"`**: 로컬/원격 세션이 띄운 개발 서버(`localhost`, `127.0.0.1`, `0.0.0.0`, `.localhost`)는 자동으로 터널링 후 Mako 인앱 브라우저 탭으로 열고, 일반 외부 웹 링크(`github.com` 등)는 사용자의 OS 기본 브라우저(기존 로그인 세션·확장 프로그램 보유)로 연다(`Cmd/Alt`+클릭으로 반대 동작 선택 가능).
  - 현재 `openWeb`은 이 기기의 루프백 URL을 터널 없이 바로 `openExternal`로 넘기므로, 인앱으로 열려면 터널 분기 앞에 로컬 노드용 인앱 분기를 새로 추가해야 한다. 루프백 판별은 기존 `openforward.IsLoopbackHost`(`localhost`, `.localhost`, 루프백·미지정 IP)를 그대로 쓴다.
- **동적 터널 포트와 Web Origin 안정성**:
  - 현재 `tunnel.go`는 원격 포트(예: `3000`)가 로컬에서 이미 사용 중일 때 임의의 빈 포트(`localhost:54120`)로 폴백한다. 브라우저 Origin은 `(scheme, host, port)` 기준이므로 재시작 후 포트가 바뀌면 `localStorage`, 쿠키, IndexedDB, Service Worker, OAuth redirect URI가 모두 초기화·실패한다.
  - 1차로는 `browser-tabs.json` 복원 시 원격 포트 우선 바인딩을 유지하되, 포트 충돌이 잦은 멀티노드 환경에서는 **단일 고정 로컬 리버스 프록시 + 결정적 서브도메인(`http://p<port>.<node>.localhost:<proxyPort>`)**으로 원격 개발 서버에 불변 Origin을 부여하는 확장을 설계 옵션으로 둔다.

### 5.4 데이터 저장소 격리 및 보안 경계 ([artifacts-plan.md](artifacts-plan.md) 정합성)

인앱 브라우저가 다루는 세 가지 용도는 신뢰 수준이 다르므로 컨트롤러 생성 시점에 프로필과 권한을 엄격히 분리한다.

| 구분 | 일반 개발 브라우저 (`web\x00`, `mako.browser`) | 에이전트 자동화/검증 탭 (MCP `open_browser` / `capture_browser`) | 격리 아티팩트 뷰어 ([artifacts-plan.md](artifacts-plan.md)) |
| --- | --- | --- | --- |
| 데이터 스토어 | 영속 프로필 (`$MAKO_HOME/webdata/default` 또는 프로젝트별 선택) | **비영속(ephemeral) 에이전트 전용 프로필** (`DataDir: ""` 기본; 영속 프로필과 쿠키·로그인 세션 완전 분리) | 비영속 메모리 스토어 (`DataDir: ""` → `nonPersistentDataStore` / InPrivate) |
| 네트워크 / 스킴 | `http://`, `https://` 허용 (`localhost` 및 터널 포함) | 기본적으로 **루프백/터널 오리진** 또는 사용자가 명시 승인한 URL만 허용 | `mako-artifact://` 커스텀 스킴 전용, 외부 네트워크는 선언된 capability에 한해 허용 |
| 로컬 파일 (`file://`) | `AllowFileURLs: false` 기본 (명시적 로컬 HTML 미리보기 탭만 해당 프로젝트 `pathscope` 하위 읽기 허용) | 전면 차단 (`AllowFileURLs: false`) | 전면 차단 (`AllowFileURLs: false`) |
| 외부 스킴 실행 | `mailto:`, `vscode:`, `cursor:` 등 비웹 스킴 이동 시 `CheckNavigate`가 가로채 사용자 확인 다이얼로그 표시 (`open_targets.go` 검증 규칙 재사용) | 전면 차단 | 전면 차단 |
| `EvalJS` / 스크린샷 접근 | 기본 **차단** (사용자가 특정 탭을 명시적으로 에이전트와 공유·승인한 경우에만 허용) | 에이전트가 직접 연 검증 탭에 한해 허용 | 아티팩트 계약이 선언한 제한된 브리지 외 차단 |

### 5.5 에이전트 MCP 연동 (후속 확장)

필수 코어 안정화 직후 Mako 내장 MCP 서버([docs/agent-mcp.md](../agent-mcp.md))에 선택적 브라우저 도구를 노출할 수 있다. 단, 프롬프트 인젝션으로 사용자 로그인 세션(GitHub/AWS 등)이 유출되지 않도록 §5.4의 **에이전트 전용 비영속 프로필**과 **오리진/탭 소유권 경계**를 전제로 한다.
- `open_browser(url, target="tab"|"panel")`: 에이전트가 띄운 루프백/터널 개발 서버를 에이전트 검증 탭으로 표시(외부 도메인 URL은 사용자 확인 필요)
- `capture_browser(tab_id)`: 해당 에이전트 세션이 소유한(또는 사용자가 명시 공유한) 탭의 렌더링 스냅샷과 최근 JS 콘솔 에러를 읽어 UI 깨짐을 스스로 검증

---

## 6. 단계별 구현 로드맵

한 번에 모든 OS와 부가 기능을 넣지 않고, 가장 리스크가 큰 **합성·포커스 아키텍처를 macOS에서 먼저 완결**한 뒤 타 OS로 확장한다.

1. **Phase 1 — `ggui` 호스팅 코어 & Mock 드라이버 (`ggui` 저장소)**
   - `ggui/internal/platform/webview` 드라이버 인터페이스 및 `unsupported`/테스트용 `MockDriver` 작성.
   - `ggui.Window`의 `nativeSlots` 수집, **`Canvas.noteCover` 기반 페인트 가림 워치 + `retryPaint` 동일 프레임 스냅샷 전환**, present 트랜잭션 동기화 커밋, 양방향 포커스·단축키 훅, 창 간 리페어런팅·닫힘 소유권 정리, `WindowProbe` 통합 구현.
2. **Phase 2 — macOS `WKWebView` 백엔드 (`ggui` 저장소)**
   - `purego/objc` 기반 `WKWebView` 생성·배치·리페어런팅·스냅샷·델리게이트(`WKUIDelegate` `opener` 보존 포함)·`performKeyEquivalent:`·`setInspectable:` 구현.
   - `ggui` 단독 예제 앱에서 팝오버·비대화형 툴팁·블렌드 오버레이·모달·창 분리·애니메이션 겹침 검증.
3. **Phase 3 — Mako 브라우저 탭 · 블록 · 터널 통합 (`mako` 저장소)**
   - `ggui.toml` ATS 설정 추가, `web\x00` 탭(`keptTab` / `isOpenTransient` / `bringBack` 포함), CRDT 안전한 `mako.browser` / `agent:<session>/browser` 블록, 네비게이션 바 위젯, `tunnel.go`의 `openWeb`(`loopback-only` 기본값) 연동, 탭 suspend/discard 및 에이전트 프로필 격리 정책 구현.
4. **Phase 4 — Windows `WebView2` 백엔드 (`ggui` 저장소)**
   - 레지스트리 기반 `EmbeddedBrowserWebView.dll` 순수 Go 로더, COM vtable 이벤트 바인딩(`NewWindowRequested` `opener` 유지 포함), `add_AcceleratorKeyPressed`, 스로틀된 `CapturePreview`, `ICoreWebView2CompositionController`(DirectComposition) 우선 평가 및 HiDPI 스케일 전환(모니터 간 드래그 이동 포함) 구현.
5. **Phase 5 — Linux `mako-gui --webview-helper` 보조 창 및 WPE WebKit 통합 평가 (`ggui` / `mako`)**
   - `PlatformWayland`/`PlatformX11` 공통 `webkit2gtk-4.1` 아웃오브프로세스 helper 보조 창(`ExportWaylandHandle` / `XSetTransientForHint`, JSON-RPC IPC) 및 `OpenURI` 폴백 구현, `.deb`/`.rpm` `Recommends` 패키징 반영. Wayland 기본 환경의 진정한 인라인 임베드를 위해 WPE WebKit(`libwpe-1.0` + `wpebackend-fdo`) 오프스크린 텍스처 백엔드를 우선 후속 과제로 추진한다.

---

## 7. 리스크 및 검증(테스트 · 퍼징) 전략

단순 커버리지가 아니라 실제 깨지기 쉬운 상태 전이와 경계 조건을 겨냥해 검증한다.

1. **`WindowProbe` 합성·가림 상태 전이 테스트 (`ggui`)**:
   - `MockDriver`를 마운트한 상태에서 ① `PopupWidget` 열림/닫힘, ② 모달 다이얼로그(`focusScope`) 진입/이탈, ③ **비대화형 시각 오버레이**(`ui.Tooltip`, 히트 영역 없는 토스트, `backdrop_overlay.go` 방식의 컬러/이미지 블렌드 오버레이) 교차/비교차(WebView 밖의 오버레이는 숨기지 않고, 겹치는 오버레이는 `noteCover` + `retryPaint`로 빈 프레임 없이 스냅샷 전환!), ④ `drawPartial` / `containedDamage` 프레임 진행, ⑤ 탭 전환·새 `Window` 리페어런팅·보조 창 닫힘 시 드라이버의 `SetVisible`·`SetBounds`·`Reparent`·`Close` 호출 시퀀스와 스냅샷 페인트 여부를 프레임 단위로 단정(assert)한다.
2. **입력·포커스 경합 테스트 (`ggui` & `mako/internal/e2e`)**:
   - WebView 포커스 중 `Cmd/Ctrl+K`(팔레트 열림 → 동시에 `occluded=true`로 WebView가 스냅샷 전환되며 팔레트 입력창이 포커스를 획득하는지) → `Escape` 닫기(다시 WebView로 포커스 복원되는지) 왕복 시나리오를 E2E로 검증한다.
   - WebView 클릭 후 Mako 채팅 입력창(`composer`) 클릭 시 첫 글자 누락 없이 즉시 입력되는지 검증한다.
3. **URL 분류 · 네비게이션 정책 · CRDT 경계 · 터널 리라이트 퍼징 (`Fuzz` / `homun` 테스트)**:
   - 주소창 입력 정규화(검색어 vs 도메인 vs `localhost:3000` vs IPv6 `[::1]:8080`), `loopbackHost` 판별, 원격 터널 URL 재작성, CRDT `WindowLayouts`에 로컬 루프백/에이전트 프리뷰가 절대 누출되지 않는 불변식, 그리고 악성 리다이렉트(`http://localhost:3000` → `file:///etc/passwd`, `javascript:`, 커스텀 외부 스킴 우회, 디렉터리 트래버설 `pathscope` 우회)에 대해 Go `testing.F` 및 `homun` 속성 테스트를 작성해 보안 경계를 검증한다.
4. **플랫폼 실기기 스모크 매트릭스**:
   - macOS (Retina + 외장 1x 모니터 간 창 이동, `TitlebarHidden`, HTTP 로컬 서버 ATS 통과, `window.open` OAuth 팝업 `opener` 유지, 컬러/이미지 오버레이 활성 시 Airspace 무결성)
   - Windows 11 (`125%` / `150%` DPI 배율 모니터 간 이동, WebView2 미설치 가상환경 폴백)
   - Linux (GNOME/KDE 기본 하이브리드 세션의 `GGWD_PLATFORM=auto`(Wayland 선택) 및 `GGWD_PLATFORM=x11` 강제 모드 각각의 동작)
