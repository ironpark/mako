package agy

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/core"
	"github.com/ironpark/mako/internal/sys/homefs"
)

const (
	maxMCPConfigRead = 1 << 20
	mcpURLKey        = "serverUrl"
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
				mcpURLKey:  s.URL,
				"disabled": false,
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
// Pre-existing user-authored entries (not matched by ownedHashes) are never
// claimed as Mako-owned: identical entries are allowed without claiming
// ownership, while differing entries return a clear conflict error before
// mutating disk. Safely handles missing files, 0-byte files, UTF-8 BOMs,
// JSON null values, non-regular files, and enforces 0600 mode when Mako
// entries are present.
func (*Agent) ApplyMCPConfigDiff(path string, upsert map[string]json.RawMessage, ownedHashes map[string]string, removeIfHashMatches map[string]string) (map[string]string, error) {
	return applyMCPConfigDiff(path, upsert, ownedHashes, removeIfHashMatches)
}

// WithServers merges servers into agy's mcp_config.json and passes per-session
// built-in MCP credentials through l.Env. When called standalone (outside the
// daemon's sharedMCPLeaseManager), the returned cleanup removes only Mako-owned
// entries whose on-disk hash still matches what this call wrote.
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
	owned, err := applyMCPConfigDiff(path, entries, nil, nil)
	if err != nil {
		return nil, err
	}
	if hasLoopbackHTTP {
		agent.EnsureLocalProxyBypass(l)
	}
	return sync.OnceFunc(func() {
		if len(owned) > 0 {
			_, _ = applyMCPConfigDiff(path, nil, nil, owned)
		}
	}), nil
}

// supersedesStagedCore reports whether prev is a stdio entry Mako wrote
// for another staged build of its own core: its command a staged mako-core
// in the directory want's command is in, the rest of it as want has it. Such
// an entry is Mako's whatever its lease says; earlier versions named the
// build itself and recorded no lease, so without this it read as the user's
// and blocked every agy launch after an update.
func supersedesStagedCore(prev, want []byte) bool {
	var p, w map[string]json.RawMessage
	if json.Unmarshal(prev, &p) != nil || json.Unmarshal(want, &w) != nil {
		return false
	}
	var pc, wc string
	if json.Unmarshal(p["command"], &pc) != nil || json.Unmarshal(w["command"], &wc) != nil {
		return false
	}
	if pc == wc || !core.IsStaged(pc) || !core.IsStaged(wc) || filepath.Dir(pc) != filepath.Dir(wc) {
		return false
	}
	delete(p, "command")
	delete(w, "command")
	pr, err1 := json.Marshal(p)
	wr, err2 := json.Marshal(w)
	return err1 == nil && err2 == nil && hashCompactJSON(pr) == hashCompactJSON(wr)
}

func hashCompactJSON(raw []byte) string {
	var v any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&v); err == nil {
		if canonical, err := json.Marshal(v); err == nil {
			sum := sha256.Sum256(canonical)
			return hex.EncodeToString(sum[:])
		}
	}
	var buf bytes.Buffer
	if json.Compact(&buf, raw) == nil {
		sum := sha256.Sum256(buf.Bytes())
		return hex.EncodeToString(sum[:])
	}
	sum := sha256.Sum256(bytes.TrimSpace(raw))
	return hex.EncodeToString(sum[:])
}

// readBoundedMCPConfig reads a regular mcp_config.json file confined under
// homefs without blocking on FIFOs/devices and bounded to limit bytes.
func readBoundedMCPConfig(path string, limit int64) ([]byte, os.FileMode, error) {
	if err := homefs.CheckConfined(path); err != nil {
		return nil, 0, err
	}
	fi, err := homefs.Stat(path)
	if err != nil {
		return nil, 0, err
	}
	if !fi.Mode().IsRegular() {
		return nil, 0, fmt.Errorf("%s: not a regular file", path)
	}
	if fi.Size() > limit {
		return nil, 0, fmt.Errorf("%s: exceeds maximum size of %d bytes", path, limit)
	}
	f, err := homefs.Open(path)
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()
	fi, err = f.Stat()
	if err != nil {
		return nil, 0, err
	}
	if !fi.Mode().IsRegular() {
		return nil, 0, fmt.Errorf("%s: not a regular file", path)
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, 0, err
	}
	if int64(len(data)) > limit {
		return nil, 0, fmt.Errorf("%s: exceeds maximum size of %d bytes", path, limit)
	}
	return data, fi.Mode().Perm(), nil
}

func applyMCPConfigDiff(path string, upsert map[string]json.RawMessage, ownedHashes map[string]string, removeIfHashMatches map[string]string) (map[string]string, error) {
	mcpMu.Lock()
	defer mcpMu.Unlock()

	doc := map[string]json.RawMessage{}
	body, filePerm, err := readBoundedMCPConfig(path, maxMCPConfigRead)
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
				return nil, fmt.Errorf("parse %s: %w", path, err) // user's file; refuse to overwrite
			}
			if doc == nil {
				doc = map[string]json.RawMessage{}
				wasNullOrEmpty = true
			}
		}
	case os.IsNotExist(err):
		if len(upsert) == 0 {
			return map[string]string{}, nil
		}
	default:
		return nil, err
	}

	mcpServers := map[string]json.RawMessage{}
	if raw := bytes.TrimSpace(doc["mcpServers"]); len(raw) > 0 && !bytes.Equal(raw, []byte("null")) {
		if err := json.Unmarshal(raw, &mcpServers); err != nil {
			return nil, fmt.Errorf("parse mcpServers in %s: %w", path, err)
		}
		if mcpServers == nil {
			mcpServers = map[string]json.RawMessage{}
		}
	}

	// Validate all upserts against pre-existing unowned user entries BEFORE
	// mutating mcpServers or writing to disk.
	type preparedEntry struct {
		encoded []byte
		hash    string
	}
	prepared := make(map[string]preparedEntry, len(upsert))
	owned := make(map[string]string, len(upsert))
	for id, raw := range upsert {
		var compact bytes.Buffer
		if err := json.Compact(&compact, raw); err != nil {
			return nil, err
		}
		encoded := compact.Bytes()
		wantHash := hashCompactJSON(encoded)
		if prev, exists := mcpServers[id]; exists {
			prevHash := hashCompactJSON(prev)
			if ownedHash := ownedHashes[id]; (ownedHash != "" && ownedHash == prevHash) || supersedesStagedCore(prev, encoded) {
				owned[id] = wantHash
			} else if prevHash != wantHash {
				return nil, fmt.Errorf("cannot configure MCP server %q in %s: conflicts with an existing user-authored entry; rename or remove the user entry or isolate HOME", id, path)
			}
			// Else: pre-existing user entry matches verbatim — allow without
			// marking it Mako-owned so release never deletes it.
		} else {
			owned[id] = wantHash
		}
		prepared[id] = preparedEntry{encoded: encoded, hash: wantHash}
	}

	changed := false
	for id, wantHash := range removeIfHashMatches {
		if _, replacing := prepared[id]; replacing {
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
	for id, entry := range prepared {
		if prev, ok := mcpServers[id]; ok && hashCompactJSON(prev) == entry.hash {
			continue
		}
		mcpServers[id] = append(json.RawMessage(nil), entry.encoded...)
		changed = true
	}

	if !changed && fileExisted && !wasNullOrEmpty {
		if len(upsert) > 0 && filePerm != 0o600 {
			if err := homefs.Chmod(path, 0o600); err != nil {
				return nil, err
			}
		}
		return owned, nil
	}
	if !changed && !fileExisted && len(mcpServers) == 0 {
		return owned, nil
	}

	encodedServers, err := json.Marshal(mcpServers)
	if err != nil {
		return nil, err
	}
	doc["mcpServers"] = encodedServers
	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := homefs.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	if err := homefs.Write(path, append(out, '\n')); err != nil {
		return nil, err
	}
	return owned, nil
}
