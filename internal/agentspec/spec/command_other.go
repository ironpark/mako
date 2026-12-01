//go:build !windows

package spec

// shortPath has nothing to shorten outside Windows.
func shortPath(string) string { return "" }
