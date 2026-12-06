package agy

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/sys/homefs"
)

// agy reads MCP servers from its global mcp_config.json, not from a CLI flag.
// Mako merges its servers there while keeping the user's own entries intact.
//
// Credential handling:
//   - For the built-in "mako" stdio bridge, session credentials (MAKO_SESSION
//     and MAKO_AGENT_MCP_TOKEN / token file) go strictly into the launch
//     process environment rather than mcp_config.json, so concurrent agy
//     sessions authenticate independently without overwriting one another.
//   - For external Streamable HTTP MCP servers that declare an explicit
//     BearerToken, agy's mcp_config.json schema requires the Authorization
//     header in the file itself. Mako writes mcp_config.json with mode 0600
//     for the lifetime of the session lease and removes the entry when the
//     last referencing lease releases (provided the user did not manually
//     edit it).

var mcpMu sync.Mutex

// mcpConfigFile is agy's global mcp_config.json, honoring HOME in env when set.
func mcpConfigFile(env map[string]string) (string, error) {
	if home := env["HOME"]; home != "" {
		return filepath.Join(home, ".gemini", "config", "mcp_config.json"), nil
	}
	home, err := os.UserHomeDir()
	return filepath.Join(home, ".gemini", "config", "mcp_config.json"), err
}

// SharesMCPConfig implements agent.SharedMCPConfig for agy, whose global
// mcp_config.json is shared across all concurrent sessions.
func (*Agent) SharesMCPConfig() bool { return true }

// MCPConfigPath implements agent.LeasedMCPConfig.
func (*Agent) MCPConfigPath(env map[string]string) (string, error) {
	return mcpConfigFile(env)
}

// FormatMCPServers implements agent.LeasedMCPConfig: converts servers into
// canonical compact JSON entries for mcp_config.json and sets built-in "mako"
// credentials on l.Env when l is non-nil.
func (*Agent) FormatMCPServers(l *agent.Launch, servers []agent.Server) (map[string]json.RawMessage, bool, error) {
	entries := make(map[string]json.RawMessage, len(servers))
	hasLoopbackHTTP := false
	for _, s := range servers {
		if s.ID == "" {
			continue
		}
		var spec map[string]any
		switch {
		case s.ID == "mako" && s.Command != "":
			// Pass per-session credentials via the agy process environment so
			// concurrent agy sessions share the static bridge entry safely.
			if l != nil {
				for k, v := range s.Env {
					l.SetEnv(k, v)
				}
			}
			spec = map[string]any{
				"command":  s.Command,
				"args":     s.ArgList(),
				"disabled": false,
			}
		case s.URL != "":
			spec = map[string]any{
				"serverUrl": s.URL,
				"disabled":  false,
			}
			if s.BearerToken != "" {
				spec["headers"] = map[string]string{"Authorization": "Bearer " + s.BearerToken}
			}
			if agent.IsLoopbackURL(s.URL) {
				hasLoopbackHTTP = true
			}
		case s.Command != "":
			spec = map[string]any{
				"command":  s.Command,
				"args":     s.ArgList(),
				"disabled": false,
			}
			if len(s.Env) > 0 {
				spec["env"] = s.Env
			}
		default:
			continue
		}
		encoded, err := json.Marshal(spec)
		if err != nil {
			return nil, false, err
		}
		entries[s.ID] = encoded
	}
	return entries, hasLoopbackHTTP, nil
}

// ApplyMCPConfigDiff implements agent.LeasedMCPConfig: atomically updates
// mcp_config.json at path by applying removeIfHashMatches (only removing an
// entry when its current compact JSON SHA-256 still matches the recorded hash,
// preserving user-authored and user-edited entries) and upserting upsert.
// Safely handles missing files, 0-byte files, UTF-8 BOMs, and JSON null values.
func (*Agent) ApplyMCPConfigDiff(path string, upsert map[string]json.RawMessage, removeIfHashMatches map[string]string) error {
	return applyMCPConfigDiff(path, upsert, removeIfHashMatches)
}

// WithServers merges servers into agy's mcp_config.json and passes per-session
// built-in MCP credentials through l.Env. When called standalone (outside the
// daemon's sharedMCPLeaseManager), the returned cleanup removes only entries
// whose on-disk hash still matches what this call wrote.
func (a *Agent) WithServers(l *agent.Launch, servers []agent.Server, _, _ string) (func(), error) {
	var env map[string]string
	if l != nil {
		env = l.Env
	}
	path, err := a.MCPConfigPath(env)
	if err != nil {
		return nil, err
	}
	entries, hasLoopbackHTTP, err := a.FormatMCPServers(l, servers)
	if err != nil {
		return nil, err
	}
	if len(entries) == 0 {
		return func() {}, nil
	}
	if err := applyMCPConfigDiff(path, entries, nil); err != nil {
		return nil, err
	}
	if hasLoopbackHTTP {
		agent.EnsureLocalProxyBypass(l)
	}
	hashes := make(map[string]string, len(entries))
	for id, raw := range entries {
		hashes[id] = hashCompactJSON(raw)
	}
	return sync.OnceFunc(func() {
		_ = applyMCPConfigDiff(path, nil, hashes)
	}), nil
}

func hashCompactJSON(raw []byte) string {
	var buf bytes.Buffer
	if json.Compact(&buf, raw) == nil {
		sum := sha256.Sum256(buf.Bytes())
		return hex.EncodeToString(sum[:])
	}
	sum := sha256.Sum256(bytes.TrimSpace(raw))
	return hex.EncodeToString(sum[:])
}

func applyMCPConfigDiff(path string, upsert map[string]json.RawMessage, removeIfHashMatches map[string]string) error {
	mcpMu.Lock()
	defer mcpMu.Unlock()

	doc := map[string]json.RawMessage{}
	body, err := homefs.ReadFile(path)
	fileExisted := false
	wasNullOrEmpty := false
	switch {
	case err == nil:
		fileExisted = true
		trimmed := bytes.TrimSpace(bytes.TrimPrefix(body, []byte("\xef\xbb\xbf")))
		switch {
		case len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")):
			wasNullOrEmpty = true
		default:
			if err := json.Unmarshal(trimmed, &doc); err != nil {
				return fmt.Errorf("parse %s: %w", path, err) // user's file; refuse to overwrite
			}
			if doc == nil {
				doc = map[string]json.RawMessage{}
				wasNullOrEmpty = true
			}
		}
	case os.IsNotExist(err):
		if len(upsert) == 0 {
			return nil
		}
	default:
		return err
	}

	mcpServers := map[string]json.RawMessage{}
	if raw := bytes.TrimSpace(doc["mcpServers"]); len(raw) > 0 && !bytes.Equal(raw, []byte("null")) {
		if err := json.Unmarshal(raw, &mcpServers); err != nil {
			return fmt.Errorf("parse mcpServers in %s: %w", path, err)
		}
		if mcpServers == nil {
			mcpServers = map[string]json.RawMessage{}
		}
	}

	changed := false
	for id, wantHash := range removeIfHashMatches {
		if _, replacing := upsert[id]; replacing {
			continue
		}
		prev, ok := mcpServers[id]
		if !ok {
			continue
		}
		if hashCompactJSON(prev) == wantHash {
			delete(mcpServers, id)
			changed = true
		}
	}
	for id, raw := range upsert {
		var compact bytes.Buffer
		if err := json.Compact(&compact, raw); err != nil {
			return err
		}
		encoded := compact.Bytes()
		var was bytes.Buffer
		if prev, ok := mcpServers[id]; ok && json.Compact(&was, prev) == nil && bytes.Equal(was.Bytes(), encoded) {
			continue
		}
		mcpServers[id] = append(json.RawMessage(nil), encoded...)
		changed = true
	}

	if !changed && fileExisted && !wasNullOrEmpty {
		return nil
	}
	if !changed && !fileExisted && len(mcpServers) == 0 {
		return nil
	}

	encodedServers, err := json.Marshal(mcpServers)
	if err != nil {
		return err
	}
	doc["mcpServers"] = encodedServers
	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	if err := homefs.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return homefs.Write(path, append(out, '\n'))
}
