// Package wasmrt selects the Wasmtime library shared by Mako and qngg.
package wasmrt

import wasmtime "github.com/ironpark/wasmtime-pure-go"

// LoadError reports whether Wasmtime is ready to use. Set the bundle path
// during package initialization, before a plugin can load it through qngg.
func LoadError() error {
	if pathErr != nil {
		return pathErr
	}
	return wasmtime.LoadError()
}
