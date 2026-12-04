.PHONY: build clean

build:
	cargo build --target wasm32-wasip2 --release --locked --target-dir target
	cp target/wasm32-wasip2/release/wasm_inspector.wasm plugin.wasm

clean:
	cargo clean --target-dir target
	rm -f plugin.wasm
