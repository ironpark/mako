package skills

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/ironpark/mako/internal/agent/agentspec/spec"
	"github.com/ironpark/mako/internal/sys/homefs"
	"github.com/ironpark/mako/internal/sys/makoenv"
	"github.com/ironpark/mako/internal/sys/safeexec"
	"github.com/ironpark/mako/internal/wire/config"
)

const (
	// ManagedManifestFile records SHA-256 digests of Mako-installed skill and
	// hook files inside <skillsRoot>/mako/.mako-managed.json so status and
	// remove distinguish clean installs, Mako upgrades, and user modifications.
	ManagedManifestFile = ".mako-managed.json"

	// ExternalHookMarkerComment tags standalone external plugin/extension files
	// written by `mako skill setup`.
	ExternalHookMarkerComment = "// mako-managed-external-hook"

	managedManifestVersion = 1
)

// InstallStatus describes the state of Mako's external skill & hook integration
// for an agent.
type InstallStatus string

const (
	StatusInstalled InstallStatus = "installed"
	StatusOutdated  InstallStatus = "outdated"
	StatusModified  InstallStatus = "modified"
	StatusMissing   InstallStatus = "missing"
)

// ExternalAgents lists the external agent CLIs managed by `mako skill` in
// deterministic display order.
var ExternalAgents = []string{"claude", "codex", "opencode", "pi"}

var externalHookEvents = []string{"SessionStart", "UserPromptSubmit", "Stop"}

// ManagedManifest is persisted at <skillsRoot>/mako/.mako-managed.json.
type ManagedManifest struct {
	Version     int               `json:"version"`
	MakoVersion string            `json:"mako_version,omitempty"`
	Agent       string            `json:"agent"`
	HookCommand string            `json:"hook_command"`
	Files       map[string]string `json:"files"`
	HookFiles   map[string]string `json:"hook_files,omitempty"`
}

// ExternalOptions configures SetupExternal, StatusExternal, and RemoveExternal.
type ExternalOptions struct {
	Agents     []string
	All        bool
	Force      bool
	Env        map[string]string
	HookBinary string
	HooksSock  string
	FindBinary func(program string, dirs ...string) (string, error)
}

// AgentIntegrationStatus reports the detection and installation state of one
// external agent's Mako skill tree and startup/lifecycle hooks.
type AgentIntegrationStatus struct {
	Agent       string        `json:"agent"`
	DisplayName string        `json:"display_name"`
	Detected    bool          `json:"detected"`
	BinaryPath  string        `json:"binary_path,omitempty"`
	ConfigDir   string        `json:"config_dir"`
	SkillDir    string        `json:"skill_dir"`
	HookPath    string        `json:"hook_path"`
	SkillStatus InstallStatus `json:"skill_status"`
	HookStatus  InstallStatus `json:"hook_status"`
	Status      InstallStatus `json:"status"`
	Action      string        `json:"action,omitempty"`
	Details     []string      `json:"details,omitempty"`
}

// ExternalAgentDisplayName returns the human-readable product name for agentName.
func ExternalAgentDisplayName(agentName string) string {
	switch agentName {
	case "claude":
		return "Claude Code"
	case "codex":
		return "Codex"
	case "opencode":
		return "OpenCode"
	case "pi":
		return "Pi"
	default:
		return agentName
	}
}

// NormalizeExternalAgents validates and deduplicates agent filter tokens
// (accepting comma-separated values and "claude-code" as an alias for "claude").
// An empty filter returns ExternalAgents.
func NormalizeExternalAgents(filter []string) ([]string, error) {
	if len(filter) == 0 {
		return slices.Clone(ExternalAgents), nil
	}
	seen := make(map[string]bool, len(ExternalAgents))
	var out []string
	for _, raw := range filter {
		for part := range strings.SplitSeq(raw, ",") {
			name := strings.ToLower(strings.TrimSpace(part))
			if name == "" {
				continue
			}
			if name == "claude-code" {
				name = "claude"
			}
			if !slices.Contains(ExternalAgents, name) {
				return nil, fmt.Errorf("unknown agent %q (supported: %s)", part, strings.Join(ExternalAgents, ", "))
			}
			if !seen[name] {
				seen[name] = true
				out = append(out, name)
			}
		}
	}
	if len(out) == 0 {
		return slices.Clone(ExternalAgents), nil
	}
	return out, nil
}

func externalAgentConfigDir(agentName string, env map[string]string) (string, error) {
	get := func(k string) string { return lookupChildEnv(env, k) }
	home := get("HOME")
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	switch agentName {
	case "claude":
		if dir := strings.TrimSpace(get("CLAUDE_CONFIG_DIR")); dir != "" {
			return filepath.Clean(dir), nil
		}
		if home == "" {
			return "", fmt.Errorf("cannot resolve home directory for claude")
		}
		return filepath.Join(home, ".claude"), nil
	case "codex":
		if dir := strings.TrimSpace(get("CODEX_HOME")); dir != "" {
			return filepath.Clean(dir), nil
		}
		if home == "" {
			return "", fmt.Errorf("cannot resolve home directory for codex")
		}
		return filepath.Join(home, ".codex"), nil
	case "opencode":
		if dir := strings.TrimSpace(get("XDG_CONFIG_HOME")); dir != "" {
			return filepath.Join(filepath.Clean(dir), "opencode"), nil
		}
		if home == "" {
			return "", fmt.Errorf("cannot resolve home directory for opencode")
		}
		return filepath.Join(home, ".config", "opencode"), nil
	case "pi":
		if dir := strings.TrimSpace(get("PI_CODING_AGENT_DIR")); dir != "" {
			return filepath.Clean(dir), nil
		}
		if home == "" {
			return "", fmt.Errorf("cannot resolve home directory for pi")
		}
		return filepath.Join(home, ".pi", "agent"), nil
	default:
		return "", fmt.Errorf("unsupported external agent %q", agentName)
	}
}

func externalAgentHookPath(agentName, configDir string) (absPath, relPath string) {
	switch agentName {
	case "claude":
		return filepath.Join(configDir, "settings.json"), "settings.json"
	case "codex":
		return filepath.Join(configDir, "hooks.json"), "hooks.json"
	case "opencode":
		rel := "plugins/mako-external.js"
		return filepath.Join(configDir, filepath.FromSlash(rel)), rel
	case "pi":
		rel := "extensions/mako-external.ts"
		return filepath.Join(configDir, filepath.FromSlash(rel)), rel
	default:
		return "", ""
	}
}

func detectExternalAgent(agentName, configDir string, findBin func(string, ...string) (string, error)) (bool, string) {
	if findBin == nil {
		findBin = safeexec.FindBinary
	}
	var extraDirs []string
	switch agentName {
	case "claude":
		extraDirs = []string{filepath.Join(".claude", "local")}
	case "codex":
		extraDirs = []string{filepath.Join(".codex", "packages", "standalone", "current", "bin")}
	}
	binPath, err := findBin(agentName, extraDirs...)
	if err != nil {
		binPath = ""
	}
	fi, statErr := homefs.Stat(configDir)
	hasDir := statErr == nil && fi.IsDir()
	return binPath != "" || hasDir, binPath
}

func resolveExternalHookEndpoints(opts ExternalOptions) (hookBin, hooksSock string, err error) {
	findBin := opts.FindBinary
	if findBin == nil {
		findBin = safeexec.FindBinary
	}
	hooksSock = strings.TrimSpace(opts.HooksSock)
	if hooksSock == "" {
		makoHome := strings.TrimSpace(lookupChildEnv(opts.Env, makoenv.EnvHome))
		runDir, rerr := makoenv.RunDirPath(makoHome)
		if rerr != nil {
			return "", "", rerr
		}
		hooksSock = filepath.Join(runDir, "hooks.sock")
	}

	hookBin = strings.TrimSpace(opts.HookBinary)
	if hookBin != "" {
		return hookBin, hooksSock, nil
	}
	if envBin := strings.TrimSpace(lookupChildEnv(opts.Env, "MAKO_CORE_BIN")); envBin != "" {
		if fi, serr := os.Stat(envBin); serr == nil && !fi.IsDir() {
			return envBin, hooksSock, nil
		}
	}
	ext := ""
	if runtime.GOOS == "windows" {
		ext = ".exe"
	}
	if exe, eerr := os.Executable(); eerr == nil && exe != "" {
		exeDir := filepath.Dir(exe)
		for _, candidate := range []string{"mako-core" + ext, "makod" + ext} {
			p := filepath.Join(exeDir, candidate)
			if fi, serr := os.Stat(p); serr == nil && !fi.IsDir() {
				return p, hooksSock, nil
			}
		}
	}
	for _, candidate := range []string{"mako-core", "makod"} {
		if p, ferr := findBin(candidate); ferr == nil && p != "" {
			return p, hooksSock, nil
		}
	}
	return "mako-core" + ext, hooksSock, nil
}

func externalBaseHookCommand(hookBin, hooksSock, agentName string) string {
	return spec.CommandLine([]string{hookBin, "hook", hooksSock, "--agent", agentName, "--external"})
}

func externalEventHookCommand(hookBin, hooksSock, agentName, event string) string {
	rawCmd := spec.CommandLine([]string{hookBin, "hook", hooksSock, event, "--agent", agentName, "--external"})
	if runtime.GOOS == "windows" {
		return rawCmd
	}
	quotedBin := spec.CommandLine([]string{hookBin})
	if filepath.IsAbs(hookBin) {
		return fmt.Sprintf("[ -z \"${MAKO_SESSION:-}${AGENT_MAKO_SESSION:-}\" ] || [ ! -x %s ] || %s", quotedBin, rawCmd)
	}
	return fmt.Sprintf("[ -z \"${MAKO_SESSION:-}${AGENT_MAKO_SESSION:-}\" ] || ! command -v %s >/dev/null 2>&1 || %s", quotedBin, rawCmd)
}

func isMakoExternalHookCommand(cmd, agentName string) bool {
	return strings.Contains(cmd, " hook ") &&
		strings.Contains(cmd, "--agent "+agentName) &&
		strings.Contains(cmd, "--external")
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func effectiveMakoSkillFiles(env map[string]string) (map[string][]byte, error) {
	overridesDir := ""
	if makoHome := strings.TrimSpace(lookupChildEnv(env, makoenv.EnvHome)); makoHome != "" {
		overridesDir = filepath.Join(makoHome, "skills")
	} else {
		overridesDir, _ = OverridesDir()
	}
	var makoSkill *Skill
	for _, sk := range EffectiveFrom(overridesDir) {
		if sk.Name == "mako" {
			cp := sk
			makoSkill = &cp
			break
		}
	}
	if makoSkill == nil {
		return nil, fmt.Errorf("built-in skill %q not found", "mako")
	}
	out := make(map[string][]byte, len(makoSkill.Files))
	for _, f := range makoSkill.Files {
		out[f.Path] = ensureManagedContent(f.Content)
	}
	return out, nil
}

func readManagedManifest(skillDir string) (*ManagedManifest, error) {
	path := filepath.Join(skillDir, ManagedManifestFile)
	body, err := homefs.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var m ManagedManifest
	if err := json.Unmarshal(body, &m); err != nil {
		return nil, err
	}
	// Setup and remove delete the files the manifest names, under the skill's
	// directory: a name that leads out of it is not one Mako wrote.
	for rel := range m.Files {
		if !filepath.IsLocal(filepath.FromSlash(rel)) {
			return nil, fmt.Errorf("%s names %q, which is outside the skill", path, rel)
		}
	}
	return &m, nil
}

func writeManagedManifest(skillDir string, m ManagedManifest) error {
	if err := homefs.MkdirAll(skillDir, 0o755); err != nil {
		return err
	}
	body, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return homefs.Write(filepath.Join(skillDir, ManagedManifestFile), append(body, '\n'))
}

func openCodeExternalPluginSource(hookCmd string) []byte {
	hookJSON, _ := json.Marshal(hookCmd)
	src := fmt.Sprintf(`%s
// Mako external lifecycle plugin for OpenCode. No-ops outside Mako sessions.
import { spawn } from "node:child_process";

const hook = %s;
const followed = new Set(["session.created", "message.updated", "message.part.updated", "session.status"]);

let hookSequence = 0n;

function runHook(input) {
	if (!process.env.MAKO_SESSION && !process.env.AGENT_MAKO_SESSION) return;
	try {
		const now = BigInt(Date.now()) * 1000000n;
		hookSequence = now > hookSequence ? now : hookSequence + 1n;
		const child = spawn(hook, { shell: true, stdio: ["pipe", "ignore", "ignore"], windowsHide: true });
		child.on("error", () => {});
		if (child.stdin) {
			child.stdin.on("error", () => {});
			child.stdin.end(JSON.stringify({ ...input, mako_hook_seq: hookSequence.toString() }));
		}
		child.unref();
	} catch {}
}

export const MakoExternalPlugin = async () => {
	const children = new Set();
	const started = new Set();
	const statuses = new Map();
	const roles = new Map();
	const latestPrompt = new Map();
	const top = (id) => id && !children.has(id);

	function ensureStarted(id) {
		if (!started.has(id)) {
			started.add(id);
			runHook({ hook_event_name: "SessionStart", session_id: id });
		}
	}

	return {
		event: async ({ event }) => {
			const props = (event && event.properties) || {};
			const id = props.sessionID;
			if ((event.type === "session.created" || event.type === "session.updated") && props.info && props.info.parentID) {
				children.add(id);
			}
			if (!top(id) || !followed.has(event.type)) return;
			ensureStarted(id);
			switch (event.type) {
				case "message.updated":
					if (props.info && props.info.id) {
						roles.set(props.info.id, props.info.role);
					}
					break;
				case "message.part.updated": {
					const p = props.part;
					if (p && p.type === "text" && !p.synthetic && !p.ignored && p.text && roles.get(p.messageID) === "user") {
						latestPrompt.set(id, p.text);
					}
					break;
				}
				case "session.status": {
					const type = props.status && props.status.type;
					if (type === statuses.get(id)) break;
					statuses.set(id, type);
					if (type === "busy") {
						const prompt = latestPrompt.get(id) || "";
						runHook({ hook_event_name: "UserPromptSubmit", session_id: id, ...(prompt ? { prompt } : {}) });
					} else if (type === "idle") {
						runHook({ hook_event_name: "Stop", session_id: id });
					}
					break;
				}
			}
		},
		"tool.execute.after": async (input) => {
			if (input && top(input.sessionID)) {
				ensureStarted(input.sessionID);
				runHook({ hook_event_name: "PostToolUse", session_id: input.sessionID, tool_name: input.tool || "" });
			}
		},
	};
};
`, ExternalHookMarkerComment, hookJSON)
	return []byte(src)
}

func piExternalExtensionSource(hookCmd string) []byte {
	hookJSON, _ := json.Marshal(hookCmd)
	src := fmt.Sprintf(`%s
// Mako external lifecycle extension for Pi. No-ops outside Mako sessions.
import { spawn } from "node:child_process";

const hook = %s;
const events: Array<[string, string]> = [
	["session_start", "SessionStart"],
	["agent_start", "UserPromptSubmit"],
	["tool_execution_end", "PostToolUse"],
	["session_before_compact", "PreCompact"],
	["session_shutdown", "SessionEnd"],
	["agent_settled", "Stop"],
];

let hookSequence = 0n;

function runHook(input: Record<string, unknown>) {
	if (!process.env.MAKO_SESSION && !process.env.AGENT_MAKO_SESSION) return;
	try {
		const now = BigInt(Date.now()) * 1000000n;
		hookSequence = now > hookSequence ? now : hookSequence + 1n;
		const child = spawn(hook, { shell: true, stdio: ["pipe", "ignore", "ignore"], windowsHide: true });
		child.on("error", () => {});
		if (child.stdin) {
			child.stdin.on("error", () => {});
			child.stdin.end(JSON.stringify({ ...input, mako_hook_seq: hookSequence.toString() }));
		}
		child.unref();
	} catch {}
}

export default function (pi: any) {
	for (const [event, name] of events) {
		pi.on(event, (e: any, ctx: any) => {
			const sessions = ctx && ctx.sessionManager;
			const prompt = name === "UserPromptSubmit" && e && typeof e.prompt === "string" ? e.prompt : "";
			runHook({
				hook_event_name: name,
				session_id: (sessions && sessions.getSessionId && sessions.getSessionId()) || "",
				transcript_path: (sessions && sessions.getSessionFile && sessions.getSessionFile()) || "",
				...(e && e.toolName ? { tool_name: e.toolName } : {}),
				...(prompt ? { prompt } : {}),
			});
		});
	}
}
`, ExternalHookMarkerComment, hookJSON)
	return []byte(src)
}

func combineInstallStatus(skillStatus, hookStatus InstallStatus) InstallStatus {
	if skillStatus == StatusModified || hookStatus == StatusModified {
		return StatusModified
	}
	if skillStatus == StatusInstalled && hookStatus == StatusInstalled {
		return StatusInstalled
	}
	if skillStatus == StatusMissing && hookStatus == StatusMissing {
		return StatusMissing
	}
	return StatusOutdated
}

func inspectSkillDirStatus(skillDir string, desiredFiles map[string][]byte, manifest *ManagedManifest, manifestErr error) (InstallStatus, []string) {
	if manifestErr != nil {
		return StatusModified, []string{fmt.Sprintf("invalid %s: %v", ManagedManifestFile, manifestErr)}
	}
	fi, err := homefs.Stat(skillDir)
	if os.IsNotExist(err) {
		return StatusMissing, nil
	}
	if err != nil {
		return StatusModified, []string{err.Error()}
	}
	if !fi.IsDir() {
		return StatusModified, []string{fmt.Sprintf("%s is not a directory", skillDir)}
	}

	desiredHashes := make(map[string]string, len(desiredFiles))
	for rel, content := range desiredFiles {
		desiredHashes[rel] = sha256Hex(content)
	}

	if manifest == nil {
		foundAny := false
		var modified []string
		for _, rel := range slices.Sorted(maps.Keys(desiredFiles)) {
			p := filepath.Join(skillDir, filepath.FromSlash(rel))
			data, rerr := homefs.ReadFile(p)
			if os.IsNotExist(rerr) {
				continue
			}
			foundAny = true
			if rerr != nil {
				return StatusModified, []string{rerr.Error()}
			}
			if !bytes.Contains(data, []byte(ManagedMarker)) && sha256Hex(data) != desiredHashes[rel] {
				modified = append(modified, fmt.Sprintf("mako/%s modified without managed marker", rel))
			}
		}
		if len(modified) > 0 {
			return StatusModified, modified
		}
		if !foundAny {
			return StatusMissing, nil
		}
		return StatusOutdated, []string{fmt.Sprintf("missing %s manifest", ManagedManifestFile)}
	}

	var details []string
	outdated := false
	for _, rel := range slices.Sorted(maps.Keys(desiredHashes)) {
		wantHash := desiredHashes[rel]
		p := filepath.Join(skillDir, filepath.FromSlash(rel))
		data, rerr := homefs.ReadFile(p)
		if os.IsNotExist(rerr) {
			outdated = true
			details = append(details, fmt.Sprintf("missing skill file mako/%s", rel))
			continue
		}
		if rerr != nil {
			return StatusModified, []string{rerr.Error()}
		}
		gotHash := sha256Hex(data)
		manifestHash, inManifest := manifest.Files[rel]
		if inManifest {
			if gotHash != manifestHash && gotHash != wantHash {
				return StatusModified, []string{fmt.Sprintf("skill file mako/%s was modified locally", rel)}
			}
			if gotHash != wantHash {
				outdated = true
				details = append(details, fmt.Sprintf("skill file mako/%s is outdated", rel))
			}
		} else if gotHash != wantHash {
			if !bytes.Contains(data, []byte(ManagedMarker)) {
				return StatusModified, []string{fmt.Sprintf("skill file mako/%s exists without managed marker", rel)}
			}
			outdated = true
			details = append(details, fmt.Sprintf("skill file mako/%s is outdated", rel))
		}
	}
	for _, rel := range slices.Sorted(maps.Keys(manifest.Files)) {
		if _, ok := desiredHashes[rel]; ok {
			continue
		}
		p := filepath.Join(skillDir, filepath.FromSlash(rel))
		data, rerr := homefs.ReadFile(p)
		if os.IsNotExist(rerr) {
			continue
		}
		if rerr != nil || sha256Hex(data) != manifest.Files[rel] {
			return StatusModified, []string{fmt.Sprintf("retired skill file mako/%s was modified locally", rel)}
		}
		outdated = true
		details = append(details, fmt.Sprintf("retired skill file mako/%s needs cleanup", rel))
	}
	if outdated {
		return StatusOutdated, details
	}
	return StatusInstalled, nil
}

func parseJSONObjectFile(path string) (map[string]json.RawMessage, bool, error) {
	body, err := homefs.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	trimmed := bytes.TrimSpace(bytes.TrimPrefix(body, []byte("\xef\xbb\xbf")))
	if len(trimmed) == 0 {
		return map[string]json.RawMessage{}, true, nil
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &doc); err != nil || doc == nil {
		if err == nil {
			err = fmt.Errorf("expected JSON object")
		}
		return nil, true, err
	}
	return doc, true, nil
}

func inspectJSONHooksStatus(path, agentName, hookBin, hooksSock string) (InstallStatus, []string) {
	doc, exists, err := parseJSONObjectFile(path)
	if !exists {
		return StatusMissing, nil
	}
	if err != nil {
		return StatusModified, []string{fmt.Sprintf("malformed JSON in %s: %v", filepath.Base(path), err)}
	}
	rawHooks, hasHooks := doc["hooks"]
	if !hasHooks || len(bytes.TrimSpace(rawHooks)) == 0 || bytes.Equal(bytes.TrimSpace(rawHooks), []byte("null")) {
		return StatusMissing, nil
	}
	var hooksMap map[string]json.RawMessage
	if err := json.Unmarshal(rawHooks, &hooksMap); err != nil || hooksMap == nil {
		return StatusModified, []string{fmt.Sprintf("malformed hooks table in %s", filepath.Base(path))}
	}

	sawAnyMako := false
	allExact := true
	var details []string
	for _, ev := range externalHookEvents {
		wantCmd := externalEventHookCommand(hookBin, hooksSock, agentName, ev)
		rawList, ok := hooksMap[ev]
		if !ok {
			allExact = false
			continue
		}
		var groups []map[string]json.RawMessage
		if err := json.Unmarshal(rawList, &groups); err != nil {
			return StatusModified, []string{fmt.Sprintf("malformed hooks.%s in %s", ev, filepath.Base(path))}
		}
		evExact := 0
		evOtherMako := 0
		for _, g := range groups {
			rawHandlers, ok := g["hooks"]
			if !ok {
				continue
			}
			var handlers []struct {
				Type    string `json:"type"`
				Command string `json:"command"`
			}
			if json.Unmarshal(rawHandlers, &handlers) != nil {
				continue
			}
			for _, h := range handlers {
				if !isMakoExternalHookCommand(h.Command, agentName) {
					continue
				}
				sawAnyMako = true
				if h.Command == wantCmd {
					evExact++
				} else {
					evOtherMako++
				}
			}
		}
		if evExact != 1 || evOtherMako > 0 {
			allExact = false
			details = append(details, fmt.Sprintf("hooks.%s needs update", ev))
		}
	}
	// Also check non-target events in case an older version registered one.
	for ev, rawList := range hooksMap {
		if slices.Contains(externalHookEvents, ev) {
			continue
		}
		var groups []map[string]json.RawMessage
		if json.Unmarshal(rawList, &groups) != nil {
			continue
		}
		for _, g := range groups {
			var handlers []struct {
				Command string `json:"command"`
			}
			if json.Unmarshal(g["hooks"], &handlers) != nil {
				continue
			}
			for _, h := range handlers {
				if isMakoExternalHookCommand(h.Command, agentName) {
					sawAnyMako = true
					allExact = false
					details = append(details, fmt.Sprintf("legacy hooks.%s entry needs cleanup", ev))
				}
			}
		}
	}

	if !sawAnyMako {
		return StatusMissing, nil
	}
	if allExact {
		return StatusInstalled, nil
	}
	return StatusOutdated, details
}

func upsertJSONHooksFile(path, agentName, hookBin, hooksSock string, withTimeout bool) error {
	doc, exists, err := parseJSONObjectFile(path)
	if err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	if !exists || doc == nil {
		doc = map[string]json.RawMessage{}
	}

	hooksMap := map[string]json.RawMessage{}
	if rawHooks, ok := doc["hooks"]; ok && len(bytes.TrimSpace(rawHooks)) > 0 && !bytes.Equal(bytes.TrimSpace(rawHooks), []byte("null")) {
		if err := json.Unmarshal(rawHooks, &hooksMap); err != nil || hooksMap == nil {
			return fmt.Errorf("parse hooks object in %s: invalid JSON object", path)
		}
	}

	// Strip any prior Mako external hook handlers across all events while
	// keeping every user matcher and handler verbatim.
	for ev, rawList := range maps.Clone(hooksMap) {
		cleaned, err := stripMakoFromEventGroups(rawList, agentName)
		if err != nil {
			return fmt.Errorf("parse hooks.%s in %s: %w", ev, path, err)
		}
		if len(cleaned) == 0 {
			delete(hooksMap, ev)
		} else {
			b, err := marshalNoEscape(cleaned)
			if err != nil {
				return err
			}
			hooksMap[ev] = b
		}
	}

	type hookHandler struct {
		Type    string `json:"type"`
		Command string `json:"command"`
		Timeout int    `json:"timeout,omitempty"`
	}
	type hookGroup struct {
		Hooks []hookHandler `json:"hooks"`
	}

	for _, ev := range externalHookEvents {
		var groups []json.RawMessage
		if existing, ok := hooksMap[ev]; ok {
			if err := json.Unmarshal(existing, &groups); err != nil {
				return fmt.Errorf("parse hooks.%s in %s: %w", ev, path, err)
			}
		}
		h := hookHandler{
			Type:    "command",
			Command: externalEventHookCommand(hookBin, hooksSock, agentName, ev),
		}
		if withTimeout {
			h.Timeout = 10
		}
		addedRaw, err := marshalNoEscape(hookGroup{Hooks: []hookHandler{h}})
		if err != nil {
			return err
		}
		groups = append(groups, addedRaw)
		listRaw, err := marshalNoEscape(groups)
		if err != nil {
			return err
		}
		hooksMap[ev] = listRaw
	}

	hooksRaw, err := marshalNoEscape(hooksMap)
	if err != nil {
		return err
	}
	doc["hooks"] = hooksRaw
	return writeFormattedJSONObject(path, doc)
}

func removeJSONHooksFromFile(path, agentName string, deleteIfEmpty bool) (bool, error) {
	doc, exists, err := parseJSONObjectFile(path)
	if !exists {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read %s: %w", path, err)
	}
	rawHooks, ok := doc["hooks"]
	if !ok || len(bytes.TrimSpace(rawHooks)) == 0 || bytes.Equal(bytes.TrimSpace(rawHooks), []byte("null")) {
		return false, nil
	}
	var hooksMap map[string]json.RawMessage
	if err := json.Unmarshal(rawHooks, &hooksMap); err != nil || hooksMap == nil {
		return false, fmt.Errorf("parse hooks object in %s: invalid JSON object", path)
	}

	changed := false
	for ev, rawList := range maps.Clone(hooksMap) {
		cleaned, stripped, err := stripMakoFromEventGroupsTracked(rawList, agentName)
		if err != nil {
			return false, fmt.Errorf("parse hooks.%s in %s: %w", ev, path, err)
		}
		if !stripped {
			continue
		}
		changed = true
		if len(cleaned) == 0 {
			delete(hooksMap, ev)
		} else {
			b, err := marshalNoEscape(cleaned)
			if err != nil {
				return false, err
			}
			hooksMap[ev] = b
		}
	}
	if !changed {
		return false, nil
	}
	if len(hooksMap) == 0 {
		delete(doc, "hooks")
	} else {
		hooksRaw, err := marshalNoEscape(hooksMap)
		if err != nil {
			return false, err
		}
		doc["hooks"] = hooksRaw
	}
	if len(doc) == 0 && deleteIfEmpty {
		if err := homefs.Remove(path); err != nil && !os.IsNotExist(err) {
			return false, err
		}
		return true, nil
	}
	if err := writeFormattedJSONObject(path, doc); err != nil {
		return false, err
	}
	return true, nil
}

func stripMakoFromEventGroups(rawList json.RawMessage, agentName string) ([]json.RawMessage, error) {
	out, _, err := stripMakoFromEventGroupsTracked(rawList, agentName)
	return out, err
}

func stripMakoFromEventGroupsTracked(rawList json.RawMessage, agentName string) ([]json.RawMessage, bool, error) {
	var groups []json.RawMessage
	if err := json.Unmarshal(rawList, &groups); err != nil {
		return nil, false, err
	}
	var kept []json.RawMessage
	stripped := false
	for _, rawGroup := range groups {
		var groupMap map[string]json.RawMessage
		if err := json.Unmarshal(rawGroup, &groupMap); err != nil || groupMap == nil {
			kept = append(kept, rawGroup)
			continue
		}
		rawHandlers, hasHooks := groupMap["hooks"]
		if !hasHooks {
			kept = append(kept, rawGroup)
			continue
		}
		var handlers []json.RawMessage
		if err := json.Unmarshal(rawHandlers, &handlers); err != nil {
			kept = append(kept, rawGroup)
			continue
		}
		var keptHandlers []json.RawMessage
		groupChanged := false
		for _, rawHandler := range handlers {
			var h struct {
				Command string `json:"command"`
			}
			if json.Unmarshal(rawHandler, &h) == nil && isMakoExternalHookCommand(h.Command, agentName) {
				groupChanged = true
				stripped = true
				continue
			}
			keptHandlers = append(keptHandlers, rawHandler)
		}
		if !groupChanged {
			kept = append(kept, rawGroup)
			continue
		}
		if len(keptHandlers) == 0 {
			continue
		}
		newHandlersRaw, err := marshalNoEscape(keptHandlers)
		if err != nil {
			return nil, false, err
		}
		groupMap["hooks"] = newHandlersRaw
		newGroupRaw, err := marshalNoEscape(groupMap)
		if err != nil {
			return nil, false, err
		}
		kept = append(kept, newGroupRaw)
	}
	return kept, stripped, nil
}

func marshalNoEscape(v any) (json.RawMessage, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return json.RawMessage(bytes.TrimSpace(buf.Bytes())), nil
}

func writeFormattedJSONObject(path string, doc map[string]json.RawMessage) error {
	raw, err := marshalNoEscape(doc)
	if err != nil {
		return err
	}
	var indented bytes.Buffer
	if err := json.Indent(&indented, raw, "", "  "); err != nil {
		return err
	}
	indented.WriteByte('\n')
	if err := homefs.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return homefs.Write(path, indented.Bytes())
}

func inspectHookFileStatus(hookPath, relHookPath string, desired []byte, manifest *ManagedManifest) (InstallStatus, []string) {
	data, err := homefs.ReadFile(hookPath)
	if os.IsNotExist(err) {
		return StatusMissing, nil
	}
	if err != nil {
		return StatusModified, []string{err.Error()}
	}
	diskHash := sha256Hex(data)
	wantHash := sha256Hex(desired)
	if diskHash == wantHash {
		if manifest == nil {
			return StatusOutdated, []string{fmt.Sprintf("missing %s manifest", ManagedManifestFile)}
		}
		return StatusInstalled, nil
	}
	if manifest != nil {
		if mHash, ok := manifest.HookFiles[relHookPath]; ok && diskHash == mHash {
			return StatusOutdated, []string{fmt.Sprintf("%s is outdated", relHookPath)}
		}
		return StatusModified, []string{fmt.Sprintf("%s was modified locally", relHookPath)}
	}
	if bytes.Contains(data, []byte(ExternalHookMarkerComment)) {
		return StatusOutdated, []string{fmt.Sprintf("%s is outdated", relHookPath)}
	}
	return StatusModified, []string{fmt.Sprintf("%s exists without Mako managed header", relHookPath)}
}

func inspectOneExternalAgent(agentName string, opts ExternalOptions, desiredFiles map[string][]byte, hookBin, hooksSock string) (AgentIntegrationStatus, *ManagedManifest, error) {
	configDir, err := externalAgentConfigDir(agentName, opts.Env)
	if err != nil {
		return AgentIntegrationStatus{}, nil, err
	}
	detected, binPath := detectExternalAgent(agentName, configDir, opts.FindBinary)
	skillDir := filepath.Join(configDir, "skills", "mako")
	hookPath, relHookPath := externalAgentHookPath(agentName, configDir)

	manifest, manifestErr := readManagedManifest(skillDir)
	skillStatus, skillDetails := inspectSkillDirStatus(skillDir, desiredFiles, manifest, manifestErr)

	var hookStatus InstallStatus
	var hookDetails []string
	baseHookCmd := externalBaseHookCommand(hookBin, hooksSock, agentName)
	switch agentName {
	case "claude", "codex":
		hookStatus, hookDetails = inspectJSONHooksStatus(hookPath, agentName, hookBin, hooksSock)
	case "opencode":
		hookStatus, hookDetails = inspectHookFileStatus(hookPath, relHookPath, openCodeExternalPluginSource(baseHookCmd), manifest)
	case "pi":
		hookStatus, hookDetails = inspectHookFileStatus(hookPath, relHookPath, piExternalExtensionSource(baseHookCmd), manifest)
	}

	details := append(slices.Clone(skillDetails), hookDetails...)
	if manifest != nil && skillStatus == StatusInstalled && hookStatus == StatusInstalled && manifest.HookCommand != "" && manifest.HookCommand != baseHookCmd {
		hookStatus = StatusOutdated
		details = append(details, "manifest hook command is outdated")
	}

	st := AgentIntegrationStatus{
		Agent:       agentName,
		DisplayName: ExternalAgentDisplayName(agentName),
		Detected:    detected,
		BinaryPath:  binPath,
		ConfigDir:   configDir,
		SkillDir:    skillDir,
		HookPath:    hookPath,
		SkillStatus: skillStatus,
		HookStatus:  hookStatus,
		Status:      combineInstallStatus(skillStatus, hookStatus),
		Details:     details,
	}
	return st, manifest, nil
}

// StatusExternal inspects the installation status of Mako's skill tree and
// external startup hooks across all selected agents (or all ExternalAgents when
// opts.Agents is empty) without modifying any files on disk.
func StatusExternal(opts ExternalOptions) ([]AgentIntegrationStatus, error) {
	agents, err := NormalizeExternalAgents(opts.Agents)
	if err != nil {
		return nil, err
	}
	desiredFiles, err := effectiveMakoSkillFiles(opts.Env)
	if err != nil {
		return nil, err
	}
	hookBin, hooksSock, err := resolveExternalHookEndpoints(opts)
	if err != nil {
		return nil, err
	}
	out := make([]AgentIntegrationStatus, 0, len(agents))
	for _, agentName := range agents {
		st, _, err := inspectOneExternalAgent(agentName, opts, desiredFiles, hookBin, hooksSock)
		if err != nil {
			return nil, err
		}
		out = append(out, st)
	}
	return out, nil
}

// SetupExternal installs or updates Mako's built-in skill tree and external
// startup/lifecycle hooks for all detected agents (or all selected agents when
// opts.All or explicit opts.Agents are specified), preserving user settings and
// locally modified files unless opts.Force is true.
func SetupExternal(opts ExternalOptions) ([]AgentIntegrationStatus, error) {
	agents, err := NormalizeExternalAgents(opts.Agents)
	if err != nil {
		return nil, err
	}
	explicitAgents := len(opts.Agents) > 0
	desiredFiles, err := effectiveMakoSkillFiles(opts.Env)
	if err != nil {
		return nil, err
	}
	hookBin, hooksSock, err := resolveExternalHookEndpoints(opts)
	if err != nil {
		return nil, err
	}

	out := make([]AgentIntegrationStatus, 0, len(agents))
	for _, agentName := range agents {
		before, prevManifest, err := inspectOneExternalAgent(agentName, opts, desiredFiles, hookBin, hooksSock)
		if err != nil {
			return nil, err
		}
		if !before.Detected && !opts.All && !explicitAgents {
			before.Action = "skipped"
			out = append(out, before)
			continue
		}
		if before.Status == StatusInstalled && !opts.Force {
			before.Action = "unchanged"
			out = append(out, before)
			continue
		}

		baseHookCmd := externalBaseHookCommand(hookBin, hooksSock, agentName)
		newManifest := ManagedManifest{
			Version:     managedManifestVersion,
			MakoVersion: config.Version,
			Agent:       agentName,
			HookCommand: baseHookCmd,
			Files:       make(map[string]string, len(desiredFiles)),
		}
		if prevManifest != nil {
			maps.Copy(newManifest.Files, prevManifest.Files)
			if len(prevManifest.HookFiles) > 0 {
				newManifest.HookFiles = maps.Clone(prevManifest.HookFiles)
			}
		}

		// 1. Sync skill files, respecting locally modified files unless Force is set.
		for _, rel := range slices.Sorted(maps.Keys(desiredFiles)) {
			desired := desiredFiles[rel]
			wantHash := sha256Hex(desired)
			dst := filepath.Join(before.SkillDir, filepath.FromSlash(rel))
			existing, rerr := homefs.ReadFile(dst)
			if rerr == nil {
				gotHash := sha256Hex(existing)
				if gotHash == wantHash {
					newManifest.Files[rel] = wantHash
					continue
				}
				if !opts.Force {
					if prevManifest != nil {
						if mHash, ok := prevManifest.Files[rel]; ok && gotHash != mHash {
							// User modified this file since setup: keep user file and old manifest hash.
							continue
						}
					} else if !bytes.Contains(existing, []byte(ManagedMarker)) {
						continue
					}
				}
			} else if !os.IsNotExist(rerr) {
				return nil, fmt.Errorf("read %s: %w", dst, rerr)
			}
			if err := homefs.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				return nil, fmt.Errorf("mkdir %s: %w", filepath.Dir(dst), err)
			}
			if err := homefs.Write(dst, desired); err != nil {
				return nil, fmt.Errorf("write %s: %w", dst, err)
			}
			newManifest.Files[rel] = wantHash
		}

		// Clean up retired skill files tracked by previous manifest if unmodified.
		if prevManifest != nil {
			for _, rel := range slices.Sorted(maps.Keys(prevManifest.Files)) {
				if _, stillDesired := desiredFiles[rel]; stillDesired {
					continue
				}
				p := filepath.Join(before.SkillDir, filepath.FromSlash(rel))
				data, rerr := homefs.ReadFile(p)
				if os.IsNotExist(rerr) {
					delete(newManifest.Files, rel)
					continue
				}
				if rerr == nil && (opts.Force || sha256Hex(data) == prevManifest.Files[rel]) {
					if homefs.Remove(p) == nil {
						pruneEmptyHomefsDirsUpTo(filepath.Dir(p), before.SkillDir)
						delete(newManifest.Files, rel)
					}
				}
			}
		}

		// Prune legacy managed skills (mako-plugin, mako-template) beside mako/.
		skillsRoot := filepath.Dir(before.SkillDir)
		for _, legacy := range LegacyBuiltinNames {
			legacyFile := filepath.Join(skillsRoot, legacy, "SKILL.md")
			if existing, rerr := homefs.ReadFile(legacyFile); rerr == nil && bytes.Contains(existing, []byte(ManagedMarker)) {
				if homefs.Remove(legacyFile) == nil {
					_ = homefs.Remove(filepath.Dir(legacyFile))
				}
			}
		}

		// 2. Install/update external hooks.
		hookPath, relHookPath := externalAgentHookPath(agentName, before.ConfigDir)
		switch agentName {
		case "claude":
			if err := upsertJSONHooksFile(hookPath, "claude", hookBin, hooksSock, false); err != nil {
				return nil, err
			}
		case "codex":
			if err := upsertJSONHooksFile(hookPath, "codex", hookBin, hooksSock, true); err != nil {
				return nil, err
			}
		case "opencode", "pi":
			var desiredHook []byte
			if agentName == "opencode" {
				desiredHook = openCodeExternalPluginSource(baseHookCmd)
			} else {
				desiredHook = piExternalExtensionSource(baseHookCmd)
			}
			wantHookHash := sha256Hex(desiredHook)
			writeHook := true
			if existing, rerr := homefs.ReadFile(hookPath); rerr == nil {
				gotHash := sha256Hex(existing)
				if gotHash == wantHookHash {
					writeHook = false
					if newManifest.HookFiles == nil {
						newManifest.HookFiles = map[string]string{}
					}
					newManifest.HookFiles[relHookPath] = wantHookHash
				} else if !opts.Force {
					managedUnmodified := false
					if prevManifest != nil {
						if mHash, ok := prevManifest.HookFiles[relHookPath]; ok && gotHash == mHash {
							managedUnmodified = true
						}
					} else if bytes.Contains(existing, []byte(ExternalHookMarkerComment)) {
						managedUnmodified = true
					}
					if !managedUnmodified {
						writeHook = false
					}
				}
			} else if !os.IsNotExist(rerr) {
				return nil, fmt.Errorf("read %s: %w", hookPath, rerr)
			}
			if writeHook {
				if err := homefs.MkdirAll(filepath.Dir(hookPath), 0o755); err != nil {
					return nil, fmt.Errorf("mkdir %s: %w", filepath.Dir(hookPath), err)
				}
				if err := homefs.Write(hookPath, desiredHook); err != nil {
					return nil, fmt.Errorf("write %s: %w", hookPath, err)
				}
				if newManifest.HookFiles == nil {
					newManifest.HookFiles = map[string]string{}
				}
				newManifest.HookFiles[relHookPath] = wantHookHash
			}
		}

		if err := writeManagedManifest(before.SkillDir, newManifest); err != nil {
			return nil, fmt.Errorf("write manifest for %s: %w", agentName, err)
		}

		after, _, err := inspectOneExternalAgent(agentName, opts, desiredFiles, hookBin, hooksSock)
		if err != nil {
			return nil, err
		}
		if before.Status == StatusMissing {
			after.Action = "installed"
		} else {
			after.Action = "updated"
		}
		out = append(out, after)
	}
	return out, nil
}

// RemoveExternal deletes Mako-managed external skill files, manifest markers,
// and startup hook entries for the selected agents while leaving all user
// files, custom hooks, and locally modified files intact (unless opts.Force is
// true for modified skill/plugin files).
func RemoveExternal(opts ExternalOptions) ([]AgentIntegrationStatus, error) {
	agents, err := NormalizeExternalAgents(opts.Agents)
	if err != nil {
		return nil, err
	}
	desiredFiles, err := effectiveMakoSkillFiles(opts.Env)
	if err != nil {
		return nil, err
	}
	hookBin, hooksSock, err := resolveExternalHookEndpoints(opts)
	if err != nil {
		return nil, err
	}

	out := make([]AgentIntegrationStatus, 0, len(agents))
	for _, agentName := range agents {
		before, manifest, err := inspectOneExternalAgent(agentName, opts, desiredFiles, hookBin, hooksSock)
		if err != nil {
			return nil, err
		}
		if before.Status == StatusMissing {
			before.Action = "unchanged"
			out = append(out, before)
			continue
		}

		changed := false

		// 1. Remove Mako-managed skill files.
		candidates := make(map[string]string, len(desiredFiles))
		for rel := range desiredFiles {
			candidates[rel] = ""
		}
		if manifest != nil {
			for rel, h := range manifest.Files {
				candidates[rel] = h
			}
		}
		for _, rel := range slices.Sorted(maps.Keys(candidates)) {
			manifestHash := candidates[rel]
			p := filepath.Join(before.SkillDir, filepath.FromSlash(rel))
			data, rerr := homefs.ReadFile(p)
			if os.IsNotExist(rerr) {
				continue
			}
			if rerr != nil {
				return nil, fmt.Errorf("read %s: %w", p, rerr)
			}
			canDelete := opts.Force
			if !canDelete {
				if manifest != nil && manifestHash != "" {
					canDelete = sha256Hex(data) == manifestHash
				} else if manifest == nil {
					canDelete = bytes.Contains(data, []byte(ManagedMarker))
				}
			}
			if !canDelete {
				continue
			}
			if err := homefs.Remove(p); err != nil && !os.IsNotExist(err) {
				return nil, fmt.Errorf("remove %s: %w", p, err)
			}
			changed = true
			pruneEmptyHomefsDirsUpTo(filepath.Dir(p), before.SkillDir)
		}

		// Remove .mako-managed.json and prune empty mako skill dir (and skills/ only if empty).
		manifestPath := filepath.Join(before.SkillDir, ManagedManifestFile)
		if err := homefs.Remove(manifestPath); err == nil {
			changed = true
		} else if !os.IsNotExist(err) {
			return nil, fmt.Errorf("remove %s: %w", manifestPath, err)
		}
		_ = homefs.Remove(before.SkillDir)
		_ = homefs.Remove(filepath.Dir(before.SkillDir))

		// 2. Remove Mako-managed hooks.
		hookPath, relHookPath := externalAgentHookPath(agentName, before.ConfigDir)
		switch agentName {
		case "claude":
			removed, rerr := removeJSONHooksFromFile(hookPath, "claude", false)
			if rerr != nil {
				return nil, rerr
			}
			if removed {
				changed = true
			}
		case "codex":
			removed, rerr := removeJSONHooksFromFile(hookPath, "codex", true)
			if rerr != nil {
				return nil, rerr
			}
			if removed {
				changed = true
			}
		case "opencode", "pi":
			if data, rerr := homefs.ReadFile(hookPath); rerr == nil {
				canDelete := opts.Force
				if !canDelete {
					if manifest != nil {
						if mHash, ok := manifest.HookFiles[relHookPath]; ok && sha256Hex(data) == mHash {
							canDelete = true
						}
					} else if bytes.Contains(data, []byte(ExternalHookMarkerComment)) {
						canDelete = true
					}
				}
				if canDelete {
					if err := homefs.Remove(hookPath); err != nil && !os.IsNotExist(err) {
						return nil, fmt.Errorf("remove %s: %w", hookPath, err)
					}
					changed = true
					_ = homefs.Remove(filepath.Dir(hookPath))
				}
			} else if !os.IsNotExist(rerr) {
				return nil, fmt.Errorf("read %s: %w", hookPath, rerr)
			}
		}

		after, _, err := inspectOneExternalAgent(agentName, opts, desiredFiles, hookBin, hooksSock)
		if err != nil {
			return nil, err
		}
		if changed {
			after.Action = "removed"
		} else {
			after.Action = "unchanged"
		}
		out = append(out, after)
	}
	return out, nil
}

func pruneEmptyHomefsDirsUpTo(dir, stop string) {
	stop = filepath.Clean(stop)
	for cur := filepath.Clean(dir); cur != stop && strings.HasPrefix(cur, stop+string(filepath.Separator)); cur = filepath.Dir(cur) {
		if err := homefs.Remove(cur); err != nil {
			break
		}
	}
}
