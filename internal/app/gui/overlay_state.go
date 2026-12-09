package gui

import (
	"strconv"
	"strings"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// overlayState owns the UI-goroutine-only transient dialogs, modals, in-tab
// find bar, project search modal, draft review drawer, and in-memory approval /
// inbox input drafts.
//
// Thread ownership: every field and method on overlayState MUST be accessed on
// the UI goroutine only. Async actions capture what they need before launching
// and hand results back through model.post / fetch / ggui.Async.
type overlayState struct {
	// Session action dialogs.
	SwitchAgent     *switchAgentState
	PromoteWorktree *promoteWorktreeState
	RenameOpen      *ggui.StateValue[bool]
	RenameText      *ggui.StateValue[string]
	RenameErr       *ggui.StateValue[string]
	renaming        string // the session RenameOpen names
	GoalOpen        *ggui.StateValue[bool]
	GoalText        *ggui.StateValue[string]
	GoalErr         *ggui.StateValue[string]
	goalSession     string // the session GoalOpen edits

	// In-tab find bar scoped by window owner and tab ID (see find.go).
	FindOpen     *ggui.StateValue[bool]
	FindText     *ggui.StateValue[string]
	FindOwner    *ggui.StateValue[string] // "", spaceID, or paneWindowOwner
	FindTab      *ggui.StateValue[string] // "" falls back to active main tab
	findFocus    ggui.FocusRef            // main window find field focus
	secFindFocus map[string]*ggui.FocusRef
	findStep     func(dir int) // steps the currently mounted findBar (+1 next, -1 prev)
	findStepGen  uint64

	// Project-wide search modal (see search.go).
	SearchQuery *ggui.StateValue[string]
	SearchOpen  *ggui.StateValue[bool]
	Search      *ggui.StateValue[searchView]
	searchFocus ggui.FocusRef

	// Diff draft review drawer and git/confirmation/trust modals.
	DraftReview     *ggui.StateValue[[]draftReviewComment]
	DraftReviewOpen *ggui.StateValue[bool]
	draftReviewSeq  int
	Rewind          *rewindDialogState
	Branch          *branchDialogState
	RepoPick        *ggui.StateValue[repoPick]
	Confirmation    *ggui.StateValue[confirmation]
	RepoTrust       *ggui.StateValue[repoTrustAsk]

	// Persistent in-memory drafts for Needs You inbox and secret approvals.
	inboxDeny    map[string]*ggui.StateValue[string]
	inboxReply   map[string]*ggui.StateValue[string]
	secretDrafts map[string]*secretDraft
}

func newOverlayState() *overlayState {
	return &overlayState{
		SwitchAgent:     newSwitchAgentState(),
		PromoteWorktree: newPromoteWorktreeState(),
		RenameOpen:      ggui.State(false),
		RenameText:      ggui.State(""),
		RenameErr:       ggui.State(""),
		GoalOpen:        ggui.State(false),
		GoalText:        ggui.State(""),
		GoalErr:         ggui.State(""),
		FindOpen:        ggui.State(false),
		FindText:        ggui.State(""),
		FindOwner:       ggui.State(""),
		FindTab:         ggui.State(""),
		SearchQuery:     ggui.State(""),
		SearchOpen:      ggui.State(false),
		Search:          ggui.State(searchView{}).WithEqual(deepEqual),
		DraftReview:     ggui.State([]draftReviewComment(nil)),
		DraftReviewOpen: ggui.State(false),
		Rewind:          newRewindDialogState(),
		Branch:          newBranchDialogState(),
		RepoPick:        ggui.State(repoPick{}),
		// Confirmation holds action closures that never compare equal.
		Confirmation: ggui.State(confirmation{}).WithEqual(func(a, b confirmation) bool { return false }),
		RepoTrust:    ggui.State(repoTrustAsk{}),
		inboxDeny:    map[string]*ggui.StateValue[string]{},
		inboxReply:   map[string]*ggui.StateValue[string]{},
		secretDrafts: map[string]*secretDraft{},
	}
}

// Rename & goal dialogs ------------------------------------------------------

func (o *overlayState) openRename(id, currentName string) {
	o.renaming = id
	o.RenameText.Set(currentName)
	o.RenameErr.Set("")
	o.RenameOpen.Set(true)
}

func (o *overlayState) renameTarget() string { return o.renaming }

func (o *overlayState) closeRename() { o.RenameOpen.Set(false) }

func (o *overlayState) openGoal(id, currentText string) {
	o.goalSession = id
	o.GoalText.Set(currentText)
	o.GoalErr.Set("")
	o.GoalOpen.Set(true)
}

func (o *overlayState) goalTarget() string { return o.goalSession }

func (o *overlayState) closeGoal() { o.GoalOpen.Set(false) }

// In-tab find bar ------------------------------------------------------------

func (o *overlayState) openFind(owner, tab string) {
	o.FindOwner.Set(owner)
	o.FindTab.Set(tab)
	o.findFocusFor(owner).Focus()
	o.FindOpen.Set(true)
}

func (o *overlayState) findFocusFor(owner string) *ggui.FocusRef {
	if owner == "" {
		return &o.findFocus
	}
	if o.secFindFocus == nil {
		o.secFindFocus = map[string]*ggui.FocusRef{}
	}
	ref := o.secFindFocus[owner]
	if ref == nil {
		ref = &ggui.FocusRef{}
		o.secFindFocus[owner] = ref
	}
	return ref
}

func (o *overlayState) findActiveFor(owner, id, activeMainTab string) bool {
	if !ggui.Peek(o.FindOpen) || ggui.Peek(o.FindOwner) != owner {
		return false
	}
	target := ggui.Peek(o.FindTab)
	if target == "" && owner == "" {
		target = activeMainTab
	}
	return target == id
}

func (o *overlayState) closeFindIn(owner string) bool {
	if !ggui.Peek(o.FindOpen) || ggui.Peek(o.FindOwner) != owner {
		return false
	}
	o.FindOpen.Set(false)
	return true
}

func (o *overlayState) clearFindForTab(id, activeMainTab string) {
	if id == "" || !ggui.Peek(o.FindOpen) {
		return
	}
	ft := ggui.Peek(o.FindTab)
	fo := ggui.Peek(o.FindOwner)
	if ft == id || (ft == "" && fo == "" && activeMainTab == id) {
		o.FindOpen.Set(false)
		o.FindTab.Set("")
		o.FindOwner.Set("")
		o.findStepGen++
		o.findStep = nil
	}
}

func (o *overlayState) stepFindIn(owner string, dir int) bool {
	if ggui.Peek(o.FindOpen) && ggui.Peek(o.FindOwner) == owner && o.findStep != nil {
		o.findStep(dir)
		return true
	}
	return false
}

// bindFindStep installs step as the active findBar stepper and returns a
// cleanup that clears it only if no newer findBar superseded it.
func (o *overlayState) bindFindStep(step func(int)) func() {
	o.findStepGen++
	gen := o.findStepGen
	o.findStep = step
	return func() {
		if o.findStepGen == gen {
			o.findStep = nil
		}
	}
}

// Project search & draft review ----------------------------------------------

func (o *overlayState) openSearch() {
	o.searchFocus.Focus()
	o.SearchOpen.Set(true)
}

func (o *overlayState) attachSearchField(w ggui.Widget) ggui.Widget {
	return o.searchFocus.Attach(w)
}

func (o *overlayState) closeSearch() { o.SearchOpen.Set(false) }

func (o *overlayState) nextDraftReviewID() string {
	o.draftReviewSeq++
	return "rc-" + strconv.Itoa(o.draftReviewSeq)
}

// Needs You inbox drafts -----------------------------------------------------

func (o *overlayState) inboxDenyState(sessionID, approvalID string) *ggui.StateValue[string] {
	if o.inboxDeny == nil {
		o.inboxDeny = map[string]*ggui.StateValue[string]{}
	}
	k := inboxDenyKey(sessionID, approvalID)
	st, ok := o.inboxDeny[k]
	if !ok {
		st = ggui.State("")
		o.inboxDeny[k] = st
	}
	return st
}

func (o *overlayState) clearInboxDeny(sessionID, approvalID string) {
	if o.inboxDeny == nil {
		return
	}
	k := inboxDenyKey(sessionID, approvalID)
	if st, ok := o.inboxDeny[k]; ok {
		st.Set("")
		delete(o.inboxDeny, k)
	}
}

func (o *overlayState) inboxReplyState(sessionID string) *ggui.StateValue[string] {
	if o.inboxReply == nil {
		o.inboxReply = map[string]*ggui.StateValue[string]{}
	}
	st, ok := o.inboxReply[sessionID]
	if !ok {
		st = ggui.State("")
		o.inboxReply[sessionID] = st
	}
	return st
}

func (o *overlayState) clearInboxReply(sessionID string) {
	if o.inboxReply == nil {
		return
	}
	if st, ok := o.inboxReply[sessionID]; ok {
		st.Set("")
		delete(o.inboxReply, sessionID)
	}
}

func (o *overlayState) pruneInboxDrafts(sessions []*protocol.SessionInfo) {
	if len(o.inboxDeny) == 0 && len(o.inboxReply) == 0 {
		return
	}
	liveSessions := make(map[string]bool, len(sessions))
	liveApprovals := make(map[string]bool)
	for _, s := range sessions {
		if s == nil {
			continue
		}
		liveSessions[s.GetId()] = true
		if a := s.GetApproval(); a != nil {
			liveApprovals[inboxDenyKey(s.GetId(), a.GetId())] = true
		}
	}
	for k := range o.inboxDeny {
		if !liveApprovals[k] {
			delete(o.inboxDeny, k)
		}
	}
	for id := range o.inboxReply {
		if !liveSessions[id] {
			delete(o.inboxReply, id)
		}
	}
}

// Secret approval drafts -----------------------------------------------------

func (o *overlayState) secretDraftOf(id string, a *protocol.Approval) *secretDraft {
	o.pruneSecretDrafts(id, a.GetId())
	k := secretDraftKey(id, a.GetId())
	if d, ok := o.secretDrafts[k]; ok {
		return d
	}
	if o.secretDrafts == nil {
		o.secretDrafts = map[string]*secretDraft{}
	}
	d := &secretDraft{
		text:           ggui.State(""),
		multiline:      ggui.State(false),
		authenticating: ggui.State(false),
		sending:        ggui.State(false),
		err:            ggui.State(""),
	}
	o.secretDrafts[k] = d
	return d
}

func (o *overlayState) pruneSecretDrafts(id, keep string) {
	for k, d := range o.secretDrafts {
		if sid, aid, _ := strings.Cut(k, "\x00"); sid == id && aid != keep {
			d.text.Set("")
			d.err.Set("")
			delete(o.secretDrafts, k)
		}
	}
}

func (o *overlayState) retainSecretDrafts(sessions []*protocol.SessionInfo) {
	if len(o.secretDrafts) == 0 {
		return
	}
	live := make(map[string]bool, len(sessions))
	for _, s := range sessions {
		if a := s.GetApproval(); a != nil && a.GetKind() == protocol.ToolSecret {
			live[secretDraftKey(s.GetId(), a.GetId())] = true
		}
	}
	for k, d := range o.secretDrafts {
		if !live[k] {
			d.text.Set("")
			d.err.Set("")
			delete(o.secretDrafts, k)
		}
	}
}

func (o *overlayState) clearSecretDrafts() {
	for k, d := range o.secretDrafts {
		d.text.Set("")
		d.err.Set("")
		delete(o.secretDrafts, k)
	}
}

func (o *overlayState) dropSecretDraft(id, approvalID string) {
	k := secretDraftKey(id, approvalID)
	if d, ok := o.secretDrafts[k]; ok {
		d.text.Set("")
		d.err.Set("")
		delete(o.secretDrafts, k)
	}
}

func (o *overlayState) isSecretBusy(id, approvalID string) bool {
	d, ok := o.secretDrafts[secretDraftKey(id, approvalID)]
	return ok && (ggui.Peek(d.sending) || ggui.Peek(d.authenticating))
}

func (o *overlayState) isCurrentSecretDraft(id, approvalID string, d *secretDraft) bool {
	return o.secretDrafts[secretDraftKey(id, approvalID)] == d
}
