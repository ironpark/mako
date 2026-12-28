package gui

import (
	"encoding/json"
	"maps"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"github.com/ironpark/mako/internal/app/gui/i18n"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/guiprefs"
	"github.com/ironpark/mako/internal/wire/keymap"
)

// prefs are the desktop app's own settings, kept apart from the daemon's
// config.json in gui.json beside it. Equal keeps a signal holding it from
// notifying on a write that changes nothing.
type prefs prefsSchema
type prefsSchema = guiprefs.Settings[backdrop, botAvatarPrefs, scopeKey, keptProject, space, agentTeam]

func (p prefs) keymapConfig() keymap.FileConfig {
	return keymap.FileConfig{
		Shortcuts:         p.Shortcuts,
		KeySequences:      p.KeySequences,
		KeyModes:          p.KeyModes,
		SequenceTimeoutMs: p.SequenceTimeoutMs,
	}
}

// Equal compares settings by value, projects included, so the prefs signal
// drops redundant writes.
func (p prefs) Equal(o prefs) bool { return reflect.DeepEqual(p, o) }

// uiScaleFactor returns the overall UI scale multiplier in [0.5, 2.0].
func (p prefs) uiScaleFactor() float64 {
	s := p.UIScale
	if s == 0 {
		s = defaultUIScale
	}
	return float64(min(max(s, minUIScale), maxUIScale)) / 100.0
}

func defaultPrefs() prefs {
	home, _ := os.UserHomeDir()
	return prefs{
		Theme:           "system",
		Language:        "system",
		UIScale:         defaultUIScale,
		ChatFontSize:    defaultChatFontSize,
		ChatMaxWidth:    defaultChatMaxWidth,
		ToolActivity:    activityBalanced,
		ToolImages:      true,
		CloudFiles:      true,
		UsageOverlay:    true,
		UsageCorner:     "top-right",
		UsageDisplay:    "used",
		WindowBackdrop:  defaultBackdrop(),
		SessionBackdrop: defaultBackdrop(),
		BotAvatar:       defaultBotAvatarPrefs(),
		FontSize:        guiprefs.DefaultFontSize,
		LineHeight:      guiprefs.DefaultLineHeight,
		CursorStyle:     "block",
		CursorBlink:     true,
		Scrollback:      10000,
		CopyOnSelect:    false,
		DefaultAgent:    "claude",
		DefaultProject:  home,
		ConfirmKill:     true,
		SyncWorkspace:   true,
		ApproveInApp:    true,
		Notify:          true,
		SleepAfter:      guiprefs.DefaultSleepAfter,
		OpenView:        openTerminal,
		OpenLinksIn:     openLinksLoopbackOnly,
		DaemonMode:      "auto",
		DaemonOnQuit:    daemonOnQuitKeep,
		UpdateChannel:   updateChannelStable,
		AgentGroup:      agentGroupFolder,
		AgentSort:       agentSortRecent,
		AgentProgress:   true,
	}
}

const (
	daemonOnQuitKeep    = "keep"
	daemonOnQuitAsk     = "ask"
	daemonOnQuitStop    = "stop"
	daemonOnQuitStopAll = "stop_all"

	updateChannelStable = "stable"
	updateChannelBeta   = "beta"

	openLinksInApp        = "in-app"
	openLinksLoopbackOnly = "loopback-only"
	openLinksExternal     = "external"
)

// Bounds the settings page offers, also applied to a hand-edited file.
const (
	uiScaleStep            = 10
	minChatMaxWidth        = guiprefs.MinChatMaxWidth
	defaultChatMaxWidth    = guiprefs.DefaultChatMaxWidth
	maxChatMaxWidth        = guiprefs.MaxChatMaxWidth
	minUIScale             = guiprefs.MinUIScale
	maxUIScale             = guiprefs.MaxUIScale
	defaultUIScale         = guiprefs.DefaultUIScale
	defaultChatFontSize    = guiprefs.DefaultChatFontSize
	minFontSize            = guiprefs.MinFontSize
	maxFontSize            = guiprefs.MaxFontSize
	minLineHeight          = guiprefs.MinLineHeight
	maxLineHeight          = guiprefs.MaxLineHeight
	minScrollback          = guiprefs.MinScrollback
	maxScrollback          = guiprefs.MaxScrollback
	minSleepAfter          = guiprefs.MinSleepAfter
	maxSleepAfter          = guiprefs.MaxSleepAfter
	defaultBackdropOpacity = 0.25
)

func (p prefs) normalized() prefs {
	d := defaultPrefs()
	(*prefsSchema)(&p).NormalizeBounds(nil)
	// A theme of the user's is checked when the window paints: skin.Pick
	// takes one that is gone for the system's.
	if p.Theme == "" {
		p.Theme = d.Theme
	}
	if !slices.Contains(activityLevels, p.ToolActivity) {
		p.ToolActivity = d.ToolActivity
	}
	p.UIFont = strings.TrimSpace(p.UIFont)
	p.CodeFont = strings.TrimSpace(p.CodeFont)
	p.TerminalFont = strings.TrimSpace(p.TerminalFont)
	p.WindowBackdrop, p.SessionBackdrop = p.WindowBackdrop.normalized(), p.SessionBackdrop.normalized()
	p.Shaders = p.Shaders.Normalized()
	p.BotAvatar = p.BotAvatar.normalized()
	if _, ok := i18n.Catalog(p.Language); !ok && p.Language != "system" {
		p.Language = d.Language
	}
	if _, ok := usageCornerLabels[p.UsageCorner]; !ok {
		p.UsageCorner = d.UsageCorner
	}
	if _, ok := usageDisplayLabels[p.UsageDisplay]; !ok {
		p.UsageDisplay = d.UsageDisplay
	}
	switch p.DaemonMode {
	case "auto", "external":
	default:
		// Legacy "embedded" (and empty/unknown values) normalize to "auto",
		// which connects to or spawns a standalone background makod.
		p.DaemonMode = d.DaemonMode
	}
	switch p.DaemonOnQuit {
	case daemonOnQuitKeep, daemonOnQuitAsk, daemonOnQuitStop, daemonOnQuitStopAll:
	default:
		p.DaemonOnQuit = d.DaemonOnQuit
	}
	switch p.UpdateChannel {
	case updateChannelStable, updateChannelBeta:
	default:
		p.UpdateChannel = d.UpdateChannel
	}
	if !slices.Contains(agentGroups, p.AgentGroup) {
		p.AgentGroup = d.AgentGroup
	}
	if !slices.Contains(agentSorts, p.AgentSort) {
		p.AgentSort = d.AgentSort
	}
	if !slices.Contains(agentFilters, p.AgentFilter) {
		p.AgentFilter = d.AgentFilter
	}
	if c, ok := skin.ParseHex(p.AgentProgressColor); ok {
		p.AgentProgressColor = skin.HexString(c)
	} else {
		p.AgentProgressColor = d.AgentProgressColor
	}
	if c, ok := skin.ParseHex(p.AgentDoneColor); ok {
		p.AgentDoneColor = skin.HexString(c)
	} else {
		p.AgentDoneColor = d.AgentDoneColor
	}
	if c, ok := skin.ParseHex(p.AgentMergedColor); ok {
		p.AgentMergedColor = skin.HexString(c)
	} else {
		p.AgentMergedColor = d.AgentMergedColor
	}
	switch p.CursorStyle {
	case "block", "bar", "underline":
	default:
		p.CursorStyle = d.CursorStyle
	}
	if p.OpenView != openChat {
		p.OpenView = openTerminal
	}
	switch p.OpenLinksIn {
	case openLinksInApp, openLinksLoopbackOnly, openLinksExternal:
	default:
		p.OpenLinksIn = d.OpenLinksIn
	}
	p.BrowserProfile = p.BrowserProfile.Normalized()
	p.BrowserExtensions = p.BrowserExtensions.Normalized()
	// A width of 0 is none kept: the window layout's applies.
	if p.SidebarWidth != 0 {
		p.SidebarWidth = min(max(p.SidebarWidth, minSidebarWidth), maxSidebarWidth)
	}
	if p.DetailsWidth != 0 {
		p.DetailsWidth = min(max(p.DetailsWidth, minDetailsWidth), maxDetailsWidth)
	}
	for id, size := range p.LayoutSizes {
		if !(size > 0) || math.IsInf(size, 0) {
			p.LayoutSizes = maps.Clone(p.LayoutSizes)
			delete(p.LayoutSizes, id)
		}
	}
	if p.SidebarSplit == 0 {
		p.SidebarSplit = sidebarSplit
	}
	p.SidebarSplit = min(max(p.SidebarSplit, minSidebarSplit), maxSidebarSplit)
	if p.SidebarMenu == 0 {
		p.SidebarMenu = sidebarMenu
	}
	p.SidebarMenu = min(max(p.SidebarMenu, minSidebarMenu), maxSidebarMenu)
	if p.DefaultAgent == "" {
		p.DefaultAgent = d.DefaultAgent
	}
	if len(p.Projects) > 0 {
		seen := make(map[fileRoot]bool, len(p.Projects))
		projects := make([]keptProject, 0, len(p.Projects))
		for _, r := range p.Projects {
			if r.Path == "" || seen[r.fileRoot] {
				continue
			}
			seen[r.fileRoot] = true
			projects = append(projects, r)
		}
		p.Projects = projects
	}
	normKM := normalizePrefsKeymap(p.keymapConfig())
	p.Shortcuts = normKM.Shortcuts
	p.KeySequences = normKM.KeySequences
	p.KeyModes = normKM.KeyModes
	p.SequenceTimeoutMs = normKM.SequenceTimeoutMs
	return p
}

func prefsPath() (string, error) { return configFile("gui.json") }

// configFile is the path of a file of the window's in mako's folder.
func configFile(name string) (string, error) {
	dir, err := config.Dir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, name), nil
}

// readPrefs reads gui.json, which w writes, falling back to the defaults for
// a missing file or field, or for what does not read.
func readPrefs(w *fileWriter) prefs {
	p := defaultPrefs()
	path, err := prefsPath()
	if err != nil {
		return p
	}
	if body, _ := w.load(path, &p); body != nil {
		p = splitCodeFont(p, body)
	}
	return p.normalized()
}

// splitCodeFont keeps code in the font it was in when gui.json, body, is
// older than the code font: the terminal's font was then every monospaced
// font's.
func splitCodeFont(p prefs, body []byte) prefs {
	var keys map[string]json.RawMessage
	if json.Unmarshal(body, &keys) != nil {
		return p
	}
	if _, ok := keys["code_font"]; !ok {
		p.CodeFont = p.TerminalFont
	}
	return p
}

// prefsFile is gui.json as p is written down.
func prefsFile(p prefs) (path string, body []byte, err error) {
	if body, err = json.MarshalIndent(p, "", "  "); err != nil {
		return "", nil, err
	}
	path, err = configFile("gui.json")
	return path, append(body, '\n'), err
}

// savePrefs writes gui.json now; the window writes it through its
// fileWriter instead, off the UI goroutine.
func savePrefs(p prefs) error {
	path, body, err := prefsFile(p)
	if err != nil {
		return err
	}
	return writeWindowFile(path, body)
}
