//go:build windows

package session

func foregroundProcessOf(p proc) ([]string, string, bool) {
	return nil, "", false
}
