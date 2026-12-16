//go:build !gostty_noembed

package kitty

import "github.com/ironpark/gostty"

var loadErr = gostty.LoadError()
