//go:build gostty_noembed

package kitty

import "github.com/ironpark/gostty"

// A hardened macOS app can only load the copy signed with the app.
var loadErr = gostty.LoadLibrary("@executable_path/../Frameworks/libgostty_zigo.dylib")
