//go:build darwin

package usage

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"time"

	"github.com/ironpark/mako/internal/sys/keychain"
	"github.com/ironpark/mako/internal/sys/safeexec"
)

var claudeKeychainTimeout = 2 * time.Second

// securityTool is macOS's keychain CLI. Claude Code writes its credentials
// with it, so the item's access list already trusts it: reading through it
// never raises a keychain prompt, as an in-process read by mako would.
var securityTool = "/usr/bin/security"

// securityItemNotFound is security's exit status for no such item.
const securityItemNotFound = 44

// readClaudeKeychainPlatform reads Claude Code's credentials as it keeps
// them on macOS: the login keychain's item of exactly service and account,
// never another item of the service. A subprocess bounded by a short
// timeout keeps a locked or prompting keychain from stalling the refresh.
// MAKO_KEYCHAIN=file keeps it off the system's keychain altogether.
func readClaudeKeychainPlatform(ctx context.Context, service, account string) (string, error) {
	if keychain.FileOnly() {
		return "", nil
	}
	ctx, cancel := context.WithTimeout(ctx, claudeKeychainTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, securityTool, "find-generic-password", "-a", account, "-s", service, "-w")
	out, err := safeexec.Output(cmd)
	if exit := (*exec.ExitError)(nil); errors.As(err, &exit) && exit.ExitCode() == securityItemNotFound {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}
