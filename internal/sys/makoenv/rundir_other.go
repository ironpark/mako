//go:build !unix

package makoenv

import "os"

func verifyRunDirOwner(_ string, _ os.FileInfo) error {
	return nil
}
