// Package portal owns temporary previews served by the external Portal CLI.
package portal

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/ironpark/mako/internal/sys/safeexec"
)

func ValidReviewer(s string) bool {
	return s != "" && !strings.ContainsAny(s, ", \t\r\n") && !strings.HasPrefix(s, "-")
}

// Invite limits the lifetime of a desktop preview. An empty link retracts readiness.
type Invite struct {
	Lifetime time.Duration
	Link     func(string)
}

func Run(ctx context.Context, addr, reviewer string, stdout, stderr io.Writer, invite *Invite) error {
	dir, err := os.MkdirTemp("", "mako-portal-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	identity := filepath.Join(dir, "identity.json")
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(ctx, "portal", "expose", addr, "--hide", "--ban-mitm", "--auth", "credential", "--auth-allow", reviewer, "--identity-path", identity, "--exit-on-stdin-eof")
	// An inline identity would override the temporary identity on both commands.
	cmd.Env = []string{}
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if !strings.EqualFold(key, "IDENTITY_JSON") {
			cmd.Env = append(cmd.Env, entry)
		}
	}
	cmd.Stderr = stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	defer in.Close()
	cmd.Cancel = in.Close
	cmd.WaitDelay = 5 * time.Second
	if invite == nil {
		cmd.Stdout = stdout
		fmt.Fprintf(stderr, "Portal preview identity: %s (temporary; use with portal auth issue --identity-path)\n", identity)
		err = safeexec.Run(cmd)
	} else {
		cmd.Args = append(cmd.Args, "--log-format", "json", "--max-active-relays", "1")
		pipe, e := cmd.StdoutPipe()
		if e != nil {
			return e
		}
		defer pipe.Close()
		if e = safeexec.Start(cmd); e != nil {
			return e
		}
		scanErr := invite.follow(ctx, pipe, cmd.Env, identity, reviewer)
		if scanErr != nil {
			cancel()
		}
		err = cmd.Wait()
		if scanErr != nil {
			return scanErr
		}
	}
	if err != nil && ctx.Err() == nil {
		return fmt.Errorf("Portal preview: %w", err)
	}
	return nil
}

func (i *Invite) follow(ctx context.Context, r io.Reader, env []string, identity, reviewer string) error {
	var current string
	s := bufio.NewScanner(r)
	for s.Scan() {
		var record struct {
			Event, State string
			Relay        string `json:"relay_url"`
			URL          string `json:"public_url"`
			Deselected   bool
		}
		if json.Unmarshal(s.Bytes(), &record) != nil || record.Event != "relay_status" || record.Relay == "" {
			continue
		}
		if record.State != "ready" || record.Deselected || record.URL == "" {
			if current == record.Relay {
				current = ""
				i.Link("")
			}
			continue
		}
		u, err := url.Parse(record.URL)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil {
			return errors.New("invalid Portal address")
		}
		issueCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		cmd := exec.CommandContext(issueCtx, "portal", "auth", "issue", u.Host, "--identity-path", identity, "--subject", reviewer, "--expires", i.Lifetime.String())
		cmd.Env = env
		output, err := safeexec.Output(cmd)
		cancel()
		if err != nil {
			return fmt.Errorf("Portal auth issue: %w", err)
		}
		_, link, ok := strings.Cut(string(output), "Redeem URL: ")
		link = strings.TrimSpace(link)
		parsed, err := url.Parse(link)
		if !ok || err != nil || parsed.Scheme != "https" || parsed.User != nil || !strings.EqualFold(parsed.Hostname(), u.Hostname()) || !strings.HasPrefix(parsed.Fragment, "credential=") {
			return errors.New("invalid Portal invite")
		}
		current = record.Relay
		i.Link(link)
	}
	return s.Err()
}
