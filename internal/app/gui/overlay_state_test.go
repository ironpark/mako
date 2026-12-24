package gui

import (
	"testing"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestOverlayStateFindBarLifecycle(t *testing.T) {
	o := newOverlayState()

	// Opening find scopes it to owner/tab and allocates per-owner FocusRef cleanly.
	o.openFind("space-1", "tab-a")
	if !o.findActiveFor("space-1", "tab-a", "main-tab") {
		t.Fatal("find bar should be active for (space-1, tab-a)")
	}
	if o.findActiveFor("", "tab-a", "tab-a") || o.findActiveFor("space-1", "tab-b", "tab-b") {
		t.Fatal("find bar matched wrong owner or tab")
	}
	secRef := o.findFocusFor("space-1")
	if o.findFocusFor("") == secRef {
		t.Fatal("main and secondary windows must not share FocusRef")
	}
	if again := o.findFocusFor("space-1"); again != secRef {
		t.Fatal("secondary owner FocusRef should be stable across calls")
	}

	// Stepper binding respects generation so stale cleanup never clears a newer binding.
	var steps []int
	unbind1 := o.bindFindStep(func(dir int) { steps = append(steps, dir) })
	unbind2 := o.bindFindStep(func(dir int) { steps = append(steps, dir*10) })
	unbind1() // stale cleanup must be a no-op
	if !o.stepFindIn("space-1", 1) {
		t.Fatal("stepFindIn did not invoke active stepper after stale unbind")
	}
	if o.stepFindIn("", 1) {
		t.Fatal("stepFindIn matched wrong owner")
	}
	if len(steps) != 1 || steps[0] != 10 {
		t.Fatalf("steps = %v, want [10]", steps)
	}
	unbind2()
	if o.stepFindIn("space-1", 1) {
		t.Fatal("stepFindIn invoked stepper after matching unbind")
	}

	// Clearing find for tab resets open/owner/tab/stepper; closing wrong owner is no-op.
	if o.closeFindIn("") {
		t.Fatal("closeFindIn closed wrong owner")
	}
	o.bindFindStep(func(dir int) {})
	o.clearFindForTab("tab-a", "main-tab")
	if signal.Peek(o.FindOpen) || signal.Peek(o.FindOwner) != "" || signal.Peek(o.FindTab) != "" || o.findStep != nil {
		t.Fatalf("clearFindForTab left stale state: open=%v owner=%q tab=%q step=%v",
			signal.Peek(o.FindOpen), signal.Peek(o.FindOwner), signal.Peek(o.FindTab), o.findStep != nil)
	}

	// Main-window fallback: empty FindTab targets activeMainTab.
	o.openFind("", "")
	if !o.findActiveFor("", "s1", "s1") || o.findActiveFor("", "s2", "s1") {
		t.Fatal("main-window fallback active tab matching failed")
	}
	o.clearFindForTab("s1", "s1")
	if signal.Peek(o.FindOpen) {
		t.Fatal("clearFindForTab did not clear fallback main-window target")
	}
}

func TestOverlayStateDialogsAndDraftReview(t *testing.T) {
	o := newOverlayState()

	o.openRename(renameAsk{ID: "s1", From: "old"})
	if signal.Peek(o.Renaming).ID != "s1" || signal.Peek(o.RenameText) != "old" {
		t.Fatal("openRename did not initialize rename dialog")
	}
	signal.Set(o.RenameErr, "bad")
	o.openRename(renameAsk{ID: "s2", From: "next"})
	if signal.Peek(o.Renaming).ID != "s2" || signal.Peek(o.RenameErr) != "" {
		t.Fatal("re-opening rename did not reset target and error")
	}
	o.closeRename()
	if signal.Peek(o.Renaming).ID != "" {
		t.Fatal("closeRename did not close dialog")
	}

	o.openGoal("s1", "ship it")
	if o.goalTarget() != "s1" || signal.Peek(o.GoalText) != "ship it" || !signal.Peek(o.GoalOpen) {
		t.Fatal("openGoal did not initialize goal dialog")
	}
	o.closeGoal()
	if signal.Peek(o.GoalOpen) {
		t.Fatal("closeGoal did not close dialog")
	}

	if id1, id2 := o.nextDraftReviewID(), o.nextDraftReviewID(); id1 != "rc-1" || id2 != "rc-2" {
		t.Fatalf("nextDraftReviewID = %q, %q, want rc-1, rc-2", id1, id2)
	}
}

func TestOverlayStateInboxAndSecretDrafts(t *testing.T) {
	o := newOverlayState()

	deny := o.inboxDenyState("s1", "ap1")
	signal.Set(deny, "not safe")
	reply := o.inboxReplyState("s1")
	signal.Set(reply, "go ahead")
	signal.Set(o.inboxReplyState("s2"), "stale")

	o.pruneInboxDrafts([]*protocol.SessionInfo{
		{Id: "s1", Approval: &protocol.Approval{Id: "ap1"}},
	})
	if got := signal.Peek(o.inboxDenyState("s1", "ap1")); got != "not safe" {
		t.Fatalf("live deny draft pruned: %q", got)
	}
	if _, ok := o.inboxReply["s2"]; ok {
		t.Fatal("dead session reply draft not pruned")
	}
	o.clearInboxDeny("s1", "ap1")
	o.clearInboxReply("s1")
	if signal.Peek(deny) != "" || signal.Peek(reply) != "" {
		t.Fatal("clearInbox* did not wipe draft signals")
	}

	// Secret drafts wipe text/err when pruned, retained, dropped, or cleared.
	d1 := o.secretDraftOf("s1", &protocol.Approval{Id: "a1", Kind: protocol.ToolSecret})
	signal.Set(d1.text, "top-secret-1")
	signal.Set(d1.err, "err-1")
	if !o.isCurrentSecretDraft("s1", "a1", d1) || o.isSecretBusy("s1", "a1") {
		t.Fatal("unexpected secret draft state")
	}
	signal.Set(d1.sending, true)
	if !o.isSecretBusy("s1", "a1") {
		t.Fatal("sending secret draft must report busy")
	}
	// Requesting a new approval on the same session prunes and wipes the old draft.
	d2 := o.secretDraftOf("s1", &protocol.Approval{Id: "a2", Kind: protocol.ToolSecret})
	signal.Set(d2.text, "top-secret-2")
	if signal.Peek(d1.text) != "" || signal.Peek(d1.err) != "" || o.isCurrentSecretDraft("s1", "a1", d1) {
		t.Fatal("superseded secret draft was not wiped and removed")
	}
	// retainSecretDrafts drops non-ToolSecret or disappeared approvals.
	o.retainSecretDrafts([]*protocol.SessionInfo{{Id: "s1", Approval: &protocol.Approval{Id: "a2", Kind: protocol.ToolShell}}})
	if signal.Peek(d2.text) != "" || len(o.secretDrafts) != 0 {
		t.Fatalf("retainSecretDrafts did not wipe non-secret draft: len=%d text=%q", len(o.secretDrafts), signal.Peek(d2.text))
	}
}
