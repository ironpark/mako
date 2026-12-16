//go:build wasmtime_noembed

package wasmrt

import wasmtime "github.com/ironpark/wasmtime-pure-go"

var pathErr = wasmtime.SetLibraryPath("@executable_path/../Frameworks/libwasmtime.dylib")
