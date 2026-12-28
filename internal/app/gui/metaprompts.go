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

// metaPromptList is a daemon's answer to ListMetaPrompts.
type metaPromptList struct {
	entries []metaPromptEntry
	readErr string // why a folder of them could not be read, "" when each was
}

func metaPromptListOf(res *protocol.MetaPrompts) metaPromptList {
	list := metaPromptList{entries: make([]metaPromptEntry, len(res.GetItems())), readErr: res.GetReadError()}
	for i, info := range res.GetItems() {
		list.entries[i] = metaPromptFromInfo(info)
	}
	return list
}

type fileCandidate struct {
	name  string
	isDir bool
}

// metaPromptMenu holds per-session daemon-cached meta prompts, domain
// completion caches (branches and project files), and live execution state.
type metaPromptMenu struct {
	entries      *ggui.StateValue[[]metaPromptEntry]
	readErr      string // metaPromptList's, of entries
	loaded       bool
	read         time.Time // when entries were, not when last asked for
	cacheKey     string    // nodeID + "\x00" + sessionID + "\x00" + projectDir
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
	// trust is where a run that waits for its file to be trusted asks, nil
	// when none does. UI goroutine only.
	trust *ggui.StateValue[repoTrustAsk]
	// holds is set too while a run is active, nil for nothing: a new
	// session's tab starts no other meanwhile, and a change to it stops the
	// run (launchState.formChanged).
	holds *ggui.StateValue[bool]
}

type metaPromptFailure struct{ draft, why string }

// metaPromptCaller is a composer whose draft calls meta prompts: a session's
// chat's, or a new session's tab's, whose session has not started yet.
type metaPromptCaller struct {
	id    string // the session's, "" before it starts
	menu  *metaPromptMenu
	draft ggui.Binding[string]
	// info is the session the prompt goes to: before it starts, where and
	// with which agent it will. Reactive.
	info func() *protocol.SessionInfo
	// targets are the agents the prompt goes to, none for a shell. Reactive.
	targets func() []string
	// alive reports whether what a call makes is still wanted, asked once
	// its answer is there.
	alive  func() bool
	model  func() string
	submit func()                  // sends the draft
	clear  func()                  // empties the composer
	fail   func(draft, why string) // says why draft was not sent
}

// peek is info without subscribing.
func (c metaPromptCaller) peek() *protocol.SessionInfo { return signal.Untrack(c.info) }

// peekTargets is targets without subscribing.
func (c metaPromptCaller) peekTargets() []string { return signal.Untrack(c.targets) }

// refusedBy is the first of targets mp is not for.
func refusedBy(mp *spec.MetaPrompt, targets []string) (string, bool) {
	for _, target := range targets {
		if agent, profile := agentspec.SplitTarget(target); !mp.For(agent, profile) {
			return target, true
		}
	}
	return "", false
}

// offeredTo reports whether mp is for each of targets, of which there is one.
func offeredTo(mp *spec.MetaPrompt, targets []string) bool {
	_, refused := refusedBy(mp, targets)
	return len(targets) > 0 && !refused
}

// chatMetaPrompts is session id's composer, as a caller of meta prompts.
func (m *model) chatMetaPrompts(id string, state *chatState) metaPromptCaller {
	info := func() *protocol.SessionInfo {
		s, _ := sessionIn(m.sessions.list(), id)
		return s
	}
	return metaPromptCaller{
		id: id, menu: state.metaPrompts, draft: state.draft, info: info,
		targets: func() []string {
			s := info()
			return []string{agentspec.Target(s.GetAgent(), s.GetProfile())}
		},
		alive:  func() bool { return true }, // a run outlasts its chat's tab
		model:  func() string { return signal.Peek(state.result).Chat.GetUsage().GetModel() },
		submit: func() { m.sendComposer(id) },
		clear: func() {
			m.composerCleared(state)
			m.setComposerDraft(id, "")
		},
		fail: func(draft, why string) { signal.Set(state.metaPrompts.failed, metaPromptFailure{draft, why}) },
	}
}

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
	metaPromptsWithin = 10 * time.Second
)

func (m *model) invalidateSessionMetaPrompts() {
	m.sessions.forEachChat(func(state *chatState) {
		if state != nil && state.metaPrompts != nil {
			state.metaPrompts.invalidate()
		}
	})
	for _, l := range m.sessions.launches {
		l.Prompts.invalidate()
	}
}

// invalidate has the meta prompts read again when next asked for.
func (menu *metaPromptMenu) invalidate() {
	menu.read = time.Time{}
	menu.loaded = false
	menu.gen++
}

// setList takes list as what there is to call now.
func (menu *metaPromptMenu) setList(list metaPromptList) {
	menu.loaded = true
	menu.read = time.Now()
	menu.loads++
	menu.readErr = list.readErr
	signal.Set(menu.entries, list.entries)
}

// setRunning notes whether a run is active.
func (menu *metaPromptMenu) setRunning(on bool) {
	signal.Set(menu.running, on)
	signal.Set(menu.statusText, "")
	if menu.holds != nil {
		signal.Set(menu.holds, on)
	}
}

func (m *model) metaPromptCacheKey(id string, s *protocol.SessionInfo) (nodeID, projectDir, key string) {
	nodeID = m.remoteID(s.GetNodeId())
	projectDir = s.GetProject()
	key = nodeID + "\x00" + id + "\x00" + projectDir
	return nodeID, projectDir, key
}

// readMetaPrompts fetches the resolved meta prompts for by from the daemon,
// scoped to its node_id, session_id, and project_dir.
func (m *model) readMetaPrompts(by metaPromptCaller, force bool) {
	menu := by.menu
	if m == nil || m.link == nil || !m.link.isLinked() {
		return
	}
	s := by.peek()
	nodeID, projectDir, key := m.metaPromptCacheKey(by.id, s)
	if menu.cacheKey != key {
		// What was read is another folder's or node's.
		menu.cacheKey, menu.loaded, menu.read = key, false, time.Time{}
		signal.Set(menu.entries, nil)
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
	reqGen := menu.gen
	req := &protocol.ListMetaPrompts{
		NodeId:     nodeID,
		SessionId:  by.id,
		ProjectDir: projectDir,
	}
	post := m.post
	run := func() (metaPromptList, error) {
		ctx, cancel := context.WithTimeout(context.Background(), metaPromptsWithin)
		defer cancel()
		c, err := m.link.client(ctx)
		if err != nil {
			return metaPromptList{}, err
		}
		res, err := c.ListMetaPrompts(ctx, req)
		if err != nil {
			return metaPromptList{}, err
		}
		return metaPromptListOf(res), nil
	}
	apply := func(list metaPromptList, err error) {
		menu.loading = false
		rerun := menu.pendingForce || menu.gen != reqGen
		menu.pendingForce = false
		if rerun {
			if by.alive() {
				m.readMetaPrompts(by, true)
			}
			return
		}
		if err == nil {
			menu.setList(list)
		}
	}
	if post == nil {
		apply(run())
		return
	}
	go func() {
		list, err := run()
		post(func() { apply(list, err) })
	}()
}

// readMetaPromptBranches caches Git branches for by's project via the
// daemon's GitStatus RPC for branch-typed argument completion.
func (m *model) readMetaPromptBranches(by metaPromptCaller) {
	menu := by.menu
	if m == nil || m.link == nil || !m.link.isLinked() {
		return
	}
	s := by.peek()
	projectDir := s.GetProject()
	nodeID := m.remoteID(s.GetNodeId())
	key := nodeID + "\x00" + projectDir
	if menu.branchKey != key {
		menu.branchKey = key
		menu.branchRead = time.Time{}
		menu.branchLoading = false
		signal.Set(menu.branches, nil)
	}
	if projectDir == "" || menu.branchLoading || time.Since(menu.branchRead) < metaBranchesStale {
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
func (m *model) readMetaPromptFiles(by metaPromptCaller, relDir string) {
	menu := by.menu
	if m == nil || m.link == nil || !m.link.isLinked() {
		return
	}
	s := by.peek()
	projectDir := s.GetProject()
	nodeID := m.remoteID(s.GetNodeId())
	rootKey := nodeID + "\x00" + projectDir
	if menu.filesKey != rootKey {
		menu.filesKey = rootKey
		menu.filesRead = map[string]time.Time{}
		menu.filesLoading = map[string]bool{}
		signal.Set(menu.files, nil)
	}
	relDir = cleanRelDir(relDir)
	if projectDir == "" || relDir == ".." || strings.HasPrefix(relDir, "../") {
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

// followMetaPrompts reads what by's draft lists as it is written: the meta
// prompts, and what the argument at its end completes to.
func (m *model) followMetaPrompts(by metaPromptCaller) {
	signal.Watch(by.draft, func(string) { m.primeMetaPrompts(by) })
	signal.Watch(by.menu.entries, func([]metaPromptEntry) {
		if draft := signal.Peek(by.draft); strings.HasPrefix(draft, "//") {
			m.primeMetaPromptCompletions(by, draft)
		}
	})
}

// primeMetaPrompts reads what by's draft lists, if it calls a meta prompt.
func (m *model) primeMetaPrompts(by metaPromptCaller) {
	draft := signal.Peek(by.draft)
	if _, ok := spec.ParseDraft(draft); ok && len(by.peekTargets()) > 0 {
		m.readMetaPrompts(by, false)
		m.primeMetaPromptCompletions(by, draft)
	}
}

// primeMetaPromptCompletions triggers any needed async daemon fetches when the
// composer draft is editing a branch, file, or files argument.
func (m *model) primeMetaPromptCompletions(by metaPromptCaller, draft string) {
	if !strings.ContainsAny(draft, " \t\n") {
		return
	}
	call, ok := spec.ParseDraft(draft)
	if !ok || call.Name == "" {
		return
	}
	entries, targets := signal.Peek(by.menu.entries), by.peekTargets()
	idx := slices.IndexFunc(entries, func(e metaPromptEntry) bool {
		return e.mp != nil && e.mp.Name == call.Name && offeredTo(e.mp, targets)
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
		m.readMetaPromptBranches(by)
	case spec.File:
		relDir, _ := splitRelPathQuery(an.typedVal)
		m.readMetaPromptFiles(by, relDir)
	case spec.Files:
		_, curTok := splitMultiArgToken(an.typedVal)
		relDir, _ := splitRelPathQuery(curTok)
		m.readMetaPromptFiles(by, relDir)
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
func (m *model) metaPromptItems(by metaPromptCaller, draft string) []menuItem {
	call, _ := spec.ParseDraft(draft)
	var ours []metaPromptEntry
	targets := by.targets()
	for _, e := range signal.Get(by.menu.entries) {
		if e.mp != nil && offeredTo(e.mp, targets) {
			ours = append(ours, e)
		}
	}
	if strings.ContainsAny(draft, " \t\n") {
		idx := slices.IndexFunc(ours, func(e metaPromptEntry) bool { return e.mp.Name == call.Name })
		if idx < 0 {
			return nil
		}
		return m.metaPromptArgItems(by, ours[idx].mp, draft, call)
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
			take:        func() { takeMetaPrompt(by, mp) },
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
func takeMetaPrompt(by metaPromptCaller, mp *spec.MetaPrompt) {
	if slices.ContainsFunc(mp.Args, func(a spec.Arg) bool { return a.Required }) {
		signal.Set(by.draft, "//"+mp.Name+" ")
		return
	}
	signal.Set(by.draft, "//"+mp.Name)
	by.submit()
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

func (m *model) metaPromptArgItems(by metaPromptCaller, mp *spec.MetaPrompt, draft string, call spec.Call) []menuItem {
	if len(mp.Args) == 0 {
		return nil
	}
	an := analyzeMetaPromptCall(mp, draft, call)
	if an.inRest && (an.active == nil || !an.active.Type.IsMulti()) {
		return nil
	}
	_, bindErr := mp.BindArgs(call.Args)
	callValid := bindErr == nil

	s := by.info()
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
					take:        func() { signal.Set(by.draft, nextDraft) },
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
					take:        func() { signal.Set(by.draft, nextDraft) },
				})
			}

		case spec.Branch:
			branches := signal.Get(by.menu.branches)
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
					take:        func() { signal.Set(by.draft, nextDraft) },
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
			filesByDir := signal.Get(by.menu.files)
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
					take:        func() { signal.Set(by.draft, nextDraft) },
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
					take:        func() { signal.Set(by.draft, nextDraft) },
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
	menu.setRunning(true)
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
	menu.setRunning(false)
	return true
}

// cancel cancels an in-flight RunMetaPrompt execution, or takes back the
// question it waits for, reporting whether there was either.
func (menu *metaPromptMenu) cancel() bool {
	asked := menu.withdrawTrust()
	if !signal.Peek(menu.running) && menu.runCancel == nil {
		return asked
	}
	menu.runGen++
	if menu.runCancel != nil {
		cancel := menu.runCancel
		menu.runCancel = nil
		cancel()
	}
	menu.setRunning(false)
	return true
}

// withdrawTrust closes the trust dialog if it asks for this menu's run,
// reporting whether it did. An answer under way is not taken back: the dialog
// goes once it is there, whatever it is, and nothing runs.
func (menu *metaPromptMenu) withdrawTrust() bool {
	trust := menu.trust
	menu.trust = nil
	if trust == nil {
		return false
	}
	ask := signal.Peek(trust)
	if ask.For != menu {
		return false
	}
	if ask.Busy {
		ask.Withdrawn, ask.OnTrusted = true, nil
		signal.Set(trust, ask)
		return false
	}
	signal.Set(trust, repoTrustAsk{})
	return true
}

// claimsEscape reports whether ev is the Escape that cancels a run, for a
// field that would otherwise give it away.
func (menu *metaPromptMenu) claimsEscape(ev ggui.KeyEvent) bool {
	return ev.Key == ggui.KeyEscape && plainKey(ev) && signal.Peek(menu.running)
}

// escape cancels a run at Escape, reporting whether ev did.
func (menu *metaPromptMenu) escape(ev ggui.KeyEvent) bool {
	return ev.Key == ggui.KeyEscape && plainKey(ev) && menu.cancel()
}

// expandDraft checks whether draft calls a meta prompt (//name ...) and, if so,
// executes it by name on the daemon via RunMetaPrompt (preserving 3-tier
// project > user > builtin resolution and repotrust gating). Unknown names are
// sent literally as normal messages. Before a session starts, a name that
// could not be looked up starts none: by fails with why instead.
func (m *model) expandDraft(by metaPromptCaller, draft string, send func(string)) {
	call, ok := spec.ParseCall(draft)
	if !ok || !spec.ValidName(call.Name) {
		send(draft)
		return
	}
	menu := by.menu
	if signal.Peek(menu.running) {
		return // already running
	}
	fail := func(why string) { by.fail(draft, why) }
	s := by.peek()
	linked := m.link != nil && m.link.isLinked()
	nodeID, projectDir, cacheKey := m.metaPromptCacheKey(by.id, s)
	find := func(entries []metaPromptEntry) int {
		return slices.IndexFunc(entries, func(e metaPromptEntry) bool {
			return e.mp != nil && e.mp.Name == call.Name
		})
	}
	// wrong is why entry can't be called as draft does, "" when it can.
	wrong := func(entry metaPromptEntry) string {
		if target, refused := refusedBy(entry.mp, by.peekTargets()); refused {
			return Tf("//%s is not for %s", entry.mp.Name, target)
		}
		if entry.parseError != "" {
			return entry.parseError
		}
		if _, err := entry.mp.BindArgs(call.Args); err != nil {
			return metaPromptError(err)
		}
		return ""
	}

	// Entries read for another folder or node say nothing of this one, nor do
	// those read a while ago: the daemon runs what the file says by now.
	cached := !linked || menu.cacheKey == cacheKey
	fresh := cached && menu.loaded && time.Since(menu.read) < metaPromptsStale
	entries := signal.Peek(menu.entries)
	idx := find(entries)
	known := cached && idx >= 0
	if known && (fresh || !linked) {
		entry := entries[idx]
		if why := wrong(entry); why != "" {
			fail(why)
			return
		}
		// Offline fallback for pure unit tests without a daemon link.
		if !linked {
			if !entry.mp.HasScripts() && entry.mp.Body != "" {
				out, err := entry.mp.ExpandPlain(call.Args, m.metaPromptBuiltins(by))
				if err != nil {
					fail(metaPromptError(err))
					return
				}
				m.completeMetaPromptRun(by, draft, call.Name, string(entry.mp.Mode), out, nil, send)
				return
			}
			fail(T("Daemon link is unavailable"))
			return
		}
		m.runMetaPromptOnDaemon(by, draft, call, send)
		return
	}

	// Not in cached entries: if cache is fresh and loaded, or daemon isn't
	// linked, treat as a literal user message (e.g. "//nothing here").
	if !linked {
		if by.id == "" {
			fail(T("Daemon link is unavailable"))
			return
		}
		send(draft)
		return
	}
	if fresh && menu.readErr == "" {
		send(draft)
		return
	}

	// Cache hasn't loaded yet (or is stale): resolve via daemon ListMetaPrompts
	// first so freshly created files or programmatic sendComposer calls work
	// while unknown //names still pass through literally.
	ctx, myGen := menu.beginRun()

	post := m.post
	listReq := &protocol.ListMetaPrompts{
		NodeId:     nodeID,
		SessionId:  by.id,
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
		var res *protocol.MetaPrompts
		within, cancel := context.WithTimeout(ctx, metaPromptsWithin)
		defer cancel()
		c, err := m.link.client(within)
		if err == nil {
			res, err = c.ListMetaPrompts(within, listReq)
		}
		if err != nil {
			dispatch(func() {
				if !menu.finishRun(myGen) || errors.Is(err, context.Canceled) || !by.alive() {
					return
				}
				// A daemon too old for meta prompts, or an SSH host without
				// one, has none to call.
				if (by.id == "" || known) && !protocol.HasCode(err, protocol.CodeUnsupported) {
					fail(metaPromptError(err))
					return
				}
				send(draft)
			})
			return
		}
		list := metaPromptListOf(res)
		dispatch(func() {
			if !menu.finishRun(myGen) || !by.alive() {
				return
			}
			menu.cacheKey = cacheKey
			menu.gen++ // a read still under way was asked for earlier
			menu.setList(list)

			found := find(list.entries)
			if found < 0 {
				// It may be in the folder that could not be read.
				if by.id == "" && list.readErr != "" {
					fail(Tf("Could not read the meta prompts: %s", list.readErr))
					return
				}
				send(draft)
				return
			}
			if why := wrong(list.entries[found]); why != "" {
				fail(why)
				return
			}
			m.runMetaPromptOnDaemon(by, draft, call, send)
		})
	}()
}

// runMetaPromptOnDaemon executes call by name on the daemon (leaving Source
// empty so the daemon performs 3-tier project > user > builtin resolution and
// repotrust verification), streaming status updates until completion or cancel.
func (m *model) runMetaPromptOnDaemon(by metaPromptCaller, draft string, call spec.Call, send func(string)) {
	menu := by.menu
	fail := func(why string) { by.fail(draft, why) }
	s := by.peek()
	conn := m.sessions.peekConn()
	if by.id == "" {
		if why := m.noFirstMetaPrompt(s.GetNodeId()); why != "" {
			fail(why)
			return
		}
	}
	nodeID := cmp.Or(m.remoteID(s.GetNodeId()), conn.Self.GetId())
	req := &protocol.RunMetaPrompt{
		NodeId:     m.remoteID(s.GetNodeId()),
		SessionId:  by.id,
		ProjectDir: s.GetProject(),
		Name:       call.Name,
		Args:       call.Args,
		Builtins:   m.metaPromptBuiltins(by),
		// The tab of a new session is the one caller without a session.
		FirstPrompt: by.id == "",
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
			if !menu.finishRun(myGen) || !by.alive() {
				return // cancelled, superseded or no longer wanted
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
				if !m.askMetaPromptTrust(menu, trustNode, call.Name, tf, func() {
					if by.alive() {
						m.runMetaPromptOnDaemon(by, draft, call, send)
					}
				}) {
					fail(T("Finish the active repository trust request before running this meta prompt."))
				}
				return
			}
			m.completeMetaPromptRun(by, draft, call.Name, res.GetMode(), res.GetOutput(), res.GetSpawned(), send)
		})
	}()
}

// noFirstMetaPrompt is why node can't make a new session's first prompt from a
// meta prompt, "" when it can. A daemon too old to be told what the prompt is
// for, this window's or node's, would leave its branch and repository empty
// and start its agents under no session.
func (m *model) noFirstMetaPrompt(node string) string {
	self := m.sessions.peekConn().Self
	if self == nil {
		return T("Daemon link is unavailable")
	}
	on, _ := nodeIn(m.sessions.peekNodes(), node)
	for _, n := range []*protocol.Node{self, on} {
		if rev := n.GetRevision(); rev > 0 && rev < protocol.RevisionFirstMetaPrompt {
			return Tf("Update Mako on %s to start a session with a meta prompt.", n.GetName())
		}
	}
	return ""
}

// completeMetaPromptRun attaches spawned child sessions and handles the
// completion branch for prompt vs workflow modes.
func (m *model) completeMetaPromptRun(by metaPromptCaller, draft, name, mode, out string, spawned []*protocol.SessionInfo, send func(string)) {
	for _, info := range spawned {
		m.noteRepoHooks(info)
		m.noteOpenedSession(info)
		m.sessions.appendIfMissing(info)
	}
	if mode == string(spec.ModeWorkflow) {
		// Workflow meta prompts orchestrate via mako.* without sending an empty
		// chat user turn. Clear the composer draft and surface completion
		// feedback as a toast notice.
		if signal.Peek(by.draft) == draft {
			by.clear()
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
			if signal.Peek(by.draft) == draft {
				by.clear()
			}
			m.toast(ui.Toast(Tf("//%s completed", name), Tf("Started %d session(s).", len(spawned))))
			return
		}
		msg := T("Meta prompt produced empty output; nothing was sent.")
		by.fail(draft, msg)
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
// Cancelling menu's run closes it.
func (m *model) askMetaPromptTrust(menu *metaPromptMenu, node, name string, tf *protocol.TrustedFile, onTrusted func()) bool {
	if tf == nil {
		return false
	}
	if signal.Peek(m.overlays.RepoTrust).Busy {
		m.toast(ui.Toast(T("Trust dialog busy"), T("Finish the active repository trust request before running this meta prompt.")).Destructive())
		return false
	}
	menu.trust = m.overlays.RepoTrust
	signal.Set(m.overlays.RepoTrust, repoTrustAsk{
		For:         menu,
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

// metaPromptBuiltins returns the built-in variables' values for by. Before
// its session starts, the branch and the repository are left out for the
// daemon to read from the folder, but for a new worktree's branch.
func (m *model) metaPromptBuiltins(by metaPromptCaller) map[string]string {
	s := by.peek()
	values := map[string]string{
		"agent":   s.GetAgent(),
		"profile": s.GetProfile(),
		"model":   by.model(),
		"project": s.GetProject(),
		"date":    time.Now().Format(time.DateOnly),
	}
	if by.id != "" {
		values["branch"], values["repo"] = s.GetBranch(), s.GetRemote()
	} else if wt := s.GetWorktree(); wt != nil {
		values["branch"] = wt.GetBranch()
	}
	return values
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
func metaPromptRunningBar(menu *metaPromptMenu) ggui.Widget {
	return ggui.Reactive(func() ggui.Widget {
		if !signal.Get(menu.running) {
			return widget.EmptyBox()
		}
		status := signal.Get(menu.statusText)
		if status == "" {
			status = T("Running meta prompt…")
		}
		row := widget.Row(
			ui.Spinner().Size(13),
			widget.Expanded(widget.Text(status).Size(12.5).Color(skin.Fg).NoWrap().Ellipsis()),
			muted(widget.Text("Esc").Size(11).Font(ggui.DefaultMonoFont()).NoWrap()),
			ui.Button(T("Cancel"), func(ggui.UI) { menu.cancel() }).Ghost().Pad(3, 8).Radius(6).Name(T("Cancel meta prompt")),
		).Gap(8).Align(widget.AlignCenter)
		return widget.Box(widget.Box(row).Fill(skin.Surface1).Border(1, skin.BorderAccent).Radius(10).Pad(6, 10)).Pad(0, 0, 6, 0)
	})
}

// metaPromptHint renders the interactive argument pill bar, active argument
// description, and validation errors when editing a //name call with arguments.
// Reactive.
func (m *model) metaPromptHint(by metaPromptCaller) ggui.Widget {
	draft := signal.Get(by.draft)
	call, ok := spec.ParseCall(draft)
	if !ok || !strings.ContainsAny(draft, " \t\n") {
		return nil
	}
	entries, targets := signal.Get(by.menu.entries), by.targets()
	i := slices.IndexFunc(entries, func(e metaPromptEntry) bool {
		return e.mp != nil && e.mp.Name == call.Name && offeredTo(e.mp, targets)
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
	if f := signal.Get(by.menu.failed); f.draft == draft {
		why = f.why
	} else if entry.parseError != "" {
		why = entry.parseError
	} else if _, err := mp.BindArgs(call.Args); err != nil && strings.TrimSpace(call.Args) != "" {
		why = metaPromptError(err)
	}
	switch {
	case signal.Get(by.menu.running):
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
