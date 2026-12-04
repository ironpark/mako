# Wasm Inspector

Rust의 `wasm32-wasip2` 타깃으로 빌드한 Mako API 2 플러그인입니다. `wit-bindgen`이 저장소의 [mako.wit](../../../internal/plugin/hostapiv2/mako.wit)에서 바인딩을 생성합니다. 컴포넌트는 `mako:plugin/guest@2.0.0`을 내보내며, 런타임에서 사용하는 호스트 인터페이스는 `storage`, `log`, `window`입니다.

## 사용 방법

- **Wasm Lab** 사이드바에서 슬라이더로 상한(1,000~50,000)을 정하고 **Run in Wasm**을 누릅니다. 컴포넌트는 에라토스테네스의 체로 소수를 찾고, 각 소수의 십진수 표기와 쉼표를 차례로 SHA-256에 입력합니다. 기본 상한 10,000에서 소수는 1,229개이며 가장 큰 값은 9,973입니다.
- **Open Report Tab**은 최근 실행 결과를 별도 탭으로 엽니다. **Run WebAssembly prime & hash benchmark** 명령은 계산과 탭 열기를 한 번에 실행합니다. 리포트에는 해당 탭의 키와 매개변수, 최근 8회의 실행 기록이 표시됩니다. 패널과 리포트는 영어와 한국어를 지원합니다.
- `storage` 권한을 승인하면 슬라이더 값과 기록이 플러그인의 전역 저장소에 유지됩니다. 기록을 지우면 슬라이더 값은 유지됩니다. 쓰기 오류가 발생하면 기존 상태를 보존하고 호스트의 오류 코드·사유·재시도 시간을 전달합니다.

## 빌드 및 검증

Rust, Cargo, Make, `wasm-tools`가 필요합니다. 저장소 루트에서 실행하세요.

```sh
rustup target add wasm32-wasip2
cd examples/plugins/wasm-inspector
make
cargo fmt --check
wasm-tools validate plugin.wasm
wasm-tools component wit plugin.wasm
wasm-tools component targets --world plugin ../../../internal/plugin/hostapiv2/mako.wit plugin.wasm
```

`make`는 `Cargo.lock`으로 릴리스 빌드를 만들고 결과물을 `plugin.wasm`으로 복사합니다. 게스트는 `no_std`와 `alloc`을 사용하므로 `mako:plugin@2.0.0` 월드에 선언된 인터페이스만으로 실행됩니다.

## 로컬 설치

빌드한 디렉터리에서 `plugin.toml`과 `plugin.wasm`을 Mako 설정 디렉터리의 `plugins/wasm-inspector/`에 복사합니다. Linux의 기본 경로에서는 다음과 같이 설치할 수 있습니다.

```sh
plugin_dir="${XDG_CONFIG_HOME:-$HOME/.config}/mako/plugins/wasm-inspector"
mkdir -p "$plugin_dir"
cp plugin.toml plugin.wasm "$plugin_dir/"
```
