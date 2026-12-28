//go:build !homun_inject

package store

import "github.com/ironpark/mako/pkg/fsutil"

// But for the tests of a crash, nothing needs to outlive one.
func init() { fsutil.DisableSync() }
