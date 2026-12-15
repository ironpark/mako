package gui

import (
	"cmp"
	"context"
	"errors"
	"image/color"
	"maps"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	uitheme "github.com/ironpark/ggui/ui/theme"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/metaprompt/spec"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// Meta Prompts (v2): resolved by the session's daemon across project
// (<repo>/.mako/meta-prompts), user (~/.mako/meta-prompts), and built-in
// tiers. A composer draft beginning with // lists the meta prompts for the
// session's agent with scope badges, tags, and workflow indicators; once
// followed by whitespace it offers domain-aware argument completions
// (select, boolean, agent, branch, file, files, list) and live validation.
// Enter executes via the daemon's streaming RunMetaPrompt RPC with live
// status progress, Esc/button cancellation, repository trust modal for
// untrusted project scripts, and prompt vs workflow completion handling.

// metaPromptEntry is one resolved meta prompt from the daemon's ListMetaPrompts.
type metaPromptEntry struct {
	mp         *spec.MetaPrompt
	scope      spec.Scope
	path       string
	repoRoot   string
	relPath    string
	sha256     string
	needsTrust bool
	trusted    bool
	parseError string
}

// metaPromptFromInfo converts a daemon MetaPromptInfo proto into a GUI entry
// with a spec.MetaPrompt usable for filtering, usage display, and argument binding.
func metaPromptFromInfo(info *protocol.MetaPromptInfo) metaPromptEntry {
	scope := spec.Scope(info.GetScope())
	mode := spec.Mode(info.GetMode())
	if mode == "" {
		mode = spec.ModePrompt
	}
	mp := &spec.MetaPrompt{
		Name:        info.GetName(),
		Path:        info.GetPath(),
		Scope:       scope,
		Builtin:     scope == spec.ScopeBuiltin,
		Description: info.GetDescription(),
		Agents:      slices.Clone(info.GetAgents()),
		Tags:        slices.Clone(info.GetTags()),
		Mode:        mode,
	}
	if len(info.GetArgs()) > 0 {
		mp.Args = make([]spec.Arg, len(info.GetArgs()))
		for i, a := range info.GetArgs() {
			arg := spec.Arg{
				Name:        a.GetName(),
				Type:        spec.Type(a.GetType()),
				Description: a.GetDescription(),
				Required:    a.GetRequired(),
				Options:     slices.Clone(a.GetOptions()),
				Rest:        a.GetRest(),
			}
			if a.DefaultValue != nil {
				v := a.GetDefaultValue()
				arg.Default = &v
			}
			mp.Args[i] = arg
		}
	}
	if len(info.GetContent()) > 0 {
		if parsed, err := spec.ParseMetadata(info.GetName(), info.GetContent()); err == nil {
			mp.Body = parsed.Body
		}
	}
	return metaPromptEntry{
		mp:         mp,
		scope:      scope,
		path:       info.GetPath(),
		repoRoot:   info.GetRepoRoot(),
		relPath:    info.GetRelPath(),
		sha256:     info.GetSha256(),
		needsTrust: info.GetNeedsTrust(),
		trusted:    info.GetTrusted(),
		parseError: info.GetParseError(),
	}
}

type fileCandidate struct {
	name  string
	isDir bool
}

// metaPromptMenu holds per-session daemon-cached meta prompts, domain
// completion caches (branches and project files), and live execution state.
type metaPromptMenu struct {
	entries      *ggui.StateValue[[]metaPromptEntry]
	loaded       bool
	read         time.Time
	cacheKey     string // nodeID + "\x00" + sessionID + "\x00" + projectDir
	loading      bool
	pendingForce bool
	gen          uint64
	loads        uint64

	// Domain argument completion caches (branches and project-relative files).
	branches      *ggui.StateValue[[]string]
	branchKey     string
	branchRead    time.Time
	branchLoading bool

	files        *ggui.StateValue[map[string][]fileCandidate]
	filesKey     string
	filesRead    map[string]time.Time
	filesLoading map[string]bool

	// failed is what was wrong with the last call Enter tried to send, and
	// the draft it was for; it clears once the draft changes.
	failed *ggui.StateValue[metaPromptFailure]

	// Execution progress and cancellation state.
	running    *ggui.StateValue[bool]
	statusText *ggui.StateValue[string]
	runCancel  context.CancelFunc // UI goroutine only
	runGen     uint64             // UI goroutine only
}

type metaPromptFailure struct{ draft, why string }

func newMetaPromptMenu() *metaPromptMenu {
	return &metaPromptMenu{
		entries:      ggui.State[[]metaPromptEntry](nil).WithEqual(deepEqual),
		branches:     ggui.State[[]string](nil).WithEqual(slices.Equal[[]string]),
		files:        ggui.State[map[string][]fileCandidate](nil).WithEqual(deepEqual),
		filesRead:    map[string]time.Time{},
		filesLoading: map[string]bool{},
		failed:       ggui.State(metaPromptFailure{}),
		running:      ggui.State(false),
		statusText:   ggui.State(""),
	}
}

const (
	metaPromptsStale  = 2 * time.Second
	metaBranchesStale = 5 * time.Second
	metaFilesStale    = 5 * time.Second
)

func (m *model) invalidateSessionMetaPrompts() {
	m.sessions.forEachChat(func(state *chatState) {
		if state != nil && state.metaPrompts != nil {
			state.metaPrompts.read = time.Time{}
			state.metaPrompts.loaded = false
			state.metaPrompts.gen++
		}
	})
}

func (m *model) metaPromptCacheKey(id string, s *protocol.SessionInfo) (nodeID, projectDir, key string) {
	nodeID = m.remoteID(s.GetNodeId())
	projectDir = s.GetProject()
	key = nodeID + "\x00" + id + "\x00" + projectDir
	return nodeID, projectDir, key
}

// readMetaPrompts fetches the resolved meta prompts for session id from the
// daemon, scoped to the session's node_id, session_id, and project_dir.
func (m *model) readMetaPrompts(id string, state *chatState, force bool) {
	menu := state.metaPrompts
	if m == nil || m.link == nil || !m.link.isLinked() {
		return
	}
	s, _ := m.session(id)
	nodeID, projectDir, key := m.metaPromptCacheKey(id, s)
	keyChanged := menu.cacheKey != key
	if keyChanged {
		force = true
	}
	if menu.loading {
		if force {
			menu.gen++
			menu.pendingForce = true
		}
		return
	}
	if !force && menu.loaded && time.Since(menu.read) < metaPromptsStale {
		return
	}
	if force {
		menu.gen++
	}
	menu.loading = true
	menu.read = time.Now()
	menu.cacheKey = key
	reqGen := menu.gen
	req := &protocol.ListMetaPrompts{
		NodeId:     nodeID,
		SessionId:  id,
		ProjectDir: projectDir,
	}
	post := m.post
	run := func() ([]metaPromptEntry, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		c, err := m.link.client(ctx)
		if err != nil {
			return nil, err
		}
		res, err := c.ListMetaPrompts(ctx, req)
		if err != nil {
			return nil, err
		}
		items := make([]metaPromptEntry, len(res.GetItems()))
		for i, info := range res.GetItems() {
			items[i] = metaPromptFromInfo(info)
		}
		return items, nil
	}
	apply := func(items []metaPromptEntry, err error) {
		menu.loading = false
		rerun := menu.pendingForce || menu.gen != reqGen
		menu.pendingForce = false
		if rerun {
			m.readMetaPrompts(id, state, true)
			return
		}
		menu.read = time.Now()
		if err == nil {
			menu.loaded = true
			menu.loads++
			signal.Set(menu.entries, items)
		}
	}
	if post == nil {
		items, err := run()
		apply(items, err)
		return
	}
	go func() {
		items, err := run()
		post(func() { apply(items, err) })
	}()
}

// readMetaPromptBranches caches Git branches for session id's project via the
// daemon's GitStatus RPC for branch-typed argument completion.
func (m *model) readMetaPromptBranches(id string, state *chatState) {
	menu := state.metaPrompts
	if m == nil || m.link == nil || !m.link.isLinked() {
		return
	}
	s, _ := m.session(id)
	projectDir := s.GetProject()
	if projectDir == "" {
		return
	}
	nodeID := m.remoteID(s.GetNodeId())
	key := nodeID + "\x00" + projectDir
	if menu.branchKey != key {
		menu.branchKey = key
		menu.branchRead = time.Time{}
		menu.branchLoading = false
		signal.Set(menu.branches, nil)
	}
	if menu.branchLoading || time.Since(menu.branchRead) < metaBranchesStale {
		return
	}
	menu.branchLoading = true
	menu.branchRead = time.Now()
	req := &protocol.GitStatus{NodeId: nodeID, Path: projectDir}
	post := m.post
	work := func() ([]string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		c, err := m.link.client(ctx)
		if err != nil {
			return nil, err
		}
		st, err := c.GitStatus(ctx, req)
		if err != nil {
			return nil, err
		}
		return collectBranchCandidates(st), nil
	}
	apply := func(list []string, err error) {
		menu.branchLoading = false
		if menu.branchKey != key {
			return
		}
		menu.branchRead = time.Now()
		if err == nil {
			signal.Set(menu.branches, list)
		}
	}
	if post == nil {
		list, err := work()
		apply(list, err)
		return
	}
	go func() {
		list, err := work()
		post(func() { apply(list, err) })
	}()
}

func collectBranchCandidates(st *protocol.GitChanges) []string {
	if st == nil {
		return nil
	}
	var out []string
	seen := map[string]bool{}
	add := func(b string) {
		b = strings.TrimSpace(b)
		if b == "" || seen[b] {
			return
		}
		seen[b] = true
		out = append(out, b)
	}
	add(st.GetBranch())
	for _, b := range st.GetBranches() {
		add(b)
	}
	for _, b := range st.GetRemoteBranches() {
		add(b)
	}
	return out
}

// readMetaPromptFiles caches project-relative directory listings via the
// daemon's ListDir RPC for file/files argument completion.
func (m *model) readMetaPromptFiles(id string, state *chatState, relDir string) {
	menu := state.metaPrompts
	if m == nil || m.link == nil || !m.link.isLinked() {
		return
	}
	s, _ := m.session(id)
	projectDir := s.GetProject()
	if projectDir == "" {
		return
	}
	nodeID := m.remoteID(s.GetNodeId())
	rootKey := nodeID + "\x00" + projectDir
	if menu.filesKey != rootKey {
		menu.filesKey = rootKey
		menu.filesRead = map[string]time.Time{}
		menu.filesLoading = map[string]bool{}
		signal.Set(menu.files, nil)
	}
	relDir = cleanRelDir(relDir)
	if relDir == ".." || strings.HasPrefix(relDir, "../") {
		return
	}
	if menu.filesLoading[relDir] {
		return
	}
	if at, ok := menu.filesRead[relDir]; ok && time.Since(at) < metaFilesStale {
		return
	}
	menu.filesLoading[relDir] = true
	menu.filesRead[relDir] = time.Now()
	targetPath := projectDir
	if relDir != "" {
		targetPath = joinPath(projectDir, strings.ReplaceAll(relDir, "/", pathSep(projectDir)))
	}
	req := &protocol.ListDir{NodeId: nodeID, Path: targetPath}
	post := m.post
	work := func() ([]fileCandidate, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		c, err := m.link.client(ctx)
		if err != nil {
			return nil, err
		}
		dir, err := c.ListDir(ctx, req)
		if err != nil {
			return nil, err
		}
		entries := dir.GetEntries()
		out := make([]fileCandidate, 0, len(entries))
		for _, e := range entries {
			name := e.GetName()
			if name == "" || name == ".git" {
				continue
			}
			out = append(out, fileCandidate{name: name, isDir: e.GetDir()})
		}
		slices.SortFunc(out, func(a, b fileCandidate) int {
			if a.isDir != b.isDir {
				if a.isDir {
					return -1
				}
				return 1
			}
			return strings.Compare(strings.ToLower(a.name), strings.ToLower(b.name))
		})
		return out, nil
	}
	apply := func(list []fileCandidate, err error) {
		delete(menu.filesLoading, relDir)
		if menu.filesKey != rootKey {
			return
		}
		menu.filesRead[relDir] = time.Now()
		if err != nil {
			return
		}
		next := make(map[string][]fileCandidate, len(signal.Peek(menu.files))+1)
		maps.Copy(next, signal.Peek(menu.files))
		next[relDir] = list
		signal.Set(menu.files, next)
	}
	if post == nil {
		list, err := work()
		apply(list, err)
		return
	}
	go func() {
		list, err := work()
		post(func() { apply(list, err) })
	}()
}

// primeMetaPromptCompletions triggers any needed async daemon fetches when the
// composer draft is editing a branch, file, or files argument.
func (m *model) primeMetaPromptCompletions(id string, state *chatState, draft string) {
	if !strings.ContainsAny(draft, " \t\n") {
		return
	}
	call, ok := spec.ParseDraft(draft)
	if !ok || call.Name == "" {
		return
	}
	s, _ := m.session(id)
	entries := signal.Peek(state.metaPrompts.entries)
	idx := slices.IndexFunc(entries, func(e metaPromptEntry) bool {
		return e.mp != nil && e.mp.Name == call.Name && e.mp.For(s.GetAgent(), s.GetProfile())
	})
	if idx < 0 {
		return
	}
	an := analyzeMetaPromptCall(entries[idx].mp, draft, call)
	if an.active == nil {
		return
	}
	switch an.active.Type {
	case spec.Branch:
		m.readMetaPromptBranches(id, state)
	case spec.File:
		relDir, _ := splitRelPathQuery(an.typedVal)
		m.readMetaPromptFiles(id, state, relDir)
	case spec.Files:
		_, curTok := splitMultiArgToken(an.typedVal)
		relDir, _ := splitRelPathQuery(curTok)
		m.readMetaPromptFiles(id, state, relDir)
	}
}

func cleanRelDir(d string) string {
	d = strings.ReplaceAll(d, "\\", "/")
	d = strings.TrimPrefix(d, "./")
	d = strings.Trim(d, "/")
	if d == "" || d == "." {
		return ""
	}
	cleaned := path.Clean(d)
	if cleaned == "." {
		return ""
	}
	return cleaned
}

func splitRelPathQuery(typed string) (relDir, basePrefix string) {
	t := strings.ReplaceAll(typed, "\\", "/")
	t = strings.TrimPrefix(t, "./")
	if i := strings.LastIndexByte(t, '/'); i >= 0 {
		return cleanRelDir(t[:i]), t[i+1:]
	}
	return "", t
}

// metaPromptScopeBadge returns the display label and accent color for a scope.
func metaPromptScopeBadge(scope spec.Scope) menuBadge {
	switch scope {
	case spec.ScopeProject:
		return menuBadge{label: T("project"), color: skin.DotWaiting}
	case spec.ScopeUser:
		return menuBadge{label: T("user"), color: skin.DotDone}
	default:
		return menuBadge{label: T("built-in"), color: skin.Muted}
	}
}

// metaPromptItems returns the composer menu items for a // draft: either
// matching meta prompts (with scope badges, tags, and workflow indicator) or
// domain-aware argument completions once the name is followed by whitespace.
// Reactive.
func (m *model) metaPromptItems(id string, state *chatState, draft string) []menuItem {
	call, _ := spec.ParseDraft(draft)
	s, _ := sessionIn(m.sessions.list(), id)
	var ours []metaPromptEntry
	for _, e := range signal.Get(state.metaPrompts.entries) {
		if e.mp != nil && e.mp.For(s.GetAgent(), s.GetProfile()) {
			ours = append(ours, e)
		}
	}
	if strings.ContainsAny(draft, " \t\n") {
		idx := slices.IndexFunc(ours, func(e metaPromptEntry) bool { return e.mp.Name == call.Name })
		if idx < 0 {
			return nil
		}
		return m.metaPromptArgItems(id, state, ours[idx].mp, draft, call)
	}
	q := strings.ToLower(call.Name)
	matches := matchMetaPromptEntries(ours, q)
	items := make([]menuItem, len(matches))
	for i, e := range matches {
		mp := e.mp
		badges := []menuBadge{metaPromptScopeBadge(e.scope)}
		if mp.Mode == spec.ModeWorkflow {
			badges = append(badges, menuBadge{label: T("workflow"), color: skin.AccentBright})
		}
		items[i] = menuItem{
			name:        "//" + mp.Name,
			usage:       mp.Usage(),
			description: mp.Description,
			badges:      badges,
			tags:        mp.Tags,
			complete:    "//" + mp.Name + " ",
			take:        func() { m.takeMetaPrompt(id, mp) },
		}
	}
	return items
}

func matchMetaPromptEntries(entries []metaPromptEntry, query string) []metaPromptEntry {
	var begins, holds, byTag []metaPromptEntry
	for _, e := range entries {
		n := strings.ToLower(e.mp.Name)
		switch {
		case strings.HasPrefix(n, query):
			begins = append(begins, e)
		case strings.Contains(n, query):
			holds = append(holds, e)
		case query != "" && slices.ContainsFunc(e.mp.Tags, func(tag string) bool {
			return strings.Contains(strings.ToLower(tag), query)
		}):
			byTag = append(byTag, e)
		}
	}
	out := append(begins, holds...)
	out = append(out, byTag...)
	if len(out) > maxMenuItems {
		out = out[:maxMenuItems]
	}
	return out
}

// takeMetaPrompt puts mp in the composer: sent at once when it needs no
// required argument, otherwise followed by a space to type them.
func (m *model) takeMetaPrompt(id string, mp *spec.MetaPrompt) {
	if slices.ContainsFunc(mp.Args, func(a spec.Arg) bool { return a.Required }) {
		m.setComposerDraft(id, "//"+mp.Name+" ")
		return
	}
	m.setComposerDraft(id, "//"+mp.Name)
	m.sendComposer(id)
}

// callAnalysis summarizes the partially typed arguments of a //name call.
type callAnalysis struct {
	bound          map[string]string
	active         *spec.Arg
	headPrefix     string // draft up to the start of the current token
	typedVal       string // typed value prefix for the current token
	namedArg       string // non-empty when editing name=val
	namedValueMode bool
	inRest         bool
}

type argToken struct {
	raw   string
	value string
	start int
}

func scanArgTokens(argsText string) (completed []argToken, curRaw string, curStart int, hasCur bool) {
	var quote byte
	inTok := false
	seenEq := false
	tokStart := 0
	for i := 0; i < len(argsText); i++ {
		c := argsText[i]
		if !inTok {
			if c == ' ' || c == '\t' || c == '\n' {
				continue
			}
			inTok = true
			seenEq = false
			tokStart = i
		}
		switch {
		case quote == '\'':
			if c == '\'' {
				quote = 0
			}
		case quote == '"':
			if c == '\\' && i+1 < len(argsText) && strings.IndexByte(`"\$`, argsText[i+1]) >= 0 {
				i++
			} else if c == '"' {
				quote = 0
			}
		case c == '[' && (i == tokStart || (seenEq && argsText[i-1] == '=')):
			if closeIdx := matchJSONBracket(argsText, i); closeIdx >= 0 && (closeIdx+1 == len(argsText) || argsText[closeIdx+1] == ' ' || argsText[closeIdx+1] == '\t' || argsText[closeIdx+1] == '\n') {
				if closeIdx+1 == len(argsText) {
					return completed, argsText[tokStart:], tokStart, true
				}
				raw := argsText[tokStart : closeIdx+1]
				completed = append(completed, argToken{raw: raw, value: raw, start: tokStart})
				inTok = false
				seenEq = false
				i = closeIdx + 1
			}
		case c == '\'' || c == '"':
			quote = c
		case c == '\\' && i+1 < len(argsText) && strings.IndexByte(" \t\n'\"$", argsText[i+1]) >= 0:
			i++
		case c == ' ' || c == '\t' || c == '\n':
			raw := argsText[tokStart:i]
			completed = append(completed, argToken{raw: raw, value: unquoteArgWord(raw), start: tokStart})
			inTok = false
			seenEq = false
		default:
			if c == '=' && !seenEq {
				seenEq = true
			}
		}
	}
	if inTok {
		return completed, argsText[tokStart:], tokStart, true
	}
	return completed, "", len(argsText), false
}

// matchJSONBracket finds the matching ']' for s[from] == '[', respecting JSON
// string literals and nested brackets. Returns -1 if unbalanced.
func matchJSONBracket(s string, from int) int {
	depth := 0
	inStr := false
	for i := from; i < len(s); i++ {
		c := s[i]
		if inStr {
			if c == '\\' {
				i++
			} else if c == '"' {
				inStr = false
			}
			continue
		}
		switch c {
		case '"':
			inStr = true
		case '[':
			depth++
		case ']':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func isBracketArgToken(raw string) bool {
	if strings.HasPrefix(raw, "[") {
		return true
	}
	for i := 0; i < len(raw); i++ {
		switch raw[i] {
		case '\'', '"', '\\', ' ', '\t', '\n':
			return false
		case '=':
			return i > 0 && i+1 < len(raw) && raw[i+1] == '['
		}
	}
	return false
}

func unquoteArgWord(raw string) string {
	if isBracketArgToken(raw) {
		return raw
	}
	words, err := agentspec.SplitArgs(raw)
	if err == nil && len(words) == 1 {
		return words[0]
	}
	s := strings.TrimSpace(raw)
	if len(s) >= 1 && (s[0] == '"' || s[0] == '\'') {
		s = s[1:]
	}
	return s
}

func analyzeMetaPromptCall(mp *spec.MetaPrompt, draft string, call spec.Call) callAnalysis {
	out := callAnalysis{bound: map[string]string{}}
	prefixLen := max(len(draft)-len(call.Args), 0)
	completed, curRaw, curStart, _ := scanArgTokens(call.Args)
	headEnd := min(prefixLen+curStart, len(draft))
	out.headPrefix = draft[:headEnd]

	nextPos := 0
	for _, tok := range completed {
		if name, val, ok := strings.Cut(tok.value, "="); ok {
			if a := mp.ArgByName(name); a != nil && !a.Rest {
				out.bound[a.Name] = val
				continue
			}
		}
		for nextPos < len(mp.Args) {
			if _, given := out.bound[mp.Args[nextPos].Name]; !given {
				break
			}
			nextPos++
		}
		if nextPos < len(mp.Args) {
			a := &mp.Args[nextPos]
			out.bound[a.Name] = tok.value
			if a.Rest {
				out.active = a
				out.inRest = true
				out.typedVal = unquoteArgWord(curRaw)
				return out
			}
			nextPos++
		}
	}

	curWord := unquoteArgWord(curRaw)
	if name, val, ok := strings.Cut(curWord, "="); ok {
		if a := mp.ArgByName(name); a != nil && !a.Rest {
			out.namedArg = a.Name
			out.namedValueMode = true
			out.active = a
			// Preserve raw value after '=' for multi-value comma scanning.
			if eqIdx := strings.IndexByte(curRaw, '='); eqIdx >= 0 && a.Type.IsMulti() {
				out.typedVal = curRaw[eqIdx+1:]
			} else {
				out.typedVal = val
			}
			return out
		}
	}

	for nextPos < len(mp.Args) {
		if _, given := out.bound[mp.Args[nextPos].Name]; !given {
			out.active = &mp.Args[nextPos]
			if out.active.Rest {
				out.inRest = true
			}
			break
		}
		nextPos++
	}
	if out.active != nil && out.active.Type.IsMulti() {
		out.typedVal = curRaw
	} else {
		out.typedVal = curWord
	}
	return out
}

// splitMultiArgToken splits a multi-value argument token (files or list) on
// the last unquoted comma, returning the prefix up to and including that comma
// (plus any spaces after it) and the unquoted current item being typed.
func splitMultiArgToken(raw string) (prefix, curToken string) {
	lastComma := -1
	var quote byte
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		switch {
		case quote == '\'':
			if c == '\'' {
				quote = 0
			}
		case quote == '"':
			if c == '\\' && i+1 < len(raw) {
				i++
			} else if c == '"' {
				quote = 0
			}
		case c == '\'' || c == '"':
			quote = c
		case c == ',':
			lastComma = i
		}
	}
	if lastComma < 0 {
		return "", unquoteArgWord(raw)
	}
	splitAt := lastComma + 1
	for splitAt < len(raw) && raw[splitAt] == ' ' {
		splitAt++
	}
	return raw[:splitAt], unquoteArgWord(raw[splitAt:])
}

// formatArgWord quotes val using POSIX shell quoting compatible with
// agentspec.SplitArgs and spec.BindArgs so completed values round-trip cleanly.
func formatArgWord(val string) string {
	if val == "" {
		return "''"
	}
	if !strings.ContainsAny(val, " \t\n\"'\\$") {
		return val
	}
	return "'" + strings.ReplaceAll(val, "'", `'\''`) + "'"
}

// formatMultiArgItem quotes a single item inside a comma-separated files/list
// argument so spec.ParseMultiValue and nextCallWord round-trip it cleanly.
func formatMultiArgItem(val string) string {
	if val == "" {
		return "''"
	}
	if strings.TrimSpace(val) == val && !strings.HasPrefix(val, "[") && !strings.ContainsAny(val, " \t\n\r,\"'\\") {
		return val
	}
	if !strings.ContainsRune(val, '\'') {
		return "'" + val + "'"
	}
	var b strings.Builder
	b.Grow(len(val) + 2)
	b.WriteByte('"')
	for i := 0; i < len(val); i++ {
		if val[i] == '\\' || val[i] == '"' {
			b.WriteByte('\\')
		}
		b.WriteByte(val[i])
	}
	b.WriteByte('"')
	return b.String()
}

func (m *model) metaPromptArgItems(id string, state *chatState, mp *spec.MetaPrompt, draft string, call spec.Call) []menuItem {
	if len(mp.Args) == 0 {
		return nil
	}
	an := analyzeMetaPromptCall(mp, draft, call)
	if an.inRest && (an.active == nil || !an.active.Type.IsMulti()) {
		return nil
	}
	_, bindErr := mp.BindArgs(call.Args)
	callValid := bindErr == nil

	s, _ := sessionIn(m.sessions.list(), id)
	var items []menuItem

	if an.active != nil {
		switch an.active.Type {
		case spec.Select, spec.Boolean:
			candidates := an.active.Options
			if an.active.Type == spec.Boolean {
				candidates = []string{"true", "false"}
			}
			matched := matchByName(candidates, strings.ToLower(an.typedVal), func(s string) string { return s })
			for _, opt := range matched {
				token := formatArgWord(opt)
				if an.namedValueMode {
					token = an.namedArg + "=" + token
				}
				nextDraft := an.headPrefix + token + " "
				tag := string(an.active.Type)
				if an.active.Default != nil && *an.active.Default == opt {
					tag = T("default")
				}
				items = append(items, menuItem{
					name:        opt,
					usage:       an.active.Name,
					description: an.active.Description,
					tag:         tag,
					complete:    nextDraft,
					passEnter:   callValid,
					take:        func() { m.setComposerDraft(id, nextDraft) },
				})
			}

		case spec.Agent:
			targets := sessionAgentTargets(nodeTargetsFor(m.sessions.conn(), m.sessions.nodes(), s.GetNodeId(), m.sessions.agents()))
			matched := matchByName(targets, strings.ToLower(an.typedVal), func(s string) string { return s })
			for _, opt := range matched {
				token := formatArgWord(opt)
				if an.namedValueMode {
					token = an.namedArg + "=" + token
				}
				nextDraft := an.headPrefix + token + " "
				items = append(items, menuItem{
					name:        opt,
					usage:       an.active.Name,
					description: an.active.Description,
					tag:         string(spec.Agent),
					complete:    nextDraft,
					passEnter:   callValid,
					take:        func() { m.setComposerDraft(id, nextDraft) },
				})
			}

		case spec.Branch:
			branches := signal.Get(state.metaPrompts.branches)
			if len(branches) == 0 && s.GetBranch() != "" {
				branches = []string{s.GetBranch()}
			}
			matched := matchByName(branches, strings.ToLower(an.typedVal), func(s string) string { return s })
			for _, opt := range matched {
				token := formatArgWord(opt)
				if an.namedValueMode {
					token = an.namedArg + "=" + token
				}
				nextDraft := an.headPrefix + token + " "
				tag := string(spec.Branch)
				if s.GetBranch() != "" && opt == s.GetBranch() {
					tag = T("current")
				}
				items = append(items, menuItem{
					name:        opt,
					usage:       an.active.Name,
					description: an.active.Description,
					tag:         tag,
					complete:    nextDraft,
					passEnter:   callValid,
					take:        func() { m.setComposerDraft(id, nextDraft) },
				})
			}

		case spec.File, spec.Files:
			isMulti := an.active.Type == spec.Files
			multiPrefix := ""
			typedPath := an.typedVal
			if isMulti {
				multiPrefix, typedPath = splitMultiArgToken(an.typedVal)
			}
			relDir, basePrefix := splitRelPathQuery(typedPath)
			filesByDir := signal.Get(state.metaPrompts.files)
			entries := filesByDir[relDir]
			matched := matchByName(entries, strings.ToLower(basePrefix), func(c fileCandidate) string { return c.name })
			for _, entry := range matched {
				relPath := entry.name
				if relDir != "" {
					relPath = relDir + "/" + entry.name
				}
				if entry.isDir {
					relPath += "/"
				}
				var token string
				if isMulti {
					token = multiPrefix + formatMultiArgItem(relPath)
				} else {
					token = formatArgWord(relPath)
				}
				if an.namedValueMode {
					token = an.namedArg + "=" + token
				}
				// Directories stay open for immediate sub-path completion;
				// multi-value files leave no trailing space so users can type "," or space.
				suffix := " "
				if entry.isDir || isMulti {
					suffix = ""
				}
				nextDraft := an.headPrefix + token + suffix
				tag := string(an.active.Type)
				if entry.isDir {
					tag = T("folder")
				}
				items = append(items, menuItem{
					name:        relPath,
					usage:       an.active.Name,
					description: an.active.Description,
					tag:         tag,
					complete:    nextDraft,
					passEnter:   callValid,
					take:        func() { m.setComposerDraft(id, nextDraft) },
				})
			}
		}
	}

	if !an.namedValueMode && !an.inRest {
		q := strings.ToLower(an.typedVal)
		// For list/files after a comma, don't suggest named arguments mid-list.
		skipNamed := an.active != nil && an.active.Type.IsMulti() && strings.Contains(an.typedVal, ",")
		if !skipNamed {
			for i := range mp.Args {
				a := &mp.Args[i]
				if a.Rest {
					continue
				}
				if _, given := an.bound[a.Name]; given {
					continue
				}
				prefix := a.Name + "="
				if q != "" && !strings.HasPrefix(strings.ToLower(a.Name), q) && !strings.Contains(strings.ToLower(prefix), q) {
					continue
				}
				nextDraft := an.headPrefix + prefix
				hint := string(a.Type)
				if a.Type.HasOptions() && len(a.Options) > 0 {
					hint = strings.Join(a.Options, "|")
				}
				items = append(items, menuItem{
					name:        prefix,
					usage:       hint,
					description: a.Description,
					tag:         T("argument"),
					complete:    nextDraft,
					passEnter:   callValid,
					take:        func() { m.setComposerDraft(id, nextDraft) },
				})
				if len(items) >= maxMenuItems {
					break
				}
			}
		}
	}
	if len(items) > maxMenuItems {
		items = items[:maxMenuItems]
	}
	return items
}

// beginRun cancels any prior in-flight context so an earlier run is never
// orphaned, advances runGen, and returns a fresh context and generation.
func (menu *metaPromptMenu) beginRun() (context.Context, uint64) {
	if menu.runCancel != nil {
		cancel := menu.runCancel
		menu.runCancel = nil
		cancel()
	}
	ctx, cancel := context.WithCancel(context.Background())
	menu.runGen++
	menu.runCancel = cancel
	signal.Set(menu.running, true)
	signal.Set(menu.statusText, "")
	return ctx, menu.runGen
}

// finishRun releases the active run's cancel function and clears running state
// when gen is still the active generation.
func (menu *metaPromptMenu) finishRun(gen uint64) bool {
	if menu.runGen != gen {
		return false
	}
	if menu.runCancel != nil {
		cancel := menu.runCancel
		menu.runCancel = nil
		cancel()
	}
	signal.Set(menu.running, false)
	signal.Set(menu.statusText, "")
	return true
}

// cancelMetaPrompt cancels an in-flight RunMetaPrompt execution for state,
// reporting whether a run was active and cancelled.
func (m *model) cancelMetaPrompt(state *chatState) bool {
	if state == nil || state.metaPrompts == nil {
		return false
	}
	menu := state.metaPrompts
	if !signal.Peek(menu.running) && menu.runCancel == nil {
		return false
	}
	menu.runGen++
	if menu.runCancel != nil {
		cancel := menu.runCancel
		menu.runCancel = nil
		cancel()
	}
	signal.Set(menu.running, false)
	signal.Set(menu.statusText, "")
	return true
}

// expandDraft checks whether draft calls a meta prompt (//name ...) and, if so,
// executes it by name on the daemon via RunMetaPrompt (preserving 3-tier
// project > user > builtin resolution and repotrust gating). Unknown names are
// sent literally as normal messages.
func (m *model) expandDraft(id string, state *chatState, draft string, send func(string)) {
	call, ok := spec.ParseCall(draft)
	if !ok || !spec.ValidName(call.Name) {
		send(draft)
		return
	}
	menu := state.metaPrompts
	if signal.Peek(menu.running) {
		return // already running
	}
	fail := func(why string) { signal.Set(menu.failed, metaPromptFailure{draft, why}) }
	s, _ := m.session(id)

	entries := signal.Peek(menu.entries)
	idx := slices.IndexFunc(entries, func(e metaPromptEntry) bool {
		return e.mp != nil && e.mp.Name == call.Name
	})

	if idx >= 0 {
		entry := entries[idx]
		if !entry.mp.For(s.GetAgent(), s.GetProfile()) {
			fail(Tf("//%s is not for %s", entry.mp.Name, s.GetAgent()))
			return
		}
		if entry.parseError != "" {
			fail(entry.parseError)
			return
		}
		if _, err := entry.mp.BindArgs(call.Args); err != nil {
			fail(metaPromptError(err))
			return
		}
		// Offline fallback for pure unit tests without a daemon link.
		if m.link == nil || !m.link.isLinked() {
			if !entry.mp.HasScripts() && entry.mp.Body != "" {
				out, err := entry.mp.ExpandPlain(call.Args, m.metaPromptBuiltins(id, state))
				if err != nil {
					fail(metaPromptError(err))
					return
				}
				m.completeMetaPromptRun(id, state, draft, call.Name, string(entry.mp.Mode), out, nil, send)
				return
			}
			fail(T("Daemon link is unavailable"))
			return
		}
		m.runMetaPromptOnDaemon(id, state, draft, call, send)
		return
	}

	// Not in cached entries: if cache is fresh and loaded, or daemon isn't
	// linked, treat as a literal user message (e.g. "//nothing here").
	if m.link == nil || !m.link.isLinked() {
		send(draft)
		return
	}
	if menu.loaded && time.Since(menu.read) < metaPromptsStale {
		send(draft)
		return
	}

	// Cache hasn't loaded yet (or is stale): resolve via daemon ListMetaPrompts
	// first so freshly created files or programmatic sendComposer calls work
	// while unknown //names still pass through literally.
	ctx, myGen := menu.beginRun()

	nodeID, projectDir, cacheKey := m.metaPromptCacheKey(id, s)
	post := m.post
	listReq := &protocol.ListMetaPrompts{
		NodeId:     nodeID,
		SessionId:  id,
		ProjectDir: projectDir,
	}
	dispatch := func(fn func()) {
		if post != nil {
			post(fn)
		} else {
			fn()
		}
	}
	go func() {
		c, err := m.link.client(ctx)
		if err != nil {
			dispatch(func() {
				if !menu.finishRun(myGen) {
					return
				}
				send(draft)
			})
			return
		}
		res, err := c.ListMetaPrompts(ctx, listReq)
		if err != nil {
			dispatch(func() {
				if !menu.finishRun(myGen) {
					return
				}
				if !errors.Is(err, context.Canceled) {
					send(draft)
				}
			})
			return
		}
		loaded := make([]metaPromptEntry, len(res.GetItems()))
		for i, info := range res.GetItems() {
			loaded[i] = metaPromptFromInfo(info)
		}
		dispatch(func() {
			if !menu.finishRun(myGen) {
				return
			}
			menu.cacheKey = cacheKey
			menu.loaded = true
			menu.read = time.Now()
			menu.loads++
			signal.Set(menu.entries, loaded)

			found := slices.IndexFunc(loaded, func(e metaPromptEntry) bool {
				return e.mp != nil && e.mp.Name == call.Name
			})
			if found < 0 {
				send(draft)
				return
			}
			entry := loaded[found]
			curSess, _ := m.session(id)
			if !entry.mp.For(curSess.GetAgent(), curSess.GetProfile()) {
				fail(Tf("//%s is not for %s", entry.mp.Name, curSess.GetAgent()))
				return
			}
			if entry.parseError != "" {
				fail(entry.parseError)
				return
			}
			if _, err := entry.mp.BindArgs(call.Args); err != nil {
				fail(metaPromptError(err))
				return
			}
			m.runMetaPromptOnDaemon(id, state, draft, call, send)
		})
	}()
}

// runMetaPromptOnDaemon executes call by name on the daemon (leaving Source
// empty so the daemon performs 3-tier project > user > builtin resolution and
// repotrust verification), streaming status updates until completion or cancel.
func (m *model) runMetaPromptOnDaemon(id string, state *chatState, draft string, call spec.Call, send func(string)) {
	menu := state.metaPrompts
	fail := func(why string) { signal.Set(menu.failed, metaPromptFailure{draft, why}) }
	s, _ := m.session(id)
	conn := m.sessions.peekConn()
	nodeID := cmp.Or(m.remoteID(s.GetNodeId()), conn.Self.GetId())
	req := &protocol.RunMetaPrompt{
		NodeId:     m.remoteID(s.GetNodeId()),
		SessionId:  id,
		ProjectDir: s.GetProject(),
		Name:       call.Name,
		Args:       call.Args,
		Builtins:   m.metaPromptBuiltins(id, state),
	}

	ctx, myGen := menu.beginRun()

	post := m.post
	dispatch := func(fn func()) {
		if post != nil {
			post(fn)
		} else {
			fn()
		}
	}

	onEvent := func(ev *protocol.MetaPromptEvent) {
		msg := strings.TrimSpace(ev.GetMessage())
		if msg == "" {
			return
		}
		dispatch(func() {
			if menu.runGen == myGen && signal.Peek(menu.running) {
				signal.Set(menu.statusText, msg)
			}
		})
	}

	go func() {
		var (
			res *protocol.MetaPromptEvent
			err error
		)
		if m.link == nil {
			err = errors.New("daemon link is unavailable")
		} else {
			c, cerr := m.link.client(ctx)
			if cerr != nil {
				err = cerr
			} else {
				res, err = c.RunMetaPrompt(ctx, req, onEvent)
			}
		}
		dispatch(func() {
			if !menu.finishRun(myGen) {
				return // cancelled or superseded
			}

			if err != nil {
				if errors.Is(err, context.Canceled) {
					return
				}
				fail(metaPromptError(err))
				return
			}
			if tf := res.GetUntrustedFile(); tf != nil {
				trustNode := m.remoteID(s.GetNodeId())
				if trustNode == "" && nodeID != "" && nodeID != conn.Self.GetId() {
					trustNode = nodeID
				}
				if !m.askMetaPromptTrust(trustNode, call.Name, tf, func() {
					m.runMetaPromptOnDaemon(id, state, draft, call, send)
				}) {
					fail(T("Finish the active repository trust request before running this meta prompt."))
				}
				return
			}
			m.completeMetaPromptRun(id, state, draft, call.Name, res.GetMode(), res.GetOutput(), res.GetSpawned(), send)
		})
	}()
}

// completeMetaPromptRun attaches spawned child sessions and handles the
// completion branch for prompt vs workflow modes.
func (m *model) completeMetaPromptRun(id string, state *chatState, draft, name, mode, out string, spawned []*protocol.SessionInfo, send func(string)) {
	for _, info := range spawned {
		m.noteRepoHooks(info)
		m.noteOpenedSession(info)
		m.sessions.appendIfMissing(info)
	}
	if mode == string(spec.ModeWorkflow) {
		// Workflow meta prompts orchestrate via mako.* without sending an empty
		// chat user turn. Clear the composer draft and surface completion
		// feedback as a toast notice.
		if m.composerDraft(id) == draft {
			m.composerCleared(state)
			m.setComposerDraft(id, "")
		}
		if trimmed := strings.TrimSpace(out); trimmed != "" {
			m.toast(ui.Toast(Tf("//%s completed", name), trimmed))
		} else if len(spawned) > 0 {
			m.toast(ui.Toast(Tf("//%s completed", name), Tf("Started %d session(s).", len(spawned))))
		} else {
			m.toast(ui.Toast(Tf("//%s completed", name), T("Meta prompt workflow completed.")))
		}
		return
	}
	trimmed := strings.TrimSpace(out)
	if trimmed == "" {
		if len(spawned) > 0 {
			if m.composerDraft(id) == draft {
				m.composerCleared(state)
				m.setComposerDraft(id, "")
			}
			m.toast(ui.Toast(Tf("//%s completed", name), Tf("Started %d session(s).", len(spawned))))
			return
		}
		msg := T("Meta prompt produced empty output; nothing was sent.")
		if state != nil && state.metaPrompts != nil {
			signal.Set(state.metaPrompts.failed, metaPromptFailure{draft, msg})
		}
		m.toast(ui.Toast(Tf("//%s produced no output", name), msg))
		return
	}
	// Default prompt mode: head with [Mako meta prompt //name] unless the output
	// begins with an agent slash command, which must remain first.
	if !strings.HasPrefix(trimmed, "/") {
		out = metaPromptMark(name) + "\n" + out
	}
	send(out)
}

// askMetaPromptTrust opens the Repository Trust modal for an untrusted project
// meta prompt, showing its path, SHA-256, and content preview with "Trust & Run"
// (which calls RepoTrustAllow and automatically re-runs onTrusted) and "Cancel".
// It reports false (and surfaces a toast) if the dialog could not be opened.
func (m *model) askMetaPromptTrust(node, name string, tf *protocol.TrustedFile, onTrusted func()) bool {
	if tf == nil {
		return false
	}
	if signal.Peek(m.overlays.RepoTrust).Busy {
		m.toast(ui.Toast(T("Trust dialog busy"), T("Finish the active repository trust request before running this meta prompt.")).Destructive())
		return false
	}
	signal.Set(m.overlays.RepoTrust, repoTrustAsk{
		Owner:       m.focusedOwner(),
		Node:        node,
		Path:        repoFilePath(tf),
		Note:        Tf("The project meta prompt //%s contains scripts or expressions that require your trust before running.", name),
		Title:       T("Trust this project meta prompt?"),
		Body:        T("Mako runs the scripts and expressions in this project meta prompt with your permissions. Trust it only if you have read all of it and know what it does. If the file changes, it is not trusted until you trust it again."),
		ActionLabel: T("Trust & Run"),
		File:        tf,
		OnTrusted:   onTrusted,
	})
	return true
}

// metaPromptBuiltins returns the built-in variables' values for session id.
func (m *model) metaPromptBuiltins(id string, state *chatState) map[string]string {
	s, _ := m.session(id)
	return map[string]string{
		"agent":   s.GetAgent(),
		"profile": s.GetProfile(),
		"model":   signal.Peek(state.result).Chat.GetUsage().GetModel(),
		"project": s.GetProject(),
		"branch":  s.GetBranch(),
		"repo":    s.GetRemote(),
		"date":    time.Now().Format(time.DateOnly),
	}
}

// metaPromptError formats an argument or execution error for display.
func metaPromptError(err error) string {
	var ae *spec.ArgError
	if !errors.As(err, &ae) {
		return err.Error()
	}
	switch ae.Kind {
	case spec.Missing:
		return Tf("%s is required", ae.Arg)
	case spec.Extra:
		return Tf("%q is one value more than the meta prompt takes", ae.Value)
	case spec.Twice:
		return Tf("%s is given twice", ae.Arg)
	case spec.BadValue:
		return Tf("%s takes %s, not %q", ae.Arg, typeWant(ae.Type, ae.Options), ae.Value)
	case spec.Unquoted:
		return T("A quote is not closed")
	}
	return err.Error()
}

// typeWant describes what an argument of type t expects.
func typeWant(t spec.Type, options []string) string {
	switch t {
	case spec.String:
		return T("one line")
	case spec.Integer:
		return T("a whole number")
	case spec.Number:
		return T("a number")
	case spec.Boolean:
		return T("true or false")
	case spec.Select:
		return Tf("one of %s", strings.Join(options, ", "))
	case spec.File:
		return T("a file path")
	case spec.Files:
		return T("file paths")
	case spec.Branch:
		return T("a git branch")
	case spec.Agent:
		return T("an agent target")
	case spec.List:
		return T("a list of items")
	}
	return string(t)
}

// metaPromptRunningBar renders an inline progress bar above the composer while
// a meta prompt is executing, showing live mako.status(...) updates and a
// Cancel button (Esc). Reactive.
func (m *model) metaPromptRunningBar(state *chatState) ggui.Widget {
	return ggui.Reactive(func() ggui.Widget {
		if !signal.Get(state.metaPrompts.running) {
			return widget.EmptyBox()
		}
		status := signal.Get(state.metaPrompts.statusText)
		if status == "" {
			status = T("Running meta prompt…")
		}
		row := widget.Row(
			ui.Spinner().Size(13),
			widget.Expanded(widget.Text(status).Size(12.5).Color(skin.Fg).NoWrap().Ellipsis()),
			muted(widget.Text("Esc").Size(11).Font(ggui.DefaultMonoFont()).NoWrap()),
			ui.Button(T("Cancel"), func(ggui.UI) { m.cancelMetaPrompt(state) }).Ghost().Pad(3, 8).Radius(6).Name(T("Cancel meta prompt")),
		).Gap(8).Align(widget.AlignCenter)
		return widget.Box(widget.Box(row).Fill(skin.Surface1).Border(1, skin.BorderAccent).Radius(10).Pad(6, 10)).Pad(0, 0, 6, 0)
	})
}

// metaPromptHint renders the interactive argument pill bar, active argument
// description, and validation errors when editing a //name call with arguments.
// Reactive.
func (m *model) metaPromptHint(id string, state *chatState) ggui.Widget {
	draft := signal.Get(state.draft)
	call, ok := spec.ParseCall(draft)
	if !ok || !strings.ContainsAny(draft, " \t\n") {
		return nil
	}
	s, _ := sessionIn(m.sessions.list(), id)
	entries := signal.Get(state.metaPrompts.entries)
	i := slices.IndexFunc(entries, func(e metaPromptEntry) bool {
		return e.mp != nil && e.mp.Name == call.Name && e.mp.For(s.GetAgent(), s.GetProfile())
	})
	if i < 0 {
		return nil
	}
	entry := entries[i]
	mp := entry.mp
	an := analyzeMetaPromptCall(mp, draft, call)

	headerParts := []ggui.Widget{
		widget.Text("//" + mp.Name).Size(13).Weight(ggui.WeightSemibold).NoWrap(),
		menuBadgeWidget(metaPromptScopeBadge(entry.scope)),
	}
	if mp.Mode == spec.ModeWorkflow {
		headerParts = append(headerParts, menuBadgeWidget(menuBadge{label: T("workflow"), color: skin.AccentBright}))
	}
	if len(mp.Args) == 0 {
		headerParts = append(headerParts, widget.Expanded(widget.Text(T("no arguments")).Size(12).Color(skin.ExtraMuted).NoWrap().Ellipsis()))
	} else {
		var pills []ggui.Widget
		for idx := range mp.Args {
			a := &mp.Args[idx]
			val, isBound := an.bound[a.Name]
			isActive := an.active != nil && an.active.Name == a.Name
			pills = append(pills, metaPromptArgPill(a, val, isBound, isActive))
		}
		headerParts = append(headerParts, widget.Expanded(widget.Wrap(pills...).Gap(4).RunGap(4)))
	}
	lines := []ggui.Widget{widget.Row(headerParts...).Gap(8).Align(widget.AlignCenter)}

	why := ""
	if f := signal.Get(state.metaPrompts.failed); f.draft == draft {
		why = f.why
	} else if entry.parseError != "" {
		why = entry.parseError
	} else if _, err := mp.BindArgs(call.Args); err != nil && strings.TrimSpace(call.Args) != "" {
		why = metaPromptError(err)
	}
	switch {
	case signal.Get(state.metaPrompts.running):
		// Live progress + Cancel button are shown in metaPromptRunningBar.
	case why != "":
		lines = append(lines, widget.Text(why).Size(12).Color(uitheme.Destructive))
	case an.active != nil && an.active.Description != "":
		lines = append(lines, muted(widget.Text(an.active.Name+": "+an.active.Description).Size(12)))
	case mp.Description != "":
		lines = append(lines, muted(widget.Text(mp.Description).Size(12)))
	}
	return widget.Box(widget.Column(lines...).Gap(4).Stretch()).Pad(6, 10)
}

func metaPromptArgPill(a *spec.Arg, boundVal string, isBound, isActive bool) ggui.Widget {
	kind := string(a.Type)
	if a.Type.HasOptions() && len(a.Options) > 0 {
		kind = strings.Join(a.Options, "|")
	}
	if a.Rest {
		kind += "…"
	}
	var label string
	switch {
	case isBound:
		label = a.Name + "=" + boundVal
	case a.Required:
		label = "<" + a.Name + ": " + kind + ">"
	case a.Default != nil:
		label = "[" + a.Name + "=" + *a.Default + "]"
	default:
		label = "[" + a.Name + ": " + kind + "]"
	}

	var fill, border, fg color.Color
	switch {
	case isActive:
		fill, border, fg = skin.SidebarSel, skin.BorderAccent, skin.AccentBright
	case isBound:
		fill, border, fg = skin.Surface2, skin.Border, skin.Fg
	default:
		fill, border, fg = skin.Surface0, skin.Border, skin.ExtraMuted
	}
	return widget.Box(widget.Text(label).Size(11.5).Font(ggui.DefaultMonoFont()).Color(fg).NoWrap()).
		Pad(2, 6).Radius(5).Fill(fill).Border(1, border)
}

// pickMigrationAgent chooses the best available non-shell agent on the local
// node that supports the built-in //migrate meta prompt. Returns "" when no
// compatible agent is enabled.
func (m *model) pickMigrationAgent() string {
	targets := sessionAgentTargets(nodeTargets(m.sessions.peekNodes(), m.sessions.selfID(), m.sessions.peekAgents()))
	if len(targets) == 0 {
		return ""
	}
	migrateMP := spec.BuiltinMetaPrompt(spec.MigrateName)
	allowed := func(target string) bool {
		if migrateMP == nil {
			return true
		}
		ag, prof := agentspec.SplitTarget(target)
		return migrateMP.For(ag, prof)
	}
	for _, pref := range []string{signal.Peek(m.Prefs).DefaultAgent, m.sessions.lastLaunchedAgent()} {
		if pref != "" && slices.Contains(targets, pref) && allowed(pref) {
			return pref
		}
	}
	for _, target := range targets {
		if allowed(target) {
			return target
		}
	}
	return ""
}

// startMigrationWithAgent opens a new agent session on the local node, switches
// to workspace Chat view, and executes the built-in //migrate source with
// kind=<kind> target=<target>. Passing the built-in source directly bypasses
// project-level .mako/meta-prompts/migrate.md overrides and repotrust prompts.
func (m *model) startMigrationWithAgent(kind, target string) {
	if m == nil {
		return
	}
	agentTarget := m.pickMigrationAgent()
	if agentTarget == "" {
		targets := sessionAgentTargets(nodeTargets(m.sessions.peekNodes(), m.sessions.selfID(), m.sessions.peekAgents()))
		if len(targets) > 0 {
			m.toast(ui.Toast(T("No compatible agent available"), T("Enable an agent supported by //migrate in Settings ▸ Agents before running migration.")).Destructive())
		} else {
			m.toast(ui.Toast(T("No agent available"), T("Configure an agent in Settings ▸ Agents before running migration.")).Destructive())
		}
		return
	}
	if m.link == nil || !m.link.isLinked() {
		m.toast(ui.Toast(T("Could not start migration"), T("Daemon link is unavailable")).Destructive())
		return
	}
	src := spec.BuiltinSource(spec.MigrateName)
	if len(src) == 0 {
		m.toast(ui.Toast(T("Could not start migration"), T("Built-in migration meta prompt is unavailable.")).Destructive())
		return
	}
	project := strings.TrimSpace(signal.Peek(m.Prefs).DefaultProject)
	if project == "" {
		if dirs := signal.Peek(m.settings.ProjectDirs); len(dirs) > 0 {
			project = dirs[0]
		}
	}
	args := "kind=" + formatArgWord(kind)
	if target != "" {
		args += " target=" + formatArgWord(target)
	}
	req := &protocol.RunMetaPrompt{
		Name:   spec.MigrateName,
		Source: src,
		Args:   args,
	}
	fetch(m, 15*time.Second, func(ctx context.Context, c *client.Client) (*protocol.MetaPromptEvent, error) {
		return c.RunMetaPrompt(ctx, req, nil)
	}, func(ev *protocol.MetaPromptEvent, err error) {
		if err != nil {
			m.toast(ui.Toast(T("Could not start migration"), err.Error()).Destructive())
			return
		}
		if ev.GetUntrustedFile() != nil {
			m.toast(ui.Toast(T("Could not start migration"), T("Built-in migration meta prompt was unexpectedly blocked by repository trust.")).Destructive())
			return
		}
		prompt := strings.TrimSpace(ev.GetOutput())
		if prompt == "" {
			m.toast(ui.Toast(T("Could not start migration"), T("Migration prompt expanded to empty output.")).Destructive())
			return
		}
		if !strings.HasPrefix(prompt, "/") {
			prompt = metaPromptMark(spec.MigrateName) + "\n" + prompt
		}
		signal.Set(m.settings.Page, "workspace")
		m.startSession("", newSession{
			NodeID:  m.sessions.selfID(),
			Agent:   agentTarget,
			Project: project,
			Prompt:  prompt,
		})
	})
}
