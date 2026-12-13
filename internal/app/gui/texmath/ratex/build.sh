#!/bin/sh
# Builds ratex.wasm, which texmath embeds, from this crate: `make ratex`.
# It needs cargo with the wasm32-unknown-unknown target and lld, which
# the flake's shell has; rustup reads them from rust-toolchain.toml.
set -eu
cd "$(dirname "$0")"
# The paths a panic would name are this machine's: the module is the same
# wherever it is built.
export RUSTFLAGS="--remap-path-prefix=${CARGO_HOME:-$HOME/.cargo}=/cargo --remap-path-prefix=$PWD=/ratex"
cargo build --release --locked --target wasm32-unknown-unknown
install -m 644 target/wasm32-unknown-unknown/release/mako_ratex.wasm ../ratex.wasm
