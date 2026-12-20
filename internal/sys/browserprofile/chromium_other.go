//go:build !darwin && !linux

package browserprofile

import "fmt"

func newPlatformChromiumDecryptor(spec BrowserSpec) (chromiumDecryptor, error) {
	return nil, fmt.Errorf("%w: %s uses App-Bound Encryption on this platform; use a Zen or Firefox profile instead", ErrDecryptionUnsupported, spec.Name)
}
