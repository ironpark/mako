package spec

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"reflect"
	"slices"
	"strings"

	"github.com/ironpark/mako/internal/wire/guiprefs"
	"github.com/ironpark/mako/internal/wire/keymap"
)

type strictGUIBackdrop struct {
	Overlay struct {
		Enabled bool   `json:"enabled"`
		Mode    string `json:"mode"`
	} `json:"overlay"`
	Image    string  `json:"image,omitempty"`
	Opacity  float64 `json:"opacity"`
	Fit      string  `json:"fit,omitempty"`
	Position string  `json:"position,omitempty"`
	Width    float64 `json:"width,omitempty"`
	Height   float64 `json:"height,omitempty"`
	MarginX  float64 `json:"margin_x,omitempty"`
	MarginY  float64 `json:"margin_y,omitempty"`
}

type strictGUIBotAvatar struct {
	Enabled    bool   `json:"enabled"`
	Avatar     string `json:"avatar,omitempty"`
	Color      string `json:"color,omitempty"`
	Mood       string `json:"mood,omitempty"`
	CustomJSON string `json:"custom_json,omitempty"`
}

type strictGUIScopeKey struct {
	Section string `json:"section"`
	Root    string `json:"root,omitempty"`
}

type strictGUIKeptProject struct {
	Node   string `json:"node"`
	Path   string `json:"path"`
	Owner  string `json:"owner,omitempty"`
	Remote string `json:"remote,omitempty"`
	Added  bool   `json:"added,omitempty"`
}

type strictGUISpace struct {
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	Color    string   `json:"color,omitempty"`
	Owners   []string `json:"owners,omitempty"`
	Projects []string `json:"projects,omitempty"`
	Hidden   []string `json:"hidden,omitempty"`
	Sessions []string `json:"sessions,omitempty"`
	Layout   string   `json:"layout,omitempty"`
}

type strictGUITeamMember struct {
	Name  string `json:"name"`
	Agent string `json:"agent"`
	Role  string `json:"role,omitempty"`
}

type strictGUITeam struct {
	Name             string                `json:"name"`
	IsolateWorktrees bool                  `json:"isolate_worktrees,omitempty"`
	Members          []strictGUITeamMember `json:"members,omitempty"`
}

type strictGUIPrefs = guiprefs.Settings[strictGUIBackdrop, strictGUIBotAvatar, strictGUIScopeKey, strictGUIKeptProject, strictGUISpace, strictGUITeam]

// GUIPrefsSchemaType exposes the reflected schema struct used by CheckGUIJSON
// so internal/app/gui tests can enforce 100% field and tag parity with gui.prefs
// without introducing a cmd/mako -> internal/app/gui dependency.
func GUIPrefsSchemaType() reflect.Type {
	return reflect.TypeFor[strictGUIPrefs]()
}

// CheckGUIJSON strictly validates a gui.json byte payload without mutating
// anything on disk, catching unknown keys, invalid shortcut action IDs or
// chords, invalid daemon modes, and out-of-range numeric settings.
func CheckGUIJSON(data []byte) []Diagnostic {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return []Diagnostic{{Line: 1, Message: "empty JSON document"}}
	}
	if trimmed[0] != '{' {
		return []Diagnostic{{Line: 1, Message: "gui.json root must be a JSON object"}}
	}

	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var gp strictGUIPrefs
	if err := dec.Decode(&gp); err != nil {
		return []Diagnostic{guiDiagnosticFromJSONErr(data, err)}
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		msg := "unexpected trailing JSON data"
		if err != nil {
			msg = err.Error()
		}
		return []Diagnostic{{Line: 1, Message: msg}}
	}

	var diags []Diagnostic

	switch gp.DaemonMode {
	case "", "auto", "embedded", "external":
	default:
		diags = append(diags, Diagnostic{
			Field:   "daemon_mode",
			Line:    findKeyLine(data, "daemon_mode"),
			Message: fmt.Sprintf("invalid daemon_mode %q (want auto, embedded, or external)", gp.DaemonMode),
		})
	}

	switch gp.DaemonOnQuit {
	case "", "keep", "ask", "stop", "stop_all":
	default:
		diags = append(diags, Diagnostic{
			Field:   "daemon_on_quit",
			Line:    findKeyLine(data, "daemon_on_quit"),
			Message: fmt.Sprintf("invalid daemon_on_quit %q (want keep, ask, stop, or stop_all)", gp.DaemonOnQuit),
		})
	}

	switch gp.OpenLinksIn {
	case "", "loopback-only", "in-app", "external":
	default:
		diags = append(diags, Diagnostic{
			Field:   "open_links_in",
			Line:    findKeyLine(data, "open_links_in"),
			Message: fmt.Sprintf("invalid open_links_in %q (want loopback-only, in-app, or external)", gp.OpenLinksIn),
		})
	}

	if !guiprefs.ValidBrowserProfile(gp.BrowserProfile.Browser) {
		diags = append(diags, Diagnostic{
			Field:   "browser_profile.browser",
			Line:    findKeyLine(data, "browser"),
			Message: fmt.Sprintf("invalid browser_profile.browser %q (want one of: %s)", gp.BrowserProfile.Browser, strings.Join(guiprefs.BrowserProfileBrowsers, ", ")),
		})
	}
	for i, raw := range gp.BrowserProfile.Domains {
		if guiprefs.NormalizeBrowserDomain(raw) == "" {
			diags = append(diags, Diagnostic{
				Field:   fmt.Sprintf("browser_profile.domains[%d]", i),
				Line:    findKeyLine(data, "domains"),
				Message: fmt.Sprintf("invalid browser_profile.domains[%d] %q", i, raw),
			})
		}
	}

	if len(gp.BrowserExtensions.Items) > guiprefs.MaxBrowserExtensions {
		diags = append(diags, Diagnostic{
			Field:   "browser_extensions.items",
			Line:    findKeyLine(data, "browser_extensions"),
			Message: fmt.Sprintf("browser_extensions.items has %d entries (max %d)", len(gp.BrowserExtensions.Items), guiprefs.MaxBrowserExtensions),
		})
	}
	seenExtIDs := make(map[string]bool, len(gp.BrowserExtensions.Items))
	for i, ext := range gp.BrowserExtensions.Items {
		field := fmt.Sprintf("browser_extensions.items[%d]", i)
		id := strings.TrimSpace(ext.ID)
		if id == "" {
			diags = append(diags, Diagnostic{
				Field:   field + ".id",
				Line:    findKeyLine(data, "items"),
				Message: fmt.Sprintf("%s.id cannot be empty", field),
			})
		} else if seenExtIDs[id] {
			diags = append(diags, Diagnostic{
				Field:   field + ".id",
				Line:    findKeyLine(data, id),
				Message: fmt.Sprintf("duplicate browser extension id %q", id),
			})
		} else {
			seenExtIDs[id] = true
		}
		if strings.TrimSpace(ext.Path) == "" {
			diags = append(diags, Diagnostic{
				Field:   field + ".path",
				Line:    findKeyLine(data, "items"),
				Message: fmt.Sprintf("%s.path cannot be empty", field),
			})
		}
	}

	switch gp.UpdateChannel {
	case "", "stable", "beta":
	default:
		diags = append(diags, Diagnostic{
			Field:   "update_channel",
			Line:    findKeyLine(data, "update_channel"),
			Message: fmt.Sprintf("invalid update_channel %q (want stable or beta)", gp.UpdateChannel),
		})
	}

	switch gp.CursorStyle {
	case "", "block", "bar", "underline":
	default:
		diags = append(diags, Diagnostic{
			Field:   "cursor_style",
			Line:    findKeyLine(data, "cursor_style"),
			Message: fmt.Sprintf("invalid cursor_style %q (want block, bar, or underline)", gp.CursorStyle),
		})
	}

	switch gp.Language {
	case "", "system", "en", "ko":
	default:
		diags = append(diags, Diagnostic{
			Field:   "language",
			Line:    findKeyLine(data, "language"),
			Message: fmt.Sprintf("invalid language %q (want system, en, or ko)", gp.Language),
		})
	}

	gp.NormalizeBounds(func(field, message string) {
		diags = append(diags, Diagnostic{Field: field, Line: findKeyLine(data, field), Message: message})
	})
	if gp.SequenceTimeoutMs < 0 {
		diags = append(diags, Diagnostic{
			Field:   "sequence_timeout_ms",
			Line:    findKeyLine(data, "sequence_timeout_ms"),
			Message: fmt.Sprintf("sequence_timeout_ms (%d) cannot be negative", gp.SequenceTimeoutMs),
		})
	}

	for id, sz := range gp.LayoutSizes {
		if !(sz > 0) || math.IsInf(sz, 0) {
			diags = append(diags, Diagnostic{
				Field:   "layout_sizes." + id,
				Line:    findKeyLine(data, id),
				Message: fmt.Sprintf("layout_sizes[%q] must be positive", id),
			})
		}
	}

	for _, surf := range []struct {
		name string
		cfg  guiprefs.SurfaceShaders
	}{
		{"terminal", gp.Shaders.Terminal},
		{"chat", gp.Shaders.Chat},
		{"window", gp.Shaders.Window},
	} {
		if len(surf.cfg.Passes) > guiprefs.MaxShaderPasses {
			diags = append(diags, Diagnostic{
				Field:   "shaders." + surf.name + ".passes",
				Line:    findKeyLine(data, surf.name),
				Message: fmt.Sprintf("shaders.%s.passes has %d entries (max %d)", surf.name, len(surf.cfg.Passes), guiprefs.MaxShaderPasses),
			})
		}
		for i, pass := range surf.cfg.Passes {
			field := fmt.Sprintf("shaders.%s.passes[%d]", surf.name, i)
			if strings.TrimSpace(pass.Shader) == "" {
				diags = append(diags, Diagnostic{
					Field:   field + ".shader",
					Line:    findKeyLine(data, "shader"),
					Message: fmt.Sprintf("%s.shader cannot be empty", field),
				})
			}
			if pass.Intensity < 0 || pass.Intensity > 1 || math.IsNaN(pass.Intensity) || math.IsInf(pass.Intensity, 0) {
				diags = append(diags, Diagnostic{
					Field:   field + ".intensity",
					Line:    findKeyLine(data, "intensity"),
					Message: fmt.Sprintf("%s.intensity (%v) must be between 0 and 1", field, pass.Intensity),
				})
			}
		}
	}

	if len(gp.Shortcuts) > 0 {
		ids := make([]string, 0, len(gp.Shortcuts))
		for id := range gp.Shortcuts {
			ids = append(ids, id)
		}
		slices.Sort(ids)
		for _, id := range ids {
			chord := gp.Shortcuts[id]
			line := findKeyLine(data, id)
			if !ValidShortcutActionID(id) {
				diags = append(diags, Diagnostic{
					Field:   "shortcuts." + id,
					Line:    line,
					Message: fmt.Sprintf("unknown shortcut action %q (expected a built-in shortcut ID or \"action:<id>\")", id),
				})
				continue
			}
			var chordErr error
			if strings.Contains(chord, ">") {
				_, chordErr = keymap.ParseNormalSequence(chord)
			} else {
				_, chordErr = ValidateChord(chord)
			}
			if chordErr != nil {
				diags = append(diags, Diagnostic{
					Field:   "shortcuts." + id,
					Line:    line,
					Message: chordErr.Error(),
				})
			}
		}
	}

	return diags
}

func guiDiagnosticFromJSONErr(data []byte, err error) Diagnostic {
	var synErr *json.SyntaxError
	if errors.As(err, &synErr) {
		return Diagnostic{
			Line:    lineAtOffset(string(data), int(synErr.Offset)),
			Message: synErr.Error(),
		}
	}
	var typeErr *json.UnmarshalTypeError
	if errors.As(err, &typeErr) {
		return Diagnostic{
			Field:   typeErr.Field,
			Line:    lineAtOffset(string(data), int(typeErr.Offset)),
			Message: fmt.Sprintf("expected %s, got %s", typeErr.Type.String(), typeErr.Value),
		}
	}
	msg := strings.TrimPrefix(err.Error(), "json: ")
	if after, ok := strings.CutPrefix(msg, `unknown field "`); ok {
		if field, _, ok := strings.Cut(after, `"`); ok {
			return Diagnostic{
				Field:   field,
				Line:    findKeyLine(data, field),
				Message: fmt.Sprintf("unknown field %q", field),
			}
		}
	}
	return Diagnostic{Message: msg}
}

func findKeyLine(data []byte, key string) int {
	needle := []byte(`"` + key + `"`)
	if idx := bytes.Index(data, needle); idx >= 0 {
		return lineAtOffset(string(data), idx)
	}
	return 0
}
