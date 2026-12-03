package sshremote

import (
	"context"
	"fmt"
	"strings"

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

// StaleDaemon says why running, the node a makod reached over SSH says it
// is, is out of date, or "" when it is not: it speaks an older protocol
// revision than this build, or runs another version than installed, the
// binary installed on its host, as when the binary was replaced and the
// daemon kept running. A daemon keeps running across an upgrade so its
// sessions do; only a restart of it brings the new binary in.
func StaleDaemon(running *protocol.Node, installed string) string {
	if rev := running.GetRevision(); rev > 0 && rev < protocol.Revision {
		return fmt.Sprintf("the running makod speaks protocol revision %d, older than this build's %d", rev, protocol.Revision)
	}
	if v := running.GetVersion(); installed != "" && v != "" && v != installed {
		return fmt.Sprintf("the running makod is %s but %s is installed", v, installed)
	}
	return ""
}
