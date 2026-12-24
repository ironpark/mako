package gui

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/inspect"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/app/gui/i18n"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/dev/mcp"
	"github.com/ironpark/mako/internal/mesh/p2p"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestPrefsNormalizeOutOfRangeValues(t *testing.T) {
	p := prefs{Theme: "", FontSize: 80, LineHeight: 0.2, CursorStyle: "beam", Scrollback: -5}.normalized()
	if p.Theme != "system" || p.FontSize != maxFontSize || p.LineHeight != minLineHeight ||
		p.CursorStyle != "block" || p.Scrollback != 0 || p.DefaultAgent == "" {
		t.Fatalf("normalized = %+v", p)
	}
}

func TestHostDraftRoundTrips(t *testing.T) {
	cfg := config.Config{
		NodeID: "n1", Name: "mbp", P2P: config.P2P{Listen: ":4243"}, SSHKey: "~/.ssh/id_ed25519.pub",
		Peers:     []string{"10.0.0.2", "10.0.0.3:5000"},
		Discovery: config.Discovery{MDNS: true, TailnetHosts: []string{"box"}},
	}
	d := draftFrom(&cfg)
	d.Peers += "\n  \n10.0.0.4"
	got, err := d.apply(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Peers) != 3 || got.Peers[2] != "10.0.0.4" {
		t.Fatalf("peers = %q", got.Peers)
	}
	if got.NodeID != "n1" {
		t.Fatal("apply dropped a field the draft does not edit")
	}
}

func TestAgentDraftRoundTrips(t *testing.T) {
	agents := map[string]agentspec.Agent{
		"claude": {Command: []string{"claude"}, Args: []string{"--verbose"}, Env: map[string]string{"B": "2", "A": "1"},
			Profiles: []agentspec.Profile{
				{Name: "opus", Description: "복잡한 Go 동시성 검토\n취소 처리와 경쟁 상태를 확인합니다.", Args: []string{"--model", "opus"}},
				{Name: "work", Env: map[string]string{"ANTHROPIC_API_KEY": "sk-x"}},
			}},
		"lazy": {Command: []string{"lazygit", "--path", "my dir"}},
	}
	rows := draftAgents(agents)
	var claude, opus agentDraft
	for _, r := range rows {
		switch {
		case r.Agent == "claude" && !r.IsProfile:
			claude = r
		case r.Profile == "opus":
			opus = r
		}
	}
	if claude.Args != "--verbose" || claude.Env != "A=1\nB=2" || opus.Args != "--model opus" {
		t.Fatalf("claude %+v, opus %+v", claude, opus)
	}
	if opus.Description != agents["claude"].Profiles[0].Description {
		t.Fatalf("profile description = %q", opus.Description)
	}
	got, err := applyAgents(rows)
	if err != nil {
		t.Fatal(err)
	}
	if !sameAgents(draftAgents(got), rows) {
		t.Fatalf("round trip changed the agents: %+v", got)
	}
	if c := got["lazy"].Command; len(c) != 3 || c[2] != "my dir" {
		t.Fatalf("lazy command = %q", c)
	}
	if p, _ := got["claude"].Profile("work"); p.Env["ANTHROPIC_API_KEY"] != "sk-x" {
		t.Fatalf("work profile = %+v", p)
	}
	// Built-ins the configuration left out still appear, to be given flags.
	if !slices.ContainsFunc(rows, func(r agentDraft) bool { return r.Agent == "codex" && r.Command == "codex" }) {
		t.Fatal("the built-in codex is not in the draft")
	}

	for _, bad := range []func([]agentDraft){
		func(r []agentDraft) {
			r[slices.IndexFunc(r, func(d agentDraft) bool { return d.Profile == "work" })].Profile = "opus"
		},
		func(r []agentDraft) {
			r[slices.IndexFunc(r, func(d agentDraft) bool { return d.Profile == "work" })].Profile = "my work"
		},
		func(r []agentDraft) { r[0].Env = "not an assignment" },
		func(r []agentDraft) { r[0].Args = "--unterminated 'quote" },
	} {
		r := slices.Clone(rows)
		bad(r)
		if _, err := applyAgents(r); err == nil {
			t.Errorf("a broken draft was accepted: %+v", r)
		}
	}
}

func TestAddingAndRemovingProfiles(t *testing.T) {
	m := newModel(&config.Config{NodeID: "n1", Agents: agentspec.Defaults()}, "")
	m.addProfile("claude")
	m.addProfile("claude")
	var names []string
	for _, r := range signal.Peek(m.settings.AgentDraft) {
		if r.Agent == "claude" && r.IsProfile {
			names = append(names, r.Profile)
		}
	}
	if !slices.Equal(names, []string{"profile", "profile2"}) {
		t.Fatalf("claude's profiles = %q", names)
	}
	if err := m.addAgent("lazy git"); err == nil {
		t.Fatal("an agent name with a space was accepted")
	}
	if err := m.addAgent("lazygit"); err != nil {
		t.Fatal(err)
	}
	rows := signal.Peek(m.settings.AgentDraft)
	m.removeAgentRow(rows[slices.IndexFunc(rows, func(r agentDraft) bool { return r.Agent == "claude" && !r.IsProfile })].ID)
	if slices.ContainsFunc(signal.Peek(m.settings.AgentDraft), func(r agentDraft) bool { return r.Agent == "claude" }) {
		t.Fatal("removing an agent left its profiles")
	}
}

func TestSettingsDeveloperPinnedAtBottom(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	last := settingsNav[len(settingsNav)-1]
	if !last.bottom || len(last.sections) != 2 || last.sections[0].id != "about" || last.sections[1].id != "developer" {
		t.Fatalf("expected Developer as the bottom-pinned last nav group, got %+v", last)
	}
	m := newModel(&config.Config{NodeID: "n1", Agents: agentspec.Defaults()}, "")
	signal.Set(m.settings.Page, "settings")
	signal.Set(m.settings.Section, "general")

	p := ggui.ProbeBuilder(func() ggui.Widget {
		return ggui.Provide(ggui.ReducedMotionKey, true, settingsDialog(m))
	}, ggui.Sz(1600, 900))
	defer p.Close()
	for range 3 {
		p.Frame()
	}

	dev, ok := p.Semantics().Find(ggui.RoleButton, T("Developer"))
	if !ok {
		t.Fatalf("Developer button missing from settings sidebar:\n%s", p.Semantics().String())
	}
	about, ok := p.Semantics().Find(ggui.RoleButton, T("About"))
	if !ok {
		t.Fatalf("About button missing from settings sidebar:\n%s", p.Semantics().String())
	}
	if dev.Rect.Origin.Y <= about.Rect.Origin.Y {
		t.Fatalf("Developer (y=%.1f) should sit below About (y=%.1f)", dev.Rect.Origin.Y, about.Rect.Origin.Y)
	}
	if dev.Rect.Origin.Y < 800 {
		t.Fatalf("Developer (y=%.1f) should be pinned near the bottom of a 900px sidebar", dev.Rect.Origin.Y)
	}

	p.Tap(T("Developer"))
	for range 3 {
		p.Frame()
	}
	if got := signal.Peek(m.settings.Section); got != "developer" {
		t.Fatalf("tapping Developer selected %q, want developer", got)
	}
}

func TestSettingsWideScreenLayout(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(&config.Config{NodeID: "n1", Agents: agentspec.Defaults()}, "")
	signal.Set(m.settings.Page, "settings")
	signal.Set(m.settings.Section, "general")

	p := ggui.ProbeBuilder(func() ggui.Widget {
		return ggui.Provide(ggui.ReducedMotionKey, true, settingsDialog(m))
	}, ggui.Sz(1680, 960))
	defer p.Close()
	step := func() {
		for range 3 {
			p.Frame()
		}
	}
	step()

	// On a wide screen, General places Sessions on the left and Language /
	// Idle agents / Connection on the right, spanning wider than the old 1120px cap.
	defAgent, ok := p.Semantics().Find(ggui.RoleSelect, T("Default agent"))
	if !ok {
		t.Fatalf("Default agent control missing:\n%s", p.Semantics().String())
	}
	lang, ok := p.Semantics().Find(ggui.RoleSelect, T("Language"))
	if !ok {
		t.Fatalf("Language control missing:\n%s", p.Semantics().String())
	}
	if lang.Rect.Origin.X <= defAgent.Rect.Origin.X+defAgent.Rect.Size.W {
		t.Fatalf("wide General should place Language (x=%.1f) to the right of Default agent (right=%.1f)",
			lang.Rect.Origin.X, defAgent.Rect.Origin.X+defAgent.Rect.Size.W)
	}
	// Content area runs well past sidebar (272) + old 1120 cap on a 1680px window.
	if right := lang.Rect.Origin.X + lang.Rect.Size.W; right <= sidebarWidth+1120 {
		t.Fatalf("wide settings content right edge %.1f did not expand beyond old 1120 cap", right)
	}

	// On a narrow screen, General collapses back to a single vertical column.
	p.Resize(ggui.Sz(900, 960))
	step()
	defAgentNarrow, ok := p.Semantics().Find(ggui.RoleSelect, T("Default agent"))
	if !ok {
		t.Fatalf("Default agent control missing when narrow:\n%s", p.Semantics().String())
	}
	langNarrow, ok := p.Semantics().Find(ggui.RoleSelect, T("Language"))
	if !ok {
		t.Fatalf("Language control missing when narrow:\n%s", p.Semantics().String())
	}
	if langNarrow.Rect.Origin.Y >= defAgentNarrow.Rect.Origin.Y {
		t.Fatalf("narrow General should stack Language (y=%.1f) above Default agent (y=%.1f)",
			langNarrow.Rect.Origin.Y, defAgentNarrow.Rect.Origin.Y)
	}

	// Switch back to wide and verify Appearance (with merged Terminal),
	// Daemon (with merged Host + Discovery), and Shell use two columns.
	p.Resize(ggui.Sz(1680, 960))

	signal.Set(m.settings.Section, "appearance")
	step()
	paneGlow, ok := p.Semantics().Find(ggui.RoleSwitch, T("Glow round the current pane"))
	if !ok {
		t.Fatalf("Glow round the current pane missing:\n%s", p.Semantics().String())
	}
	usageOverlay, ok := p.Semantics().Find(ggui.RoleSwitch, T("Show usage overlay"))
	if !ok {
		t.Fatalf("Show usage overlay missing:\n%s", p.Semantics().String())
	}
	if usageOverlay.Rect.Origin.X <= paneGlow.Rect.Origin.X+paneGlow.Rect.Size.W {
		t.Fatalf("wide Appearance should place Agent usage (x=%.1f) beside Panes (right=%.1f)",
			usageOverlay.Rect.Origin.X, paneGlow.Rect.Origin.X+paneGlow.Rect.Size.W)
	}
	cursorStyle, ok := p.Semantics().Find(ggui.RoleSelect, T("Cursor style"))
	if !ok {
		t.Fatalf("Cursor style missing in merged Appearance:\n%s", p.Semantics().String())
	}
	lineHeight, ok := p.Semantics().Find(ggui.RoleSlider, T("Line height"))
	if !ok {
		t.Fatalf("Line height missing in merged Appearance:\n%s", p.Semantics().String())
	}
	if cursorStyle.Rect.Origin.X <= lineHeight.Rect.Origin.X+lineHeight.Rect.Size.W {
		t.Fatalf("wide Appearance should place Cursor style (x=%.1f) beside Line height (right=%.1f)",
			cursorStyle.Rect.Origin.X, lineHeight.Rect.Origin.X+lineHeight.Rect.Size.W)
	}

	signal.Set(m.settings.Section, "daemon")
	step()
	nodeName, ok := p.Semantics().Find(ggui.RoleTextField, T("Node name"))
	if !ok {
		t.Fatalf("Node name missing in merged Daemon:\n%s", p.Semantics().String())
	}
	p2pSwitch, ok := p.Semantics().Find(ggui.RoleSwitch, T("Link over IVNP"))
	if !ok {
		t.Fatalf("Link over IVNP missing in merged Daemon:\n%s", p.Semantics().String())
	}
	if p2pSwitch.Rect.Origin.X <= nodeName.Rect.Origin.X+nodeName.Rect.Size.W {
		t.Fatalf("wide Daemon should place P2P Network (IVNP) (x=%.1f) beside Identity (right=%.1f)",
			p2pSwitch.Rect.Origin.X, nodeName.Rect.Origin.X+nodeName.Rect.Size.W)
	}
	if _, ok := p.Semantics().Find(ggui.RoleSlider, T("Network participation")); !ok {
		t.Fatalf("Network participation slider missing in merged Daemon:\n%s", p.Semantics().String())
	}
	bonjour, ok := p.Semantics().Find(ggui.RoleSwitch, T("Bonjour"))
	if !ok {
		t.Fatalf("Bonjour missing in merged Daemon:\n%s", p.Semantics().String())
	}
	peers, ok := p.Semantics().Find(ggui.RoleTextField, T("Peers"))
	if !ok {
		t.Fatalf("Peers missing in merged Daemon:\n%s", p.Semantics().String())
	}
	if peers.Rect.Origin.X <= bonjour.Rect.Origin.X+bonjour.Rect.Size.W {
		t.Fatalf("wide Daemon should place Peers (x=%.1f) beside Bonjour (right=%.1f)",
			peers.Rect.Origin.X, bonjour.Rect.Origin.X+bonjour.Rect.Size.W)
	}

	// Legacy merged section IDs still resolve cleanly to their new homes.
	for legacy, want := range map[string]string{
		"terminal":  "appearance",
		"host":      "daemon",
		"discovery": "daemon",
		"templates": "metaprompts",
	} {
		if got := canonicalSettingsSection(legacy); got != want {
			t.Fatalf("canonicalSettingsSection(%q) = %q, want %q", legacy, got, want)
		}
	}

	// Verify Agents, API keys, Teams, Meta Prompts, Plugins (when present), and Extensions
	// live together under "Agents & extensions".
	var agentIDs []string
	for _, g := range settingsGroups(true) {
		if g.title == "Agents & extensions" {
			for _, s := range g.sections {
				agentIDs = append(agentIDs, s.id)
			}
		}
	}
	wantAgentIDs := []string{"agents", "apikeys", "teams", "metaprompts", "skills", "plugins", "extensions", "routines", "policies"}
	if !slices.Equal(agentIDs, wantAgentIDs) {
		t.Fatalf("Agents & extensions sections = %v, want %v", agentIDs, wantAgentIDs)
	}

	signal.Set(m.settings.Section, "shell")
	step()
	shellProg, ok := p.Semantics().Find(ggui.RoleTextField, T("Shell program"))
	if !ok {
		t.Fatalf("Shell program missing:\n%s", p.Semantics().String())
	}
	shellEnv, ok := p.Semantics().Find(ggui.RoleTextField, T("Shell environment"))
	if !ok {
		t.Fatalf("Shell environment missing:\n%s", p.Semantics().String())
	}
	if shellEnv.Rect.Origin.X <= shellProg.Rect.Origin.X+shellProg.Rect.Size.W {
		t.Fatalf("wide Shell should place Environment (x=%.1f) beside Program (right=%.1f)",
			shellEnv.Rect.Origin.X, shellProg.Rect.Origin.X+shellProg.Rect.Size.W)
	}
}

func TestSettingsListBesideScalesWidth(t *testing.T) {
	var listW, detailW float64
	lb := &listBesideLayout{
		list: ggui.FromFuncs(func(c ggui.Constraints, _ ggui.Env) ggui.Size {
			listW = c.MaxW
			return ggui.Sz(c.MaxW, 100)
		}, func(*ggui.Canvas, ggui.Rect) {}),
		detail: ggui.FromFuncs(func(c ggui.Constraints, _ ggui.Env) ggui.Size {
			detailW = c.MaxW
			return ggui.Sz(c.MaxW, 200)
		}, func(*ggui.Canvas, ggui.Rect) {}),
		narrow: ggui.FromFuncs(func(c ggui.Constraints, _ ggui.Env) ggui.Size {
			return ggui.Sz(c.MaxW, 300)
		}, func(*ggui.Canvas, ggui.Rect) {}),
	}
	env := ggui.Env{}
	// Below settingsWide: narrow branch.
	sz := lb.Layout(ggui.Constraints{MinW: 700, MaxW: 700, MaxH: ggui.Unbounded}, env)
	if lb.wide || sz.H != 300 {
		t.Fatalf("at 700px expected narrow (h=300), got wide=%v sz=%+v", lb.wide, sz)
	}
	// At 1500px: list scales proportionally up to listBesideMaxWidth (440), detail gets the rest.
	sz = lb.Layout(ggui.Constraints{MinW: 1500, MaxW: 1500, MaxH: ggui.Unbounded}, env)
	if !lb.wide || listW != listBesideMaxWidth || detailW != 1500-listBesideMaxWidth-settingsColumnGap || sz.H != 200 {
		t.Fatalf("at 1500px got wide=%v listW=%.1f detailW=%.1f sz=%+v", lb.wide, listW, detailW, sz)
	}
}

func TestHostDraftMeshRoundTrips(t *testing.T) {
	hash := config.EncodeRouterHash([32]byte{9})
	cfg := config.Config{Name: "mbp", P2P: config.P2P{Listen: "0.0.0.0:4243", Mesh: config.Mesh{
		NetID: 42, Admission: config.MeshAdmissionAllowlist,
		AllowRouters: []string{hash}, Floodfills: []string{"~/ff.dat"},
		Advertise: "203.0.113.7:4243", Exclusive: true,
	}}}
	d := draftFrom(&cfg)
	if d.MeshNetID != "42" || !d.MeshAllowlist || !d.MeshExclusive || d.MeshAllowed != hash {
		t.Fatalf("draft = %+v", d)
	}
	got, err := d.apply(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if m := got.P2P.Mesh; m.NetID != 42 || m.AdmissionPolicy() != config.MeshAdmissionAllowlist ||
		!slices.Equal(m.AllowRouters, []string{hash}) || !m.Exclusive || m.Advertise != "203.0.113.7:4243" {
		t.Fatalf("mesh = %+v", m)
	}

	// An empty network ID turns the mesh off and keeps the rest to turn
	// it back on.
	d.MeshNetID = " "
	if got, err = d.apply(cfg); err != nil || got.P2P.Mesh.Enabled() || got.P2P.Mesh.Advertise == "" {
		t.Fatalf("mesh off = %+v, %v", got.P2P.Mesh, err)
	}

	for _, bad := range []func(*hostDraft){
		func(d *hostDraft) { d.MeshNetID = "x" },
		func(d *hostDraft) { d.MeshNetID = "105" },
		func(d *hostDraft) { d.MeshAllowed = "not-a-hash" },
		func(d *hostDraft) { d.MeshReseedURLs = "https://seed.example/i2pseeds.su3" },
		func(d *hostDraft) { d.Listen = "" }, // advertise needs a fixed port
	} {
		d := draftFrom(&cfg)
		bad(&d)
		if _, err := d.apply(cfg); err == nil {
			t.Fatalf("apply took a bad mesh: %+v", d)
		}
	}
}

// An admission the switch cannot name shows, and is saved, as the
// allowlist: saving another field must not open a mesh whose admission was
// mistyped, and the switch still turns it open. A save leaves the page
// clean.
func TestHostDraftMeshAdmission(t *testing.T) {
	hash := config.EncodeRouterHash([32]byte{1})
	cfg := config.Config{Name: "mbp", P2P: config.P2P{Mesh: config.Mesh{
		NetID: 42, Admission: "allowlst", AllowRouters: []string{hash},
	}}}
	d := draftFrom(&cfg)
	if !d.MeshAllowlist {
		t.Fatal("a mistyped admission shows as open")
	}
	d.Name = "mbp2"
	got, err := d.apply(cfg)
	if err != nil || got.P2P.Mesh.Admission != config.MeshAdmissionAllowlist {
		t.Fatalf("admission = %q, %v; want allowlist", got.P2P.Mesh.Admission, err)
	}
	if draftFrom(&got) != d {
		t.Fatal("the page is dirty after a save")
	}
	d.MeshAllowlist = false
	if got, err = d.apply(cfg); err != nil || got.P2P.Mesh.AdmissionPolicy() != config.MeshAdmissionOpen {
		t.Fatalf("admission = %q, %v; want open", got.P2P.Mesh.Admission, err)
	}
	for _, admission := range []string{"", "open", "OPEN"} {
		if meshAllowlistShown(admission) {
			t.Fatalf("%q shows as the allowlist", admission)
		}
	}
	// Turning the allowlist on and saving leaves the page clean.
	cfg.P2P.Mesh.Admission = ""
	d = draftFrom(&cfg)
	d.MeshAllowlist = true
	if got, err = d.apply(cfg); err != nil || draftFrom(&got) != d {
		t.Fatalf("the page is dirty after saving the allowlist: %v", err)
	}
}

// Settings shows the router hash only of the mesh p2p is set to join: a
// mesh-router.json of another mesh, or of one left, names a router no one
// should be handed.
func TestMeshRouterHashMatchesTheMesh(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("MAKO_HOME", dir)
	if err := os.WriteFile(filepath.Join(dir, config.MeshRouterFile), []byte(`{"net_id": 42, "router_hash": "h"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		p2p  config.P2P
		want string
	}{
		{"on the mesh", config.P2P{Mesh: config.Mesh{NetID: 42}}, "h"},
		{"another mesh", config.P2P{Mesh: config.Mesh{NetID: 43}}, ""},
		{"mesh off", config.P2P{}, ""},
		{"p2p off", config.P2P{Disabled: true, Mesh: config.Mesh{NetID: 42}}, ""},
	} {
		if got, _ := meshRouterHash(tc.p2p); got != tc.want {
			t.Errorf("%s: hash %q, want %q", tc.name, got, tc.want)
		}
	}
}

// What Settings shows of the mesh router follows the configuration: after a
// save that moves to another mesh, the old mesh's hash is gone.
func TestMeshRouterTextFollowsTheMesh(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("MAKO_HOME", dir)
	if err := os.WriteFile(filepath.Join(dir, config.MeshRouterFile), []byte(`{"net_id": 42, "router_hash": "h42"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := meshRouterText(config.P2P{Mesh: config.Mesh{NetID: 42}}); !strings.HasPrefix(got, "h42") {
		t.Fatalf("on mesh 42: %q", got)
	}
	if got := meshRouterText(config.P2P{Mesh: config.Mesh{NetID: 43}}); strings.Contains(got, "h42") {
		t.Fatalf("on mesh 43: %q", got)
	}
}

// A save that settles a mistyped admission changes what the daemon reads
// at start, so it asks for a restart though only the shell was edited.
func TestSaveHostAsksForARestartWhenTheMeshChanges(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	cfg := config.Default()
	cfg.P2P.Mesh = config.Mesh{NetID: 42, Admission: "allowlst", AllowRouters: []string{config.EncodeRouterHash([32]byte{1})}}
	m := newModel(onDisk(t, cfg), "")
	d := draftFrom(cfg)
	d.ShellArgs = "-l"
	signal.Set(m.settings.Host, d)
	m.saveHost()
	if note := signal.Peek(m.settings.HostNote); note != T("Saved. Restart makod for the daemon to use it.") {
		t.Fatalf("note = %q", note)
	}
}

// Saving twice in a row, the second time another network ID, each with the
// same note and the draft already as saved, leaves the router shown on the
// page that of the mesh saved last.
func TestMeshRouterShownFollowsSaves(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("MAKO_HOME", dir)
	if err := os.WriteFile(filepath.Join(dir, config.MeshRouterFile), []byte(`{"net_id": 42, "router_hash": "h42"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.P2P.Mesh = config.Mesh{NetID: 42}
	m := newModel(cfg, "")
	p := ggui.ProbeBuilder(func() ggui.Widget {
		return ggui.View(meshRouterSignal(m), func(text string) ggui.Widget { return widget.Text(text) })
	}, ggui.Sz(600, 200))
	defer p.Close()
	p.Frame()
	if !strings.Contains(p.Semantics().String(), "h42") {
		t.Fatalf("on mesh 42:\n%s", p.Semantics().String())
	}
	d := draftFrom(m.cfg)
	d.Listen = ":4243"
	signal.Set(m.settings.Host, d)
	m.saveHost()
	d = signal.Peek(m.settings.Host)
	d.MeshNetID = "43"
	signal.Set(m.settings.Host, d)
	p.Frame()
	m.saveHost()
	p.Frame()
	if m.cfg.P2P.Mesh.NetID != 43 {
		t.Fatalf("saved net_id %d: %s", m.cfg.P2P.Mesh.NetID, signal.Peek(m.settings.HostNote))
	}
	if page := p.Semantics().String(); strings.Contains(page, "h42") {
		t.Fatalf("after moving to mesh 43:\n%s", page)
	}
}

// A save of the shell alone on a fresh configuration, whose p2p defaults the
// save spells out, asks for no restart.
func TestSaveHostShellAloneAsksNoRestart(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	d := draftFrom(m.cfg)
	d.ShellArgs = "-l"
	signal.Set(m.settings.Host, d)
	m.saveHost()
	if note := signal.Peek(m.settings.HostNote); note != T("Saved. Sessions started from now on use it.") {
		t.Fatalf("note = %q", note)
	}
}

// A save of the shell alone keeps "open" written out, or an allowlist in
// capitals, as the same p2p, and asks for no restart; settling a mistyped
// admission still asks for one.
func TestSaveHostShellAloneOnAMesh(t *testing.T) {
	hash := config.EncodeRouterHash([32]byte{1})
	for _, tc := range []struct {
		admission string
		restart   bool
	}{
		{"open", false},
		{"ALLOWLIST", false},
		{"allowlst", true},
	} {
		t.Setenv("MAKO_HOME", t.TempDir())
		cfg := config.Default()
		cfg.P2P.Mesh = config.Mesh{NetID: 42, Admission: tc.admission, AllowRouters: []string{hash}, Floodfills: []string{}}
		m := newModel(onDisk(t, cfg), "")
		d := draftFrom(m.cfg)
		d.ShellArgs = "-l"
		signal.Set(m.settings.Host, d)
		m.saveHost()
		restart := signal.Peek(m.settings.HostNote) == T("Saved. Restart makod for the daemon to use it.")
		if restart != tc.restart {
			t.Errorf("admission %q: restart asked %v, want %v (%q)", tc.admission, restart, tc.restart, signal.Peek(m.settings.HostNote))
		}
	}
}

// A floodfill of base64 wrapped into lines survives a save of the shell
// alone whole, as one entry the daemon still reads, and asks no restart.
func TestSaveHostKeepsAWrappedFloodfill(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	ri := meshRouterInfo(t, 42)
	b64 := base64.StdEncoding.EncodeToString(ri)
	var wrapped strings.Builder
	for i := 0; i < len(b64); i += 64 {
		wrapped.WriteString(b64[i:min(i+64, len(b64))] + "\n")
	}
	cfg := config.Default()
	cfg.P2P.Mesh = config.Mesh{NetID: 42, Floodfills: []string{wrapped.String()}}
	m := newModel(onDisk(t, cfg), "")
	d := draftFrom(m.cfg)
	d.ShellArgs = "-l"
	signal.Set(m.settings.Host, d)
	m.saveHost()
	if note := signal.Peek(m.settings.HostNote); note != T("Saved. Sessions started from now on use it.") {
		t.Fatalf("note = %q", note)
	}
	saved, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	got, skipped, err := saved.P2P.Mesh.LoadFloodfills()
	if err != nil || len(skipped) != 0 || len(got) != 1 || !bytes.Equal(got[0].RouterInfo, ri) {
		t.Fatalf("after the save: %d floodfills, skipped %v, %v; want the one RouterInfo", len(got), skipped, err)
	}
}

// A save that drops a blank floodfill, on which the daemon fails, changes
// what it starts with, and asks for a restart.
func TestSaveHostDroppingABlankFloodfillAsksARestart(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	cfg := config.Default()
	cfg.P2P.Mesh = config.Mesh{NetID: 42, Exclusive: true, Floodfills: []string{""}}
	m := newModel(onDisk(t, cfg), "")
	d := draftFrom(m.cfg)
	d.ShellArgs = "-l"
	signal.Set(m.settings.Host, d)
	m.saveHost()
	if note := signal.Peek(m.settings.HostNote); note != T("Saved. Restart makod for the daemon to use it.") {
		t.Fatalf("note = %q", note)
	}
}

// A listen address with spaces, which the daemon fails on, settled by a
// save of the shell alone asks for a restart.
func TestSaveHostTrimmingListenAsksARestart(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	cfg := config.Default()
	cfg.P2P.Listen = " :4243 "
	m := newModel(onDisk(t, cfg), "")
	d := draftFrom(m.cfg)
	d.ShellArgs = "-l"
	signal.Set(m.settings.Host, d)
	m.saveHost()
	if note := signal.Peek(m.settings.HostNote); note != T("Saved. Restart makod for the daemon to use it.") {
		t.Fatalf("note = %q", note)
	}
}

// A network ID written otherwise, 042 for 42, saves the same configuration
// and asks for no restart.
func TestSaveHostSameNetIDWrittenOtherwise(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	cfg := config.Default()
	cfg.P2P.Mesh = config.Mesh{NetID: 42}
	m := newModel(onDisk(t, cfg), "")
	d := draftFrom(m.cfg)
	d.MeshNetID = "042"
	signal.Set(m.settings.Host, d)
	m.saveHost()
	if note := signal.Peek(m.settings.HostNote); note != T("Saved. Sessions started from now on use it.") {
		t.Fatalf("note = %q", note)
	}
}

// A p2p.mesh that does not decode is written back as it was by a save of
// the shell alone; editing the page's mesh fields replaces it.
func TestSaveHostKeepsAMeshThatDoesNotDecode(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("MAKO_HOME", dir)
	body := `{"node_id": "n", "name": "mbp", "p2p": {"mesh": {"net_id": 42, "floodfills": "/srv/ff.json"}}}`
	path, _ := config.Path()
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	m := newModel(cfg, "")
	d := draftFrom(m.cfg)
	d.ShellArgs = "-l"
	signal.Set(m.settings.Host, d)
	m.saveHost()
	saved, _ := os.ReadFile(path)
	if !strings.Contains(string(saved), `"floodfills": "/srv/ff.json"`) {
		t.Fatalf("the mesh was rewritten:\n%s", saved)
	}
	// The page shows the one path as the list it was meant to be; a change
	// to the mesh fields writes them as shown.
	d = signal.Peek(m.settings.Host)
	if d.MeshFloodfills != "/srv/ff.json" {
		t.Fatalf("floodfills shown as %q", d.MeshFloodfills)
	}
	d.MeshFloodfills = "/srv/ff.json\n/srv/ff2.json"
	signal.Set(m.settings.Host, d)
	m.saveHost()
	again, err := config.Load()
	if err != nil || again.P2P.Mesh.DecodeError() != nil || !slices.Equal(again.P2P.Mesh.Floodfills, []string{"/srv/ff.json", "/srv/ff2.json"}) {
		t.Fatalf("after editing the mesh: %+v, %v (%s)", again.P2P.Mesh, err, signal.Peek(m.settings.HostNote))
	}
}

// A router hash written across lines, which the daemon reads whole, stays
// one entry through a save of the shell alone.
func TestSaveHostKeepsARouterHashAcrossLines(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	hash := config.EncodeRouterHash([32]byte{7, 7, 7})
	cfg := config.Default()
	cfg.P2P.Mesh = config.Mesh{NetID: 42, Admission: "allowlist", AllowRouters: []string{hash[:24] + "\n" + hash[24:]}}
	m := newModel(onDisk(t, cfg), "")
	d := draftFrom(m.cfg)
	d.ShellArgs = "-l"
	signal.Set(m.settings.Host, d)
	m.saveHost()
	if note := signal.Peek(m.settings.HostNote); note != T("Saved. Sessions started from now on use it.") {
		t.Fatalf("note = %q", note)
	}
	if !slices.Equal(m.cfg.P2P.Mesh.AllowRouters, []string{hash}) {
		t.Fatalf("allow_routers = %q", m.cfg.P2P.Mesh.AllowRouters)
	}
}

// A reseed certificate's path with a space in it is the same path to the
// daemon, which only trims it: a save of the shell alone asks no restart.
// A network ID past 255 is refused in the page's own words.
func TestSaveHostReseedCertPathAndNetIDBound(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	cfg := config.Default()
	cfg.P2P.Mesh = config.Mesh{NetID: 42, ReseedCerts: []string{"/etc/mako/my cert.crt\n"}}
	m := newModel(cfg, "")
	d := draftFrom(m.cfg)
	d.ShellArgs = "-l"
	signal.Set(m.settings.Host, d)
	m.saveHost()
	if note := signal.Peek(m.settings.HostNote); note != T("Saved. Sessions started from now on use it.") {
		t.Fatalf("note = %q", note)
	}
	d = draftFrom(m.cfg)
	d.MeshNetID = "256"
	if _, err := d.apply(*m.cfg); err == nil || err.Error() != T("the mesh's network ID is a number from 1 to 255; clear it to leave the mesh off") {
		t.Fatalf("net id 256: %v", err)
	}
}

// Fixing on the page the one field of a mesh that did not decode keeps the
// fields that did: the allowlist and its routers, and exclusive.
func TestSaveHostFixingAMeshThatDoesNotDecode(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("MAKO_HOME", dir)
	hash := config.EncodeRouterHash([32]byte{5})
	body := `{"node_id": "n", "name": "mbp", "p2p": {"mesh": {"net_id": 42, "admission": "allowlist", "allow_routers": ["` + hash + `"], "exclusive": true, "floodfills": "/srv/ff.json"}}}`
	path, _ := config.Path()
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	m := newModel(cfg, "")
	d := draftFrom(m.cfg)
	d.MeshFloodfills = "/srv/ff.json\n/srv/ff2.json"
	signal.Set(m.settings.Host, d)
	m.saveHost()
	again, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if mesh := again.P2P.Mesh; mesh.DecodeError() != nil || mesh.AdmissionPolicy() != config.MeshAdmissionAllowlist ||
		!slices.Equal(mesh.AllowRouters, []string{hash}) || !mesh.Exclusive || !slices.Equal(mesh.Floodfills, []string{"/srv/ff.json", "/srv/ff2.json"}) {
		t.Fatalf("after fixing the floodfills: %+v (%s)", mesh, signal.Peek(m.settings.HostNote))
	}
}

// Fixing another field of a mesh that does not decode and says nothing of
// exclusive writes no exclusive in; a list written as one string is kept as
// meant through the save.
func TestSaveHostWritesNoExclusiveTheFileDidNotSay(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("MAKO_HOME", dir)
	body := `{"node_id": "n", "name": "mbp", "p2p": {"mesh": {"net_id": 42, "reseed_certs": "/etc/c.crt", "floodfills": ["/srv/ff.json"]}}}`
	path, _ := config.Path()
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	m := newModel(cfg, "")
	d := draftFrom(m.cfg)
	if d.MeshExclusive || d.MeshReseedCerts != "/etc/c.crt" {
		t.Fatalf("draft = exclusive %v, reseed certs %q", d.MeshExclusive, d.MeshReseedCerts)
	}
	d.MeshFloodfills = "/srv/ff.json\n/srv/ff2.json"
	signal.Set(m.settings.Host, d)
	m.saveHost()
	again, err := config.Load()
	if err != nil || again.P2P.Mesh.Exclusive || !slices.Equal(again.P2P.Mesh.ReseedCerts, []string{"/etc/c.crt"}) {
		t.Fatalf("saved %+v, %v", again.P2P.Mesh, err)
	}
}

// exclusive written as "true" stays true through a save that fixes another
// field of the mesh.
func TestSaveHostKeepsExclusiveWrittenAsAString(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("MAKO_HOME", dir)
	body := `{"node_id": "n", "name": "mbp", "p2p": {"mesh": {"net_id": 42, "exclusive": "true", "floodfills": "/srv/ff.json"}}}`
	path, _ := config.Path()
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	m := newModel(cfg, "")
	d := draftFrom(m.cfg)
	if !d.MeshExclusive {
		t.Fatal("exclusive written as \"true\" shows as off")
	}
	d.MeshFloodfills = "/srv/ff.json\n/srv/ff2.json"
	signal.Set(m.settings.Host, d)
	m.saveHost()
	again, err := config.Load()
	if err != nil || !again.P2P.Mesh.Exclusive || again.P2P.Mesh.DecodeError() != nil {
		t.Fatalf("saved %+v, %v", again.P2P.Mesh, err)
	}
}

// Turning IVNP off keeps a mesh the page's fields were not edited for, so a
// mistake it held blocks no save; a save with IVNP on that would make one,
// clearing the listen address an advertised address needs, is refused.
func TestApplyKeepsAMeshItDidNotEdit(t *testing.T) {
	cfg := config.Config{Name: "mbp", P2P: config.P2P{Mesh: config.Mesh{NetID: 105}}}
	d := draftFrom(&cfg)
	d.P2P = false
	got, err := d.apply(cfg)
	if err != nil || !got.P2P.Disabled || got.P2P.Mesh.NetID != 105 {
		t.Fatalf("turning IVNP off beside a reserved net_id: %+v, %v", got.P2P, err)
	}
	cfg = config.Config{Name: "mbp", P2P: config.P2P{Listen: "0.0.0.0:4243", Mesh: config.Mesh{NetID: 42, Advertise: "203.0.113.7:4243"}}}
	d = draftFrom(&cfg)
	d.Listen = ""
	if _, err := d.apply(cfg); err == nil {
		t.Fatal("cleared the listen address the advertised address needs")
	}
}

// A net_id that does not read as a number shows as written, and a save of
// another mesh field is refused until it is put right, rather than saving
// no mesh.
func TestSaveHostKeepsANetIDThatDoesNotRead(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("MAKO_HOME", dir)
	body := `{"node_id": "n", "name": "mbp", "p2p": {"mesh": {"net_id": "4O", "exclusive": true, "floodfills": ["/srv/ff.json"]}}}`
	path, _ := config.Path()
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	d := draftFrom(cfg)
	if d.MeshNetID != "4O" {
		t.Fatalf("net_id shown as %q", d.MeshNetID)
	}
	d.MeshFloodfills = "/srv/ff2.json"
	if got, err := d.apply(*cfg); err == nil {
		t.Fatalf("saved %+v with a net_id that does not read", got.P2P.Mesh)
	}
}

// Settings refuses a floodfill the daemon would refuse at start, and saves
// an "exclusive": false written outright back as written.
func TestSaveHostChecksFloodfillsAndKeepsExclusiveFalse(t *testing.T) {
	cfg := config.Config{Name: "mbp", P2P: config.P2P{Mesh: config.Mesh{NetID: 42}}}
	for _, bad := range []string{"203.0.113.7:4243", "https://ff.example/mesh-router.json", strings.Repeat("a", 52) + ".b32.i2p"} {
		d := draftFrom(&cfg)
		d.MeshFloodfills = bad
		if _, err := d.apply(cfg); err == nil {
			t.Errorf("saved a floodfill of %q", bad)
		}
	}
	d := draftFrom(&cfg)
	d.MeshFloodfills = "/srv/not-there-yet.json"
	if _, err := d.apply(cfg); err != nil {
		t.Fatalf("a floodfill file not there yet: %v", err)
	}

	dir := t.TempDir()
	t.Setenv("MAKO_HOME", dir)
	path, _ := config.Path()
	if err := os.WriteFile(path, []byte(`{"node_id": "n", "name": "mbp", "p2p": {"mesh": {"net_id": 42, "exclusive": false}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	m := newModel(loaded, "")
	d = draftFrom(m.cfg)
	d.MeshAdvertise = ""
	d.MeshFloodfills = "/srv/ff.json"
	signal.Set(m.settings.Host, d)
	m.saveHost()
	saved, _ := os.ReadFile(path)
	if !strings.Contains(string(saved), `"exclusive": false`) {
		t.Fatalf("exclusive false was dropped:\n%s", saved)
	}
}

// Text pasted that is no RouterInfo, which Settings, linking no IVNP, saves,
// the daemon refuses at start. A net_id written as null refuses a save of
// another field.
func TestSaveHostChecksFloodfillRouterInfos(t *testing.T) {
	ri := bytes.Repeat([]byte{0xfb, 0xef, 0x01}, 200)
	cfg := config.Config{Name: "mbp", P2P: config.P2P{Mesh: config.Mesh{NetID: 42}}}
	d := draftFrom(&cfg)
	d.MeshFloodfills = base64.StdEncoding.EncodeToString(ri)
	got, err := d.apply(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p2p.MeshConfigFrom(got.P2P); err == nil {
		t.Fatal("the daemon takes inline text that is no RouterInfo")
	}

	dir := t.TempDir()
	t.Setenv("MAKO_HOME", dir)
	path, _ := config.Path()
	if err := os.WriteFile(path, []byte(`{"node_id": "n", "name": "mbp", "p2p": {"mesh": {"net_id": null, "exclusive": true}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	d = draftFrom(loaded)
	d.MeshFloodfills = "/srv/ff.json"
	if got, err := d.apply(*loaded); err == nil {
		t.Fatalf("saved %+v from a net_id written as null", got.P2P.Mesh)
	}
}

// meshRouterInfo is a signed RouterInfo of a router on mesh netID, as a
// floodfill's mesh-router.json carries.
func meshRouterInfo(t *testing.T, netID uint32) []byte {
	t.Helper()
	h, err := p2p.New(t.Context(), p2p.Config{
		Dir: t.TempDir(), Host: "127.0.0.1", ExplicitListen: true, NoNAT: true, Node: "ff", Name: "ff",
		Mesh: &p2p.MeshConfig{NetID: netID, Exclusive: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	_, ri, err := h.MeshRouterInfo()
	if err != nil {
		t.Fatal(err)
	}
	return ri
}

// A RouterInfo of another mesh pasted among the floodfills, which Settings,
// linking no IVNP, cannot tell, the daemon refuses at start.
func TestSaveHostRefusesARouterInfoOfAnotherMesh(t *testing.T) {
	cfg := config.Config{Name: "mbp", P2P: config.P2P{Mesh: config.Mesh{NetID: 42}}}
	d := draftFrom(&cfg)
	d.MeshFloodfills = base64.StdEncoding.EncodeToString(meshRouterInfo(t, 43))
	got, err := d.apply(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p2p.MeshConfigFrom(got.P2P); err == nil || !strings.Contains(err.Error(), "network 43") {
		t.Fatalf("a RouterInfo of mesh 43 on mesh 42: %v", err)
	}
}

// Turning Mesh only on beside an "exclusive": false written outright, then
// saving the shell alone, asks for no restart.
func TestSaveHostMeshOnlyOnThenShellAlone(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("MAKO_HOME", dir)
	path, _ := config.Path()
	if err := os.WriteFile(path, []byte(`{"node_id": "n", "name": "mbp", "p2p": {"mesh": {"net_id": 42, "exclusive": false}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	m := newModel(cfg, "")
	d := draftFrom(m.cfg)
	d.MeshExclusive = true
	signal.Set(m.settings.Host, d)
	m.saveHost()
	d = draftFrom(m.cfg)
	d.ShellArgs = "-l"
	signal.Set(m.settings.Host, d)
	m.saveHost()
	if note := signal.Peek(m.settings.HostNote); note != T("Saved. Sessions started from now on use it.") {
		t.Fatalf("note = %q", note)
	}
}

// A mesh whose net_id key is mistyped is not turned off by a save of its
// other fields; giving its ID lets the save through.
func TestSaveHostAMeshWithNoNetIDThatReads(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("MAKO_HOME", dir)
	path, _ := config.Path()
	if err := os.WriteFile(path, []byte(`{"node_id": "n", "name": "mbp", "p2p": {"mesh": {"netid": 42, "exclusive": true, "floodfills": ["/srv/ff.json"]}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	d := draftFrom(cfg)
	d.MeshFloodfills = "/srv/ff2.json"
	if got, err := d.apply(*cfg); err == nil {
		t.Fatalf("saved %+v with no network ID", got.P2P.Mesh)
	}
	d.MeshNetID = "42"
	got, err := d.apply(*cfg)
	if err != nil || got.P2P.Mesh.NetID != 42 || !got.P2P.Mesh.Exclusive {
		t.Fatalf("with its ID given: %+v, %v", got.P2P.Mesh, err)
	}
}

// A save of the shell alone reads none of the files the mesh names: a
// reseed certificate gone for a moment blocks it not.
func TestSaveHostShellAloneReadsNoMeshFiles(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	cfg := config.Default()
	cfg.P2P.Mesh = config.Mesh{NetID: 42, ReseedURLs: []string{"https://seed.example/i2pseeds.su3?netid=42"}, ReseedCerts: []string{"/gone/for/now.crt"}}
	m := newModel(cfg, "")
	d := draftFrom(m.cfg)
	d.ShellArgs = "-l"
	signal.Set(m.settings.Host, d)
	m.saveHost()
	if note := signal.Peek(m.settings.HostNote); note != T("Saved. Sessions started from now on use it.") {
		t.Fatalf("note = %q", note)
	}
}

// Clearing on the page a network ID it showed turns a mesh that did not
// read off, as the user asked.
func TestSaveHostClearingTheNetIDOfAMeshThatDoesNotRead(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("MAKO_HOME", dir)
	path, _ := config.Path()
	if err := os.WriteFile(path, []byte(`{"node_id": "n", "name": "mbp", "p2p": {"mesh": {"net_id": 42, "floodfills": "/srv/ff.json"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	d := draftFrom(cfg)
	if d.MeshNetID != "42" {
		t.Fatalf("net_id shown as %q", d.MeshNetID)
	}
	d.MeshNetID = ""
	got, err := d.apply(*cfg)
	if err != nil || got.P2P.Mesh.Enabled() {
		t.Fatalf("clearing the ID: %+v, %v", got.P2P.Mesh, err)
	}
}

// A mesh that reads but holds a mistake (a reserved network ID, an
// allowlist of no one) holds no save of the shell back; it is kept as
// written.
func TestSaveHostShellAloneBesideAMeshWithAMistake(t *testing.T) {
	for _, mesh := range []config.Mesh{
		{NetID: 105},
		{NetID: 42, Admission: "allowlist"},
		{NetID: 42, ReseedURLs: []string{"https://seed.example/i2pseeds.su3?netid=42"}},
	} {
		cfg := config.Config{Name: "mbp", P2P: config.P2P{Mesh: mesh}}
		d := draftFrom(&cfg)
		d.ShellArgs = "-l"
		got, err := d.apply(cfg)
		if err != nil || got.P2P.Mesh.NetID != mesh.NetID {
			t.Errorf("%+v: %v", mesh, err)
		}
	}
}

// A reseed certificate named by a relative path is the daemon's to find:
// the page, run from elsewhere, does not refuse the save for it.
func TestSaveHostLeavesRelativeCertificatesToTheDaemon(t *testing.T) {
	cfg := config.Config{Name: "mbp", P2P: config.P2P{Mesh: config.Mesh{NetID: 42,
		ReseedURLs: []string{"https://seed.example/i2pseeds.su3?netid=42"}, ReseedCerts: []string{"./reseed.crt"}}}}
	d := draftFrom(&cfg)
	d.MeshExclusive = true
	got, err := d.apply(cfg)
	if err != nil || !got.P2P.Mesh.Exclusive {
		t.Fatalf("%+v, %v", got.P2P.Mesh, err)
	}
}

// A relative reseed certificate is left to the daemon, but the floodfills
// beside it are still checked.
func TestSaveHostChecksFloodfillsBesideARelativeCertificate(t *testing.T) {
	cfg := config.Config{Name: "mbp", P2P: config.P2P{Mesh: config.Mesh{NetID: 42, ReseedCerts: []string{"./old.crt"}}}}
	d := draftFrom(&cfg)
	d.MeshFloodfills = "203.0.113.7:4243"
	if got, err := d.apply(cfg); err == nil {
		t.Fatalf("saved a floodfill of an address: %+v", got.P2P.Mesh)
	}
}

// A floodfill file named by a relative path is the daemon's to read: Settings
// saves it, and the daemon, from where it runs, refuses one whose signature
// fails. (That Settings reads no relative path is held in config's
// WithoutRelativeFiles tests: it checks no signature to tell here.)
func TestSaveHostLeavesRelativeFloodfillsToTheDaemon(t *testing.T) {
	wd, _ := os.Getwd()
	t.Cleanup(func() { os.Chdir(wd) })
	if err := os.Chdir(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	tampered := meshRouterInfo(t, 42)
	tampered[len(tampered)-1] ^= 1 // its signature fails
	if err := os.WriteFile("seed.dat", tampered, 0o600); err != nil {
		t.Fatal(err)
	}
	ri := base64.StdEncoding.EncodeToString(meshRouterInfo(t, 42))
	for _, entry := range []string{"./seed.dat", "seed.dat"} {
		cfg := config.Config{Name: "mbp", P2P: config.P2P{Mesh: config.Mesh{NetID: 42, Floodfills: []string{entry, ri}}}}
		d := draftFrom(&cfg)
		d.MeshExclusive = true
		got, err := d.apply(cfg)
		if err != nil || !got.P2P.Mesh.Exclusive {
			t.Errorf("%s: %+v, %v", entry, got.P2P.Mesh, err)
			continue
		}
		if _, err := p2p.MeshConfigFrom(got.P2P); err == nil || !strings.Contains(err.Error(), "floodfills[0]") || !strings.Contains(err.Error(), "signature") {
			t.Errorf("%s: the daemon tells the RouterInfo whose signature fails as %v", entry, err)
		}
	}
}

// A save of anything but the mesh writes it back as config.json holds it
// now: one made exclusive there since the window read it stays exclusive.
func TestASaveOfAnythingElseKeepsTheMeshOnDisk(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	cfg := config.Default()
	cfg.Name = "mbp"
	cfg.P2P.Mesh = config.Mesh{NetID: 42}
	if err := config.Save(cfg); err != nil {
		t.Fatal(err)
	}
	m := newModel(cfg, "")
	edited := *cfg
	edited.P2P.Mesh = config.Mesh{NetID: 42, Exclusive: true}
	if err := config.Save(&edited); err != nil {
		t.Fatal(err)
	}
	m.setHandoffBudget(8000)
	got, err := config.Load()
	if err != nil || !got.P2P.Mesh.ExclusiveEffective() {
		t.Fatalf("after a save of the handoff budget: %+v, %v", got.P2P.Mesh, err)
	}
	d := draftFrom(m.cfg)
	d.ShellArgs = "-l"
	signal.Set(m.settings.Host, d)
	m.saveHost()
	if got, err = config.Load(); err != nil || !got.P2P.Mesh.ExclusiveEffective() {
		t.Fatalf("after a save of the shell: %+v, %v", got.P2P.Mesh, err)
	}
}

// A save of the isolated home writes the mesh on disk but leaves the
// window's, so a later save of the shell, the page's mesh fields not
// edited, does not take the difference for an edit.
func TestASaveOfTheHomeThenTheShellKeepsTheMeshOnDisk(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	cfg := config.Default()
	cfg.Name = "mbp"
	cfg.P2P.Mesh = config.Mesh{NetID: 42}
	if err := config.Save(cfg); err != nil {
		t.Fatal(err)
	}
	m := newModel(cfg, "")
	edited := *cfg
	edited.P2P.Mesh = config.Mesh{NetID: 42, Exclusive: true}
	if err := config.Save(&edited); err != nil {
		t.Fatal(err)
	}
	m.persistIsolateHome(true)
	d := signal.Peek(m.settings.Host)
	d.ShellArgs = "-l"
	signal.Set(m.settings.Host, d)
	m.saveHost()
	got, err := config.Load()
	if err != nil || !got.P2P.Mesh.ExclusiveEffective() || !got.IsolateHome {
		t.Fatalf("after the home then the shell: %+v, %v (%s)", got.P2P.Mesh, err, signal.Peek(m.settings.HostNote))
	}
}

// A save that clears the listen address the mesh on disk advertises from
// is refused, though the window read the mesh without one.
func TestSaveHostChecksTheListenAgainstTheMeshOnDisk(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	cfg := config.Default()
	cfg.Name = "mbp"
	cfg.P2P.Listen = ":4243"
	cfg.P2P.Mesh = config.Mesh{NetID: 42}
	if err := config.Save(cfg); err != nil {
		t.Fatal(err)
	}
	m := newModel(cfg, "")
	edited := *cfg
	edited.P2P.Mesh = config.Mesh{NetID: 42, Advertise: "203.0.113.7:4243"}
	if err := config.Save(&edited); err != nil {
		t.Fatal(err)
	}
	d := signal.Peek(m.settings.Host)
	d.Listen = ""
	signal.Set(m.settings.Host, d)
	m.saveHost()
	got, err := config.Load()
	if err != nil || got.P2P.Listen != ":4243" {
		t.Fatalf("listen cleared beside an advertised address: %q, %v (%s)", got.P2P.Listen, err, signal.Peek(m.settings.HostNote))
	}
}

// A config.json with invalid JSON syntax is not written over by any save; a
// section with a wrong type ("name": 5) stays untouched as written while an
// unrelated section saves cleanly alongside it, and refuses a save of itself.
func TestASaveOverAConfigThatDoesNotReadIsRefused(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	cfg := config.Default()
	cfg.Name = "mbp"
	if err := config.Save(cfg); err != nil {
		t.Fatal(err)
	}
	m := newModel(cfg, "")
	path, _ := config.Path()

	// 1) Syntax-corrupt config.json refuses every save and stays byte-identical.
	corrupt := []byte(`{"name": "mbp", "p2p": {corrupt`)
	if err := os.WriteFile(path, corrupt, 0o600); err != nil {
		t.Fatal(err)
	}
	d := signal.Peek(m.settings.Host)
	d.ShellArgs = "-l"
	signal.Set(m.settings.Host, d)
	m.saveHost()
	m.setHandoffBudget(8000)
	m.persistIsolateHome(true)
	if body, _ := os.ReadFile(path); !bytes.Equal(body, corrupt) {
		t.Fatalf("syntax-corrupt file written over:\n%s", body)
	}

	// 2) A single undecodable section ("name": 5) is preserved as written when
	// saving unrelated sections, while editing Name itself is refused.
	brokenName := []byte(`{"name": 5, "p2p": {"mesh": {"net_id": 42, "exclusive": true}}}`)
	if err := os.WriteFile(path, brokenName, 0o600); err != nil {
		t.Fatal(err)
	}
	m.saveHost() // saves ShellArgs = "-l"
	m.setHandoffBudget(8000)
	m.persistIsolateHome(true)
	afterUnrelated, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(afterUnrelated, []byte(`"name": 5`)) || !bytes.Contains(afterUnrelated, []byte(`"exclusive": true`)) || !bytes.Contains(afterUnrelated, []byte(`"-l"`)) {
		t.Fatalf("broken name or exclusive mesh not preserved alongside unrelated saves:\n%s", afterUnrelated)
	}
	d = signal.Peek(m.settings.Host)
	d.Name = "overwrite-broken"
	signal.Set(m.settings.Host, d)
	m.saveHost()
	if body, _ := os.ReadFile(path); !bytes.Equal(body, afterUnrelated) {
		t.Fatalf("edit of broken name section overwrote file:\n%s", body)
	}
}

// A reseed certificate is always a path: one relative without an extension
// is the daemon's to read too.
func TestSaveHostLeavesARelativeCertificateWithoutAnExtension(t *testing.T) {
	wd, _ := os.Getwd()
	t.Cleanup(func() { os.Chdir(wd) })
	if err := os.Chdir(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{Name: "mbp", P2P: config.P2P{Mesh: config.Mesh{NetID: 42,
		ReseedURLs: []string{"https://seed.example/i2pseeds.su3?netid=42"}, ReseedCerts: []string{"CompanyCA"}}}}
	d := draftFrom(&cfg)
	d.MeshExclusive = true
	if got, err := d.apply(cfg); err != nil || !got.P2P.Mesh.Exclusive {
		t.Fatalf("%+v, %v", got.P2P.Mesh, err)
	}
}

// An absolute certificate is checked though the only router allowed is a
// relative floodfill's, left to the daemon.
func TestSaveHostChecksAnAbsoluteCertificateBesideARelativeAllowedSeed(t *testing.T) {
	cfg := config.Config{Name: "mbp", P2P: config.P2P{Mesh: config.Mesh{NetID: 42,
		Floodfills: []string{"./seed.json"}, Admission: config.MeshAdmissionAllowlist,
		ReseedURLs: []string{"https://seed.example/i2pseeds.su3?netid=42"}, ReseedCerts: []string{filepath.Join(t.TempDir(), "gone.crt")}}}}
	d := draftFrom(&cfg)
	d.MeshExclusive = true
	if got, err := d.apply(cfg); err == nil {
		t.Fatalf("saved with a certificate not there: %+v", got.P2P.Mesh)
	}
}

// A sync read while the page's draft is edited elsewhere than its mesh
// fields gives the draft the mesh read now: its save keeps the mesh on disk.
func TestASyncWhileTheDraftIsEditedKeepsTheMeshOnDisk(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	cfg := config.Default()
	cfg.Name = "mbp"
	cfg.P2P.Mesh = config.Mesh{NetID: 42}
	if err := config.Save(cfg); err != nil {
		t.Fatal(err)
	}
	m := newModel(cfg, "")
	d := signal.Peek(m.settings.Host)
	d.Name = "renamed"
	signal.Set(m.settings.Host, d)
	edited := *cfg
	edited.P2P.Mesh = config.Mesh{NetID: 42, Exclusive: true}
	if err := config.Save(&edited); err != nil {
		t.Fatal(err)
	}
	m.reloadSyncedConfig()
	if signal.Peek(m.settings.Host).Name != "renamed" {
		t.Fatal("the draft's edit was lost")
	}
	m.saveHost()
	got, err := config.Load()
	if err != nil || !got.P2P.Mesh.ExclusiveEffective() || got.Name != "renamed" {
		t.Fatalf("after a sync then a save: %+v, %q, %v (%s)", got.P2P.Mesh, got.Name, err, signal.Peek(m.settings.HostNote))
	}
}

// Two saves of the shell beside a mesh that does not read ask no restart:
// the mesh, written back indented, reads again the same.
func TestTwoSavesOfTheShellBesideAMeshThatDoesNotRead(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	path, _ := config.Path()
	if err := os.WriteFile(path, []byte(`{"node_id":"n","name":"mbp","p2p":{"mesh":{"net_id":42,"floodfills":"/srv/ff.json"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	m := newModel(cfg, "")
	for _, args := range []string{"-l", "-i"} {
		d := signal.Peek(m.settings.Host)
		d.ShellArgs = args
		signal.Set(m.settings.Host, d)
		m.saveHost()
		if note := signal.Peek(m.settings.HostNote); note != T("Saved. Sessions started from now on use it.") {
			t.Fatalf("save of %s: %q", args, note)
		}
	}
}

// onDisk is cfg written as config.json, under the MAKO_HOME the test set,
// for a window to read and save into.
func onDisk(t *testing.T, cfg *config.Config) *config.Config {
	t.Helper()
	if os.Getenv("MAKO_HOME") == "" {
		t.Fatal("onDisk without MAKO_HOME")
	}
	if err := config.Save(cfg); err != nil {
		t.Fatal(err)
	}
	return cfg
}

// A save made while config.json was changed since the window read it keeps
// what changed there in the fields the page did not edit, with a sync read
// between or not: the floodfills edited, "Mesh only" turned on in the file.
func TestSaveHostMergesWithTheFileAsItIsNow(t *testing.T) {
	for _, sync := range []bool{false, true} {
		t.Setenv("MAKO_HOME", t.TempDir())
		cfg := config.Default()
		cfg.Name = "mbp"
		cfg.P2P.Mesh = config.Mesh{NetID: 42}
		m := newModel(onDisk(t, cfg), "")
		d := signal.Peek(m.settings.Host)
		d.MeshFloodfills = "/srv/ff.json"
		signal.Set(m.settings.Host, d)
		edited := *cfg
		edited.P2P.Mesh = config.Mesh{NetID: 42, Exclusive: true}
		if err := config.Save(&edited); err != nil {
			t.Fatal(err)
		}
		if sync {
			m.reloadSyncedConfig()
		}
		m.saveHost()
		got, err := config.Load()
		if err != nil || !got.P2P.Mesh.Exclusive || len(got.P2P.Mesh.Floodfills) != 1 {
			t.Fatalf("sync %v: %+v, %v (%s)", sync, got.P2P.Mesh, err, signal.Peek(m.settings.HostNote))
		}
	}
}

// A listen address set in the file since the window read it, which the
// mesh there advertises from, is kept by a save of the shell, of the
// handoff budget, of an MCP server or of the isolated home.
func TestSavesKeepTheListenTheMeshOnDiskNeeds(t *testing.T) {
	for _, save := range []func(*model){
		func(m *model) {
			d := signal.Peek(m.settings.Host)
			d.ShellArgs = "-l"
			signal.Set(m.settings.Host, d)
			m.saveHost()
		},
		func(m *model) { m.setHandoffBudget(8000) },
		func(m *model) { m.persistIsolateHome(true) },
		func(m *model) {
			on := true
			m.saveMCPServer("team", mcp.Server{Enabled: &on})
		},
	} {
		t.Setenv("MAKO_HOME", t.TempDir())
		cfg := config.Default()
		cfg.Name = "mbp"
		m := newModel(onDisk(t, cfg), "")
		edited := *cfg
		edited.P2P.Listen = ":4243"
		edited.P2P.Mesh = config.Mesh{NetID: 42, Advertise: "203.0.113.7:4243", Exclusive: true, Floodfills: []string{"/srv/ff.json"}}
		if err := config.Save(&edited); err != nil {
			t.Fatal(err)
		}
		save(m)
		got, err := config.Load()
		if err != nil || got.P2P.Listen != ":4243" || got.P2P.ValidateMesh() != nil {
			t.Fatalf("listen %q, %v, %v", got.P2P.Listen, got.P2P.ValidateMesh(), err)
		}
	}
}

// Two saves of the shell beside a mesh written twice on one line ask no
// restart: its blocks, written back indented, read again the same.
func TestTwoSavesOfTheShellBesideAMeshWrittenTwice(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	path, _ := config.Path()
	if err := os.WriteFile(path, []byte(`{"node_id":"n","name":"mbp","p2p":{"mesh":{"net_id":42,"exclusive":true},"mesh":{"net_id":43}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	m := newModel(cfg, "")
	for _, args := range []string{"-l", "-i"} {
		d := signal.Peek(m.settings.Host)
		d.ShellArgs = args
		signal.Set(m.settings.Host, d)
		m.saveHost()
		if note := signal.Peek(m.settings.HostNote); note != T("Saved. Sessions started from now on use it.") {
			t.Fatalf("save of %s: %q", args, note)
		}
	}
}

// A save with config.json removed since the window read it saves the
// window's, not the defaults a read writes in its place.
func TestSaveHostWithTheFileRemovedSavesTheWindows(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	cfg := config.Default()
	cfg.Name = "mbp"
	cfg.P2P.Mesh = config.Mesh{NetID: 42, Exclusive: true}
	m := newModel(onDisk(t, cfg), "")
	path, _ := config.Path()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	d := signal.Peek(m.settings.Host)
	d.ShellArgs = "-l"
	signal.Set(m.settings.Host, d)
	m.saveHost()
	got, err := config.Load()
	if err != nil || got.NodeID != cfg.NodeID || !got.P2P.Mesh.Exclusive || got.P2P.Mesh.NetID != 42 {
		t.Fatalf("%q %+v, %v (%s)", got.NodeID, got.P2P.Mesh, err, signal.Peek(m.settings.HostNote))
	}
}

// A network ID edited on the page while the file came to write it so it no
// longer reads (as a string) is refused, the file's mesh kept closed, to be
// seen first.
func TestSaveHostRefusesAnIDEditOverAnIDTheFileWroteAsAString(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	cfg := config.Default()
	cfg.Name = "mbp"
	cfg.P2P.Mesh = config.Mesh{NetID: 41, Floodfills: []string{"/srv/ff.json"}}
	m := newModel(onDisk(t, cfg), "")
	d := signal.Peek(m.settings.Host)
	d.MeshNetID = "42"
	signal.Set(m.settings.Host, d)
	path, _ := config.Path()
	body, _ := os.ReadFile(path)
	body = bytes.Replace(body, []byte(`"net_id": 41`), []byte(`"net_id": "42"`), 1)
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	m.saveHost()
	got, err := config.Load()
	if err != nil || got.P2P.Mesh.DecodeError() == nil || !got.P2P.Mesh.ExclusiveEffective() {
		t.Fatalf("mesh saved as %+v, %v (%s)", got.P2P.Mesh, err, signal.Peek(m.settings.HostNote))
	}
}

// Clearing on the page the network ID it read leaves the mesh, though the
// file's mesh has no network ID that reads since.
func TestSaveHostClearingTheNetIDTheFileLostSince(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	cfg := config.Default()
	cfg.Name = "mbp"
	cfg.P2P.Mesh = config.Mesh{NetID: 42, Floodfills: []string{"/srv/ff.json"}}
	m := newModel(onDisk(t, cfg), "")
	d := signal.Peek(m.settings.Host)
	d.MeshNetID = ""
	signal.Set(m.settings.Host, d)
	path, _ := config.Path()
	body, _ := os.ReadFile(path)
	body = bytes.Replace(body, []byte(`"net_id": 42,`), []byte(`"exclusive": true, "floodfills": "./ff.json",`), 1)
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	m.saveHost()
	got, err := config.Load()
	if err != nil || got.P2P.Mesh.Enabled() {
		t.Fatalf("mesh saved as %+v, %v (%s)", got.P2P.Mesh, err, signal.Peek(m.settings.HostNote))
	}
}

// A mesh field edited on the page, the network ID not, while the file's
// network ID came not to read since (a typo of its key), is refused, not
// saved as a mesh turned off: an exclusive mesh is not opened by it.
func TestSaveHostRefusesTurningOffAMeshWhoseIDTheFileLost(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	cfg := config.Default()
	cfg.Name = "mbp"
	cfg.P2P.Listen = ":4243"
	cfg.P2P.Mesh = config.Mesh{NetID: 42, Exclusive: true, Floodfills: []string{"/srv/ff.json"}}
	m := newModel(onDisk(t, cfg), "")
	d := signal.Peek(m.settings.Host)
	d.MeshAdvertise = "203.0.113.7:4243"
	signal.Set(m.settings.Host, d)
	path, _ := config.Path()
	body, _ := os.ReadFile(path)
	body = bytes.Replace(body, []byte(`"net_id": 42`), []byte(`"netid": 42`), 1)
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	m.saveHost()
	got, err := config.Load()
	if err != nil || !got.P2P.Mesh.ExclusiveEffective() || got.P2P.Mesh.DecodeError() == nil {
		t.Fatalf("mesh saved as %+v, %v (%s)", got.P2P.Mesh, err, signal.Peek(m.settings.HostNote))
	}
}

// Turning IVNP off, while the file's mesh came to have a network ID that
// does not read since: with a mesh field edited in the same save it is
// refused, as a mesh written of no ID would open the public overlays once
// IVNP is on; alone it is saved, the file's mesh kept as it is, closed, so
// that turning IVNP on again opens nothing either.
func TestSaveHostTurnsIVNPOffBesideAMeshWhoseIDTheFileLost(t *testing.T) {
	for _, broken := range []string{`"netid": 42`, `"net_id": null`} {
		t.Setenv("MAKO_HOME", t.TempDir())
		cfg := config.Default()
		cfg.Name = "mbp"
		cfg.P2P.Listen = ":4243"
		cfg.P2P.Mesh = config.Mesh{NetID: 42, Exclusive: true, Floodfills: []string{"/srv/ff.json"}}
		m := newModel(onDisk(t, cfg), "")
		path, _ := config.Path()
		body, _ := os.ReadFile(path)
		body = bytes.Replace(body, []byte(`"net_id": 42`), []byte(broken), 1)
		if err := os.WriteFile(path, body, 0o600); err != nil {
			t.Fatal(err)
		}
		d := signal.Peek(m.settings.Host)
		d.P2P = false
		d.MeshAdvertise = "203.0.113.7:4243"
		signal.Set(m.settings.Host, d)
		m.saveHost()
		if got, _ := config.Load(); got.P2P.Disabled {
			t.Fatalf("%s: turned off beside a mesh edit (%s)", broken, signal.Peek(m.settings.HostNote))
		}
		m.revertHost()
		d = signal.Peek(m.settings.Host)
		d.P2P = false
		signal.Set(m.settings.Host, d)
		m.saveHost()
		got, err := config.Load()
		if err != nil || !got.P2P.Disabled || !got.P2P.Mesh.ExclusiveEffective() {
			t.Fatalf("%s: off as %+v, %v (%s)", broken, got.P2P, err, signal.Peek(m.settings.HostNote))
		}
		d = signal.Peek(m.settings.Host)
		d.P2P = true
		signal.Set(m.settings.Host, d)
		m.saveHost()
		if got, err = config.Load(); err != nil || got.P2P.Disabled || !got.P2P.Mesh.ExclusiveEffective() || got.P2P.Mesh.DecodeError() == nil {
			t.Fatalf("%s: on again as %+v, %v (%s)", broken, got.P2P.Mesh, err, signal.Peek(m.settings.HostNote))
		}
	}
}

// Spaces typed into a blank network ID edit nothing: a mesh whose ID no
// longer reads is not turned off by them.
func TestSaveHostSpacesInABlankNetIDEditNothing(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	path, _ := config.Path()
	if err := os.WriteFile(path, []byte(`{"node_id":"n","name":"mbp","p2p":{"listen":":4243","mesh":{"netid":42,"exclusive":true}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	m := newModel(cfg, "")
	d := signal.Peek(m.settings.Host)
	d.MeshNetID = "  "
	signal.Set(m.settings.Host, d)
	m.saveHost()
	got, _ := config.Load()
	if !got.P2P.Mesh.ExclusiveEffective() || got.P2P.Mesh.DecodeError() == nil {
		t.Fatalf("mesh saved as %+v (%s)", got.P2P.Mesh, signal.Peek(m.settings.HostNote))
	}
}

// Spaces typed into a blank network ID are no edit: a mesh set in the file
// since, one that reads or one that does not, is saved as the file has it,
// a sync read between or not.
func TestSaveHostSpacesInABlankNetIDTakeTheFilesMesh(t *testing.T) {
	for _, mesh := range []string{`{"net_id": 42, "exclusive": true}`, `{"net_id": "42", "exclusive": true}`} {
		for _, sync := range []bool{false, true} {
			t.Setenv("MAKO_HOME", t.TempDir())
			cfg := config.Default()
			cfg.Name = "mbp"
			m := newModel(onDisk(t, cfg), "")
			d := signal.Peek(m.settings.Host)
			d.MeshNetID = " "
			signal.Set(m.settings.Host, d)
			path, _ := config.Path()
			body, _ := os.ReadFile(path)
			body = bytes.Replace(body, []byte(`"name": "mbp",`), []byte(`"name": "mbp", "p2p": {"mesh": `+mesh+`},`), 1)
			if err := os.WriteFile(path, body, 0o600); err != nil {
				t.Fatal(err)
			}
			if sync {
				m.reloadSyncedConfig()
			}
			m.saveHost()
			got, err := config.Load()
			if err != nil || !got.P2P.Mesh.ExclusiveEffective() || !got.P2P.Mesh.Enabled() {
				t.Fatalf("%s, sync %v: mesh saved as %+v, %v (%s)", mesh, sync, got.P2P.Mesh, err, signal.Peek(m.settings.HostNote))
			}
		}
	}
}

// A mesh field edited on the page while the file's mesh came not to read
// since is refused, not written over it as a mesh that reads, open.
func TestSaveHostRefusesAMeshEditOverOneThatNoLongerReads(t *testing.T) {
	for _, broken := range []string{`"reseed_urls": 5,`, `"floodfills": ["/srv/ff-a.json"],`} {
		t.Setenv("MAKO_HOME", t.TempDir())
		cfg := config.Default()
		cfg.Name = "mbp"
		cfg.P2P.Listen = ":4243"
		cfg.P2P.Mesh = config.Mesh{NetID: 42, Floodfills: []string{"/srv/ff-b.json"}}
		m := newModel(onDisk(t, cfg), "")
		d := signal.Peek(m.settings.Host)
		d.MeshAdvertise = "203.0.113.7:4243"
		signal.Set(m.settings.Host, d)
		path, _ := config.Path()
		body, _ := os.ReadFile(path)
		body = bytes.Replace(body, []byte(`"net_id": 42,`), []byte(`"net_id": 42, `+broken), 1)
		if err := os.WriteFile(path, body, 0o600); err != nil {
			t.Fatal(err)
		}
		if c, _ := config.Load(); c.P2P.Mesh.DecodeError() == nil {
			t.Fatalf("%s: the file's mesh still reads", broken)
		}
		m.saveHost()
		got, _ := config.Load()
		if got.P2P.Mesh.DecodeError() == nil || !got.P2P.Mesh.ExclusiveEffective() {
			t.Fatalf("%s: mesh saved as %+v (%s)", broken, got.P2P.Mesh, signal.Peek(m.settings.HostNote))
		}
		if note := signal.Peek(m.settings.HostNote); note != T("p2p.mesh in config.json no longer reads since Settings read it: revert to see it, then edit it again") {
			t.Fatalf("%s: note %q", broken, note)
		}
		// The revert the note asks for shows the mesh that does not read.
		before := meshRouterText(m.cfg.P2P)
		m.revertHost()
		if m.cfg.P2P.Mesh.DecodeError() == nil || meshRouterText(m.cfg.P2P) == before {
			t.Fatalf("%s: after a revert the page shows %q", broken, meshRouterText(m.cfg.P2P))
		}
	}
}

// Spaces or blank lines typed into a p2p field are no edit: what the file
// set there since is kept.
func TestSaveHostSpacesInAP2PFieldTakeTheFiles(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	cfg := config.Default()
	cfg.Name = "mbp"
	cfg.P2P.Mesh = config.Mesh{NetID: 42, Exclusive: true, Floodfills: []string{"/srv/a.json"}}
	m := newModel(onDisk(t, cfg), "")
	d := signal.Peek(m.settings.Host)
	d.MeshNetID = "42 "
	d.MeshFloodfills = "/srv/a.json\n\n "
	signal.Set(m.settings.Host, d)
	edited, _ := config.Load()
	edited.P2P.Mesh = config.Mesh{NetID: 43, Exclusive: true, Floodfills: []string{"/srv/a.json", "/srv/b.json"}}
	if err := config.Save(edited); err != nil {
		t.Fatal(err)
	}
	m.saveHost()
	got, _ := config.Load()
	if got.P2P.Mesh.NetID != 43 || len(got.P2P.Mesh.Floodfills) != 2 || !got.P2P.Mesh.Exclusive {
		t.Fatalf("mesh saved as %+v (%s)", got.P2P.Mesh, signal.Peek(m.settings.HostNote))
	}
}

// Mesh edits held while a sync reads a mesh that no longer reads are not
// saved over it until a revert shows it; after the revert, an edit of what
// is shown is saved.
func TestASyncReadingABrokenMeshHoldsTheEditsBack(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	cfg := config.Default()
	cfg.Name = "mbp"
	cfg.P2P.Listen = ":4243"
	cfg.P2P.Mesh = config.Mesh{NetID: 42, Floodfills: []string{"/srv/ff.json"}}
	m := newModel(onDisk(t, cfg), "")
	d := signal.Peek(m.settings.Host)
	d.MeshAdvertise = "203.0.113.7:4243"
	signal.Set(m.settings.Host, d)
	path, _ := config.Path()
	body, _ := os.ReadFile(path)
	body = bytes.Replace(body, []byte(`"net_id": 42,`), []byte(`"net_id": 42, "reseed_urls": 5,`), 1)
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	m.reloadSyncedConfig()
	m.saveHost()
	if got, _ := config.Load(); got.P2P.Mesh.DecodeError() == nil || !got.P2P.Mesh.ExclusiveEffective() {
		t.Fatalf("saved over the break: %+v (%s)", got.P2P.Mesh, signal.Peek(m.settings.HostNote))
	}
	m.revertHost()
	d = signal.Peek(m.settings.Host)
	d.MeshExclusive = true
	signal.Set(m.settings.Host, d)
	m.saveHost()
	if got, _ := config.Load(); got.P2P.Mesh.DecodeError() != nil || !got.P2P.Mesh.Exclusive || got.P2P.Mesh.NetID != 42 {
		t.Fatalf("after a revert: %+v, %v (%s)", got.P2P.Mesh, got.P2P.Mesh.DecodeError(), signal.Peek(m.settings.HostNote))
	}
}

// A revert after a refused save shows the file's mesh as it is now.
func TestRevertShowsTheFilesMeshNow(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	cfg := config.Default()
	cfg.Name = "mbp"
	cfg.P2P.Mesh = config.Mesh{NetID: 42, Floodfills: []string{"/srv/ff.json"}}
	m := newModel(onDisk(t, cfg), "")
	path, _ := config.Path()
	body, _ := os.ReadFile(path)
	body = bytes.Replace(body, []byte(`"net_id": 42`), []byte(`"net_id": "43"`), 1)
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	m.revertHost()
	if got := signal.Peek(m.settings.Host).MeshNetID; got != "43" {
		t.Fatalf("network ID shown as %q", got)
	}
}

// Spaces typed into a blank network ID leave the save bar off.
func TestSpacesInABlankNetIDAreNothingToSave(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	cfg := config.Default()
	cfg.Name = "mbp"
	m := newModel(onDisk(t, cfg), "")
	d := signal.Peek(m.settings.Host)
	d.MeshNetID = " "
	if m.settings.dirty(d, signal.Peek(m.settings.AgentDraft)) {
		t.Fatal("spaces in a blank network ID are something to save")
	}
}

// A mesh edit is refused over a mesh that does not read written otherwise
// than the one, not reading either, Settings read.
func TestSaveHostRefusesAMeshEditOverAnotherBrokenMesh(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	path, _ := config.Path()
	if err := os.WriteFile(path, []byte(`{"node_id":"n","name":"mbp","p2p":{"listen":":4243","mesh":{"net_id":42,"reseed_urls":5,"exclusive":false}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	m := newModel(cfg, "")
	d := signal.Peek(m.settings.Host)
	d.MeshAdvertise = "203.0.113.7:4243"
	signal.Set(m.settings.Host, d)
	if err := os.WriteFile(path, []byte(`{"node_id":"n","name":"mbp","p2p":{"listen":":4243","mesh":{"net_id":42,"floodfills":["/srv/ff-a.json"],"floodfills":["/srv/ff-b.json"]}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	m.saveHost()
	got, _ := config.Load()
	if got.P2P.Mesh.DecodeError() == nil || !got.P2P.Mesh.ExclusiveEffective() {
		t.Fatalf("mesh saved as %+v (%s)", got.P2P.Mesh, signal.Peek(m.settings.HostNote))
	}
}

// Mesh edits the file came to agree with by a sync hold nothing back: a new
// edit of what the page then shows is saved.
func TestASyncAgreeingWithTheMeshEditsHoldsNothingBack(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	cfg := config.Default()
	cfg.Name = "mbp"
	cfg.P2P.Mesh = config.Mesh{NetID: 42, Floodfills: []string{"/srv/a.json"}}
	m := newModel(onDisk(t, cfg), "")
	d := signal.Peek(m.settings.Host)
	d.MeshFloodfills = "/srv/b.json"
	signal.Set(m.settings.Host, d)
	path, _ := config.Path()
	if err := os.WriteFile(path, []byte(`{"node_id":"`+cfg.NodeID+`","name":"mbp","p2p":{"mesh":{"net_id":42,"floodfills":["/srv/b.json"],"reseed_certs":"/x.crt"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	m.reloadSyncedConfig()
	if m.settings.meshEditsOverABreak {
		t.Fatal("edits the file agrees with hold the page back")
	}
	d = signal.Peek(m.settings.Host)
	d.MeshReseedCerts = "/y.crt"
	signal.Set(m.settings.Host, d)
	m.saveHost()
	got, _ := config.Load()
	if got.P2P.Mesh.DecodeError() != nil || !slices.Equal(got.P2P.Mesh.ReseedCerts, []string{"/y.crt"}) {
		t.Fatalf("mesh saved as %+v, %v (%s)", got.P2P.Mesh, got.P2P.Mesh.DecodeError(), signal.Peek(m.settings.HostNote))
	}
}

// A revert puts the drafts back though config.json does not read, and says
// so.
func TestRevertPutsTheDraftsBackThoughTheFileDoesNotRead(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	cfg := config.Default()
	cfg.Name = "mbp"
	m := newModel(onDisk(t, cfg), "")
	d := signal.Peek(m.settings.Host)
	d.Name = "renamed"
	signal.Set(m.settings.Host, d)
	path, _ := config.Path()
	if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	m.revertHost()
	if signal.Peek(m.settings.Host).Name != "mbp" || signal.Peek(m.settings.HostNote) == "" {
		t.Fatalf("after a revert: name %q, note %q", signal.Peek(m.settings.Host).Name, signal.Peek(m.settings.HostNote))
	}
}

// Mesh edits held over a break by a sync, then put back by hand and made
// again over the mesh then shown, are the user's to save.
func TestMeshEditsMadeOverTheBreakShownAreSaved(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	cfg := config.Default()
	cfg.Name = "mbp"
	cfg.P2P.Listen = ":4243"
	cfg.P2P.Mesh = config.Mesh{NetID: 42, Floodfills: []string{"/srv/ff.json"}}
	m := newModel(onDisk(t, cfg), "")
	d := signal.Peek(m.settings.Host)
	d.MeshAdvertise = "203.0.113.7:4243"
	signal.Set(m.settings.Host, d)
	path, _ := config.Path()
	body, _ := os.ReadFile(path)
	body = bytes.Replace(body, []byte(`"net_id": 42,`), []byte(`"net_id": 42, "reseed_urls": 5,`), 1)
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	m.reloadSyncedConfig()
	if !m.settings.meshEditsOverABreak {
		t.Fatal("the edits are not held")
	}
	d = draftFrom(m.cfg) // put back by hand
	d.MeshExclusive = true
	signal.Set(m.settings.Host, d)
	m.saveHost()
	if got, _ := config.Load(); got.P2P.Mesh.DecodeError() != nil || !got.P2P.Mesh.Exclusive {
		t.Fatalf("mesh saved as %+v (%s)", got.P2P.Mesh, signal.Peek(m.settings.HostNote))
	}
}

// A sync that reads a mesh that reads, or the page unedited, clears the
// mark of mesh edits held over a break.
func TestASyncClearsTheMarkOfHeldMeshEdits(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	cfg := config.Default()
	cfg.Name = "mbp"
	m := newModel(onDisk(t, cfg), "")
	m.settings.meshEditsOverABreak = true
	m.reloadSyncedConfig()
	if m.settings.meshEditsOverABreak {
		t.Fatal("a sync of an unedited page left the mark")
	}
}

// A sync that reads a change elsewhere than the p2p fields, the page holding
// only spaces typed into one, shows it, and leaves nothing to save.
func TestASyncOverSpacesInAP2PFieldShowsTheFile(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	cfg := config.Default()
	cfg.Name = "mbp"
	m := newModel(onDisk(t, cfg), "")
	d := signal.Peek(m.settings.Host)
	d.MeshNetID = " "
	signal.Set(m.settings.Host, d)
	edited, _ := config.Load()
	edited.Name = "renamed"
	if err := config.Save(edited); err != nil {
		t.Fatal(err)
	}
	m.reloadSyncedConfig()
	if signal.Peek(m.settings.Host).Name != "renamed" || m.settings.dirty(signal.Peek(m.settings.Host), signal.Peek(m.settings.AgentDraft)) {
		t.Fatalf("after a sync: name %q, dirty %v", signal.Peek(m.settings.Host).Name, m.settings.dirty(signal.Peek(m.settings.Host), signal.Peek(m.settings.AgentDraft)))
	}
}

// Spaces added to mesh edits held over a break do not lift the hold.
func TestSpacesOnHeldMeshEditsHoldThemStill(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	cfg := config.Default()
	cfg.Name = "mbp"
	cfg.P2P.Listen = ":4243"
	cfg.P2P.Mesh = config.Mesh{NetID: 42, Floodfills: []string{"/srv/ff.json"}}
	m := newModel(onDisk(t, cfg), "")
	d := signal.Peek(m.settings.Host)
	d.MeshAdvertise = "203.0.113.7:4243"
	signal.Set(m.settings.Host, d)
	path, _ := config.Path()
	body, _ := os.ReadFile(path)
	body = bytes.Replace(body, []byte(`"net_id": 42,`), []byte(`"net_id": 42, "reseed_urls": 5,`), 1)
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	m.reloadSyncedConfig()
	d = signal.Peek(m.settings.Host)
	d.MeshAdvertise += " "
	d.MeshFloodfills += "\n"
	signal.Set(m.settings.Host, d)
	m.saveHost()
	if got, _ := config.Load(); got.P2P.Mesh.DecodeError() == nil || !got.P2P.Mesh.ExclusiveEffective() {
		t.Fatalf("saved over the break: %+v (%s)", got.P2P.Mesh, signal.Peek(m.settings.HostNote))
	}
}

// A network ID edited to what a sync then reads, written otherwise (042 for
// 42), is no longer an edit: a change in the file after it is kept.
func TestANetIDWrittenOtherwiseAgreesWithASync(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	cfg := config.Default()
	cfg.Name = "mbp"
	cfg.P2P.Mesh = config.Mesh{NetID: 41, Floodfills: []string{"/srv/ff.json"}}
	m := newModel(onDisk(t, cfg), "")
	d := signal.Peek(m.settings.Host)
	d.MeshNetID = "042"
	signal.Set(m.settings.Host, d)
	write := func(id int) {
		c, _ := config.Load()
		c.P2P.Mesh.NetID = id
		if err := config.Save(c); err != nil {
			t.Fatal(err)
		}
	}
	write(42)
	m.reloadSyncedConfig()
	write(43)
	m.reloadSyncedConfig()
	d = signal.Peek(m.settings.Host)
	d.Name = "renamed"
	signal.Set(m.settings.Host, d)
	m.saveHost()
	if got, _ := config.Load(); got.P2P.Mesh.NetID != 43 {
		t.Fatalf("network ID saved as %d (%s)", got.P2P.Mesh.NetID, signal.Peek(m.settings.HostNote))
	}
}

// A held mesh edit stays held though another mesh field is edited since:
// "Mesh only" turned off over a break is not saved with a floodfill added.
func TestAHeldMeshEditStaysHeldBesideAnotherEdit(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	cfg := config.Default()
	cfg.Name = "mbp"
	cfg.P2P.Mesh = config.Mesh{NetID: 42, Exclusive: true, Floodfills: []string{"/srv/ff.json"}}
	m := newModel(onDisk(t, cfg), "")
	d := signal.Peek(m.settings.Host)
	d.MeshExclusive = false
	signal.Set(m.settings.Host, d)
	path, _ := config.Path()
	body, _ := os.ReadFile(path)
	body = bytes.Replace(body, []byte(`"net_id": 42,`), []byte(`"net_id": 42, "reseed_urls": 5,`), 1)
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	m.reloadSyncedConfig()
	m.saveHost()
	d = signal.Peek(m.settings.Host)
	d.MeshFloodfills += "\n/srv/ff2.json"
	signal.Set(m.settings.Host, d)
	m.saveHost()
	if got, _ := config.Load(); !got.P2P.Mesh.ExclusiveEffective() {
		t.Fatalf("saved off over the break: %+v (%s)", got.P2P.Mesh, signal.Peek(m.settings.HostNote))
	}
}

// An allowed router pasted in standard base64 agrees with the same hash a
// sync reads: a change in the file after it is kept.
func TestAnAllowedRouterPastedOtherwiseAgreesWithASync(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	b := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0xff}, 32))
	c := config.EncodeRouterHash([32]byte{7})
	cfg := config.Default()
	cfg.Name = "mbp"
	cfg.P2P.Mesh = config.Mesh{NetID: 42, Floodfills: []string{"/srv/ff.json"}}
	m := newModel(onDisk(t, cfg), "")
	d := signal.Peek(m.settings.Host)
	d.MeshAllowed = b
	signal.Set(m.settings.Host, d)
	write := func(h string) {
		e, _ := config.Load()
		e.P2P.Mesh.AllowRouters = []string{h}
		if err := config.Save(e); err != nil {
			t.Fatal(err)
		}
	}
	write(b)
	m.reloadSyncedConfig()
	write(c)
	m.reloadSyncedConfig()
	d = signal.Peek(m.settings.Host)
	d.Name = "renamed"
	signal.Set(m.settings.Host, d)
	m.saveHost()
	got, _ := config.Load()
	if len(got.P2P.Mesh.AllowRouters) != 1 || routerHash(got.P2P.Mesh.AllowRouters[0]) != c {
		t.Fatalf("allowlist saved as %v (%s)", got.P2P.Mesh.AllowRouters, signal.Peek(m.settings.HostNote))
	}
}

// A mesh written twice as two mesh keys and one written as a list of the
// same two blocks are written otherwise.
func TestSameMeshWrittenTellsKeysFromAList(t *testing.T) {
	var twice, list config.P2P
	if err := json.Unmarshal([]byte(`{"mesh":{"net_id":42},"mesh":{"net_id":42}}`), &twice); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(`{"mesh":[{"net_id":42},{"net_id":42}]}`), &list); err != nil {
		t.Fatal(err)
	}
	if sameMeshWritten(twice.Mesh, list.Mesh) {
		t.Fatal("two mesh keys taken for a list")
	}
	if !sameMeshWritten(twice.Mesh, twice.Mesh.Clone()) {
		t.Fatal("a mesh written twice is not itself")
	}
}

// A held field edited further, over the user's own text, stays held: a
// floodfill the file added since is not dropped by a line more.
func TestAHeldFieldEditedFurtherStaysHeld(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	cfg := config.Default()
	cfg.Name = "mbp"
	cfg.P2P.Mesh = config.Mesh{NetID: 42, Exclusive: true, Floodfills: []string{"/srv/a.json"}}
	m := newModel(onDisk(t, cfg), "")
	d := signal.Peek(m.settings.Host)
	d.MeshFloodfills = "/srv/a.json\n/srv/b.json"
	signal.Set(m.settings.Host, d)
	path, _ := config.Path()
	body, _ := os.ReadFile(path)
	body = bytes.Replace(body, []byte(`"net_id": 42,`), []byte(`"net_id": 42, "reseed_urls": 5,`), 1)
	body = bytes.Replace(body, []byte(`"/srv/a.json"`), []byte(`"/srv/a.json", "/srv/d.json"`), 1)
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	m.reloadSyncedConfig()
	m.saveHost()
	d = signal.Peek(m.settings.Host)
	d.MeshFloodfills += "\n/srv/c.json"
	signal.Set(m.settings.Host, d)
	m.saveHost()
	got, _ := config.Load()
	if got.P2P.Mesh.DecodeError() == nil {
		t.Fatalf("saved over the break: %+v (%s)", got.P2P.Mesh, signal.Peek(m.settings.HostNote))
	}
}

// Opening Settings again puts the draft back to what the window holds and
// holds no mesh edits back: a fresh edit over the mesh shown is saved.
func TestOpeningSettingsAgainHoldsNothingBack(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	cfg := config.Default()
	cfg.Name = "mbp"
	cfg.P2P.Mesh = config.Mesh{NetID: 42, Exclusive: true, Floodfills: []string{"/srv/ff.json"}}
	m := newModel(onDisk(t, cfg), "")
	d := signal.Peek(m.settings.Host)
	d.MeshExclusive = false
	signal.Set(m.settings.Host, d)
	path, _ := config.Path()
	body, _ := os.ReadFile(path)
	body = bytes.Replace(body, []byte(`"net_id": 42,`), []byte(`"net_id": 42, "reseed_urls": 5,`), 1)
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	m.reloadSyncedConfig()
	m.openSettings("daemon")
	d = signal.Peek(m.settings.Host)
	d.MeshExclusive = false
	signal.Set(m.settings.Host, d)
	m.saveHost()
	if note := signal.Peek(m.settings.HostNote); note == T("p2p.mesh in config.json no longer reads since Settings read it: revert to see it, then edit it again") {
		t.Fatalf("a fresh edit refused: %q", note)
	}
}

// A router_info pasted with its quotes is refused at the save, as the
// daemon would refuse it.
func TestSaveHostRefusesARouterInfoPastedWithQuotes(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	cfg := config.Default()
	cfg.Name = "mbp"
	m := newModel(onDisk(t, cfg), "")
	d := signal.Peek(m.settings.Host)
	d.MeshNetID = "42"
	d.MeshFloodfills = `"` + base64.StdEncoding.EncodeToString(meshRouterInfo(t, 42)) + `"`
	signal.Set(m.settings.Host, d)
	m.saveHost()
	if got, _ := config.Load(); got.P2P.Mesh.Enabled() {
		t.Fatalf("saved %+v (%s)", got.P2P.Mesh, signal.Peek(m.settings.HostNote))
	}
}

// A held field put back to what was read and then edited again is held,
// whether a sync of the same break came between or not: the rule is the
// user's to see, not the sync's timing.
func TestAHeldFieldPutBackThenEditedIsHeldWhateverTheSync(t *testing.T) {
	for _, between := range []bool{false, true} {
		t.Setenv("MAKO_HOME", t.TempDir())
		cfg := config.Default()
		cfg.Name = "mbp"
		cfg.P2P.Mesh = config.Mesh{NetID: 42, Floodfills: []string{"/srv/a.json"}}
		m := newModel(onDisk(t, cfg), "")
		d := signal.Peek(m.settings.Host)
		d.MeshFloodfills = "/srv/b.json"
		signal.Set(m.settings.Host, d)
		path, _ := config.Path()
		body, _ := os.ReadFile(path)
		body = bytes.Replace(body, []byte(`"net_id": 42,`), []byte(`"net_id": 42, "reseed_urls": 5,`), 1)
		body = bytes.Replace(body, []byte(`"/srv/a.json"`), []byte(`"/srv/c.json"`), 1)
		if err := os.WriteFile(path, body, 0o600); err != nil {
			t.Fatal(err)
		}
		m.reloadSyncedConfig()
		d = signal.Peek(m.settings.Host)
		d.MeshFloodfills = "/srv/c.json"
		signal.Set(m.settings.Host, d)
		if between {
			m.reloadSyncedConfig()
		}
		d = signal.Peek(m.settings.Host)
		d.MeshFloodfills = "/srv/d.json"
		signal.Set(m.settings.Host, d)
		m.saveHost()
		if got, _ := config.Load(); got.P2P.Mesh.DecodeError() == nil {
			t.Fatalf("sync between %v: saved %+v (%s)", between, got.P2P.Mesh, signal.Peek(m.settings.HostNote))
		}
	}
}

// A router_info cut short as pasted, slashes in it, is refused at the save,
// not left to the daemon as a relative path.
func TestSaveHostRefusesARouterInfoCutShort(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	cfg := config.Default()
	cfg.Name = "mbp"
	m := newModel(onDisk(t, cfg), "")
	piece := strings.Repeat("ab/c", 100) // 400 letters of base64, slashes in them
	d := signal.Peek(m.settings.Host)
	d.MeshNetID = "42"
	d.MeshExclusive = true
	d.MeshFloodfills = piece
	signal.Set(m.settings.Host, d)
	m.saveHost()
	if got, _ := config.Load(); got.P2P.Mesh.Enabled() {
		t.Fatalf("saved %+v (%s)", got.P2P.Mesh, signal.Peek(m.settings.HostNote))
	}
}

// A whole mesh-router.json pasted on one line into Floodfills is refused at
// the save, as the daemon would refuse it, not left to it as a path.
func TestSaveHostRefusesAMeshRouterJSONPastedInline(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	cfg := config.Default()
	cfg.Name = "mbp"
	m := newModel(onDisk(t, cfg), "")
	d := signal.Peek(m.settings.Host)
	d.MeshNetID = "42"
	d.MeshExclusive = true
	d.MeshFloodfills = `{"network":"mesh_42","net_id":42,"router_info":"` + base64.StdEncoding.EncodeToString(meshRouterInfo(t, 42)) + `"}`
	signal.Set(m.settings.Host, d)
	m.saveHost()
	if got, _ := config.Load(); got.P2P.Mesh.Enabled() {
		t.Fatalf("saved %+v (%s)", got.P2P.Mesh, signal.Peek(m.settings.HostNote))
	}
}

// A router_info pasted with a space in it, or a quote after it, one of
// another mesh, is refused: by Settings, or, what only IVNP tells, by the
// daemon at start.
func TestSaveHostChecksARouterInfoPastedWithASpaceOrAQuote(t *testing.T) {
	b64 := base64.StdEncoding.EncodeToString(meshRouterInfo(t, 43))
	for _, pasted := range []string{b64[:40] + " " + b64[40:], b64 + `"`} {
		// A quote after it Settings tells with no IVNP: refused at the save.
		settingsRefuses := strings.HasSuffix(pasted, `"`)
		t.Setenv("MAKO_HOME", t.TempDir())
		cfg := config.Default()
		cfg.Name = "mbp"
		m := newModel(onDisk(t, cfg), "")
		d := signal.Peek(m.settings.Host)
		d.MeshNetID = "42"
		d.MeshExclusive = true
		d.MeshFloodfills = pasted
		signal.Set(m.settings.Host, d)
		m.saveHost()
		if got, _ := config.Load(); got.P2P.Mesh.Enabled() {
			if settingsRefuses {
				t.Fatalf("saved %q (%s)", pasted, signal.Peek(m.settings.HostNote))
			}
			if _, err := p2p.MeshConfigFrom(got.P2P); err == nil {
				t.Fatalf("saved %+v (%s), and the daemon takes it", got.P2P.Mesh, signal.Peek(m.settings.HostNote))
			}
		}
	}
}

// A router_info pasted with a comma after it, or a label before it, is
// checked at the save, not left to the daemon as a path.
func TestSaveHostChecksARouterInfoPastedWithACommaOrALabel(t *testing.T) {
	b64 := base64.StdEncoding.EncodeToString(meshRouterInfo(t, 42))
	for _, pasted := range []string{b64 + ",", "router_info: " + b64} {
		t.Setenv("MAKO_HOME", t.TempDir())
		cfg := config.Default()
		cfg.Name = "mbp"
		m := newModel(onDisk(t, cfg), "")
		d := signal.Peek(m.settings.Host)
		d.MeshNetID = "42"
		d.MeshExclusive = true
		d.MeshFloodfills = pasted
		signal.Set(m.settings.Host, d)
		m.saveHost()
		if got, _ := config.Load(); got.P2P.Mesh.Enabled() {
			t.Fatalf("%.20q: saved %+v (%s)", pasted, got.P2P.Mesh, signal.Peek(m.settings.HostNote))
		}
	}
}

// A piece of a router_info starting with a slash is refused at the save.
func TestSaveHostRefusesAPieceOfARouterInfoStartingWithASlash(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	cfg := config.Default()
	cfg.Name = "mbp"
	m := newModel(onDisk(t, cfg), "")
	d := signal.Peek(m.settings.Host)
	d.MeshNetID = "42"
	d.MeshExclusive = true
	d.MeshFloodfills = "/" + strings.Repeat("ab/C", 16) + `",`
	signal.Set(m.settings.Host, d)
	m.saveHost()
	if got, _ := config.Load(); got.P2P.Mesh.Enabled() {
		t.Fatalf("saved %+v (%s)", got.P2P.Mesh, signal.Peek(m.settings.HostNote))
	}
}

// A floodfill of two paths run together on lines, which the daemon refuses,
// is written back as written by a save of the shell alone: not joined into
// one path, nor split into two files gone, either of which the daemon would
// leave out with a warning.
// So with paths of base64's letters alone (/srv/mesh/ff1). A save that
// edits the mesh, its network ID, writes the floodfills as the page shows
// them, a line each.
func TestSaveHostShellKeepsTwoPathsRunTogether(t *testing.T) {
	dir := t.TempDir()
	for _, entry := range []string{
		filepath.Join(dir, "ff-one.json") + "\n" + filepath.Join(dir, "ff-two.json"),
		"/srv/mesh/ff1\n/srv/mesh/ff2",
		"~/mesh/ff1\n~/mesh/ff2",
		"./seeds/one.json\n./seeds/two.json",
		// Two paths of one base64 alphabet, as long as a RouterInfo's
		// base64 joined.
		"/" + strings.Repeat("abcd/", 52) + "ff1\n/" + strings.Repeat("abcd/", 52) + "ff2",
	} {
		for _, edit := range []string{"shell", "net_id"} {
			t.Setenv("MAKO_HOME", t.TempDir())
			cfg := config.Default()
			cfg.P2P.Mesh = config.Mesh{NetID: 42, Exclusive: true, Floodfills: []string{entry}}
			m := newModel(onDisk(t, cfg), "")
			d := draftFrom(m.cfg)
			if edit == "shell" {
				d.ShellArgs = "-l"
			} else {
				d.MeshNetID = "43"
			}
			signal.Set(m.settings.Host, d)
			m.saveHost()
			got, err := config.Load()
			if err != nil {
				t.Fatal(err)
			}
			want := []string{entry}
			if edit == "shell" && !slices.Equal(got.Shell.Args, []string{"-l"}) {
				t.Fatalf("%q: the shell not saved (%s)", entry, signal.Peek(m.settings.HostNote))
			}
			if edit == "net_id" {
				if got.P2P.Mesh.NetID != 43 {
					t.Fatalf("%q: the network ID not saved (%s)", entry, signal.Peek(m.settings.HostNote))
				}
				want = strings.Split(config.OneLineFloodfill(entry), "\n") // as the page shows it
			}
			if !slices.Equal(got.P2P.Mesh.Floodfills, want) {
				t.Fatalf("%q, %s edited: floodfills written %q", entry, edit, got.P2P.Mesh.Floodfills)
			}
		}
	}
}

// Floodfills edited on the page are saved as the page has them, a line each,
// though config.json changed underneath to hold the same lines as one entry:
// what is compared is what Settings showed when it read config.json.
func TestSaveHostKeepsFloodfillsEditedOverAChangeOnDisk(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	dir := t.TempDir()
	one, two := filepath.Join(dir, "ff-one.json"), filepath.Join(dir, "ff-two.json")
	cfg := config.Default()
	cfg.P2P.Mesh = config.Mesh{NetID: 42, Exclusive: true, Floodfills: []string{filepath.Join(dir, "ff.json")}}
	m := newModel(onDisk(t, cfg), "")
	changed := config.Default()
	changed.P2P.Mesh = config.Mesh{NetID: 42, Exclusive: true, Floodfills: []string{one + "\n" + two}}
	onDisk(t, changed)
	d := signal.Peek(m.settings.Host)
	d.MeshFloodfills = one + "\n" + two
	signal.Set(m.settings.Host, d)
	m.saveHost()
	got, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got.P2P.Mesh.Floodfills, []string{one, two}) {
		t.Fatalf("floodfills written %q (%s)", got.P2P.Mesh.Floodfills, signal.Peek(m.settings.HostNote))
	}
}

func TestDaemonSettingsShowsIVNPStartupFailure(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	signal.Set(m.sessions.Conn, connState{
		OK: true,
		Self: &protocol.Node{
			Id:       "local",
			Name:     "This Mac",
			P2PError: "listen tcp :4243: bind: address already in use",
		},
	})
	signal.Set(m.settings.Section, "daemon")

	p := ggui.ProbeBuilder(func() ggui.Widget { return daemonSettings(m) }, ggui.Sz(1100, 1200))
	defer p.Close()
	p.Frame()

	sem := p.Semantics().String()
	if !strings.Contains(sem, T("IVNP failed to start")) {
		t.Fatalf("expected IVNP startup failure label in settings:\n%s", sem)
	}
	if !strings.Contains(sem, "address already in use") {
		t.Fatalf("expected IVNP startup failure reason in settings:\n%s", sem)
	}
	if strings.Contains(sem, T("Not on IVNP")) {
		t.Fatalf("must not show 'Not on IVNP' when P2PError is set:\n%s", sem)
	}
}

// A search of the settings finds a setting by its words in the window's
// language or in English, and leads to its page, where it is marked.
func TestSearchingTheSettingsLeadsToASetting(t *testing.T) {
	t.Cleanup(func() { i18n.Set("en") })
	all := map[string]bool{}
	for _, g := range settingsGroups(true) {
		for _, s := range g.sections {
			all[s.id] = true
		}
	}
	first := func(q string) settingsHit {
		t.Helper()
		hits := searchSettings(q, all)
		if len(hits) == 0 {
			t.Fatalf("%q found nothing", q)
		}
		return hits[0]
	}
	i18n.Set("ko")
	for _, q := range []string{"코드 폰트", "code font", "  CODE   font "} {
		if h := first(q); h.Section != "appearance" || h.Title != "Code font" {
			t.Errorf("%q found first %+v, want Appearance's Code font", q, h.settingsEntry)
		}
	}
	if h := first("모양"); h.Section != "appearance" || h.Title != "" {
		t.Errorf("a section's name found first %+v, want the section", h.settingsEntry)
	}
	if hits := searchSettings("code font", map[string]bool{"general": true}); len(hits) != 0 {
		t.Errorf("a section not shown was searched: %+v", hits)
	}
	if hits := searchSettings("   ", all); hits != nil {
		t.Errorf("a blank search found %d", len(hits))
	}
	i18n.Set("en")

	t.Setenv("MAKO_HOME", t.TempDir())
	m := newShortcutsTestModel(t)
	m.openSettings("general")
	p := newShortcutsProbe(t, m)
	probeUntil(t, p, "settings open", func() bool {
		_, ok := p.FindRole(ggui.RoleTextField, T("Search settings"))
		return ok
	})
	p.Text("code font")
	probeUntil(t, p, "the setting found", func() bool {
		_, ok := p.FindRole(ggui.RoleButton, T("Code font"))
		return ok
	})
	p.Tap(T("Code font"))
	p.Frame()
	if got, target := signal.Peek(m.settings.Section), signal.Peek(m.settings.Target); got != "appearance" || target.Title != "Code font" || signal.Peek(m.settings.Query) != "" {
		t.Fatalf("the result led to %q, %+v, query %q", got, target, signal.Peek(m.settings.Query))
	}
	probeUntil(t, p, "its page", func() bool {
		_, ok := p.Semantics().Find(ggui.RoleCombobox, T("Code font"))
		return ok
	})

	// Escape clears the search, then closes the settings.
	field, _ := p.FindRole(ggui.RoleTextField, T("Search settings"))
	p.Click(field.Center())
	p.Text("theme")
	p.Frame()
	p.Key("escape")
	if q, page := signal.Peek(m.settings.Query), signal.Peek(m.settings.Page); q != "" || page != "settings" {
		t.Fatalf("Escape in the search: query %q, page %q", q, page)
	}
	p.Key("escape")
	if page := signal.Peek(m.settings.Page); page != "workspace" {
		t.Fatalf("Escape in an empty search left the page %q", page)
	}
}

// A search finds an installed plugin by its name or a setting of its, and
// leads to its card.
func TestSearchingTheSettingsFindsAPlugin(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newShortcutsTestModel(t)
	m.setPlugins([]*protocol.PluginInfo{{
		Id: "definition", Publisher: "local", State: protocol.PluginRunning,
		Settings: []*protocol.PluginSetting{{Key: "kind", Type: "string", Label: "Type of definitions"}},
	}})
	for _, q := range []string{"definition", "type of def"} {
		hits := searchSettings(q, settingsShown(m), pluginEntries(m)...)
		if len(hits) == 0 || hits[0].Section != "plugins" || hits[0].Title != "definition" {
			t.Errorf("%q found %+v, want the plugin first", q, hits)
		}
	}

	m.openSettings("general")
	p := newShortcutsProbe(t, m)
	probeUntil(t, p, "settings open", func() bool {
		_, ok := p.FindRole(ggui.RoleTextField, T("Search settings"))
		return ok
	})
	p.Text("definition")
	probeUntil(t, p, "the plugin found", func() bool {
		_, ok := p.FindRole(ggui.RoleButton, "definition")
		return ok
	})
	p.Tap("definition")
	probeUntil(t, p, "its card", func() bool {
		return strings.Contains(p.Semantics().String(), "Type of definitions")
	})
	if got, target := signal.Peek(m.settings.Section), signal.Peek(m.settings.Target); got != "plugins" || target.Title != "definition" {
		t.Fatalf("the result led to %q, %+v", got, target)
	}
}

func TestSettingsPreserveLabelsAndActionsAtMinimumWidth(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	i18n.Set("en")
	m := newModel(config.Default(), "")
	signal.Set(m.ext.Results, extSearch{Loading: true})
	p := ggui.ProbeBuilder(func() ggui.Widget {
		return widget.Column(
			keyRow(m, "Node key", "A fingerprint", &protocol.AccessKey{Fingerprint: strings.Repeat("a", 64)}),
			extensionsHeader(m),
			extensionCard(m, extCard{ID: "java", Name: "Java", Version: "6.8.30", Provides: []string{"languages", "grammars", "language-servers", "debug-adapters"}}),
		).Stretch()
	}, ggui.Sz(375, 600))
	defer p.Close()
	var labelRect, searchRect ggui.Rect
	p.OnInspect(func(f *inspect.Frame) {
		for i := range f.Nodes {
			n := f.Describe(i)
			switch n.Label {
			case "A fingerprint":
				labelRect = n.Rect
			case "Search extensions":
				searchRect = n.Rect
			}
		}
	})
	for range 3 {
		p.Frame()
	}
	copyRect := findNode(t, p, ggui.RoleButton, "Copy")
	if labelRect.Size.W < 160 || labelRect.Origin.Y+labelRect.Size.H > copyRect.Origin.Y {
		t.Errorf("fingerprint control must sit below the hint: %v, copy %v", labelRect, copyRect)
	}
	if searchRect.Size.W < 200 {
		t.Errorf("search squeezed by filters: %v", searchRect)
	}
	for label, minW := range map[string]float64{"Copy": 16, "Install Java": 65} {
		r := findNode(t, p, ggui.RoleButton, label)
		if r.Size.W < minW || r.Origin.X+r.Size.W > 375 {
			t.Errorf("%s squeezed or outside card: %v", label, r)
		}
	}
}

// The section shown fills its row in the sidebar as the others do, rather
// than shrinking to its label, where "Meta Prompts" wrapped onto a second
// line that overran the row.
func TestSettingsNavSelectedFillsRow(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(&config.Config{NodeID: "n1", Agents: agentspec.Defaults()}, "")
	signal.Set(m.settings.Page, "settings")
	signal.Set(m.settings.Section, "metaprompts")

	p := ggui.ProbeBuilder(func() ggui.Widget {
		return ggui.Provide(ggui.ReducedMotionKey, true, settingsDialog(m))
	}, ggui.Sz(1200, 900))
	defer p.Close()
	for range 3 {
		p.Frame()
	}
	chosen, ok := p.Semantics().Find(ggui.RoleButton, T("Meta Prompts"))
	if !ok {
		t.Fatalf("Meta Prompts button missing from settings sidebar:\n%s", p.Semantics().String())
	}
	other, ok := p.Semantics().Find(ggui.RoleButton, T("Skills"))
	if !ok {
		t.Fatalf("Skills button missing from settings sidebar:\n%s", p.Semantics().String())
	}
	if chosen.Rect.Size != other.Rect.Size {
		t.Fatalf("the section shown is %v, the others %v", chosen.Rect.Size, other.Rect.Size)
	}
}
