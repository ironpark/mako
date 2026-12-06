package sshremote

import (
	"context"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// InstalledMakodVersion is the version the makod binary at makodPath on h
// reports with -version, as "v0.6.1-72-g349b7d44".
func InstalledMakodVersion(ctx context.Context, h config.SSHHost, controlPath, makodPath string) (string, error) {
	if strings.TrimSpace(makodPath) == "" {
		return "", fmt.Errorf("no makod path")
	}
	out, err := RunSSH(ctx, h, controlPath, RemotePathPrelude+"; "+ShellQuote(makodPath)+" -version")
	if err != nil {
		return "", err
	}
	return ParseMakodVersion(string(out)), nil
}

// ParseMakodVersion reads the version out of `makod -version` output,
// "makod <version>".
func ParseMakodVersion(out string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(out), "\n")
	fields := strings.Fields(line)
	switch {
	case len(fields) >= 2 && fields[0] == "makod":
		return fields[1]
	case len(fields) == 1 && fields[0] != "makod":
		return fields[0]
	}
	return ""
}

func validLegacyHome(v string) bool {
	return strings.HasPrefix(v, "/") && len(v) <= 1024 && utf8.ValidString(v) &&
		!strings.ContainsFunc(v, func(r rune) bool { return !unicode.IsGraphic(r) })
}

// LegacyDaemonHome is the MAKO_HOME of a makod an older build started for
// SSH alone on the host of n, an SSH host's node, and that still runs
// there beside the one tunneled to, or "" for none.
func LegacyDaemonHome(n *protocol.Node) string {
	if n.GetSource() != "ssh" {
		return ""
	}
	for _, f := range n.GetFeatures() {
		if home, ok := strings.CutPrefix(f, FeatureSSHLegacyDaemon+"="); ok {
			if validLegacyHome(home) {
				return home
			}
			return ""
		}
	}
	return ""
}

// LegacyDaemonStopCommand returns the POSIX shell command to stop the legacy
// makod whose lock file lives under home.
func LegacyDaemonStopCommand(home string) string {
	return `kill "$(cat ` + ShellQuote(home+"/makod.lock") + `)"`
}

// LegacyDaemonRuns reports whether a legacy makod on h still holds the lock
// file under home.
func LegacyDaemonRuns(ctx context.Context, h config.SSHHost, controlPath, home string) (bool, error) {
	if strings.TrimSpace(home) == "" {
		return false, fmt.Errorf("no legacy home")
	}
	out, err := RunSSH(ctx, h, controlPath, legacyDaemonRunsScript(home))
	if err != nil {
		return false, err
	}
	var held, seen bool
	for line := range strings.SplitSeq(string(out), "\n") {
		switch strings.TrimSpace(line) {
		case "LEGACY_HELD=1":
			held, seen = true, true
		case "LEGACY_HELD=0":
			held, seen = false, true
		}
	}
	if !seen {
		return false, fmt.Errorf("unexpected legacy daemon check output from %s", h.DisplayName())
	}
	return held, nil
}

// legacyDaemonRunsScript checks whether home/makod.lock is currently held.
// It deliberately omits SOCK=, MAKOD=, and " -version" substrings so fake-SSH
// test harnesses that branch on those markers dispatch it independently.
func legacyDaemonRunsScript(home string) string {
	return RemotePathPrelude + "; " + lockHeldShellFunc + "if _lock_held " + ShellQuote(home) + "; then printf 'LEGACY_HELD=1\\n'; else printf 'LEGACY_HELD=0\\n'; fi"
}

// StaleDaemon says why running, the node a makod reached over SSH says it
// is, is out of date, or "" when it is not: it speaks an older protocol
// revision than this build, or runs another version than installed, the
// binary installed on its host, as when the binary was replaced and the
// daemon kept running. A daemon keeps running across an upgrade so its
// sessions do; only a restart of it brings the new binary in.
func StaleDaemon(running *protocol.Node, installed string) string {
	if running.Outdated() {
		return fmt.Sprintf("the running makod speaks protocol revision %d, older than this build's %d", running.GetRevision(), protocol.Revision)
	}
	if v := running.GetVersion(); installed != "" && v != "" && v != installed {
		return fmt.Sprintf("the running makod is %s but %s is installed", v, installed)
	}
	return ""
}
