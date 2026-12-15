package helper

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/ironpark/mako/internal/wire/agentcli"
)

const agentOpenActiveEnv = "MAKO_OPEN_ACTIVE"

const agentOpenUsage = `Usage:
  mako-open [--no-tunnel] <url|path>...

Open a URL or file on your connected Mako client (mako-gui, mako attach, or
mako open --listen), falling back to the local desktop opener when available.
`

// RunAgentOpen implements the single-word `mako-open` $BROWSER shim placed in
// every Mako session's PATH.
func RunAgentOpen(args []string, _ io.Reader, stdout, stderr io.Writer) int {
	if len(args) < 1 {
		fmt.Fprintln(stderr, "mako-open: missing hook socket argument")
		return 2
	}
	if os.Getenv(agentOpenActiveEnv) == "1" {
		fmt.Fprintln(stderr, "mako-open: refusing recursive $BROWSER invocation")
		return 1
	}

	socket := args[0]
	rest := args[1:]

	var (
		noTunnel bool
		targets  []string
		afterSep bool
	)
	for _, a := range rest {
		if afterSep {
			targets = append(targets, a)
			continue
		}
		switch a {
		case "--":
			afterSep = true
		case "-h", "--help":
			_, _ = io.WriteString(stdout, agentOpenUsage)
			return 0
		case "-no-tunnel", "--no-tunnel":
			noTunnel = true
		default:
			if strings.HasPrefix(a, "-") {
				fmt.Fprintf(stderr, "mako-open: unknown flag %q\n", a)
				return 2
			}
			targets = append(targets, a)
		}
	}
	if len(targets) == 0 {
		fmt.Fprintln(stderr, "mako-open: missing URL or file target")
		return 2
	}

	session := cmp.Or(os.Getenv("MAKO_SESSION"), os.Getenv("AGENT_MAKO_SESSION"))
	cwd, _ := os.Getwd()

	for _, raw := range targets {
		kind, resolved, err := classifyLocalOpenTarget(raw, cwd)
		if err != nil {
			fmt.Fprintf(stderr, "mako-open: %v\n", err)
			return 1
		}
		if session != "" && socket != "" {
			delivered, deniedMsg := sendHookOpenTarget(socket, session, agentcli.AgentOpenInput{
				Kind:     kind,
				Target:   resolved,
				NoTunnel: noTunnel,
			})
			if deniedMsg != "" {
				fmt.Fprintf(stderr, "mako-open: %s\n", deniedMsg)
				return 1
			}
			if delivered {
				continue
			}
		}
		if !hasLocalDesktopOpener() {
			fmt.Fprintln(stderr, "mako-open: no connected Mako client (mako attach, mako-gui, or mako open --listen) is watching this session and no local desktop display is available")
			return 1
		}
		if err := launchLocalOpener(resolved); err != nil {
			fmt.Fprintf(stderr, "mako-open: %v\n", err)
			return 1
		}
	}
	return 0
}

func classifyLocalOpenTarget(raw, cwd string) (kind, resolved string, err error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", "", errors.New("empty target")
	}
	if u, perr := url.Parse(trimmed); perr == nil && len(u.Scheme) > 1 {
		scheme := strings.ToLower(u.Scheme)
		switch scheme {
		case "http", "https":
			if u.Host == "" {
				return "", "", fmt.Errorf("invalid URL %q", raw)
			}
			return "url", trimmed, nil
		case "mailto":
			if strings.TrimSpace(u.Opaque) == "" && u.Path == "" {
				return "", "", fmt.Errorf("invalid mailto URL %q", raw)
			}
			return "url", trimmed, nil
		case "file":
			if (u.Host == "" || strings.EqualFold(u.Host, "localhost")) && u.Path != "" {
				p := u.Path
				if runtime.GOOS == "windows" && len(p) >= 3 && p[0] == '/' && p[2] == ':' {
					p = p[1:]
				}
				trimmed = filepath.FromSlash(p)
			} else {
				return "", "", fmt.Errorf("unsupported file URL %q", raw)
			}
		default:
			if strings.HasPrefix(trimmed, u.Scheme+"://") {
				return "url", trimmed, nil
			}
		}
	}

	p := trimmed
	if p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		if home, herr := os.UserHomeDir(); herr == nil && home != "" {
			if p == "~" {
				p = home
			} else {
				p = filepath.Join(home, p[2:])
			}
		}
	}
	if !filepath.IsAbs(p) && cwd != "" {
		p = filepath.Join(cwd, p)
	}
	p = filepath.Clean(p)
	info, statErr := os.Stat(p)
	if statErr != nil {
		return "", "", statErr
	}
	if info.IsDir() {
		return "", "", fmt.Errorf("%s is a directory", raw)
	}
	return "file", p, nil
}

func sendHookOpenTarget(socket, session string, in agentcli.AgentOpenInput) (delivered bool, deniedMsg string) {
	payload, err := json.Marshal(in)
	if err != nil {
		return false, ""
	}
	conn, err := dialUnixWithRetry(socket, time.Second, 2*time.Second)
	if err != nil {
		return false, ""
	}
	defer conn.Close()

	msg := agentcli.HookMessage{
		Session: session,
		Token:   agentcli.ReadHookToken(socket, session),
		Seq:     time.Now().UnixNano(),
		Kind:    agentcli.ArgAgentOpen,
		Input:   payload,
	}
	_ = conn.SetDeadline(time.Now().Add(4 * time.Second))
	if err := json.NewEncoder(conn).Encode(msg); err != nil {
		return false, ""
	}
	var reply agentcli.HookReply
	if err := json.NewDecoder(conn).Decode(&reply); err != nil {
		return false, ""
	}
	if reply.Decision == agentcli.DecisionDeny {
		return false, cmp.Or(reply.Message, "open request refused by daemon")
	}
	return reply.Decision == agentcli.DecisionAllow, ""
}

func hasLocalDesktopOpener() bool {
	switch runtime.GOOS {
	case "darwin", "windows":
		return true
	default:
		return strings.TrimSpace(os.Getenv("DISPLAY")) != "" || strings.TrimSpace(os.Getenv("WAYLAND_DISPLAY")) != ""
	}
}

func launchLocalOpener(target string) error {
	if strings.HasPrefix(target, "-") {
		return fmt.Errorf("refusing target with leading '-': %q", target)
	}
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", "--", target)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", target)
	default:
		cmd = exec.Command("xdg-open", target)
	}
	environ := os.Environ()
	env := make([]string, 0, len(environ)+1)
	for _, kv := range environ {
		k, _, ok := strings.Cut(kv, "=")
		if ok && (strings.EqualFold(k, "BROWSER") || strings.EqualFold(k, agentOpenActiveEnv)) {
			continue
		}
		env = append(env, kv)
	}
	env = append(env, agentOpenActiveEnv+"=1")
	cmd.Env = env
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() {
		done <- cmd.Wait()
	}()
	select {
	case err := <-done:
		return err
	case <-time.After(250 * time.Millisecond):
		return nil
	}
}
