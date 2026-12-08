//go:build darwin

package usage

import (
	"context"

	"github.com/ironpark/mako/internal/sys/keychain"
)

// readClaudeKeychainPlatform reads Claude Code's credentials as it keeps
// them on macOS: the login keychain's item of service under the user's
// account, and no other item of the service. It goes through mako's
// keychain, so MAKO_KEYCHAIN=file keeps it off the system's, and macOS asks
// the user before mako reads another program's secret.
func readClaudeKeychainPlatform(ctx context.Context, service, account string) (string, error) {
	kc, err := keychain.SystemContext(ctx)
	if err != nil {
		return "", err
	}
	return keychain.GetContext(ctx, kc, service, account)
}
