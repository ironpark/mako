//go:build !unix

package metaprompt

import "os"

func openSandboxedRegular(rootFS *os.Root, rel string) (*os.File, error) {
	return rootFS.Open(rel)
}
