package agy

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/sys/homefs"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// agy takes hooks from no command line, only from the hooks.json files of
// its customization roots: mako keeps an entry of its own in the global
// one, which runs its hook in every agy, and the hook passes on only what
// a session of mako's runs. Each event's command names its event after the
// hook's own arguments so mako can dispatch even when agy omits hookEventName.

const (
	// preToolHookTimeout is the timeout (seconds) registered with agy for
	// PreToolUse hooks, leaving headroom above preToolClientTimeoutMs so
	// mako-core always emits its fail-closed fallback before agy times out.
	preToolHookTimeout = 15

	// preToolClientTimeoutMs is the single monotonic deadline (ms) enforced by
	// mako-core hook on PreToolUse requests (< preToolHookTimeout).
	preToolClientTimeoutMs = 8000

	// injectFlag has the hook print what mako has to tell the agent, if
	// anything, on the events that take it (agent.TurnInbox).
	injectFlag = " --inject"

	defaultPreToolFallbackReason = "Blocked by Mako fail-closed policy: policy service unavailable"
)

// hookEvents are the events mako hooks. PreInvocation comes before each call
// of the model, PreToolUse gates tool calls synchronously against Mako policy,
// PostToolUse tracks tool completion, and Stop reports turn completion/errors.
var hookEvents = []agent.HookEvent{
	{Name: "SessionStart", Timeout: agent.HookTimeout},
	{Name: "PreInvocation", Timeout: agent.HookTimeout},
	{Name: "PreToolUse", Timeout: preToolHookTimeout},
	{Name: "PostToolUse", Timeout: agent.HookTimeout},
	{Name: "Stop", Timeout: agent.HookTimeout},
}

// hooksFile is agy's global hooks.json, honoring HOME in env when set.
func hooksFile(env map[string]string) (string, error) {
	if home := env["HOME"]; home != "" {
		return filepath.Join(home, ".gemini", "config", "hooks.json"), nil
	}
	home, err := os.UserHomeDir()
	return filepath.Join(home, ".gemini", "config", "hooks.json"), err
}

// WithHooks keeps mako's entry, for hook, in agy's global hooks.json, and
// attaches mako's statusLine via --settings when status is given, merging into
// any existing --settings JSON/file (unless it already sets statusLine) so agy
// reports its context window, state, and remaining quota without modifying
// settings.json on disk.
func (*Agent) WithHooks(l *agent.Launch, hook, status, _ string) bool {
	var env map[string]string
	if l != nil {
		env = l.Env
	}
	path, err := hooksFile(env)
	if err != nil || writeHooks(path, hook) != nil {
		return false
	}
	if l != nil && status != "" {
		statusCfg := map[string]any{
			"type":               "command",
			"command":            status,
			"enabled":            true,
			"stack_with_default": true,
		}
		l.Command = attachSettingsStatusLine(l.Command, statusCfg, env)
	}
	return true
}

func attachSettingsStatusLine(command []string, statusCfg map[string]any, env map[string]string) []string {
	return mergeSettingsFlag(command, env, func(doc map[string]any) bool {
		if _, has := doc["statusLine"]; has {
			return false // respect explicit user statusLine in --settings
		}
		doc["statusLine"] = statusCfg
		return true
	})
}

func mergeSettingsFlag(command []string, env map[string]string, update func(doc map[string]any) bool) []string {
	if len(command) == 0 {
		return command
	}
	for i := 1; i < len(command); i++ {
		arg := command[i]
		var raw string
		inlineEq := false
		switch {
		case arg == "--settings" && i+1 < len(command):
			raw = command[i+1]
		case strings.HasPrefix(arg, "--settings="):
			raw = strings.TrimPrefix(arg, "--settings=")
			inlineEq = true
		default:
			continue
		}
		doc, ok := loadSettingsObject(raw, env)
		if !ok {
			return command // leave unrecognized/unreadable --settings untouched
		}
		if !update(doc) {
			return command
		}
		merged, err := json.Marshal(doc)
		if err != nil {
			return command
		}
		out := slices.Clone(command)
		if inlineEq {
			out[i] = "--settings=" + string(merged)
		} else {
			out[i+1] = string(merged)
		}
		return out
	}
	doc := map[string]any{}
	if !update(doc) {
		return command
	}
	b, err := json.Marshal(doc)
	if err != nil {
		return command
	}
	return append(command, "--settings", string(b))
}

func loadSettingsObject(raw string, env map[string]string) (map[string]any, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, false
	}
	var body []byte
	if strings.HasPrefix(trimmed, "{") {
		body = []byte(trimmed)
	} else {
		p := trimmed
		if strings.HasPrefix(p, "~/") {
			home := env["HOME"]
			if home == "" {
				home, _ = os.UserHomeDir()
			}
			if home != "" {
				p = filepath.Join(home, p[2:])
			}
		}
		var err error
		body, err = homefs.ReadFile(p)
		if err != nil {
			return nil, false
		}
	}
	var doc map[string]any
	if err := json.Unmarshal(bytes.TrimPrefix(body, []byte("\xef\xbb\xbf")), &doc); err != nil || doc == nil {
		return nil, false
	}
	return doc, true
}

var hooksMu sync.Mutex

// writeHooks writes mako's entry for hook into the hooks.json at path,
// keeping the rest, unless it is there already.
func writeHooks(path, hook string) error {
	hooksMu.Lock()
	defer hooksMu.Unlock()

	doc := map[string]json.RawMessage{}
	body, err := homefs.ReadFile(path)
	switch {
	case err == nil:
		// agy reads a file saved with a byte-order mark too.
		trimmed := bytes.TrimSpace(bytes.TrimPrefix(body, []byte("\xef\xbb\xbf")))
		if len(trimmed) > 0 {
			if err := json.Unmarshal(trimmed, &doc); err != nil {
				return err // the user's, which mako will not overwrite
			}
			if doc == nil {
				doc = map[string]json.RawMessage{}
			}
		}
	case !os.IsNotExist(err):
		return err
	}
	entry, err := json.Marshal(hookEntry(hook))
	if err != nil {
		return err
	}
	sum := sha256.Sum256([]byte(hook))
	name := "mako-" + hex.EncodeToString(sum[:4])
	pruned := false
	for k := range doc {
		if k != name && strings.HasPrefix(k, "mako-") {
			delete(doc, k)
			pruned = true
		}
	}
	// As written, the entry is indented.
	var was bytes.Buffer
	if !pruned && len(body) > 0 && json.Compact(&was, doc[name]) == nil && bytes.Equal(was.Bytes(), entry) {
		return nil
	}
	doc[name] = entry
	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	if err := homefs.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return homefs.Write(path, append(out, '\n'))
}

// hookEntry is mako's entry in hooks.json: hook on each event, the event
// named after it. PreToolUse uses trailing flags (--reply, --timeout-ms,
// --fallback-b64) so mako-core enforces a single 8s monotonic deadline and
// fails closed on any outage without shell-quoting hazards. PreInvocation and
// Stop print the messages mako has for the agent, and nothing when it has none
// or does not answer at once: neither may hold up or fail a turn. Outside Mako
// sessions, mako-core emits empty stdout (empirically verified on agy 1.5.25
// as the non-interfering pass-through, whereas "{}" causes agy to deny).
func hookEntry(hook string) map[string]any {
	type handler struct {
		Type    string `json:"type"`
		Command string `json:"command"`
		Timeout int    `json:"timeout"`
	}
	type group struct {
		Matcher string    `json:"matcher"`
		Hooks   []handler `json:"hooks"`
	}
	fallbackB64 := base64.RawURLEncoding.EncodeToString(preToolDenyReply(defaultPreToolFallbackReason))
	entry := map[string]any{}
	for _, e := range hookEvents {
		cmd := hook + " " + e.Name + " --agent agy"
		switch e.Name {
		case "SessionStart", "PreInvocation", "Stop":
			cmd += injectFlag
		case "PreToolUse":
			cmd = fmt.Sprintf("%s %s --agent agy --reply --timeout-ms %d --fallback-b64 %s",
				hook, e.Name, preToolClientTimeoutMs, fallbackB64)
		}
		h := handler{Type: "command", Command: cmd, Timeout: e.Timeout}
		// Tool events (PreToolUse, PostToolUse) group their handlers under a matcher.
		if e.Name == "PreToolUse" || e.Name == "PostToolUse" {
			entry[e.Name] = []group{{Matcher: "*", Hooks: []handler{h}}}
		} else {
			entry[e.Name] = []handler{h}
		}
	}
	return entry
}

// hookInput is what agy hands a hook, with the event the hook's command
// names, which the hook adds.
type hookInput struct {
	Event                string `json:"hook_event_name"`
	CamelEvent           string `json:"hookEventName"`
	ConversationID       string `json:"conversationId"`
	SnakeConversationID  string `json:"conversation_id"`
	RootConversationID   string `json:"rootConversationId"`
	SnakeRootConvID      string `json:"root_conversation_id"`
	SessionID            string `json:"session_id"`
	TranscriptPath       string `json:"transcriptPath"`
	SnakeTranscriptPath  string `json:"transcript_path"`
	Cwd                  string `json:"cwd"`
	TerminationReason    string `json:"terminationReason"`
	SnakeTermReason      string `json:"termination_reason"`
	Error                string `json:"error"`
	AgentID              string `json:"agent_id"`
	CamelAgentID         string `json:"agentId"`
	SubagentID           string `json:"subagentId"`
	SnakeSubagentID      string `json:"subagent_id"`
	ParentConversationID string `json:"parentConversationId"`
	SnakeParentID        string `json:"parent_conversation_id"`
	IsSubagent           bool   `json:"isSubagent"`
	SnakeIsSubagent      bool   `json:"is_subagent"`
	// InvocationNum counts the calls of the model within a turn from 0, on
	// PreInvocation, and InitialNumSteps the steps logged before it.
	InvocationNum   *int   `json:"invocationNum"`
	InitialNumSteps int    `json:"initialNumSteps"`
	LastUserInput   string `json:"lastUserInput"`
	// FullyIdle is false on a Stop with background tasks still running,
	// and ContinuationActive true on one after a Stop hook had the turn go
	// on.
	FullyIdle          *bool `json:"fullyIdle"`
	ContinuationActive bool  `json:"continuationActive"`
	ToolCall           struct {
		ID   string          `json:"id"`
		Name string          `json:"name"`
		Args json.RawMessage `json:"args"`
	} `json:"toolCall"`
}

func (in hookInput) eventName() string { return cmp.Or(in.Event, in.CamelEvent) }

func (in hookInput) terminationReason() string {
	return strings.TrimSpace(cmp.Or(in.TerminationReason, in.SnakeTermReason))
}

// prompt is the user's words the turn starts with, "" for a call of the model
// within one, and for a message of mako's, which is not the user's.
func (in hookInput) prompt() string {
	if in.InvocationNum == nil || *in.InvocationNum != 0 {
		return ""
	}
	text := userText(in.LastUserInput)
	if isMakoMessage(text) {
		return ""
	}
	return text
}

func (*Agent) Event(input []byte) (agent.Event, bool) {
	var in hookInput
	if json.Unmarshal(input, &in) != nil {
		return agent.Event{}, false
	}
	eventName := in.eventName()
	convID := cmp.Or(in.ConversationID, in.SnakeConversationID, in.SessionID)
	transcript := normalizeTranscriptPath(in.TranscriptPath)
	if transcript == "" {
		transcript = normalizeTranscriptPath(in.SnakeTranscriptPath)
	}
	agentID := cmp.Or(in.AgentID, in.CamelAgentID, in.SubagentID, in.SnakeSubagentID)
	parentID := cmp.Or(in.ParentConversationID, in.SnakeParentID)
	rootID := cmp.Or(in.RootConversationID, in.SnakeRootConvID)
	isSubagent := in.IsSubagent || in.SnakeIsSubagent || agentID != "" ||
		(parentID != "" && parentID != convID) ||
		(rootID != "" && convID != "" && rootID != convID)

	// PreToolUse must always be evaluated by the daemon's policy gate —
	// including for subagents and malformed tool payloads — without touching
	// parent UI state.
	if eventName == "PreToolUse" {
		return agent.Event{
			Kind:       agent.PreTool,
			SessionID:  convID,
			AgentID:    agentID,
			Subagent:   isSubagent,
			Transcript: transcript,
			Cwd:        strings.TrimSpace(in.Cwd),
			Tool:       in.ToolCall.Name,
			Input:      in.ToolCall.Args,
			CallID:     in.ToolCall.ID,
		}, true
	}

	// If agy marks a non-PreToolUse hook payload as belonging to a subagent,
	// only surface explicit subagent lifecycle events and never let it
	// overwrite parent state.
	if isSubagent {
		if agentID == "" {
			agentID = convID
		}
		if parentID == "" {
			parentID = cmp.Or(rootID, convID)
		}
		switch eventName {
		case "SubagentStart":
			return agent.Event{Kind: agent.ChildStarted, SessionID: parentID, AgentID: agentID}, true
		case "SubagentStop":
			return agent.Event{Kind: agent.ChildStopped, SessionID: parentID, AgentID: agentID}, true
		}
		return agent.Event{}, false
	}
	ev := agent.Event{
		SessionID:  convID,
		Transcript: transcript,
		Cwd:        strings.TrimSpace(in.Cwd),
		Tool:       in.ToolCall.Name,
		Input:      in.ToolCall.Args,
		CallID:     in.ToolCall.ID,
	}
	switch eventName {
	case "SessionStart":
		ev.Kind = agent.Started
	case "PreInvocation":
		ev.Kind, ev.Prompt = agent.Prompted, in.prompt()
	case "PostToolUse":
		ev.Kind = agent.ToolDone
	case "Stop":
		switch in.terminationReason() {
		case "ERROR":
			ev.Kind = agent.Idle
			ev.AuthError = ClassifyAuthErrorText(in.Error)
		case "USER_CANCELED":
			ev.Kind = agent.Idle
		default:
			ev.Kind = agent.Stopped
			ev.Background = in.FullyIdle != nil && !*in.FullyIdle
		}
	default:
		return agent.Event{}, false
	}
	return ev, true
}

// normalizeTranscriptPath maps agy's compact transcript.jsonl sibling path to
// the full transcript_full.jsonl path expected by LogPath.
func normalizeTranscriptPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	clean := filepath.Clean(p)
	if filepath.Base(clean) == "transcript.jsonl" &&
		filepath.Base(filepath.Dir(clean)) == "logs" &&
		filepath.Base(filepath.Dir(filepath.Dir(clean))) == ".system_generated" {
		return filepath.Join(filepath.Dir(clean), logFile)
	}
	return p
}

// maxClassifyRead caps hook/statusLine disk reads when inspecting agy
// transcript step 0 or swarm metadata so a huge record or non-regular file
// can never trigger unbounded memory allocation or blocking in the daemon.
const maxClassifyRead = 256 << 10

// IsSubAgent reports whether childID is a subagent or swarm worker spawned by
// parentID (directly or transitively) so that its lifecycle hooks never hijack
// the parent session's bound conversation or working/idle state.
func (a *Agent) IsSubAgent(parentID, parentLog, childID, childLog string) bool {
	if parentID == "" || childID == "" || childID == parentID {
		return false
	}
	return a.ClassifyConversation(parentID, parentLog, childID, childLog) == agent.ConversationSubAgent
}

// ClassifyConversation classifies convID as a confirmed foreground interactive
// conversation, a confirmed subagent/swarm worker, or unknown (missing, empty,
// partial, non-regular, or inconclusive record).
func (*Agent) ClassifyConversation(parentID, parentLog, convID, convLog string) agent.ConversationRole {
	if convID == "" || !agent.ValidID.MatchString(convID) {
		return agent.ConversationUnknown
	}
	if parentID != "" && convID == parentID {
		return agent.ConversationForeground
	}
	brainDir, _ := convPathParts(parentLog)
	convBrain, logConvID := convPathParts(convLog)
	validConvLog := ""
	if convBrain != "" && logConvID == convID {
		validConvLog = filepath.Clean(convLog)
		if brainDir == "" {
			brainDir = convBrain
		}
	}
	if parentID != "" && agent.ValidID.MatchString(parentID) && brainDir != "" {
		if isDescendantSubAgent(brainDir, parentID, convID) {
			return agent.ConversationSubAgent
		}
	}
	canonicalLog := ""
	if brainDir != "" {
		canonicalLog = filepath.Join(brainDir, convID, ".system_generated", "logs", logFile)
	}
	if canonicalLog != "" {
		if role := classifyFirstRecord(canonicalLog); role != agent.ConversationUnknown {
			return role
		}
	}
	if validConvLog != "" && validConvLog != canonicalLog {
		if role := classifyFirstRecord(validConvLog); role != agent.ConversationUnknown {
			return role
		}
	}
	return agent.ConversationUnknown
}

// isDescendantSubAgent walks <brainDir>/<id>/.system_generated/{subagents,swarm}
// breadth-first from parentID to catch direct subagents, swarm workers, and
// nested subagents spawned by subagents.
func isDescendantSubAgent(brainDir, parentID, targetID string) bool {
	const maxVisit = 256
	visited := map[string]bool{parentID: true}
	queue := []string{parentID}
	for len(queue) > 0 && len(visited) <= maxVisit {
		cur := queue[0]
		queue = queue[1:]

		// 1. Direct metadata check for fast-path hit.
		subDir := filepath.Join(brainDir, cur, ".system_generated", "subagents")
		subMeta := filepath.Join(subDir, targetID+".json")
		if homefs.CheckConfined(subMeta) == nil {
			if fi, err := homefs.Stat(subMeta); err == nil && fi.Mode().IsRegular() {
				return true
			}
		}

		// 2. Swarm members list under cur (bounded regular-file read).
		membersPath := filepath.Join(brainDir, cur, ".system_generated", "swarm", "members.json")
		if body, ok := readBoundedRegularFile(membersPath, maxClassifyRead); ok {
			if bytes.Contains(body, []byte(`"`+targetID+`"`)) {
				return true
			}
			for _, mid := range swarmMemberIDs(body) {
				if !visited[mid] && len(visited) < maxVisit {
					visited[mid] = true
					queue = append(queue, mid)
				}
			}
		}

		// 3. Queue child subagents to inspect nested descendants.
		if homefs.CheckConfined(subDir) == nil {
			if entries, err := homefs.ReadDir(subDir); err == nil {
				for _, e := range entries {
					name := e.Name()
					if !strings.HasSuffix(name, ".json") {
						continue
					}
					cid := strings.TrimSuffix(name, ".json")
					if cid == targetID {
						return true
					}
					if agent.ValidID.MatchString(cid) && !visited[cid] && len(visited) < maxVisit {
						visited[cid] = true
						queue = append(queue, cid)
					}
				}
			}
		}
	}
	return false
}

func swarmMemberIDs(body []byte) []string {
	var doc struct {
		Members map[string]struct {
			ConversationID string `json:"conversation_id"`
		} `json:"members"`
	}
	if json.Unmarshal(body, &doc) != nil || len(doc.Members) == 0 {
		return nil
	}
	out := make([]string, 0, len(doc.Members))
	for _, m := range doc.Members {
		if agent.ValidID.MatchString(m.ConversationID) {
			out = append(out, m.ConversationID)
		}
	}
	return out
}

// brainDirFromLog extracts <root>/brain from a canonical agy transcript path.
func brainDirFromLog(logPath string) string {
	brainDir, _ := convPathParts(logPath)
	return brainDir
}

// convPathParts extracts (brainDir, convID) from a canonical agy transcript
// path of the form <root>/brain/<id>/.system_generated/logs/(transcript_full.jsonl|transcript.jsonl).
func convPathParts(logPath string) (brainDir, convID string) {
	if logPath == "" {
		return "", ""
	}
	clean := filepath.Clean(logPath)
	base := filepath.Base(clean)
	if base != logFile && base != "transcript.jsonl" {
		return "", ""
	}
	logsDir := filepath.Dir(clean)
	if filepath.Base(logsDir) != "logs" {
		return "", ""
	}
	sysDir := filepath.Dir(logsDir)
	if filepath.Base(sysDir) != ".system_generated" {
		return "", ""
	}
	convDir := filepath.Dir(sysDir)
	id := filepath.Base(convDir)
	if !agent.ValidID.MatchString(id) {
		return "", ""
	}
	brainDir = filepath.Dir(convDir)
	if filepath.Base(brainDir) != "brain" {
		return "", ""
	}
	return brainDir, id
}

// readBoundedRegularFile opens path confined under home, verifies it is a
// regular file (never blocking on FIFOs/devices), and reads at most limit bytes.
func readBoundedRegularFile(path string, limit int64) ([]byte, bool) {
	if homefs.CheckConfined(path) != nil {
		return nil, false
	}
	fi, err := homefs.Stat(path)
	if err != nil || !fi.Mode().IsRegular() {
		return nil, false
	}
	f, err := homefs.Open(path)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		return nil, false
	}
	buf, err := io.ReadAll(io.LimitReader(f, limit))
	if err != nil {
		return nil, false
	}
	return buf, true
}

func classifyFirstRecord(path string) agent.ConversationRole {
	buf, ok := readBoundedRegularFile(path, maxClassifyRead)
	if !ok || len(buf) == 0 {
		return agent.ConversationUnknown
	}
	if before, _, ok := bytes.Cut(buf, []byte{'\n'}); ok {
		return classifyCompleteRecord(before)
	}
	if len(buf) < maxClassifyRead {
		return classifyCompleteRecord(buf)
	}
	// First record exceeded maxClassifyRead; scan top-level JSON fields safely
	// within the bounded prefix without unbounded memory allocation.
	return classifyLongRecordPrefix(buf)
}

func classifyCompleteRecord(raw []byte) agent.ConversationRole {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return agent.ConversationUnknown
	}
	var first struct {
		Source string `json:"source"`
		Type   string `json:"type"`
	}
	if json.Unmarshal(trimmed, &first) != nil {
		return agent.ConversationUnknown
	}
	return classifyStepFields(first.Source, first.Type)
}

func classifyLongRecordPrefix(buf []byte) agent.ConversationRole {
	dec := json.NewDecoder(bytes.NewReader(buf))
	tok, err := dec.Token()
	if err != nil {
		return agent.ConversationUnknown
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return agent.ConversationUnknown
	}
	var stepSource, stepType string
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			break
		}
		key, ok := keyTok.(string)
		if !ok {
			return agent.ConversationUnknown
		}
		if key == "source" || key == "type" {
			valTok, err := dec.Token()
			if err != nil {
				break
			}
			if s, ok := valTok.(string); ok {
				if key == "source" {
					stepSource = s
				} else {
					stepType = s
				}
				if stepType == "SYSTEM_MESSAGE" || stepSource == "SYSTEM" {
					return agent.ConversationSubAgent
				}
				if stepSource != "" && stepType != "" {
					return classifyStepFields(stepSource, stepType)
				}
			} else if d, ok := valTok.(json.Delim); ok {
				if !skipJSONDelim(dec, d) {
					break
				}
			}
			continue
		}
		if !skipJSONValue(dec) {
			break
		}
	}
	return classifyStepFields(stepSource, stepType)
}

func skipJSONValue(dec *json.Decoder) bool {
	tok, err := dec.Token()
	if err != nil {
		return false
	}
	d, ok := tok.(json.Delim)
	if !ok {
		return true
	}
	return skipJSONDelim(dec, d)
}

func skipJSONDelim(dec *json.Decoder, open json.Delim) bool {
	if open != '{' && open != '[' {
		return false
	}
	depth := 1
	for depth > 0 {
		t, err := dec.Token()
		if err != nil {
			return false
		}
		if delim, ok := t.(json.Delim); ok {
			switch delim {
			case '{', '[':
				depth++
			case '}', ']':
				depth--
			}
		}
	}
	return true
}

func classifyStepFields(source, typ string) agent.ConversationRole {
	if typ == "SYSTEM_MESSAGE" || source == "SYSTEM" {
		return agent.ConversationSubAgent
	}
	if typ == "USER_INPUT" || source == "USER_EXPLICIT" {
		return agent.ConversationForeground
	}
	return agent.ConversationUnknown
}

// Reply formats a permission decision for agy.
func (*Agent) Reply(decision, message string) []byte {
	return (&Agent{}).PreToolReply(decision, message)
}

// PreToolReply formats a PreTool policy verdict as agy PreToolUse stdout JSON.
// agy takes "allow" for no objection, and still asks the user where its mode
// says to; "auto_approve" answers that for them, and leaves the rules the user
// gave agy in force.
func (*Agent) PreToolReply(decision, reason string) []byte {
	switch decision {
	case protocol.DecisionAllow:
		return []byte("{\"decision\":\"auto_approve\"}\n")
	case protocol.DecisionDeny:
		return preToolDenyReply(reason)
	default:
		return nil
	}
}

// PreToolPassReply returns nil (empty stdout) so agy delegates unmatched or
// interactive tool calls to its own permission mode. Empirically verified on
// agy 1.5.25: "{}" with no decision causes agy to deny even in YOLO mode,
// whereas empty stdout preserves default/accept-edits/YOLO behavior.
func (*Agent) PreToolPassReply() []byte { return nil }

// PreToolFallbackReply returns a fail-closed deny response for agy PreToolUse.
// Empirically verified on agy 1.5.25: "force_ask" still executes tools under
// --dangerously-skip-permissions, whereas "deny" blocks execution across every
// mode (default, accept-edits, auto, YOLO, and headless -p).
func (*Agent) PreToolFallbackReply(reason string) []byte {
	if strings.TrimSpace(reason) == "" {
		reason = defaultPreToolFallbackReason
	}
	return preToolDenyReply(reason)
}

func preToolDenyReply(reason string) []byte {
	out, _ := json.Marshal(struct {
		Decision string `json:"decision"`
		Reason   string `json:"reason,omitempty"`
	}{
		Decision: protocol.DecisionDeny,
		Reason:   strings.TrimSpace(reason),
	})
	return append(out, '\n')
}
