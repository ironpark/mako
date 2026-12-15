package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/mesh/openforward"
	"github.com/ironpark/mako/internal/wire/protocol"
)

const openCmdUsage = `Usage:
  mako open [--node <node>] [--no-tunnel] [--allow-unsafe] [--wait] [--tunnel-timeout <dur>] [--json] <url|path|node:path>
  mako open --listen [--session <id>] [--no-tunnel] [--allow-unsafe] [--tunnel-timeout <dur>] [--json]
  mako open --env [--shell sh|fish|pwsh]

Open a URL or file in your local desktop browser or default application.
Inside a Mako session (or via $BROWSER=mako-open), mako open forwards the
target to the connected Mako client (mako attach, mako-gui, or mako open --listen),
automatically port-forwarding remote localhost and OAuth redirect_uri URLs.
`

const (
	openWatchQueueSize = 32
	openWatchWorkers   = 4
)

type openParsedArgs struct {
	help          bool
	env           bool
	shell         string
	listen        bool
	session       string
	node          string
	noTunnel      bool
	allowUnsafe   bool
	wait          bool
	tunnelTimeout time.Duration
	tunnelSet     bool
	asJSON        bool
	targets       []string
}

type openOptions struct {
	globalNodeID  string
	cwd           string
	tempRoot      string
	chunkSize     int64
	maxDownload   int64
	checkPeriod   time.Duration
	getenv        func(string) string
	opener        func(ctx context.Context, target string) error
	revealer      func(ctx context.Context, filePath string) error
	hasDesktop    *bool // optional override for headless/desktop tests
	onListenReady func()
}

type openActionReport struct {
	Action     string `json:"action"` // "forwarded_to_client", "opened_locally", "tunneled_and_opened", "downloaded_and_opened", "downloaded_and_revealed"
	Kind       string `json:"kind"`
	Input      string `json:"input"`
	Opened     string `json:"opened,omitempty"`
	SessionID  string `json:"session_id,omitempty"`
	OriginNode string `json:"origin_node,omitempty"`
	Delivered  bool   `json:"delivered,omitempty"`
	Tunneled   bool   `json:"tunneled,omitempty"`
	RemotePort int    `json:"remote_port,omitempty"`
	LocalPort  int    `json:"local_port,omitempty"`
}

func parseOpenArgs(args []string, stderr io.Writer) (openParsedArgs, error) {
	fs := flag.NewFlagSet("open", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {}
	envFlag := fs.Bool("env", false, "print shell configuration setting BROWSER=mako-open")
	shellFlag := fs.String("shell", "sh", "shell syntax for --env (sh, fish, pwsh)")
	listenFlag := fs.Bool("listen", false, "listen for remote open targets and open them locally")
	sessionFlag := fs.String("session", "", "restrict --listen to a specific session ID")
	nodeFlag := fs.String("node", "", "open target originating from a remote node")
	noTunnelFlag := fs.Bool("no-tunnel", false, "disable automatic localhost TCP port forwarding")
	allowUnsafeFlag := fs.Bool("allow-unsafe", false, "open non-passive remote file types directly with OS handler instead of revealing in file manager")
	waitFlag := fs.Bool("wait", false, "keep running while forwarded localhost tunnels remain active")
	tunnelTimeoutFlag := fs.Duration("tunnel-timeout", openforward.DefaultIdleTimeout, "idle timeout for auto-forwarded localhost tunnels (0 keeps tunnels until exit)")
	jsonFlag := fs.Bool("json", false, "output JSON")

	pos, err := parseFlagsBeforeDashDash(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return openParsedArgs{help: true}, nil
		}
		return openParsedArgs{}, err
	}
	var tunnelSet bool
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "tunnel-timeout" {
			tunnelSet = true
		}
	})
	if *tunnelTimeoutFlag < 0 {
		return openParsedArgs{}, errors.New("open --tunnel-timeout must be non-negative")
	}

	out := openParsedArgs{
		env:           *envFlag,
		shell:         strings.TrimSpace(*shellFlag),
		listen:        *listenFlag,
		session:       strings.TrimSpace(*sessionFlag),
		node:          strings.TrimSpace(*nodeFlag),
		noTunnel:      *noTunnelFlag,
		allowUnsafe:   *allowUnsafeFlag,
		wait:          *waitFlag,
		tunnelTimeout: *tunnelTimeoutFlag,
		tunnelSet:     tunnelSet,
		asJSON:        *jsonFlag,
		targets:       pos,
	}
	if out.env && out.listen {
		return openParsedArgs{}, errors.New("open --env and --listen cannot be used together")
	}
	if out.env && len(out.targets) > 0 {
		return openParsedArgs{}, fmt.Errorf("open --env takes no target arguments (got %q)", out.targets[0])
	}
	if out.listen && len(out.targets) > 0 {
		return openParsedArgs{}, fmt.Errorf("open --listen takes no target arguments (got %q)", out.targets[0])
	}
	if !out.env && !out.listen && len(out.targets) == 0 {
		return openParsedArgs{}, errors.New("open needs a URL or file path (or use --listen / --env)")
	}
	return out, nil
}

// openIsOfflineArgs reports whether `mako open <args>` can be served without
// connecting to or autostarting a daemon (`-h`/`--help` or `--env`).
func openIsOfflineArgs(args []string) bool {
	parsed, err := parseOpenArgs(args, io.Discard)
	return err == nil && (parsed.help || parsed.env)
}

func openOfflineCmd(args []string, stdout, stderr io.Writer) error {
	parsed, err := parseOpenArgs(args, stderr)
	if err != nil {
		return err
	}
	if parsed.help {
		_, err := io.WriteString(stdout, openCmdUsage)
		return err
	}
	if parsed.env {
		snippet, err := openEnvSnippet(parsed.shell)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(stdout, snippet)
		return err
	}
	return errors.New("open requires a daemon connection")
}

func openEnvSnippet(shell string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(shell)) {
	case "", "sh", "bash", "zsh", "posix", "ksh", "ash", "dash":
		return `export BROWSER=mako-open`, nil
	case "fish":
		return `set -gx BROWSER mako-open`, nil
	case "pwsh", "powershell", "ps":
		return `$env:BROWSER = "mako-open"`, nil
	default:
		return "", fmt.Errorf("unsupported shell %q (supported: sh, fish, pwsh)", shell)
	}
}

func openCmd(ctx context.Context, c *client.Client, globalNodeID string, args []string, stdout, stderr io.Writer) error {
	sigCtx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	return runOpen(sigCtx, c, openOptions{globalNodeID: globalNodeID}, args, stdout, stderr)
}

func runOpen(ctx context.Context, c *client.Client, opts openOptions, args []string, stdout, stderr io.Writer) error {
	parsed, err := parseOpenArgs(args, stderr)
	if err != nil {
		return err
	}
	if parsed.help {
		_, err := io.WriteString(stdout, openCmdUsage)
		return err
	}
	if parsed.env {
		snippet, err := openEnvSnippet(parsed.shell)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(stdout, snippet)
		return err
	}

	getenv := opts.getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	if getenv(openforward.OpenActiveEnv) == "1" {
		return errors.New("open: refusing recursive $BROWSER invocation")
	}
	opener := opts.opener
	if opener == nil {
		opener = openforward.OpenWithOS
	}
	revealer := opts.revealer
	if revealer == nil {
		revealer = openforward.RevealWithOS
	}
	cwd := opts.cwd
	if cwd == "" {
		cwd, _ = os.Getwd()
	}

	localNodeID := ""
	if c != nil && c.Node() != nil {
		localNodeID = c.Node().GetId()
	}

	explicitNodeRef := cmp.Or(parsed.node, opts.globalNodeID)
	resolvedNodeID := ""
	if explicitNodeRef != "" && c != nil {
		resolvedNodeID, err = resolveNode(ctx, c, explicitNodeRef)
		if err != nil {
			return err
		}
	}

	newFwd := func() *openforward.Forwarder {
		disableIdle := parsed.tunnelSet && parsed.tunnelTimeout == 0
		var dial openforward.TunnelDialer
		if c != nil {
			dial = openforward.ClientTunnelDialer(c)
		}
		return openforward.New(openforward.Options{
			Dial:        dial,
			IdleTimeout: parsed.tunnelTimeout,
			DisableIdle: disableIdle,
			CheckPeriod: opts.checkPeriod,
		})
	}

	if parsed.listen {
		if c == nil {
			return errors.New("open --listen requires a daemon connection")
		}
		if resolvedNodeID != "" && resolvedNodeID != localNodeID {
			if err := ensureRevisionSupport(ctx, c, resolvedNodeID, protocol.RevisionOpenAndAtomicCopy, "open --listen"); err != nil {
				return err
			}
		} else if err := ensureRevisionSupport(ctx, c, "", protocol.RevisionOpenAndAtomicCopy, "open --listen"); err != nil {
			return err
		}
		fwd := newFwd()
		defer fwd.Close()
		defer openforward.CleanupAllStagedDirs()

		var ioMu sync.Mutex
		enc := json.NewEncoder(stdout)
		err := watchOpenEventsAsync(ctx, c, &protocol.WatchOpenTargets{
			NodeId:    resolvedNodeID,
			SessionId: parsed.session,
		}, opts.onListenReady, func(ev *protocol.OpenTargetEvent) {
			rep, execErr := executeOpenEvent(ctx, c, fwd, opener, revealer, localNodeID, opts.tempRoot, opts.chunkSize, opts.maxDownload, parsed.noTunnel, parsed.allowUnsafe, ev)
			ioMu.Lock()
			defer ioMu.Unlock()
			if execErr != nil {
				fmt.Fprintf(stderr, "mako open: %s\n", protocol.PrintableLine(execErr.Error()))
				return
			}
			if parsed.asJSON {
				_ = enc.Encode(rep)
				return
			}
			if rep.Tunneled {
				fmt.Fprintf(stderr, "[mako] forwarding localhost:%d -> %s:%d\n", rep.LocalPort, short(rep.OriginNode), rep.RemotePort)
			}
			if rep.Action == "downloaded_and_revealed" {
				fmt.Fprintf(stderr, "[mako] staged %s (revealed in file manager instead of executing; pass --allow-unsafe to open directly)\n", rep.Opened)
			}
		})
		if errors.Is(err, context.Canceled) {
			return nil
		}
		return err
	}

	var nodesCache []*protocol.Node
	var nodesLoaded bool
	loadNodes := func() ([]*protocol.Node, error) {
		if nodesLoaded {
			return nodesCache, nil
		}
		if c == nil {
			return nil, nil
		}
		var nerr error
		nodesCache, nerr = c.Nodes(ctx)
		if nerr != nil {
			return nil, nerr
		}
		nodesLoaded = true
		return nodesCache, nil
	}

	fwd := newFwd()
	defer fwd.Close()

	var (
		reports     []openActionReport
		anyTunneled bool
		cpHelper    = &cpEngine{
			c:           c,
			localNodeID: localNodeID,
			chunkSize:   cmp.Or(opts.chunkSize, int64(openforward.DefaultChunkSize)),
			cwd:         cwd,
			remoteHome:  map[string]string{},
			nodeOS:      map[string]string{},
		}
	)

	for _, rawTarget := range parsed.targets {
		spec, err := classifyOpenTarget(rawTarget, localNodeID, loadNodes)
		if err != nil {
			return err
		}

		targetNodeID := resolvedNodeID
		if spec.nodeID != "" {
			if targetNodeID != "" && targetNodeID != spec.nodeID {
				return fmt.Errorf("conflicting node %q (--node) and %q in %q", explicitNodeRef, spec.nodeRef, rawTarget)
			}
			targetNodeID = spec.nodeID
		}
		isExplicitRemote := targetNodeID != "" && targetNodeID != localNodeID

		if isExplicitRemote {
			if c == nil {
				return errors.New("opening from a remote node requires a daemon connection")
			}
			if err := ensureRevisionSupport(ctx, c, targetNodeID, protocol.RevisionTransfers, "open --node"); err != nil {
				return err
			}
			switch spec.kind {
			case protocol.OpenKindURL:
				if !openforward.IsSafeRemoteURL(spec.value) {
					return fmt.Errorf("refusing to open non-web URL scheme in %q", spec.value)
				}
				res, err := fwd.ForwardURL(ctx, localNodeID, targetNodeID, spec.value, parsed.noTunnel)
				if err != nil {
					return err
				}
				if err := opener(ctx, res.URL); err != nil {
					return err
				}
				action := "opened_locally"
				if res.Tunneled {
					action = "tunneled_and_opened"
					anyTunneled = true
					if !parsed.asJSON {
						fmt.Fprintf(stderr, "[mako] forwarding localhost:%d -> %s:%d\n", res.LocalPort, short(targetNodeID), res.RemotePort)
					}
				}
				reports = append(reports, openActionReport{
					Action:     action,
					Kind:       protocol.OpenKindURL,
					Input:      rawTarget,
					Opened:     res.URL,
					OriginNode: targetNodeID,
					Tunneled:   res.Tunneled,
					RemotePort: res.RemotePort,
					LocalPort:  res.LocalPort,
				})

			case protocol.OpenKindFile:
				remotePath, err := cpHelper.resolveRemotePath(ctx, targetNodeID, spec.value)
				if err != nil {
					return fmt.Errorf("resolve %s: %w", rawTarget, err)
				}
				stagedPath, err := openforward.DownloadRemoteFileWithLimit(ctx, c, targetNodeID, remotePath, opts.tempRoot, opts.chunkSize, opts.maxDownload)
				if err != nil {
					return err
				}
				action := "downloaded_and_opened"
				if parsed.allowUnsafe || openforward.IsSafeRemoteFile(stagedPath) {
					if err := opener(ctx, stagedPath); err != nil {
						return err
					}
				} else {
					action = "downloaded_and_revealed"
					if err := revealer(ctx, stagedPath); err != nil {
						return err
					}
					if !parsed.asJSON {
						fmt.Fprintf(stderr, "[mako] staged %s (revealed in file manager instead of executing; pass --allow-unsafe to open directly)\n", stagedPath)
					}
				}
				reports = append(reports, openActionReport{
					Action:     action,
					Kind:       protocol.OpenKindFile,
					Input:      rawTarget,
					Opened:     stagedPath,
					OriginNode: targetNodeID,
				})
			}
			continue
		}

		// Local / inside-session target: resolve local file paths before sending
		// OpenTarget so remote watching clients receive an absolute path they can
		// fetch via ReadFile(raw=true).
		resolvedValue := spec.value
		if spec.kind == protocol.OpenKindFile {
			resolvedValue, err = resolveLocalCpPath(spec.value, cwd)
			if err != nil {
				return err
			}
			info, statErr := os.Stat(resolvedValue)
			if statErr != nil {
				return statErr
			}
			if info.IsDir() {
				return fmt.Errorf("%s is a directory", rawTarget)
			}
		}

		sessionID, _ := envSessionContext(getenv)
		if c != nil {
			res, err := c.OpenTarget(ctx, &protocol.OpenTarget{
				SessionId: sessionID,
				Kind:      spec.kind,
				Target:    resolvedValue,
				NoTunnel:  parsed.noTunnel,
			})
			if err == nil && res.GetDelivered() {
				reports = append(reports, openActionReport{
					Action:     "forwarded_to_client",
					Kind:       spec.kind,
					Input:      rawTarget,
					SessionID:  sessionID,
					OriginNode: localNodeID,
					Delivered:  true,
				})
				continue
			}
		}

		// No connected watching Mako client handled it: fall back to local OS opener
		// when a desktop opener (or injected test opener) is available.
		desktopOK := opts.opener != nil || openforward.HasDesktopOpener(runtime.GOOS, getenv)
		if opts.hasDesktop != nil {
			desktopOK = *opts.hasDesktop
		}
		if !desktopOK {
			return errors.New("no connected Mako client (mako attach, mako-gui, or mako open --listen) is watching this session and no local desktop display is available")
		}
		if err := opener(ctx, resolvedValue); err != nil {
			return err
		}
		reports = append(reports, openActionReport{
			Action:     "opened_locally",
			Kind:       spec.kind,
			Input:      rawTarget,
			Opened:     resolvedValue,
			SessionID:  sessionID,
			OriginNode: localNodeID,
		})
	}

	if parsed.asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		var payload any = reports
		if len(reports) == 1 {
			payload = reports[0]
		}
		if err := enc.Encode(payload); err != nil {
			return err
		}
	}

	if anyTunneled || (parsed.wait && fwd.ActiveCount() > 0) {
		waitErr := fwd.Wait(ctx)
		if errors.Is(waitErr, context.Canceled) {
			return nil
		}
		return waitErr
	}
	return nil
}

// watchOpenEventsAsync decouples WatchOpenTargets stream reads from event
// execution (such as chunked remote file downloads) using a bounded worker pool
// so large downloads never head-of-line block incoming OAuth URL events.
func watchOpenEventsAsync(
	ctx context.Context,
	c *client.Client,
	req *protocol.WatchOpenTargets,
	onReady func(),
	handle func(*protocol.OpenTargetEvent),
) error {
	queue := make(chan *protocol.OpenTargetEvent, openWatchQueueSize)
	var wg sync.WaitGroup
	for range openWatchWorkers {
		wg.Go(func() {
			for ev := range queue {
				if ctx.Err() != nil {
					continue
				}
				handle(ev)
			}
		})
	}
	err := c.WatchOpenTargets(ctx, req, onReady, func(ev *protocol.OpenTargetEvent) {
		select {
		case queue <- ev:
		case <-ctx.Done():
		}
	})
	close(queue)
	wg.Wait()
	return err
}

type classifiedOpenTarget struct {
	kind    string
	value   string
	nodeRef string
	nodeID  string
}

func hasURLScheme(s string) (scheme string, hasSlashes bool, ok bool) {
	colon := strings.IndexByte(s, ':')
	if colon <= 1 { // single-letter prefixes like C: are Windows drives, not URL schemes
		return "", false, false
	}
	cand := s[:colon]
	if !isASCIIAlpha(cand[0]) {
		return "", false, false
	}
	for i := 1; i < len(cand); i++ {
		ch := cand[i]
		if !isASCIIAlpha(ch) && (ch < '0' || ch > '9') && ch != '+' && ch != '-' && ch != '.' {
			return "", false, false
		}
	}
	rest := s[colon+1:]
	return strings.ToLower(cand), strings.HasPrefix(rest, "//"), true
}

func isNonSlashURLScheme(scheme string) bool {
	switch scheme {
	case "mailto", "tel", "sms", "about", "data", "javascript", "urn", "magnet":
		return true
	default:
		return false
	}
}

func classifyOpenTarget(raw string, localNodeID string, loadNodes func() ([]*protocol.Node, error)) (classifiedOpenTarget, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.ContainsRune(trimmed, 0) {
		return classifiedOpenTarget{}, errors.New("empty or invalid target")
	}
	if isWindowsDrivePath(trimmed) || isWindowsUNCPath(trimmed) {
		return classifiedOpenTarget{kind: protocol.OpenKindFile, value: trimmed}, nil
	}

	if scheme, hasSlashes, ok := hasURLScheme(trimmed); ok {
		if hasSlashes {
			if scheme == "file" {
				if u, err := url.Parse(trimmed); err == nil && (u.Host == "" || strings.EqualFold(u.Host, "localhost")) && u.Path != "" {
					p := u.Path
					if runtime.GOOS == "windows" && len(p) >= 3 && p[0] == '/' && isWindowsDrivePath(p[1:]) {
						p = p[1:]
					}
					return classifiedOpenTarget{kind: protocol.OpenKindFile, value: filepath.FromSlash(p)}, nil
				}
			}
			return classifiedOpenTarget{kind: protocol.OpenKindURL, value: trimmed}, nil
		}
		if isNonSlashURLScheme(scheme) {
			return classifiedOpenTarget{kind: protocol.OpenKindURL, value: trimmed}, nil
		}
	}

	prefix, rest, leadingColon, isRemoteCandidate := splitRemoteNodePrefix(trimmed)
	if leadingColon {
		return classifiedOpenTarget{}, fmt.Errorf("missing node name before ':' in %q", raw)
	}
	if !isRemoteCandidate {
		return classifiedOpenTarget{kind: protocol.OpenKindFile, value: trimmed}, nil
	}

	// <prefix>:<rest> (including ssh:<id>:<rest>) without "://" — check for <node>:<path>.
	nodes, err := loadNodes()
	if err != nil {
		return classifiedOpenTarget{}, err
	}
	if len(nodes) > 0 || localNodeID != "" {
		id, count := resolveNodeRef(localNodeID, nodes, prefix)
		if count > 1 {
			return classifiedOpenTarget{}, fmt.Errorf("node %q in %q matches %d nodes; give more of its ID", prefix, raw, count)
		}
		if count == 1 {
			if rest == "" {
				return classifiedOpenTarget{}, fmt.Errorf("missing remote file path in %q", raw)
			}
			return classifiedOpenTarget{
				kind:    protocol.OpenKindFile,
				value:   rest,
				nodeRef: prefix,
				nodeID:  id,
			}, nil
		}
	}
	if strings.HasPrefix(prefix, "ssh:") || strings.HasPrefix(rest, "/") || strings.HasPrefix(rest, "~/") || strings.HasPrefix(rest, `~\`) || strings.HasPrefix(rest, `\`) {
		return classifiedOpenTarget{}, fmt.Errorf("unknown node %q in %q", prefix, raw)
	}
	return classifiedOpenTarget{kind: protocol.OpenKindFile, value: trimmed}, nil
}

func executeOpenEvent(
	ctx context.Context,
	c *client.Client,
	fwd *openforward.Forwarder,
	opener func(context.Context, string) error,
	revealer func(context.Context, string) error,
	localNodeID string,
	tempRoot string,
	chunkSize int64,
	maxDownload int64,
	forceNoTunnel bool,
	allowUnsafe bool,
	ev *protocol.OpenTargetEvent,
) (openActionReport, error) {
	if ev == nil {
		return openActionReport{}, errors.New("nil open event")
	}
	if revealer == nil {
		revealer = openforward.RevealWithOS
	}
	origin := strings.TrimSpace(ev.GetOriginNodeId())
	target := strings.TrimSpace(ev.GetTarget())
	if target == "" || strings.HasPrefix(target, "-") {
		return openActionReport{}, fmt.Errorf("refusing empty or flag-like open target %q", target)
	}
	switch ev.GetKind() {
	case protocol.OpenKindURL:
		if !openforward.IsSafeRemoteURL(target) {
			return openActionReport{}, fmt.Errorf("refusing to open non-web URL scheme in %q", target)
		}
		res, err := fwd.ForwardURL(ctx, localNodeID, origin, target, forceNoTunnel || ev.GetNoTunnel())
		if err != nil {
			return openActionReport{}, err
		}
		if err := opener(ctx, res.URL); err != nil {
			return openActionReport{}, err
		}
		action := "opened_locally"
		if res.Tunneled {
			action = "tunneled_and_opened"
		}
		return openActionReport{
			Action:     action,
			Kind:       protocol.OpenKindURL,
			Input:      target,
			Opened:     res.URL,
			SessionID:  ev.GetSessionId(),
			OriginNode: origin,
			Delivered:  true,
			Tunneled:   res.Tunneled,
			RemotePort: res.RemotePort,
			LocalPort:  res.LocalPort,
		}, nil

	case protocol.OpenKindFile:
		isLocal := origin == "" || (localNodeID != "" && origin == localNodeID)
		if isLocal {
			if err := opener(ctx, target); err != nil {
				return openActionReport{}, err
			}
			return openActionReport{
				Action:     "opened_locally",
				Kind:       protocol.OpenKindFile,
				Input:      target,
				Opened:     target,
				SessionID:  ev.GetSessionId(),
				OriginNode: origin,
				Delivered:  true,
			}, nil
		}
		stagedPath, err := openforward.DownloadRemoteFileWithLimit(ctx, c, origin, target, tempRoot, chunkSize, maxDownload)
		if err != nil {
			return openActionReport{}, err
		}
		action := "downloaded_and_opened"
		if allowUnsafe || openforward.IsSafeRemoteFile(stagedPath) {
			if err := opener(ctx, stagedPath); err != nil {
				return openActionReport{}, err
			}
		} else {
			action = "downloaded_and_revealed"
			if err := revealer(ctx, stagedPath); err != nil {
				return openActionReport{}, err
			}
		}
		return openActionReport{
			Action:     action,
			Kind:       protocol.OpenKindFile,
			Input:      target,
			Opened:     stagedPath,
			SessionID:  ev.GetSessionId(),
			OriginNode: origin,
			Delivered:  true,
		}, nil

	default:
		return openActionReport{}, fmt.Errorf("unsupported open target kind %q", ev.GetKind())
	}
}

// attachWithOpenWatch attaches to req while concurrently subscribing to
// WatchOpenTargets for req.SessionId whenever a local desktop opener (or
// injected test opener) is available, so remote $BROWSER / mako-open calls
// inside the attached session automatically open (and port-forward localhost
// OAuth URLs) on the user's client machine.
func attachWithOpenWatch(ctx context.Context, c *client.Client, req *protocol.Attach) error {
	return attachWithOpenWatchCustom(ctx, c, req, nil, "", nil)
}

func attachWithOpenWatchCustom(
	ctx context.Context,
	c *client.Client,
	req *protocol.Attach,
	opener func(context.Context, string) error,
	tempRoot string,
	onReady func(),
) error {
	watchEnabled := opener != nil || openforward.HasDesktopOpener(runtime.GOOS, os.Getenv)
	if !watchEnabled || c == nil || req.GetSessionId() == "" {
		return c.Attach(ctx, req)
	}
	if opener == nil {
		opener = openforward.OpenWithOS
	}
	localNodeID := ""
	if c.Node() != nil {
		localNodeID = c.Node().GetId()
	}

	watchCtx, stopWatch := context.WithCancel(ctx)
	fwd := openforward.New(openforward.Options{
		Dial:        openforward.ClientTunnelDialer(c),
		IdleTimeout: openforward.DefaultIdleTimeout,
	})
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer fwd.Close()
		defer openforward.CleanupAllStagedDirs()
		_ = watchOpenEventsAsync(watchCtx, c, &protocol.WatchOpenTargets{
			SessionId: req.GetSessionId(),
		}, onReady, func(ev *protocol.OpenTargetEvent) {
			rep, err := executeOpenEvent(watchCtx, c, fwd, opener, nil, localNodeID, tempRoot, 0, 0, false, false, ev)
			if err != nil {
				return
			}
			if rep.Tunneled {
				fmt.Fprintf(os.Stderr, "\r\n[mako] forwarding localhost:%d -> %s:%d\r\n", rep.LocalPort, short(rep.OriginNode), rep.RemotePort)
			} else if rep.Action == "downloaded_and_revealed" {
				fmt.Fprintf(os.Stderr, "\r\n[mako] staged %s (revealed in file manager instead of executing)\r\n", rep.Opened)
			}
		})
	}()

	err := c.Attach(ctx, req)
	stopWatch()
	<-done
	return err
}
