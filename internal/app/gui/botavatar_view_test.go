package gui

import (
	"strings"
	"testing"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/botavatar"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestSessionAvatarStateMapping(t *testing.T) {
	m := newModel(&config.Config{NodeID: "n1"}, "")
	cases := []struct {
		name string
		s    *protocol.SessionInfo
		want botavatar.State
	}{
		{"idle", &protocol.SessionInfo{Id: "s1", Agent: "claude", State: protocol.StateRunning}, botavatar.StateIdle},
		{"working", &protocol.SessionInfo{Id: "s2", Agent: "claude", State: protocol.StateRunning, Status: protocol.AgentWorking}, botavatar.StateWorking},
		{"compacting", &protocol.SessionInfo{Id: "s3", Agent: "claude", State: protocol.StateRunning, Status: protocol.AgentCompacting}, botavatar.StateThinking},
		{"waiting", &protocol.SessionInfo{Id: "s4", Agent: "claude", State: protocol.StateRunning, Status: protocol.AgentWaiting}, botavatar.StateWaiting},
		{"approval", &protocol.SessionInfo{Id: "s5", Agent: "claude", State: protocol.StateRunning, Approval: &protocol.Approval{Tool: "bash"}}, botavatar.StateBlocked},
		{"error", &protocol.SessionInfo{Id: "s5b", Agent: "shell", State: protocol.StateRunning, Status: protocol.AgentError}, botavatar.StateBlocked},
		{"done", &protocol.SessionInfo{Id: "s6", Agent: "claude", State: protocol.StateRunning, Status: protocol.AgentDone}, botavatar.StateDone},
	}
	for _, tc := range cases {
		if got := m.sessionAvatarState(tc.s); got != tc.want {
			t.Errorf("%s: sessionAvatarState = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestBotAvatarBlockAndSettingsRender(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(&config.Config{NodeID: "n1"}, "")
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{
		{Id: "s1", NodeId: "n1", Agent: "claude", Project: "/work/mako", State: protocol.StateRunning, Status: protocol.AgentWorking},
	})
	signal.Set(m.sessions.Titles, map[string]string{"s1": "Build feature"})
	m.showTab("s1")

	// Render the built-in mako.avatar block.
	blockProbe := ggui.ProbeBuilder(func() ggui.Widget { return avatarBlockPanel(m) }, ggui.Sz(320, 320))
	defer blockProbe.Close()
	sem := blockProbe.Semantics().String()
	if !strings.Contains(sem, "Brain") {
		t.Fatalf("expected Brain bot avatar SVG in mako.avatar semantics, got:\n%s", sem)
	}
	if !strings.Contains(sem, "Build feature") {
		t.Fatalf("expected Build feature session title in mako.avatar semantics, got:\n%s", sem)
	}
	if _, ok := blockProbe.Find(T("Avatar")); !ok {
		t.Fatal("expected Avatar picker menu in mako.avatar block")
	}
	if _, ok := blockProbe.Find(T("Neutral")); !ok {
		t.Fatal("expected Neutral mood toggle button in mako.avatar block")
	}
	blockProbe.Tap(T("Neutral"))
	if got := signal.Peek(m.Prefs).BotAvatar.Mood; got != string(botavatar.MoodHappy) {
		t.Fatalf("tapping mood toggle gave %q, want happy", got)
	}

	// Render Appearance settings including Bot avatar gallery & preview.
	settingsProbe := ggui.ProbeBuilder(func() ggui.Widget { return botAvatarSettings(m) }, ggui.Sz(900, 700))
	defer settingsProbe.Close()
	if _, ok := settingsProbe.Find(T("Show avatars")); !ok {
		t.Fatal("expected Show bot avatars switch in settings")
	}
	if _, ok := settingsProbe.Find("Mug"); !ok {
		t.Fatal("expected Mug avatar button in settings gallery")
	}
}

func TestAgentRowRendersProfileBotAvatar(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(&config.Config{NodeID: "n1"}, "")
	sess := &protocol.SessionInfo{
		Id:      "b293a229",
		NodeId:  "n1",
		Agent:   "agy",
		Project: "/work/mako",
		State:   protocol.StateRunning,
	}
	tag := agentTag{Host: "studio.local", OS: "darwin", Here: true}

	// Detailed profile avatar renders a 28px bot SVG inside a 36×36 badge.
	detailedAvatar := ggui.ProbeBuilder(func() ggui.Widget {
		return sessionProfileAvatar(m, sess, false)
	}, ggui.Sz(80, 80))
	defer detailedAvatar.Close()
	img, ok := detailedAvatar.Semantics().Find(ggui.RoleImage, "Cloud")
	if !ok {
		t.Fatalf("expected Cloud bot avatar image in detailed sessionProfileAvatar:\n%s", detailedAvatar.Semantics().String())
	}
	if img.Rect.Size.W < 26 || img.Rect.Size.H < 26 {
		t.Fatalf("expected profile-sized bot avatar (>=26px), got %.1f×%.1f", img.Rect.Size.W, img.Rect.Size.H)
	}

	// Compact profile avatar renders a smaller single-line avatar.
	compactAvatar := ggui.ProbeBuilder(func() ggui.Widget {
		return sessionProfileAvatar(m, sess, true)
	}, ggui.Sz(80, 80))
	defer compactAvatar.Close()
	cimg, ok := compactAvatar.Semantics().Find(ggui.RoleImage, "Cloud")
	if !ok {
		t.Fatalf("expected Cloud bot avatar image in compact sessionProfileAvatar:\n%s", compactAvatar.Semantics().String())
	}
	if cimg.Rect.Size.W >= img.Rect.Size.W {
		t.Fatalf("expected compact avatar (%.1f) smaller than detailed avatar (%.1f)", cimg.Rect.Size.W, img.Rect.Size.W)
	}

	// Full agentRow renders cleanly with the profile avatar beside the 2-line column.
	detailedRow := ggui.ProbeBuilder(func() ggui.Widget {
		return widget.Column(agentRow(m, sess, agentRowKey{}, false, "agy session", tag, "", false)).Stretch()
	}, ggui.Sz(300, 120))
	defer detailedRow.Close()
	dBtn, ok := detailedRow.Semantics().Find(ggui.RoleButton, "agy session")
	if !ok {
		t.Fatalf("expected agy session row button:\n%s", detailedRow.Semantics().String())
	}
	compactRow := ggui.ProbeBuilder(func() ggui.Widget {
		return widget.Column(agentRow(m, sess, agentRowKey{}, false, "agy session", tag, "", true)).Stretch()
	}, ggui.Sz(300, 120))
	defer compactRow.Close()
	cBtn, ok := compactRow.Semantics().Find(ggui.RoleButton, "agy session")
	if !ok {
		t.Fatalf("expected compact agy session row button:\n%s", compactRow.Semantics().String())
	}
	if dBtn.Rect.Size.H <= cBtn.Rect.Size.H {
		t.Fatalf("expected detailed row height (%.1f) > compact row height (%.1f)", dBtn.Rect.Size.H, cBtn.Rect.Size.H)
	}
}

// A live avatar plays in the compositor; following the pointer, it asks
// for frames while its gaze eases on, and none once the gaze rests on it.
func TestALiveAvatarAsksForFramesOnlyWhileItsGazeMoves(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	defer ggui.SetClock(func() time.Time { return now })()
	def, _ := botavatar.ForAgent("claude")
	p := ggui.NewWindowProbe(func() ggui.Widget {
		return widget.Align(newLiveBotAvatar(def, botavatar.Options{State: botavatar.StateThinking}, 64, 30, true, "a")).At(0, 0)
	}, ggui.Sz(300, 200))
	defer p.Close()
	var layers []ggui.MotionLayer
	p.SetMotionHook(func(l []ggui.MotionLayer) bool { layers = append(layers[:0], l...); return true })
	step := func() ggui.WindowFrame {
		now = now.Add(16 * time.Millisecond)
		return p.Step(16 * time.Millisecond)
	}
	// rest steps until the window asks for no frame, now or later, and
	// how many it took.
	rest := func() int {
		for n := 1; n <= 200; n++ {
			if fr := step(); !fr.Next && fr.Wake.IsZero() {
				return n
			}
		}
		t.Fatalf("the window never came to rest, with %d layers", len(layers))
		return 0
	}
	p.SetFocused(true)
	p.Step(0)
	t.Logf("rested after %d", rest())
	if len(layers) == 0 {
		t.Fatal("a thinking avatar at rest has no layers in the compositor")
	}
	p.Move(ggui.Pt(280, 180))
	if n := rest(); n < 5 {
		t.Fatalf("the gaze came to rest %d frames after the pointer moved, want it eased on over frames", n)
	}
	if len(layers) == 0 {
		t.Fatal("the avatar did not go back to the compositor once its gaze rested")
	}
}

func TestDockFrameOffloadsWideRetinaAndReleasesWhenIdle(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	defer ggui.SetClock(func() time.Time { return now })()

	working := ggui.State(true)
	df := &dockFrame{
		child:   widget.EmptyBox().Size(1600, 240),
		working: working,
		radius:  dockRadius,
	}
	p := ggui.NewWindowProbe(func() ggui.Widget {
		return ggui.Provide(ggui.CornerShapeKey, ggui.CornerSquircle, surface.Widget(df))
	}, ggui.Sz(1640, 280))
	defer p.Close()

	var commits int
	var lastLayers []ggui.MotionLayer
	p.SetMotionHook(func(l []ggui.MotionLayer) bool {
		commits++
		lastLayers = append(lastLayers[:0], l...)
		return true
	})

	p.SetFocused(true)
	p.Step(0)
	if len(lastLayers) != 2 {
		t.Fatalf("expected wide Retina dockFrame to offload 2 corner layers, got %d", len(lastLayers))
	}
	for i, l := range lastLayers {
		if l.Content.Kind != ggui.MotionSprite || l.Content.Sprite == nil {
			t.Fatalf("layer %d missing MotionSprite: %+v", i, l.Content)
		}
		if l.Frame.Dx() >= 1600 {
			t.Fatalf("layer %d was not split into compact corner piece: frame=%v", i, l.Frame)
		}
		inked := false
		for j := 3; j < len(l.Content.Sprite.Pix); j += 4 {
			if l.Content.Sprite.Pix[j] != 0 {
				inked = true
				break
			}
		}
		if !inked {
			t.Fatalf("layer %d corner sprite had zero inked pixels", i)
		}
	}

	// Steady frames must not re-commit motion layers.
	before := commits
	for range 10 {
		now = now.Add(16 * time.Millisecond)
		p.Step(16 * time.Millisecond)
	}
	if commits != before {
		t.Fatalf("dockFrame thrashed commits across steady frames: %d -> %d", before, commits)
	}

	// Going idle releases retained edge pieces cleanly.
	signal.Set(working, false)
	now = now.Add(16 * time.Millisecond)
	p.Step(16 * time.Millisecond)
	if len(df.pieces) != 0 {
		t.Fatalf("expected idle dockFrame to release pieces, got %d", len(df.pieces))
	}
}

func TestDockTeamOffloadsAvatarsAndDockFramesWithoutLayerClip(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	defer ggui.SetClock(func() time.Time { return now })()

	m := newModel(config.Default(), "")
	defer m.shutdown()
	signal.Update(m.Prefs, func(p prefs) prefs {
		p.BotAvatar.Enabled = true
		return p
	})
	parent := &protocol.SessionInfo{Id: "parent", Agent: "claude", State: protocol.StateRunning, Status: protocol.AgentWorking}
	kid := &protocol.SessionInfo{Id: "kid", Agent: "claude", ParentSessionId: "parent", State: protocol.StateRunning, Status: protocol.AgentWorking}
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{parent, kid})
	signal.Set(m.usageState("kid").usage, &protocol.Usage{Context: 40000, Window: 100000})

	p := ggui.NewWindowProbe(func() ggui.Widget {
		return widget.Box(dockTeam(m, "parent", m.chatState("parent"))).Width(360)
	}, ggui.Sz(400, 260))
	defer p.Close()

	var commits int
	var lastLayers []ggui.MotionLayer
	p.SetMotionHook(func(l []ggui.MotionLayer) bool {
		commits++
		lastLayers = append(lastLayers[:0], l...)
		return true
	})

	p.SetFocused(true)
	// Keep the pointer outside the team card so tooltip overlays do not cover it.
	p.Move(ggui.Pt(390, 250))
	for range 20 {
		now = now.Add(16 * time.Millisecond)
		p.Step(16 * time.Millisecond)
	}
	// Must contain offloaded layers for BOTH working rows' bot avatars and breathing dockFrames.
	roots := 0
	for _, l := range lastLayers {
		if l.Parent == 0 {
			roots++
		}
	}
	if roots < 6 {
		t.Fatalf("expected dockTeam to offload both avatars and dockFrames (without BoxWidget.Clip blocking), got %d root layers (%d total)", roots, len(lastLayers))
	}
	// Steady-state frames must settle to skipped with zero offload commits.
	before := commits
	for range 5 {
		now = now.Add(16 * time.Millisecond)
		if fr := p.Step(16 * time.Millisecond); fr.Painted != ggui.FrameSkipped {
			t.Fatalf("expected settled dockTeam frame to be skipped, got %v", fr.Painted)
		}
	}
	if commits != before {
		t.Fatalf("dockTeam thrashed offload commits at rest: %d -> %d", before, commits)
	}
}

// Simultaneous avatars for the same session at different sizes (sidebar row,
// peer thread header, approval card, team capsule) must hold independent SVG
// offload slots so they do not overwrite each other's offload key every frame.
func TestSessionAvatarTilesAtDifferentSizesDoNotThrashOffload(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	defer ggui.SetClock(func() time.Time { return now })()

	m := newModel(config.Default(), "")
	defer m.shutdown()
	signal.Update(m.Prefs, func(p prefs) prefs {
		p.BotAvatar.Enabled = true
		return p
	})
	sess := &protocol.SessionInfo{
		Id:     "sess-shared",
		Agent:  "claude",
		State:  protocol.StateRunning,
		Status: protocol.AgentWorking,
	}

	p := ggui.NewWindowProbe(func() ggui.Widget {
		return widget.Row(
			sessionProfileAvatar(m, sess, false),
			sessionAvatarTile(m, sess, 26, 8, "thread:host"),
			sessionAvatarTile(m, sess, 20, 6, "approval:host"),
			agentBadged(m, sess, 44, 20, "team:host"),
		).Gap(8)
	}, ggui.Sz(320, 80))
	defer p.Close()

	var commits int
	var lastLayers []ggui.MotionLayer
	p.SetMotionHook(func(l []ggui.MotionLayer) bool {
		commits++
		lastLayers = append(lastLayers[:0], l...)
		return true
	})

	p.SetFocused(true)
	p.Step(0)
	// Let any intro delay (e.g. ribbon begin offsets) settle into steady offload.
	for range 30 {
		now = now.Add(16 * time.Millisecond)
		p.Step(16 * time.Millisecond)
	}
	if len(lastLayers) == 0 {
		t.Fatal("expected working session avatars to offload motion layers")
	}
	// Count distinct root layers (Parent == 0): each of the 4 tiles must keep
	// its own offloaded layer tree rather than fighting over one shared slot.
	roots := 0
	for _, l := range lastLayers {
		if l.Parent == 0 {
			roots++
		}
	}
	if roots < 4 {
		t.Fatalf("expected 4 distinct offloaded avatar roots, got %d (total layers %d)", roots, len(lastLayers))
	}

	// Steady-state frames must not re-upload/re-commit motion layers.
	before := commits
	for range 20 {
		now = now.Add(16 * time.Millisecond)
		p.Step(16 * time.Millisecond)
	}
	if commits != before {
		t.Fatalf("offload thrashed across steady frames: commits grew from %d to %d", before, commits)
	}
}

func TestDockEdgeSpriteCacheReusesAcrossFramesAndToggles(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	defer ggui.SetClock(func() time.Time { return now })()

	// Use an uncommon dock dimension so prior tests do not pre-warm this key.
	const w, h = 1337, 173
	working := ggui.State(true)
	df1 := &dockFrame{child: widget.EmptyBox().Size(w, h), working: working, radius: dockRadius}
	p1 := ggui.NewWindowProbe(func() ggui.Widget {
		return ggui.Provide(ggui.CornerShapeKey, ggui.CornerSquircle, surface.Widget(df1))
	}, ggui.Sz(w+40, h+40))
	defer p1.Close()

	var layers1 []ggui.MotionLayer
	p1.SetMotionHook(func(l []ggui.MotionLayer) bool {
		layers1 = append(layers1[:0], l...)
		return true
	})

	dockEdgeSprites.mu.Lock()
	rastersBefore := dockEdgeSprites.rasters
	dockEdgeSprites.mu.Unlock()

	p1.SetFocused(true)
	p1.Step(0)

	dockEdgeSprites.mu.Lock()
	rastersAfterFirst := dockEdgeSprites.rasters
	dockEdgeSprites.mu.Unlock()
	if rastersAfterFirst <= rastersBefore {
		t.Fatalf("expected initial rasterization, got %d -> %d", rastersBefore, rastersAfterFirst)
	}

	// Idle then working again must reuse cached sprites without re-rasterizing.
	signal.Set(working, false)
	now = now.Add(16 * time.Millisecond)
	p1.Step(16 * time.Millisecond)
	signal.Set(working, true)
	now = now.Add(16 * time.Millisecond)
	p1.Step(16 * time.Millisecond)

	// A second dockFrame with identical geometry shares the same SpriteIDs with
	// distinct per-instance LayerIDs and zero extra rasterizations.
	df2 := &dockFrame{child: widget.EmptyBox().Size(w, h), working: ggui.State(true), radius: dockRadius}
	p2 := ggui.NewWindowProbe(func() ggui.Widget {
		return ggui.Provide(ggui.CornerShapeKey, ggui.CornerSquircle, surface.Widget(df2))
	}, ggui.Sz(w+40, h+40))
	defer p2.Close()
	var layers2 []ggui.MotionLayer
	p2.SetMotionHook(func(l []ggui.MotionLayer) bool {
		layers2 = append(layers2[:0], l...)
		return true
	})
	p2.SetFocused(true)
	p2.Step(0)

	dockEdgeSprites.mu.Lock()
	rastersFinal := dockEdgeSprites.rasters
	dockEdgeSprites.mu.Unlock()
	if rastersFinal != rastersAfterFirst {
		t.Fatalf("cache missed across toggle/second dockFrame: rasters %d -> %d", rastersAfterFirst, rastersFinal)
	}
	if len(layers1) != len(layers2) || len(layers2) == 0 {
		t.Fatalf("layer counts mismatch: %d vs %d", len(layers1), len(layers2))
	}
	for i := range layers1 {
		if layers1[i].Content.SpriteID != layers2[i].Content.SpriteID {
			t.Fatalf("piece %d did not share SpriteID: %d vs %d", i, layers1[i].Content.SpriteID, layers2[i].Content.SpriteID)
		}
		if layers1[i].ID == layers2[i].ID {
			t.Fatalf("piece %d collided LayerID across instances: %d", i, layers1[i].ID)
		}
	}
}
