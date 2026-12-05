package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/agent/transcript"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/pkg/fsutil"
)

const ompRPCCaps = protocol.CapOMPRPC | protocol.CapChat | protocol.CapSideQuestion

func (e savedSession) isOMPRPC() bool {
	return e.Info.GetAgentProtocol() == agentspec.ProtocolOMPRPC
}

func (d *Daemon) ompRPCBridge(id string) *ompRPCBridge {
	d.sessionMu.Lock()
	defer d.sessionMu.Unlock()
	return d.ompRPCBridges[id]
}

func (d *Daemon) removeOMPRPCBridge(id string, b *ompRPCBridge) {
	d.noteOMPRPCTranscript(b)
	d.sessionMu.Lock()
	defer d.sessionMu.Unlock()
	if d.ompRPCBridges[id] == b {
		delete(d.ompRPCBridges, id)
	}
}

// Verify that this bridge still owns a running, non-closing OMP RPC session
// before admitting a prompt. OMPTranscriptExpected is persisted only once a
// non-empty transcript file is actually observed on disk.
func (d *Daemon) admitOMPRPCPrompt(b *ompRPCBridge) error {
	id := b.session.ID()
	d.sessionMu.Lock()
	defer d.sessionMu.Unlock()
	entry := d.saved[id]
	if d.ompRPCBridges[id] != b || entry.Intent == "closing" || entry.Intent == "stopping" {
		return fmt.Errorf("OMP RPC session %q is not running", id)
	}
	return nil
}

func ompRPCTranscriptWritten(path string) bool {
	if path == "" {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular() && info.Size() > 0
}

// Record that the native OMP RPC session has produced a non-empty transcript
// file so a later resume will not silently recreate a deleted conversation.
func (d *Daemon) noteOMPRPCTranscript(b *ompRPCBridge) {
	if d == nil || b == nil || b.session == nil {
		return
	}
	select {
	case <-b.initialized:
	default:
		return
	}
	path := b.sessionFile
	if path == "" {
		return
	}
	id := b.session.ID()
	d.sessionMu.Lock()
	entry, ok := d.saved[id]
	if !ok || d.ompRPCBridges[id] != b || entry.Intent == "closing" || entry.OMPTranscriptExpected ||
		(entry.TranscriptPath != "" && cleanPath(entry.TranscriptPath) != cleanPath(path)) {
		d.sessionMu.Unlock()
		return
	}
	d.sessionMu.Unlock()

	if !ompRPCTranscriptWritten(path) {
		return
	}

	d.sessionMu.Lock()
	defer d.sessionMu.Unlock()
	entry, ok = d.saved[id]
	if !ok || d.ompRPCBridges[id] != b || entry.Intent == "closing" || entry.OMPTranscriptExpected ||
		(entry.TranscriptPath != "" && cleanPath(entry.TranscriptPath) != cleanPath(path)) {
		return
	}
	entry.OMPTranscriptExpected = true
	if err := d.storeSessionLocked(id, entry); err != nil {
		d.log.Warn("record OMP RPC transcript state", "session", id, "err", err)
	}
}

type ompRPCResumeTarget struct {
	id   string
	file string // empty for a named startup of an unwritten conversation
}

func prepareOMPRPCLaunch(launch *agentspec.Launch, saved savedSession, resumeSaved, forceFresh bool) (ompRPCResumeTarget, error) {
	command := launch.Command
	if i := slices.Index(command, "--"); i >= 0 {
		// OMP ignores positional startup messages in RPC mode. Discard this
		// tail so the daemon's MCP and resume flags remain options.
		command = command[:i]
	}
	out := command[:1]
	picks := false
	for i := 1; i < len(command); i++ {
		arg := command[i]
		name, _, inline := strings.Cut(arg, "=")
		switch name {
		case "--resume", "-r", "--session", "--session-id", "--restore", "--fork",
			"--continue", "-c", "--from-claude", "--from-codex", "--no-session":
			picks = true
			if resumeSaved || forceFresh {
				switch name {
				case "--resume", "-r", "--session", "--session-id", "--restore", "--fork":
					if !inline && i+1 < len(command) && !strings.HasPrefix(command[i+1], "-") {
						i++
					}
				}
				continue
			}
			if name == "--no-session" {
				return ompRPCResumeTarget{}, errors.New("OMP native RPC requires session persistence")
			}
		}
		out = append(out, arg)
	}
	if !resumeSaved {
		if picks && !forceFresh {
			launch.Command = out
			return ompRPCResumeTarget{}, nil
		}
		id := conversationUUID()
		launch.Command = append(out, "--session-id", id)
		return ompRPCResumeTarget{id: id}, nil
	}

	id, file := saved.Info.GetConversationId(), saved.TranscriptPath
	if id == "" || !filepath.IsAbs(file) {
		return ompRPCResumeTarget{}, errors.New("cannot resume OMP RPC without a saved conversation ID and transcript path")
	}
	stat, err := os.Stat(file)
	if !saved.OMPTranscriptExpected && (errors.Is(err, os.ErrNotExist) || err == nil && stat.Mode().IsRegular() && stat.Size() == 0) {
		// OMP only creates its file once there is state worth keeping.
		// The named startup retains its UUID and storage directory.
		launch.Command = append(out, "--session-dir", filepath.Dir(file), "--session-id", id)
		return ompRPCResumeTarget{id: id}, nil
	}
	if err != nil {
		return ompRPCResumeTarget{}, fmt.Errorf("cannot resume saved OMP RPC conversation %s: %w", id, err)
	}
	if !stat.Mode().IsRegular() {
		return ompRPCResumeTarget{}, fmt.Errorf("cannot resume saved OMP RPC conversation %s: transcript is not a regular file", id)
	}
	if err := transcript.Verify(saved.Info, file); err != nil {
		return ompRPCResumeTarget{}, fmt.Errorf("cannot resume saved OMP RPC conversation %s: %w", id, err)
	}
	// OMP replays its last model and thinking level from the saved session.
	// Apply startup preferences only for a new conversation.
	out = append(out[:1], stripFlagWithValue(out[1:], "--model", "--provider", "--thinking", "--preset")...)
	launch.Command = append(out, "--resume", file)
	return ompRPCResumeTarget{id: id, file: file}, nil
}

func (d *Daemon) startOMPRPCSession(ctx context.Context, spec session.Spec, target ompRPCResumeTarget) (*session.Session, *ompRPCBridge, *agentPeer, error) {
	var bridgeRef atomic.Pointer[ompRPCBridge]
	spec.OnClose = func() error {
		if b := bridgeRef.Load(); b != nil {
			err := b.Close()
			d.noteOMPRPCTranscript(b)
			return err
		}
		return nil
	}
	s, err := session.StartHeadless(spec)
	if err != nil {
		return nil, nil, nil, err
	}
	// MCP initialization may be synchronous. Let OMP's peer serve its own
	// handshake while the session remains unpublished to front-ends.
	peer := d.projectAgents.activate(s)
	b, err := d.openOMPRPC(ctx, s, spec.Command, s.ChildEnv(), spec.Project)
	if err != nil {
		_ = s.Close()
		return nil, nil, nil, err
	}
	bridgeRef.Store(b)
	if b.sessionID == "" || !filepath.IsAbs(b.sessionFile) {
		_ = s.Close()
		return nil, nil, nil, errors.New("OMP RPC did not report a persistent conversation")
	}
	if target.id != "" && b.sessionID != target.id || target.file != "" && cleanPath(b.sessionFile) != cleanPath(target.file) {
		_ = s.Close()
		return nil, nil, nil, fmt.Errorf("OMP RPC opened a different conversation than %s", target.id)
	}
	return s, b, peer, nil
}

const ompRPCMCPPrefix = "omp-rpc-mcp-"

// OMP loads --plugin-dir's .mcp.json for this invocation without replacing
// the user's profile or project MCP settings.
func (d *Daemon) withOMPRPCMCP(ctx context.Context, launch *agentspec.Launch, id, parent string) (_ string, _ func(), err error) {
	servers, release := d.resolveACPMCPServers(ctx, launch, id, parent)
	if len(servers) == 0 && launch.Sandbox == "" {
		return "", release, nil
	}
	defer func() {
		if err != nil {
			release()
		}
	}()
	run, err := d.runDir()
	if err != nil {
		return "", nil, err
	}
	root, err := os.MkdirTemp(run, ompRPCMCPPrefix)
	if err != nil {
		return "", nil, err
	}
	defer func() {
		if err != nil {
			_ = os.RemoveAll(root)
		}
	}()

	if len(servers) > 0 {
		type serverConfig struct {
			Type    string            `json:"type"`
			Command string            `json:"command,omitempty"`
			Args    []string          `json:"args,omitempty"`
			Env     map[string]string `json:"env,omitempty"`
			URL     string            `json:"url,omitempty"`
			Headers map[string]string `json:"headers,omitempty"`
		}
		// OMP treats placeholder-expanded server env values as literal.
		// Keep resolved secrets and bearer tokens out of the plugin file.
		nextEnv := 0
		envRef := func(value string) string {
			key := "MAKO_MCP_TOKEN_OMP_" + strconv.Itoa(nextEnv)
			nextEnv++
			launch.SetEnv(key, value)
			return "${" + key + "}"
		}
		config := make(map[string]serverConfig, len(servers))
		for _, server := range servers {
			if server.URL != "" {
				c := serverConfig{Type: "http", URL: envRef(server.URL)}
				if server.BearerToken != "" {
					c.Headers = map[string]string{"Authorization": "Bearer " + envRef(server.BearerToken)}
				}
				config[server.ID] = c
				continue
			}
			if server.Command != "" {
				command := server.Command
				if !filepath.IsAbs(command) && strings.ContainsAny(command, `/\`) {
					command = filepath.Join(launch.Dir, command)
				}
				c := serverConfig{Type: "stdio", Command: command, Args: server.Args}
				if len(server.Env) > 0 {
					c.Env = make(map[string]string, len(server.Env))
					for key, value := range server.Env {
						c.Env[key] = envRef(value)
					}
				}
				config[server.ID] = c
			}
		}
		body, err := json.Marshal(struct {
			Servers map[string]serverConfig `json:"mcpServers"`
		}{config})
		if err != nil {
			return "", nil, err
		}
		pluginDir := filepath.Join(root, "mako-context")
		if err := os.Mkdir(pluginDir, 0o700); err != nil {
			return "", nil, err
		}
		if err := fsutil.Write(filepath.Join(pluginDir, ".mcp.json"), body); err != nil {
			return "", nil, err
		}
		launch.Command = append(launch.Command, "--plugin-dir", pluginDir)
	}

	// The servers inherit this session's credentials and, when boxed, must
	// run inside its sandbox, not the user's shared OMP daemon.
	settings := filepath.Join(root, "settings.json")
	if err := fsutil.Write(settings, []byte(`{"mcp":{"shared":false}}`)); err != nil {
		return "", nil, err
	}
	launch.Command = append(launch.Command, "--config", settings)
	return root, func() {
		release()
		_ = os.RemoveAll(root)
	}, nil
}

func gcOMPRPCMCP(run string) error {
	// Native processes do not survive daemon restart. No overlay from a
	// previous daemon can still have an owner.
	paths, err := os.ReadDir(run)
	if err != nil {
		return err
	}
	for _, ent := range paths {
		suffix, ok := strings.CutPrefix(ent.Name(), ompRPCMCPPrefix)
		if !ent.IsDir() || !ok {
			continue
		}
		if _, parseErr := strconv.ParseUint(suffix, 10, 64); parseErr == nil {
			err = errors.Join(err, os.RemoveAll(filepath.Join(run, ent.Name())))
		}
	}
	return err
}
