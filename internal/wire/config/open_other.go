//go:build !unix

package config

import "os"

// openNonBlock opens path for reading.
func openNonBlock(path string) (*os.File, error) { return os.Open(path) }
