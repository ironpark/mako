package gui

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"testing"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

var red, blue = color.RGBA{0xe0, 0x10, 0x10, 0xff}, color.RGBA{0x10, 0x10, 0xe0, 0xff}

// halves is a w×h picture, red over its left half and blue over its right.
func halves(w, h int) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.SetRGBA(x, y, pick(x < w/2, red, blue))
		}
	}
	return img
}

func pngOf(t testing.TB, img image.Image) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// jpegHeld is img as a JPEG whose EXIF header has orientation o.
func jpegHeld(t testing.TB, img image.Image, o uint16) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := jpeg.Encode(&b, img, nil); err != nil {
		t.Fatal(err)
	}
	tiff := []byte("II*\x00\x08\x00\x00\x00\x01\x00\x12\x01\x03\x00\x01\x00\x00\x00")
	tiff = binary.LittleEndian.AppendUint16(tiff, o)
	tiff = append(tiff, 0, 0, 0, 0, 0, 0)
	exif := append([]byte("Exif\x00\x00"), tiff...)
	out := []byte{0xff, 0xd8, 0xff, 0xe1}
	out = binary.BigEndian.AppendUint16(out, uint16(len(exif)+2))
	return append(append(out, exif...), b.Bytes()[2:]...)
}

func decodeAvatar(t *testing.T, pic string) image.Image {
	t.Helper()
	data, err := base64.StdEncoding.DecodeString(pic)
	if err != nil {
		t.Fatal(err)
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	return img
}

func reddish(c color.Color) bool { r, _, b, _ := c.RGBA(); return r > b }

func TestEncodeAvatarPicture(t *testing.T) {
	// The middle of a wide picture is kept, at the largest side.
	pic, err := encodeAvatarPicture(pngOf(t, halves(900, 300)))
	if err != nil {
		t.Fatal(err)
	}
	img := decodeAvatar(t, pic)
	if img.Bounds() != image.Rect(0, 0, 256, 256) {
		t.Fatalf("kept %v", img.Bounds())
	}
	if !reddish(img.At(20, 128)) || reddish(img.At(236, 128)) {
		t.Error("the square is not the picture's middle")
	}

	// Noise, seen through, encodes large: it is kept smaller, not refused.
	noise := image.NewNRGBA(image.Rect(0, 0, 600, 600))
	seed := uint32(1)
	for i := range noise.Pix {
		seed = seed*1664525 + 1013904223
		noise.Pix[i] = byte(seed >> 24)
	}
	if pic, err = encodeAvatarPicture(pngOf(t, noise)); err != nil {
		t.Fatal(err)
	}
	if got := (agentspec.Avatar{Picture: pic}).Normalized().Picture; got == "" {
		t.Errorf("a kept picture of %d bytes is over the limit", len(pic))
	}

	if _, err := encodeAvatarPicture([]byte("not a picture")); err == nil {
		t.Error("text was taken for a picture")
	}
}

// Where the red half of a picture shows once it is turned upright.
func TestAvatarPictureIsUpright(t *testing.T) {
	for o, at := range map[uint16]image.Point{
		1: {20, 128}, 2: {236, 128}, 3: {236, 128}, 4: {20, 128},
		5: {128, 20}, 6: {128, 20}, 7: {128, 236}, 8: {128, 236},
	} {
		pic, err := encodeAvatarPicture(jpegHeld(t, halves(300, 300), o))
		if err != nil {
			t.Fatal(err)
		}
		img := decodeAvatar(t, pic)
		if other := image.Pt(256-at.X, 256-at.Y); !reddish(img.At(at.X, at.Y)) || reddish(img.At(other.X, other.Y)) && other != at {
			t.Errorf("orientation %d: the red half is not at %v", o, at)
		}
	}
}

func FuzzJPEGOrientation(f *testing.F) {
	held := jpegHeld(f, halves(8, 8), 6)
	f.Add(held)
	f.Add(held[:30])
	f.Add([]byte("\xff\xd8\xff\xe1\x00\x10Exif\x00\x00MM\x00*\xff\xff\xff\xff"))
	f.Fuzz(func(t *testing.T, data []byte) {
		if o := jpegOrientation(data); o < 1 || o > 8 {
			t.Fatalf("orientation %d", o)
		}
	})
}

func avatarTestModel(t *testing.T, client agentspec.Avatar) *model {
	t.Helper()
	t.Setenv("MAKO_HOME", t.TempDir())
	return newModel(&config.Config{NodeID: "n1", Agents: map[string]agentspec.Agent{"claude": {
		Command: []string{"claude"}, Avatar: agentspec.Avatar{Bot: "ghost"},
		Profiles: []agentspec.Profile{{Name: "client", Avatar: client}, {Name: "review"}},
	}}}, "")
}

func TestSessionsShowTheirProfilesAvatar(t *testing.T) {
	pic, err := encodeAvatarPicture(pngOf(t, halves(64, 64)))
	if err != nil {
		t.Fatal(err)
	}
	m := avatarTestModel(t, agentspec.Avatar{Bot: "cat"})
	shows := func(target, alt string) {
		t.Helper()
		p := ggui.ProbeBuilder(func() ggui.Widget {
			return sessionProfileAvatar(m, &protocol.SessionInfo{Id: "s1", Agent: target, State: protocol.StateRunning}, false)
		}, ggui.Sz(80, 80))
		defer p.Close()
		if _, ok := p.Semantics().Find(ggui.RoleImage, alt); !ok {
			t.Errorf("%s is not shown as %q:\n%s", target, alt, p.Semantics())
		}
	}
	shows("claude:client", "Cat")
	shows("claude:review", "Ghost")
	shows("claude:unknown-here", "Ghost")
	shows("claude-cloud", "Ghost") // claude, elsewhere
	shows("codex", "Rocket")

	// What is saved next shows without a restart.
	next := m.settings.base().Clone()
	next.Agents["claude"].Profiles[0].Avatar = agentspec.Avatar{Picture: pic}
	m.settings.commitSaved(next, nil)
	shows("claude:client", "claude · client")
}

func TestAvatarPickerEditsTheDraft(t *testing.T) {
	m := avatarTestModel(t, agentspec.Avatar{})
	rows := signal.Peek(m.settings.AgentDraft)
	i := indexDraft(rows, "claude", "client")
	id := rows[i].ID
	own := func() agentspec.Avatar { return signal.Peek(m.settings.AgentDraft)[i].Avatar }

	p := ggui.ProbeBuilder(func() ggui.Widget { return avatarPicker(m, id, "claude:client") }, ggui.Sz(348, 400))
	defer p.Close()
	// In another colour, the bot inherited from the agent keeps its shape.
	p.Tap("#1f7cf2")
	if got := own(); got != (agentspec.Avatar{Bot: "ghost", Color: "#1f7cf2"}) {
		t.Fatalf("a colour gave %+v", got)
	}
	p.Tap("Cat")
	if got := own(); got != (agentspec.Avatar{Bot: "cat", Color: "#1f7cf2"}) {
		t.Fatalf("a bot gave %+v", got)
	}
	if !m.settings.dirty(signal.Peek(m.settings.Host), signal.Peek(m.settings.AgentDraft)) {
		t.Error("an avatar picked leaves nothing to save")
	}
	agents, err := applyAgents(signal.Peek(m.settings.AgentDraft))
	if err != nil {
		t.Fatal(err)
	}
	if prof, _ := agents["claude"].Profile("client"); prof.Avatar != own() {
		t.Errorf("saved %+v", prof.Avatar)
	}
	p.Tap(Tf("Use %s's", "claude"))
	if got := own(); !got.IsZero() {
		t.Errorf("following the agent left %+v", got)
	}
}

func indexDraft(rows []agentDraft, agent, profile string) int {
	for i, r := range rows {
		if r.Agent == agent && r.Profile == profile {
			return i
		}
	}
	return -1
}
