package gui

import (
	"errors"
	"slices"
	"testing"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
)

// Entering Settings puts the drafts back to their base, lets go of mesh
// edits held over a break, clears the note, and shows the canonical section.
func TestSettingsStateEnterResetsDrafts(t *testing.T) {
	cfg := config.Default()
	cfg.Name = "studio"
	s := newSettingsState(cfg)
	signal.Update(s.Host, func(d hostDraft) hostDraft { d.Name = "edited"; return d })
	signal.Set(s.HostNote, "Could not save")
	s.holdMeshEdits(hostDraft{MeshNetID: "7"}, hostDraft{})

	s.enter("host")

	if got := signal.Peek(s.Section); got != "computer" {
		t.Fatalf("section = %q, want computer (canonical for host)", got)
	}
	if got := signal.Peek(s.Page); got != "settings" || s.onWorkspace() {
		t.Fatalf("page = %q, want settings", got)
	}
	if got := signal.Peek(s.Host).Name; got != "studio" {
		t.Fatalf("host draft name = %q, want studio", got)
	}
	if signal.Peek(s.HostNote) != "" || s.meshEditsOverABreak {
		t.Fatalf("note %q, held %v after enter", signal.Peek(s.HostNote), s.meshEditsOverABreak)
	}
	if !s.showingSection("computer") || s.showingSection("general") {
		t.Fatal("showingSection disagrees with the section shown")
	}

	s.enter("")
	if got := signal.Peek(s.Section); got != "computer" {
		t.Fatalf("enter without a section moved it to %q", got)
	}
	s.leaveSettings()
	if !s.onWorkspace() || s.showingSection("computer") {
		t.Fatalf("page = %q after leaveSettings", signal.Peek(s.Page))
	}
}

// A save becomes the drafts' base on a copy of its own: later changes to
// the configuration saved leave it be, and the drafts are clean against it.
func TestSettingsStateCommitSavedTakesItsOwnCopy(t *testing.T) {
	s := newSettingsState(config.Default())
	saves := signal.Peek(s.HostSaves)
	s.markCatalogAsked("claude")
	s.holdMeshEdits(hostDraft{MeshNetID: "7"}, hostDraft{})

	saved := config.Default()
	saved.Name = "saved"
	sectionErr := map[string]error{"p2p": errors.New("broken")}
	s.commitSaved(saved, sectionErr)
	saved.Name = "changed after"
	delete(sectionErr, "p2p")

	if got := s.base().Name; got != "saved" {
		t.Fatalf("base name = %q, want saved", got)
	}
	if s.formBase.SectionErr["p2p"] == nil {
		t.Fatal("section errors were not copied")
	}
	if s.catalogAskedFor("claude") || s.meshEditsOverABreak {
		t.Fatal("catalogs or mesh hold survived a save")
	}
	if got := signal.Peek(s.HostSaves); got != saves+1 {
		t.Fatalf("HostSaves = %d, want %d", got, saves+1)
	}
	if got := signal.Peek(s.Host).Name; got != "saved" {
		t.Fatalf("host draft name = %q, want saved", got)
	}
	if s.dirty(signal.Peek(s.Host), signal.Peek(s.AgentDraft)) {
		t.Fatal("drafts dirty right after a save")
	}
}

// Mesh edits held over a break stay held while the page keeps any field
// the user changed from what the sync read, and not once all go back.
func TestSettingsStateMeshHeldOverABreak(t *testing.T) {
	s := newSettingsState(config.Default())
	from := hostDraft{MeshNetID: "1", MeshAdvertise: "a"}
	held := hostDraft{MeshNetID: "2", MeshAdvertise: "a"}
	if s.meshHeldOverABreak(held) {
		t.Fatal("held with nothing held")
	}
	s.holdMeshEdits(held, from)
	if !s.meshHeldOverABreak(hostDraft{MeshNetID: "2", MeshAdvertise: "a"}) {
		t.Fatal("the held edit is not held")
	}
	if s.meshHeldOverABreak(hostDraft{MeshNetID: "1", MeshAdvertise: "a"}) {
		t.Fatal("held after the page went back to what was read")
	}
	s.releaseMeshHold()
	if s.meshHeldOverABreak(held) {
		t.Fatal("held after release")
	}
}

// Each daemon generation discards the last's answers; one probe runs at a
// time.
func TestSettingsStateDaemonControl(t *testing.T) {
	s := newSettingsState(config.Default())
	gen := s.nextDaemonGen()
	if s.daemonGenNow() != gen || s.nextDaemonGen() == gen {
		t.Fatal("generations do not advance")
	}
	if !s.beginDaemonProbe() || s.beginDaemonProbe() {
		t.Fatal("a second probe started while one ran")
	}
	s.endDaemonProbe()
	if !s.beginDaemonProbe() {
		t.Fatal("no probe after the last ended")
	}
	s.setDaemonState(func(d *daemonState) { d.Mode, d.Addr = "external", "/sock" })
	s.setDaemonState(func(d *daemonState) { d.Starting = true })
	if got := signal.Peek(s.DaemonState); got.Mode != "external" || got.Addr != "/sock" || !got.Starting {
		t.Fatalf("daemon state = %+v", got)
	}
}

// Requests answered elsewhere hand back their toasts for dismissal; those
// still waiting keep theirs.
func TestSettingsStateAccessToasts(t *testing.T) {
	s := newSettingsState(config.Default())
	s.replaceAskedToasts(map[string]toastID{"a": 1, "b": 2})
	if toast, ok := s.askedToast("a"); !ok || toast != 1 {
		t.Fatalf("askedToast(a) = %v, %v", toast, ok)
	}
	stale := s.replaceAskedToasts(map[string]toastID{"b": 2, "c": 3})
	if !slices.Equal(stale, []toastID{1}) {
		t.Fatalf("stale = %v, want [1]", stale)
	}
	if _, ok := s.askedToast("a"); ok {
		t.Fatal("an answered request kept its toast")
	}
}
