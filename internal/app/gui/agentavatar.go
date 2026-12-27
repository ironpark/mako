package gui

import (
	"cmp"
	"errors"
	"fmt"
	"image/color"
	"maps"
	"os"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/platform"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/app/gui/botavatar"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/wire/config"
)

// Agent avatars --------------------------------------------------------------
//
// An agent or a profile may have an avatar of its own, a bot in a colour or a
// picture, kept with its settings so that it goes where they are synced. A
// profile without one is shown as its agent, and an agent without one as
// Appearance says.

// agentAvatars are the avatars cfg gives each target that has one, a profile's
// its agent's while it has none of its own.
func agentAvatars(cfg *config.Config) map[string]agentspec.Avatar {
	out := map[string]agentspec.Avatar{}
	if cfg == nil {
		return out
	}
	for name, a := range cfg.Agents {
		if v := a.Avatar.Normalized(); !v.IsZero() {
			out[name] = v
		}
		for _, p := range a.Profiles {
			if v := p.EffectiveAvatar(a); !v.IsZero() {
				out[agentspec.Target(name, p.Name)] = v
			}
		}
	}
	return out
}

// reconcileAvatars takes the avatars of cfg, just read or saved.
func (s *settingsState) reconcileAvatars(cfg *config.Config) {
	if cfg != nil {
		signal.Set(s.Avatars, agentAvatars(cfg))
	}
}

func newAvatars(cfg *config.Config) *ggui.StateValue[map[string]agentspec.Avatar] {
	return ggui.State(agentAvatars(cfg)).WithEqual(maps.Equal)
}

// avatarOf is the avatar target's sessions have of their own, or their
// agent's; zero for what Appearance says. A profile this device does not know,
// as one of another's may be, is shown as its agent.
func (m *model) avatarOf(target string) agentspec.Avatar {
	all := signal.Get(m.settings.Avatars)
	if v, ok := all[target]; ok {
		return v
	}
	name, _ := agentspec.SplitTarget(target)
	if v, ok := all[name]; ok || !isCloudTarget(name) {
		return v
	}
	return all[claudeAgent]
}

// claudeAgent is the agent whose avatar its cloud sessions are shown with
// while they have none of their own.
const claudeAgent = "claude"

// avatarLook is how an avatar is drawn at one place.
type avatarLook struct {
	Size   float64
	State  botavatar.State
	Seed   uint32
	FPS    int
	Follow bool // the bot looks at the pointer
	Still  bool // the bot does not move
	Key    string
}

// drawAvatar draws own, the avatar of the agent or profile target, or
// Appearance's while it is zero.
func drawAvatar(cfg botAvatarPrefs, own agentspec.Avatar, target string, look avatarLook) ggui.Widget {
	if own.Picture != "" {
		if img := avatarImage(own.Picture, look.Size); img != nil {
			return widget.ClipRoundRect(
				widget.Image(img).Size(look.Size, look.Size).Fit(ggui.FitCover).Alt(targetLabel(target)),
				look.Size*.24)
		}
	}
	def, col, mood := resolveBotAvatar(cfg.with(own), target)
	opts := botavatar.Options{Color: col, State: look.State, Mood: mood, Seed: look.Seed, ReducedMotion: look.Still}
	// Keep the SVG slot key stable across state/color/size transitions:
	// SVGWidget.retainSlot resets the slot whenever doc changes and overwrites
	// the same slot entry instead of stranding prior offload flipbooks.
	return newLiveBotAvatar(def, opts, look.Size, look.FPS, look.Follow, look.Key)
}

// with is p with own's bot and colour in place of the ones picked for every
// agent.
func (p botAvatarPrefs) with(own agentspec.Avatar) botAvatarPrefs {
	if _, ok := botavatar.Lookup(own.Bot); ok {
		p.Avatar, p.Color = own.Bot, ""
	}
	p.Color = cmp.Or(own.Color, p.Color)
	return p
}

// avatarColors are the colours the picker offers for a bot.
var avatarColors = []string{
	"#d97757", "#ff6a1a", "#f8a01c", "#1fbf68", "#14b3a5", "#1f7cf2",
	"#6366f1", "#8b5cf6", "#ec4899", "#f2384b", "#7a7a7a", "#f4f4f4",
}

// draftAvatar is the avatar the drafted row id would be shown with.
func draftAvatar(rows []agentDraft, id int) (row agentDraft, shown agentspec.Avatar) {
	for _, r := range rows {
		if r.ID == id {
			row = r
		}
	}
	shown = row.Avatar
	of := func(agent string) (v agentspec.Avatar) {
		for _, r := range rows {
			if !r.IsProfile && r.Agent == agent {
				v = r.Avatar
			}
		}
		return v
	}
	if shown.IsZero() && row.IsProfile {
		shown = of(row.Agent)
	}
	if shown.IsZero() && isCloudTarget(row.Agent) {
		shown = of(claudeAgent)
	}
	return row, shown
}

// draftAvatarFace draws the avatar the drafted row id would be shown with, or
// other while avatars are off.
func draftAvatarFace(m *model, id int, size float64, other ggui.Widget) ggui.Widget {
	face := signal.Derived(func() agentspec.Avatar {
		_, v := draftAvatar(signal.Get(m.settings.AgentDraft), id)
		return v
	})
	row, _ := draftAvatar(signal.Peek(m.settings.AgentDraft), id)
	return ggui.Reactive(func() ggui.Widget {
		cfg := signal.Get(m.Prefs).BotAvatar
		if !cfg.Enabled {
			return other
		}
		return widget.Box(widget.Center(drawAvatar(cfg, signal.Get(face), row.Agent, avatarLook{
			Size: size, State: botavatar.StateIdle, FPS: 15, Still: true, Key: fmt.Sprintf("draft-avatar:%d", id),
		}))).Size(size, size)
	})
}

// avatarButton is the avatar of the drafted row id, which opens its picker.
func avatarButton(m *model, id int, target string, size float64, other ggui.Widget) ggui.Widget {
	content := ggui.Component(func(ggui.Build) ggui.Widget { return avatarPicker(m, id, target) })
	picker := ui.PopoverWith(draftAvatarFace(m, id, size, other), content).
		Name(Tf("Avatar of %s", target)).Width(348).Pad(12).Align(widget.PopupStart).Key(fmt.Sprintf("avatar:%d", id))
	picker.Trigger().Ghost().Pad(4).Radius(8)
	return borderless(picker)
}

// The two things an avatar may be, as the picker's tabs.
const (
	avatarBot     = "bot"
	avatarPicture = "picture"
)

// avatarPicker picks the avatar of the drafted row id: a bot and its colour,
// or a picture; or gives it up for the one it would be shown with without.
func avatarPicker(m *model, id int, target string) ggui.Widget {
	field := agentField(m, id, func(d *agentDraft) *agentspec.Avatar { return &d.Avatar })
	set := signal.Setter(field)
	row, now := draftAvatar(signal.Peek(m.settings.AgentDraft), id)
	kind := ggui.State(pick(now.Picture != "", avatarPicture, avatarBot))
	kinds := segmented(ui.ToggleGroup(kind).Options([]string{avatarBot, avatarPicture}).
		Format(func(s string) string { return pick(s == avatarPicture, T("Picture"), T("Bot")) }).Name(T("Kind of avatar")))

	follow := pick(row.IsProfile, Tf("Use %s's", row.Agent), T("Use Appearance's"))
	if !row.IsProfile && isCloudTarget(row.Agent) {
		follow = Tf("Use %s's", claudeAgent)
	}
	none := ggui.Map(field, agentspec.Avatar.IsZero)
	return widget.Column(
		widget.Row(kinds, widget.Spacer(),
			ui.Button(follow, func(ggui.UI) { set(agentspec.Avatar{}) }).Ghost().BindDisabled(none),
		).Gap(8).Align(widget.AlignCenter),
		ggui.Reactive(func() ggui.Widget {
			if signal.Get(kind) == avatarPicture {
				return avatarPictureChoice(m, id, set)
			}
			return avatarBotChoice(m, id, set)
		}),
	).Gap(12).Stretch()
}

// avatarBotChoice is the picker's bots and colours.
func avatarBotChoice(m *model, id int, set func(agentspec.Avatar)) ggui.Widget {
	const perRow = 8
	row, shown := draftAvatar(signal.Get(m.settings.AgentDraft), id)
	def, col, _ := resolveBotAvatar(signal.Get(m.Prefs).BotAvatar.with(shown), row.Agent)
	rows := []ggui.Widget{}
	line := []ggui.Widget{}
	for _, d := range botavatar.Builtin {
		thumb := drawAvatar(botAvatarPrefs{}, agentspec.Avatar{Bot: d.ID, Color: col}, row.Agent,
			avatarLook{Size: 26, State: botavatar.StateIdle, FPS: 15, Still: true, Key: fmt.Sprintf("avatar-choice:%d:%s", id, d.ID)})
		face := widget.Box(widget.Center(thumb)).Size(37, 37).Radius(8)
		if d.ID == def.ID && shown.Picture == "" {
			face = face.Fill(skin.Surface3).Border(1.5, skin.Fg)
		}
		line = append(line, ui.ButtonWith(face, func(ggui.UI) { set(agentspec.Avatar{Bot: d.ID, Color: col}) }).
			Ghost().Pad(0).Radius(8).Name(d.Name))
		if len(line) == perRow {
			rows, line = append(rows, widget.Row(line...).Gap(4)), nil
		}
	}
	if len(line) > 0 {
		rows = append(rows, widget.Row(line...).Gap(4))
	}

	// The bot shown keeps its shape in another colour, wherever the shape is
	// from; one drawn from Appearance's own JSON has no ID to keep.
	recolor := func(c string) agentspec.Avatar {
		v := agentspec.Avatar{Color: c}
		if _, ok := botavatar.Lookup(def.ID); ok {
			v.Bot = def.ID
		}
		return v
	}
	swatches := make([]ggui.Widget, len(avatarColors))
	for i, c := range avatarColors {
		rgb, _ := botavatar.ParseHex(c)
		face := widget.Box(widget.Center(widget.EmptyBox().Size(16, 16).Radius(8).Fill(color.NRGBA{uint8(rgb[0]), uint8(rgb[1]), uint8(rgb[2]), 0xff}).Border(1, skin.Border))).Size(24, 24).Radius(12)
		if c == col {
			face = face.Border(1.5, skin.Fg)
		}
		swatches[i] = ui.ButtonWith(face, func(ggui.UI) { set(recolor(c)) }).Ghost().Pad(0).Radius(12).Name(c)
	}
	return widget.Column(
		widget.Column(rows...).Gap(4),
		widget.Row(swatches...).Gap(3),
	).Gap(12)
}

// avatarPictureChoice is the picker's picture: the one shown, and where
// another may come from.
func avatarPictureChoice(m *model, id int, set func(agentspec.Avatar)) ggui.Widget {
	_, shown := draftAvatar(signal.Get(m.settings.AgentDraft), id)
	note := ggui.State("")
	over := ggui.State(false)
	take := func(read func() ([]byte, error)) {
		signal.Set(note, "")
		signal.Async(func() (string, error) {
			data, err := read()
			if err != nil {
				return "", err
			}
			return encodeAvatarPicture(data)
		}, func(pic string, err error) {
			switch {
			case errors.Is(err, platform.ErrCanceled):
			case err != nil:
				signal.Set(note, T("That file is not a picture Mako can show."))
			default:
				set(agentspec.Avatar{Picture: pic})
			}
		})
	}
	choose := ui.Button(T("Choose a picture…"), func(ggui.UI) {
		dialogs := ggui.CurrentHost().Dialogs()
		take(func() ([]byte, error) {
			path, err := dialogs.OpenFile(platform.FileDialog{Title: T("Choose a picture"), Filters: []platform.FileFilter{
				{Name: T("Images"), Extensions: []string{"png", "jpg", "jpeg", "gif", "webp", "bmp"}},
			}})
			if err != nil {
				return nil, err
			}
			return readAvatarFile(path)
		})
	}).Secondary()
	paste := ui.Button(T("Paste"), func(ggui.UI) {
		data, ok := platform.ReadImage(ggui.CurrentClipboard())
		if !ok {
			signal.Set(note, T("The clipboard has no picture."))
			return
		}
		take(func() ([]byte, error) { return data, nil })
	}).Ghost()

	var face ggui.Widget = icon("file-image").Size(24).Color(skin.ExtraMuted)
	if img := avatarImage(shown.Picture, 64); shown.Picture != "" && img != nil {
		face = widget.ClipRoundRect(widget.Image(img).Size(64, 64).Alt(T("Picture")), 14)
	}
	body := widget.Row(
		widget.Box(widget.Center(face)).Size(64, 64).Radius(14).Fill(skin.Surface2),
		widget.Expanded(widget.Column(
			widget.Row(choose, paste).Gap(6),
			muted(widget.Text(T("Or drop one here. It is cut to a square.")).Size(12)),
			ggui.View(note, func(s string) ggui.Widget {
				if s == "" {
					return widget.EmptyBox()
				}
				return widget.Text(s).Size(12).Color(skin.DotDown)
			}),
		).Gap(6).Stretch()),
	).Gap(12).Align(widget.AlignCenter)
	zone := ggui.Reactive(func() ggui.Widget {
		// The popover is borderless, so the zone is told by its fill.
		return widget.Box(body).Pad(10).Radius(10).Fill(pick(signal.Get(over), skin.Surface3, skin.Surface1))
	})
	return widget.Pointer(zone).OnDropHover(signal.Setter(over)).OnDrop(func(ev ggui.DropEvent) {
		signal.Set(over, false)
		if paths := ev.Paths(); len(paths) > 0 {
			take(func() ([]byte, error) { return readAvatarFile(paths[0]) })
		}
	})
}

// maxAvatarFile bounds a file read to take a picture from.
const maxAvatarFile = 32 << 20

func readAvatarFile(path string) ([]byte, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() || fi.Size() > maxAvatarFile {
		return nil, errors.New("not a file a picture is read from")
	}
	return os.ReadFile(path)
}
