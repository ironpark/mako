// Package resolver resolves configured MCP servers (Zed's context servers)
// into agent launch commands, executing installed Zed extension Wasm
// modules when a server does not specify a static command.
package resolver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/ironpark/mako/internal/dev/mcp"
	"github.com/ironpark/mako/internal/dev/zed"
	"github.com/ironpark/mako/internal/dev/zedhost"
	"github.com/ironpark/mako/internal/sys/secretref"
)

// Launch is a server resolved to the command that starts it, as an
// agent's driver gives it to the agent.
type Launch = mcp.Launch

// Resolver turns the servers configured into commands, running the wasm
// of the extensions that have them. What an extension answered is kept
// for a while, since asking can mean looking up and installing packages.
type Resolver struct {
	// Extensions is where the Zed extensions are installed; Work holds
	// their work directories, where they install their servers.
	Extensions, Work string
	Log              *slog.Logger

	mu    sync.Mutex // guards cache
	cache map[string]cached
}

type extensionTurnKey struct {
	work  string
	extID string
}

var (
	extensionTurnsMu sync.Mutex
	extensionTurns   = map[extensionTurnKey]chan struct{}{}
)

// extensionTurn returns the shared per-(work, extID) serialization semaphore
// used by both Resolver.resolveServer and Configuration so concurrent resolves
// and settings previews never mutate the same extension work directory at once.
func extensionTurn(work, extID string) chan struct{} {
	if work != "" {
		if abs, err := filepath.Abs(work); err == nil {
			work = abs
		} else {
			work = filepath.Clean(work)
		}
	}
	key := extensionTurnKey{work: work, extID: extID}
	extensionTurnsMu.Lock()
	defer extensionTurnsMu.Unlock()
	ch, ok := extensionTurns[key]
	if !ok {
		ch = make(chan struct{}, 1)
		extensionTurns[key] = ch
	}
	return ch
}

type cached struct {
	key    string // the extension's version and the server's settings
	launch Launch
	at     time.Time
}

// cacheFor is how long an extension's answer is used before asking again,
// which updates a server the extension installs from its latest release.
const cacheFor = 6 * time.Hour

func (r *Resolver) log() *slog.Logger {
	if r.Log == nil {
		return slog.New(slog.DiscardHandler)
	}
	return r.Log
}

// Resolve lists the enabled servers as commands, sorted by ID: those
// configured with a command, and those of the extensions installed. A
// server that cannot be resolved, as one lacking its settings, is logged
// and left out.
//
// Each extension server resolves one at a time across callers. A server
// waiting past ctx returns any cached command instead, without asking its
// extension.
func (r *Resolver) Resolve(ctx context.Context, servers map[string]mcp.Server) []Launch {
	return r.resolveAll(ctx, servers, func(_ string, s mcp.Server) bool { return s.On() })
}

// ResolveOnly is Resolve for the servers ids alone, as a profile picks
// them, whether or not they are enabled.
func (r *Resolver) ResolveOnly(ctx context.Context, servers map[string]mcp.Server, ids []string) []Launch {
	return r.resolveAll(ctx, servers, func(id string, _ mcp.Server) bool { return slices.Contains(ids, id) })
}

func (r *Resolver) serverTurn(id string) chan struct{} {
	return extensionTurn(r.Work, id)
}

func cloneLaunch(l Launch) Launch {
	l.Args = slices.Clone(l.Args)
	l.Env = maps.Clone(l.Env)
	return l
}

func (r *Resolver) resolveAll(ctx context.Context, servers map[string]mcp.Server, on func(string, mcp.Server) bool) []Launch {
	byServer := map[string]zed.Extension{}
	if r.Extensions != "" {
		exts, err := (&zed.Store{Dir: r.Extensions}).Installed()
		if err != nil {
			r.log().Warn("mcp: reading the extensions", "err", err)
		}
		for _, e := range exts {
			for _, id := range e.ContextServerIDs() {
				byServer[id] = e
			}
		}
	}
	ids := slices.Sorted(maps.Keys(servers))
	for id := range byServer {
		if _, ok := servers[id]; !ok {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)

	var out []Launch
	for _, id := range ids {
		s := servers[id]
		if !on(id, s) {
			continue
		}
		// An extension's settings are handed to its wasm and kept with
		// its answer: no place for a secret, nor a reference to one,
		// which would reach the server unread.
		if secretref.ContainsRefJSON(s.Settings) {
			r.log().Warn("mcp: server left out: its settings name a secret reference; use command.env for external secret references", "server", id)
			continue
		}
		if s.Command != nil && s.Command.Path != "" {
			out = append(out, Launch{
				ID:      id,
				Command: mcp.ExpandHome(s.Command.Path),
				Args:    slices.Clone(s.Command.Args),
				Env:     maps.Clone(s.Command.Env),
			})
			continue
		}
		ext, ok := byServer[id]
		if !ok {
			continue // configured for an extension since removed
		}
		if l, ok := r.resolveServer(ctx, id, servers, ext); ok {
			out = append(out, l)
		}
	}
	return out
}

func (r *Resolver) resolveServer(ctx context.Context, id string, servers map[string]mcp.Server, ext zed.Extension) (Launch, bool) {
	s := servers[id]
	if l, ok := r.cached(id, s, ext); ok {
		return l, true
	}
	if ctx.Err() != nil {
		return Launch{}, false
	}
	// Key turns by extension ID so two context servers backed by the same
	// Zed extension never race on its shared work directory.
	turn := r.serverTurn(ext.ID)
	select {
	case turn <- struct{}{}:
		defer func() { <-turn }()
	case <-ctx.Done():
		if l, ok := r.cached(id, s, ext); ok {
			return l, true
		}
		return Launch{}, false
	}
	if ctx.Err() != nil {
		if l, ok := r.cached(id, s, ext); ok {
			return l, true
		}
		return Launch{}, false
	}
	l, err := r.resolve(ctx, id, servers, ext)
	if err != nil {
		r.log().Warn("mcp: server left out", "server", id, "extension", ext.ID, "err", err)
		return Launch{}, false
	}
	return l, true
}

func (r *Resolver) isolatedRequestFor(id string, servers map[string]mcp.Server, ext zed.Extension) zedhost.IsolatedRequest {
	s := servers[id]
	settings := make(map[string]string, len(ext.ContextServers)+1)
	addSettings := func(serverID string) {
		srv, ok := servers[serverID]
		if !ok || secretref.ContainsRefJSON(srv.Settings) {
			return
		}
		if v, err := settingsFor("context_servers", srv); err == nil && v != "" {
			settings[serverID] = v
		}
	}
	for _, serverID := range ext.ContextServerIDs() {
		addSettings(serverID)
	}
	addSettings(id)
	defaultSettings, _ := settingsFor("context_servers", mcp.Server{})
	return zedhost.IsolatedRequest{
		WorkDir:                      r.Work,
		Extension:                    ext,
		ServerID:                     id,
		Settings:                     settings,
		DefaultContextServerSettings: defaultSettings,
		AllowInstall:                 true,
		AllowExec:                    s.AllowExtensionExec,
	}
}

func configurationRequest(ext zed.Extension, work, id string) zedhost.IsolatedRequest {
	return zedhost.IsolatedRequest{
		WorkDir:      work,
		Extension:    ext,
		ServerID:     id,
		AllowInstall: false,
		AllowExec:    false,
	}
}

func (r *Resolver) resolve(ctx context.Context, id string, servers map[string]mcp.Server, ext zed.Extension) (Launch, error) {
	s := servers[id]
	if l, ok := r.cached(id, s, ext); ok {
		return l, nil
	}
	start := time.Now()
	cmd, err := zedhost.RunIsolatedCommand(ctx, r.isolatedRequestFor(id, servers, ext))
	if err != nil {
		return Launch{}, err
	}
	l := Launch{ID: id, Command: stable(cmd.Command), Args: cmd.Args, Env: map[string]string{}}
	for _, kv := range cmd.Env {
		l.Env[kv[0]] = kv[1]
	}
	r.mu.Lock()
	if r.cache == nil {
		r.cache = map[string]cached{}
	}
	r.cache[id] = cached{key: cacheKey(s, ext), launch: l, at: time.Now()}
	r.mu.Unlock()
	r.log().Info("mcp: server resolved", "server", id, "command", l.Command, "took", time.Since(start).Round(time.Millisecond))
	return cloneLaunch(l), nil
}

func cacheKey(s mcp.Server, ext zed.Extension) string {
	return fmt.Sprintf("%s@%s\x00%t\x00%s", ext.ID, ext.Version, s.AllowExtensionExec, string(s.Settings))
}

// cached is what the extension answered for the server before, while it
// still holds: for the same version and settings, and not too long ago.
func (r *Resolver) cached(id string, s mcp.Server, ext zed.Extension) (Launch, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c, ok := r.cache[id]
	if !ok || c.key != cacheKey(s, ext) || time.Since(c.at) >= cacheFor || !runnable(c.launch.Command) {
		return Launch{}, false
	}
	return cloneLaunch(c.launch), true
}

// settingsFor answers an extension's get-settings for a server, the key
// of category context_servers: its settings, as Zed's
// ContextServerSettings reads them.
func settingsFor(category string, s mcp.Server) (string, error) {
	if category != "context_servers" {
		return "", nil
	}
	settings := json.RawMessage("null")
	if len(s.Settings) > 0 {
		settings = s.Settings
	}
	b, err := json.Marshal(struct {
		Settings json.RawMessage `json:"settings"`
	}{settings})
	return string(b), err
}

// Configuration asks the extension that has the server how to set it up,
// for the settings page: its instructions and default settings. Previewing
// configuration never permits npm installs or host command execution, and
// serializes on the shared (work, ext.ID) turn so it never races with an
// active Resolve on the same extension work directory.
func Configuration(ctx context.Context, ext zed.Extension, work, id string) (*zedhost.ContextServerConfiguration, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	turn := extensionTurn(work, ext.ID)
	select {
	case turn <- struct{}{}:
		defer func() { <-turn }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return zedhost.RunIsolatedConfiguration(ctx, configurationRequest(ext, work, id))
}

// runnable reports whether a resolved command can still start, its
// program not removed since.
func runnable(command string) bool {
	if !filepath.IsAbs(command) {
		return true
	}
	_, err := os.Stat(command)
	return err == nil
}

// stable resolves a program reached through symlinks, as version managers
// put node behind a per-shell link that goes when the shell does.
func stable(command string) string {
	if !filepath.IsAbs(command) {
		return command
	}
	if p, err := filepath.EvalSymlinks(command); err == nil {
		return p
	}
	return command
}

// ErrNoServer is returned for a server no extension installed has.
var ErrNoServer = errors.New("mcp: no extension installed has the server")

// Find is the installed extension that has the server id.
func Find(extensions, id string) (zed.Extension, error) {
	exts, err := (&zed.Store{Dir: extensions}).Installed()
	if err != nil {
		return zed.Extension{}, err
	}
	for _, e := range exts {
		if _, ok := e.ContextServers[id]; ok {
			return e, nil
		}
	}
	return zed.Extension{}, fmt.Errorf("%w: %s", ErrNoServer, id)
}
