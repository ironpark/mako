//go:build !unix

package daemon

import "os"

func openRootReadNonBlock(root *os.Root, name string) (*os.File, error) {
	return root.Open(name)
}
