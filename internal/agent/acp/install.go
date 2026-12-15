package acp

import (
	"context"

	"github.com/ironpark/mako/internal/agent/acp/acpinstall"
)

// DefaultMaxInstallBytes caps the maximum size of a downloaded ACP binary or
// archive (512 MiB) when InstallOptions.MaxBytes is unset.
const DefaultMaxInstallBytes = acpinstall.DefaultMaxInstallBytes

// ErrChecksumMismatch is returned by InstallBinary when the downloaded payload
// does not match the required SHA-256 digest.
var ErrChecksumMismatch = acpinstall.ErrChecksumMismatch

type (
	// InstallOptions configures a SHA-256 verified ACP agent binary download and
	// atomic installation.
	InstallOptions = acpinstall.InstallOptions
	// InstallResult reports the verified binary installed by InstallBinary.
	InstallResult = acpinstall.InstallResult
)

// DefaultBinDir returns the default directory under makoDir where Mako installs
// verified ACP agent binaries.
func DefaultBinDir(makoDir string) string { return acpinstall.DefaultBinDir(makoDir) }

// NormalizeSHA256 validates and normalizes a 64-character hexadecimal SHA-256
// digest string, stripping an optional "sha256:" prefix.
func NormalizeSHA256(raw string) (string, error) { return acpinstall.NormalizeSHA256(raw) }

func executableNameForOS(name, goos string) string {
	return acpinstall.ExecutableNameForOS(name, goos)
}

// InstallBinary downloads opts.URL, verifies its SHA-256 digest before touching
// the target path or unpacking any archive, extracts the executable when the
// payload is a .tar.gz/.tgz or .zip archive, and atomically renames the
// verified binary into place with 0755 permissions.
func InstallBinary(ctx context.Context, opts InstallOptions) (InstallResult, error) {
	return acpinstall.InstallBinary(ctx, opts)
}
