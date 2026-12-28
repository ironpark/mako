// Package spec provides pure-Go lexical, structural, interval, and shortcut
// chord validation for Mako's single-file custom actions script (actions.js)
// and GUI shortcut bindings without pulling in QuickJS or GUI toolkits.
package spec

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	metaspec "github.com/ironpark/mako/internal/agent/metaprompt/spec"
	"github.com/ironpark/mako/internal/wire/keymap"
)

// MinInterval is the minimum periodic timer interval accepted by mako.every.
const MinInterval = time.Second

// ActionShortcutPrefix prefixes custom action IDs in gui.json's "shortcuts" map.
const ActionShortcutPrefix = "action:"

// Supported mako.on(...) lifecycle event names.
const (
	EventSessionCreated = "session.created"
	EventSessionStatus  = "session.status"
	EventSessionDone    = "session.done"
	EventSessionExited  = "session.exited"
)

var validEvents = []string{
	EventSessionCreated,
	EventSessionStatus,
	EventSessionDone,
	EventSessionExited,
}

// BuiltinShortcutIDs lists the built-in window shortcut action IDs accepted in
// gui.json alongside "action:<custom-id>" bindings.
var BuiltinShortcutIDs = []string{
	"new_session",
	"close_tab",
	"reopen_session",
	"rename_session",
	"save_file",
	"command_palette",
	"toggle_preview",
	"toggle_chat",
	"next_waiting",
	"allow_approval",
	"deny_approval",
	"toggle_sidebar",
	"toggle_details",
	"toggle_pane_zoom",
	"open_settings",
	"quick_open",
	"search_project",
	"search_chats",
	"archive_chat",
	"find_in_session",
	"find_next",
	"find_prev",
	"next_diff",
	"prev_diff",
	"open_inbox",
	"side_question",
	"zoom_in",
	"zoom_out",
	"zoom_reset",
	"go_to_agent_1",
	"go_to_agent_2",
	"go_to_agent_3",
	"go_to_agent_4",
	"go_to_agent_5",
	"go_to_agent_6",
	"go_to_agent_7",
	"go_to_agent_8",
	"go_to_agent_9",
}

// Diagnostic describes a single validation issue in actions.js.
type Diagnostic struct {
	Line    int    `json:"line,omitempty"`
	Field   string `json:"field,omitempty"`
	Message string `json:"message"`
}

func (d Diagnostic) Error() string {
	if d.Line > 0 {
		return fmt.Sprintf("line %d: %s", d.Line, d.Message)
	}
	return d.Message
}

// ActionDecl summarizes a statically discovered mako.action(...) registration.
type ActionDecl struct {
	ID          string `json:"id"`
	Title       string `json:"title,omitempty"`
	Description string `json:"description,omitempty"`
	Shortcut    string `json:"shortcut,omitempty"`
	Line        int    `json:"line"`
}

// EventDecl summarizes a statically discovered mako.on(...) registration.
type EventDecl struct {
	Event string `json:"event"`
	Line  int    `json:"line"`
}

// TimerDecl summarizes a statically discovered mako.every(...) registration.
type TimerDecl struct {
	Interval time.Duration `json:"interval"`
	Line     int           `json:"line"`
}

// CheckResult holds statically discovered registrations and diagnostics from
// pure-Go validation of actions.js.
type CheckResult struct {
	Actions []ActionDecl `json:"actions,omitempty"`
	Events  []EventDecl  `json:"events,omitempty"`
	Timers  []TimerDecl  `json:"timers,omitempty"`
	Errors  []Diagnostic `json:"errors,omitempty"`
}

// OK reports whether validation found zero errors.
func (r CheckResult) OK() bool { return len(r.Errors) == 0 }

// ValidateActionID checks that id is a non-empty, single-token custom action ID
// without whitespace or control characters.
func ValidateActionID(id string) error {
	if strings.TrimSpace(id) == "" {
		return errors.New("action id cannot be empty")
	}
	if id != strings.TrimSpace(id) {
		return fmt.Errorf("action id %q must not have leading or trailing whitespace", id)
	}
	if len(id) > 128 {
		return fmt.Errorf("action id %q exceeds 128 characters", id)
	}
	for _, r := range id {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return fmt.Errorf("action id %q must not contain whitespace or control characters", id)
		}
	}
	return nil
}

// ValidateEvent checks whether ev is a supported mako.on(...) lifecycle event.
func ValidateEvent(ev string) error {
	if strings.TrimSpace(ev) == "" {
		return errors.New("mako.on event name cannot be empty")
	}
	if !slices.Contains(validEvents, ev) {
		return fmt.Errorf("unknown mako.on event %q (expected one of %s)", ev, strings.Join(validEvents, ", "))
	}
	return nil
}

// ValidShortcutActionID reports whether id is a valid key in gui.json's
// "shortcuts" object (either a built-in window shortcut ID or "action:<id>").
func ValidShortcutActionID(id string) bool {
	if slices.Contains(BuiltinShortcutIDs, id) {
		return true
	}
	if _, ok := keymap.LookupAction(id); ok {
		return true
	}
	if customID, ok := strings.CutPrefix(id, ActionShortcutPrefix); ok {
		return ValidateActionID(customID) == nil
	}
	return false
}

// ParseInterval parses a mako.every interval given as milliseconds (int, int64,
// float64) or a duration string ("30s", "5m", "1h", "1d") and enforces minFloor.
func ParseInterval(v any, minFloor time.Duration) (time.Duration, error) {
	if minFloor <= 0 {
		minFloor = MinInterval
	}
	switch x := v.(type) {
	case int:
		return parseIntervalMS(float64(x), minFloor)
	case int64:
		return parseIntervalMS(float64(x), minFloor)
	case float64:
		return parseIntervalMS(x, minFloor)
	case string:
		return parseIntervalString(x, minFloor)
	default:
		return 0, errors.New("mako.every interval must be a positive millisecond number or duration string (e.g. \"30s\", \"5m\")")
	}
}

func parseIntervalMS(ms float64, minFloor time.Duration) (time.Duration, error) {
	if math.IsNaN(ms) || math.IsInf(ms, 0) || ms <= 0 {
		return 0, fmt.Errorf("mako.every interval %v must be a positive duration", ms)
	}
	if ms > float64(math.MaxInt64/int64(time.Millisecond)) {
		return 0, errors.New("mako.every interval is too large")
	}
	d := time.Duration(ms * float64(time.Millisecond))
	if d < minFloor {
		return 0, fmt.Errorf("mako.every interval %s must be at least %s", d, minFloor)
	}
	return d, nil
}

func parseIntervalString(raw string, minFloor time.Duration) (time.Duration, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, errors.New("mako.every interval cannot be empty")
	}
	var (
		d   time.Duration
		err error
	)
	if numPart, ok := strings.CutSuffix(s, "d"); ok && numPart != "" {
		if days, ferr := strconv.ParseFloat(numPart, 64); ferr == nil && !math.IsNaN(days) && !math.IsInf(days, 0) {
			d = time.Duration(days * float64(24*time.Hour))
		} else {
			err = fmt.Errorf("invalid duration %q", raw)
		}
	} else {
		d, err = time.ParseDuration(s)
	}
	if err != nil {
		return 0, fmt.Errorf("invalid mako.every interval %q: %w", raw, err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("mako.every interval %q must be positive", raw)
	}
	if d < minFloor {
		return 0, fmt.Errorf("mako.every interval %q (%s) must be at least %s", raw, d, minFloor)
	}
	return d, nil
}

// ValidateChord checks that raw is a valid keyboard shortcut chord matching
// Mako's GUI chord parser (at least one modifier + non-modifier key, or F1..F24).
func ValidateChord(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", errors.New("shortcut chord cannot be empty")
	}
	lower := strings.ToLower(s)
	parts := strings.Split(lower, "+")
	if strings.HasSuffix(lower, "++") {
		if len(parts) < 3 {
			return "", fmt.Errorf("invalid shortcut chord %q", raw)
		}
		parts = append(parts[:len(parts)-2], "plus")
	}
	var hasCmd, hasCtrl, hasAlt, hasShift, hasMeta bool
	var keyName string
	for i, p := range parts {
		last := i == len(parts)-1
		switch p {
		case "cmd", "command", "super":
			if last {
				return "", fmt.Errorf("shortcut chord %q names no key", raw)
			}
			hasCmd = true
		case "ctrl", "control":
			if last {
				return "", fmt.Errorf("shortcut chord %q names no key", raw)
			}
			hasCtrl = true
		case "alt", "option", "opt":
			if last {
				return "", fmt.Errorf("shortcut chord %q names no key", raw)
			}
			hasAlt = true
		case "shift":
			if last {
				return "", fmt.Errorf("shortcut chord %q names no key", raw)
			}
			hasShift = true
		case "meta", "win":
			if last {
				return "", fmt.Errorf("shortcut chord %q names no key", raw)
			}
			hasMeta = true
		default:
			if !last {
				return "", fmt.Errorf("invalid modifier %q in shortcut chord %q", p, raw)
			}
			canonKey, isFunc, isMod, ok := lookupChordKey(p)
			if !ok || isMod {
				return "", fmt.Errorf("unknown key %q in shortcut chord %q", p, raw)
			}
			modified := hasCmd || hasCtrl || hasAlt || hasShift || hasMeta
			if !modified && !isFunc {
				return "", fmt.Errorf("shortcut chord %q must include a modifier key (or use F1..F24)", raw)
			}
			keyName = canonKey
		}
	}
	if keyName == "" {
		return "", fmt.Errorf("shortcut chord %q names no key", raw)
	}
	var canon []string
	if hasCtrl {
		canon = append(canon, "ctrl")
	}
	if hasAlt {
		canon = append(canon, "alt")
	}
	if hasShift {
		canon = append(canon, "shift")
	}
	if hasMeta {
		canon = append(canon, "meta")
	}
	if hasCmd {
		canon = append(canon, "cmd")
	}
	canon = append(canon, keyName)
	return strings.Join(canon, "+"), nil
}

func lookupChordKey(name string) (canon string, isFunc, isMod, ok bool) {
	if len(name) == 1 && name[0] >= 'a' && name[0] <= 'z' {
		return name, false, false, true
	}
	if len(name) == 1 && name[0] >= '0' && name[0] <= '9' {
		return name, false, false, true
	}
	if strings.HasPrefix(name, "digit") && len(name) == 6 && name[5] >= '0' && name[5] <= '9' {
		return name[5:], false, false, true
	}
	if strings.HasPrefix(name, "f") && len(name) >= 2 && len(name) <= 3 {
		if n, err := strconv.Atoi(name[1:]); err == nil && n >= 1 && n <= 24 {
			return name, true, false, true
		}
	}
	if strings.HasPrefix(name, "numpad") {
		rest := name[len("numpad"):]
		if len(rest) == 1 && rest[0] >= '0' && rest[0] <= '9' {
			return name, false, false, true
		}
		switch rest {
		case "add", "decimal", "divide", "enter", "equal", "multiply", "subtract":
			return name, false, false, true
		}
	}
	switch name {
	case "alt", "altleft", "altright",
		"control", "controlleft", "controlright",
		"shift", "shiftleft", "shiftright",
		"meta", "metaleft", "metaright",
		"capslock", "numlock", "scrolllock":
		return name, false, true, true
	case "esc", "escape":
		return "escape", false, false, true
	case "return", "enter":
		return "enter", false, false, true
	case "up", "arrowup":
		return "up", false, false, true
	case "down", "arrowdown":
		return "down", false, false, true
	case "left", "arrowleft":
		return "left", false, false, true
	case "right", "arrowright":
		return "right", false, false, true
	case "plus", "=", "equal":
		return "=", false, false, true
	case "minus", "-":
		return "-", false, false, true
	case "del", "delete":
		return "delete", false, false, true
	case "pgup", "pageup":
		return "pageup", false, false, true
	case "pgdn", "pagedown":
		return "pagedown", false, false, true
	case "bksp", "backspace":
		return "backspace", false, false, true
	case ",", "comma":
		return ",", false, false, true
	case ".", "period":
		return ".", false, false, true
	case "/", "slash":
		return "/", false, false, true
	case ";", "semicolon":
		return ";", false, false, true
	case "'", "quote":
		return "'", false, false, true
	case "[", "bracketleft":
		return "[", false, false, true
	case "]", "bracketright":
		return "]", false, false, true
	case `\`, "backslash", "intlbackslash":
		return `\`, false, false, true
	case "`", "backquote":
		return "`", false, false, true
	case "space", "tab", "home", "end", "insert", "pause", "printscreen", "contextmenu":
		return name, false, false, true
	}
	return "", false, false, false
}

// ValidateSource performs pure-Go lexical, delimiter, and mako.{action,on,every}
// registration checks on an actions.js script using MinInterval (1s).
func ValidateSource(src string) CheckResult {
	return ValidateSourceWithMinInterval(src, MinInterval)
}

// ValidateSourceWithMinInterval performs pure-Go lexical, delimiter, and
// mako.{action,on,every} registration checks using minFloor for mako.every.
func ValidateSourceWithMinInterval(src string, minFloor time.Duration) CheckResult {
	if minFloor <= 0 {
		minFloor = MinInterval
	}
	var res CheckResult
	toks, lexErr := metaspec.LexJSWithErrors(src)
	if lexErr != nil {
		line := lexErrorLine(src, toks)
		res.Errors = append(res.Errors, Diagnostic{
			Line:    line,
			Message: lexErr.Error(),
		})
		return res
	}

	seenTopLevelActions := map[string]int{} // action ID -> first top-level declaration line
	braceDepth := 0

	for i := range len(toks) {
		t0 := toks[i]
		if t0.Kind == metaspec.JSTokPunct {
			switch t0.Text {
			case "{", "${":
				braceDepth++
			case "}":
				if braceDepth > 0 {
					braceDepth--
				}
			}
		}
		if i+3 >= len(toks) {
			continue
		}
		if t0.Kind != metaspec.JSTokIdent || t0.Text != "mako" {
			continue
		}
		if i > 0 && toks[i-1].Kind == metaspec.JSTokPunct && (toks[i-1].Text == "." || toks[i-1].Text == "?.") {
			continue
		}
		tDot := toks[i+1]
		if tDot.Kind != metaspec.JSTokPunct || (tDot.Text != "." && tDot.Text != "?.") {
			continue
		}
		tMethod := toks[i+2]
		if tMethod.Kind != metaspec.JSTokIdent {
			continue
		}
		tOpen := toks[i+3]
		if tOpen.Kind != metaspec.JSTokPunct || tOpen.Text != "(" {
			continue
		}

		closeIdx, args := splitCallArgs(toks, i+3)
		if closeIdx < 0 {
			continue
		}
		callLine := lineAtOffset(src, t0.Start)

		switch tMethod.Text {
		case "action":
			checkActionCall(src, callLine, braceDepth == 0, args, seenTopLevelActions, &res)
		case "on":
			checkOnCall(src, callLine, args, &res)
		case "every":
			checkEveryCall(src, callLine, args, minFloor, &res)
		}
	}

	return res
}

func hasSpreadArg(args [][]metaspec.JSToken) bool {
	for _, a := range args {
		if len(a) > 0 && a[0].Kind == metaspec.JSTokPunct && a[0].Text == "..." {
			return true
		}
	}
	return false
}

func checkActionCall(src string, callLine int, topLevel bool, args [][]metaspec.JSToken, seenTopLevel map[string]int, res *CheckResult) {
	if hasSpreadArg(args) {
		return
	}
	if len(args) < 2 || len(args) > 3 {
		res.Errors = append(res.Errors, Diagnostic{
			Line:    callLine,
			Field:   "mako.action",
			Message: fmt.Sprintf("mako.action expects 2 or 3 arguments (got %d)", len(args)),
		})
		return
	}

	var decl ActionDecl
	decl.Line = callLine

	idLine := tokenSliceLine(src, args[0], callLine)
	if idStr, isLit, ok := literalString(args[0]); isLit {
		if !ok {
			res.Errors = append(res.Errors, Diagnostic{
				Line:    idLine,
				Field:   "mako.action",
				Message: "mako.action id must be a string",
			})
		} else if err := ValidateActionID(idStr); err != nil {
			res.Errors = append(res.Errors, Diagnostic{
				Line:    idLine,
				Field:   "mako.action",
				Message: fmt.Sprintf("mako.action: %v", err),
			})
		} else if topLevel {
			if firstLine, dup := seenTopLevel[idStr]; dup {
				res.Errors = append(res.Errors, Diagnostic{
					Line:    idLine,
					Field:   "mako.action",
					Message: fmt.Sprintf("duplicate mako.action id %q (already registered on line %d)", idStr, firstLine),
				})
			} else {
				seenTopLevel[idStr] = idLine
				decl.ID = idStr
			}
		} else {
			decl.ID = idStr
		}
	} else if isDefinitelyNonStringLiteral(args[0]) {
		res.Errors = append(res.Errors, Diagnostic{
			Line:    idLine,
			Field:   "mako.action",
			Message: "mako.action id must be a non-empty string",
		})
	}

	if len(args) == 2 {
		if isObjectLiteral(args[1]) {
			props, hasSpread := extractObjectProps(args[1])
			applyMetaProps(src, callLine, props, &decl, res)
			if !hasSpread {
				if _, hasRun := props["run"]; !hasRun {
					if _, hasHandler := props["handler"]; !hasHandler {
						res.Errors = append(res.Errors, Diagnostic{
							Line:    tokenSliceLine(src, args[1], callLine),
							Field:   "mako.action",
							Message: "mako.action metadata object requires a handler function argument (or run/handler property)",
						})
					}
				}
			}
		} else if isNonCallableLiteral(args[1]) {
			res.Errors = append(res.Errors, Diagnostic{
				Line:    tokenSliceLine(src, args[1], callLine),
				Field:   "mako.action",
				Message: "mako.action handler must be a function",
			})
		}
	} else {
		// 3 arguments: (id, meta, fn)
		if isObjectLiteral(args[1]) {
			props, _ := extractObjectProps(args[1])
			applyMetaProps(src, callLine, props, &decl, res)
		} else if isDefinitelyNonObjectLiteral(args[1]) {
			res.Errors = append(res.Errors, Diagnostic{
				Line:    tokenSliceLine(src, args[1], callLine),
				Field:   "mako.action",
				Message: "mako.action metadata must be an object",
			})
		}
		if isNonCallableLiteral(args[2]) || isObjectLiteral(args[2]) {
			res.Errors = append(res.Errors, Diagnostic{
				Line:    tokenSliceLine(src, args[2], callLine),
				Field:   "mako.action",
				Message: "mako.action handler must be a function",
			})
		}
	}

	if decl.ID != "" {
		res.Actions = append(res.Actions, decl)
	}
}

func applyMetaProps(src string, callLine int, props map[string][]metaspec.JSToken, decl *ActionDecl, res *CheckResult) {
	if titleToks, ok := props["title"]; ok {
		if s, isLit, valid := literalString(titleToks); isLit && valid {
			decl.Title = s
		}
	}
	if descToks, ok := props["description"]; ok {
		if s, isLit, valid := literalString(descToks); isLit && valid {
			decl.Description = s
		}
	}
	if scToks, ok := props["shortcut"]; ok {
		scLine := tokenSliceLine(src, scToks, callLine)
		if s, isLit, valid := literalString(scToks); isLit {
			if !valid {
				res.Errors = append(res.Errors, Diagnostic{
					Line:    scLine,
					Field:   "mako.action.shortcut",
					Message: "mako.action shortcut must be a valid chord string",
				})
			} else if strings.TrimSpace(s) != "" {
				canon, err := ValidateChord(s)
				if err != nil {
					res.Errors = append(res.Errors, Diagnostic{
						Line:    scLine,
						Field:   "mako.action.shortcut",
						Message: err.Error(),
					})
				} else {
					decl.Shortcut = canon
				}
			}
		} else if isDefinitelyNonStringLiteral(scToks) {
			res.Errors = append(res.Errors, Diagnostic{
				Line:    scLine,
				Field:   "mako.action.shortcut",
				Message: "mako.action shortcut must be a string",
			})
		}
	}
}

func checkOnCall(src string, callLine int, args [][]metaspec.JSToken, res *CheckResult) {
	if hasSpreadArg(args) {
		return
	}
	if len(args) != 2 {
		res.Errors = append(res.Errors, Diagnostic{
			Line:    callLine,
			Field:   "mako.on",
			Message: fmt.Sprintf("mako.on expects 2 arguments (got %d)", len(args)),
		})
		return
	}
	evLine := tokenSliceLine(src, args[0], callLine)
	if evStr, isLit, ok := literalString(args[0]); isLit {
		if !ok {
			res.Errors = append(res.Errors, Diagnostic{
				Line:    evLine,
				Field:   "mako.on",
				Message: "mako.on event must be a string",
			})
		} else if err := ValidateEvent(evStr); err != nil {
			res.Errors = append(res.Errors, Diagnostic{
				Line:    evLine,
				Field:   "mako.on",
				Message: err.Error(),
			})
		} else {
			res.Events = append(res.Events, EventDecl{Event: evStr, Line: evLine})
		}
	} else if isDefinitelyNonStringLiteral(args[0]) {
		res.Errors = append(res.Errors, Diagnostic{
			Line:    evLine,
			Field:   "mako.on",
			Message: "mako.on event must be a string",
		})
	}
	if isNonCallableLiteral(args[1]) || isObjectLiteral(args[1]) {
		res.Errors = append(res.Errors, Diagnostic{
			Line:    tokenSliceLine(src, args[1], callLine),
			Field:   "mako.on",
			Message: "mako.on handler must be a function",
		})
	}
}

func checkEveryCall(src string, callLine int, args [][]metaspec.JSToken, minFloor time.Duration, res *CheckResult) {
	if hasSpreadArg(args) {
		return
	}
	if len(args) != 2 {
		res.Errors = append(res.Errors, Diagnostic{
			Line:    callLine,
			Field:   "mako.every",
			Message: fmt.Sprintf("mako.every expects 2 arguments (got %d)", len(args)),
		})
		return
	}
	ivLine := tokenSliceLine(src, args[0], callLine)
	if strVal, isStr, ok := literalString(args[0]); isStr {
		if !ok {
			res.Errors = append(res.Errors, Diagnostic{
				Line:    ivLine,
				Field:   "mako.every",
				Message: "invalid mako.every interval string",
			})
		} else if d, err := ParseInterval(strVal, minFloor); err != nil {
			res.Errors = append(res.Errors, Diagnostic{
				Line:    ivLine,
				Field:   "mako.every",
				Message: err.Error(),
			})
		} else {
			res.Timers = append(res.Timers, TimerDecl{Interval: d, Line: ivLine})
		}
	} else if numVal, isNum, ok := literalNumber(args[0]); isNum {
		if !ok {
			res.Errors = append(res.Errors, Diagnostic{
				Line:    ivLine,
				Field:   "mako.every",
				Message: "invalid mako.every numeric interval",
			})
		} else if d, err := ParseInterval(numVal, minFloor); err != nil {
			res.Errors = append(res.Errors, Diagnostic{
				Line:    ivLine,
				Field:   "mako.every",
				Message: err.Error(),
			})
		} else {
			res.Timers = append(res.Timers, TimerDecl{Interval: d, Line: ivLine})
		}
	} else if isDefinitelyInvalidIntervalLiteral(args[0]) {
		res.Errors = append(res.Errors, Diagnostic{
			Line:    ivLine,
			Field:   "mako.every",
			Message: "mako.every interval must be a positive millisecond number or duration string (e.g. \"30s\", \"5m\")",
		})
	}

	if isNonCallableLiteral(args[1]) || isObjectLiteral(args[1]) {
		res.Errors = append(res.Errors, Diagnostic{
			Line:    tokenSliceLine(src, args[1], callLine),
			Field:   "mako.every",
			Message: "mako.every handler must be a function",
		})
	}
}

func splitCallArgs(toks []metaspec.JSToken, openParenIdx int) (int, [][]metaspec.JSToken) {
	depth := 0
	argStart := openParenIdx + 1
	var args [][]metaspec.JSToken
	for i := openParenIdx; i < len(toks); i++ {
		t := toks[i]
		if t.Kind == metaspec.JSTokPunct {
			switch t.Text {
			case "(", "[", "{", "${":
				depth++
				continue
			case ")", "]", "}":
				depth--
				if depth == 0 && t.Text == ")" {
					rem := toks[argStart:i]
					if len(rem) > 0 {
						args = append(args, rem)
					}
					return i, args
				}
				continue
			case ",":
				if depth == 1 {
					args = append(args, toks[argStart:i])
					argStart = i + 1
				}
			}
		}
	}
	return -1, nil
}

func isObjectLiteral(toks []metaspec.JSToken) bool {
	return len(toks) >= 2 &&
		toks[0].Kind == metaspec.JSTokPunct && toks[0].Text == "{" &&
		toks[len(toks)-1].Kind == metaspec.JSTokPunct && toks[len(toks)-1].Text == "}"
}

func extractObjectProps(toks []metaspec.JSToken) (map[string][]metaspec.JSToken, bool) {
	props := map[string][]metaspec.JSToken{}
	hasSpread := false
	if !isObjectLiteral(toks) {
		return props, false
	}
	inner := toks[1 : len(toks)-1]
	depth := 0
	entryStart := 0
	processEntry := func(entry []metaspec.JSToken) {
		if len(entry) == 0 {
			return
		}
		if entry[0].Kind == metaspec.JSTokPunct && entry[0].Text == "..." {
			hasSpread = true
			return
		}
		// Method shorthand: run(...) { ... } or async run(...) { ... }
		k := 0
		if entry[k].Kind == metaspec.JSTokIdent && entry[k].Text == "async" && len(entry) > 1 {
			k++
		}
		if k+1 < len(entry) && entry[k].Kind == metaspec.JSTokIdent &&
			entry[k+1].Kind == metaspec.JSTokPunct && entry[k+1].Text == "(" {
			props[entry[k].Text] = entry
			return
		}
		// Key: value
		if len(entry) >= 3 && entry[1].Kind == metaspec.JSTokPunct && entry[1].Text == ":" {
			var key string
			switch entry[0].Kind {
			case metaspec.JSTokIdent:
				key = entry[0].Text
			case metaspec.JSTokLiteral:
				if s, isLit, ok := literalString(entry[:1]); isLit && ok {
					key = s
				}
			}
			if key != "" {
				props[key] = entry[2:]
			}
			return
		}
		// Shorthand property { title }
		if len(entry) == 1 && entry[0].Kind == metaspec.JSTokIdent {
			props[entry[0].Text] = entry
		}
	}
	for i, t := range inner {
		if t.Kind == metaspec.JSTokPunct {
			switch t.Text {
			case "(", "[", "{", "${":
				depth++
			case ")", "]", "}":
				depth--
			case ",":
				if depth == 0 {
					processEntry(inner[entryStart:i])
					entryStart = i + 1
				}
			}
		}
	}
	if entryStart < len(inner) {
		processEntry(inner[entryStart:])
	}
	return props, hasSpread
}

func literalString(toks []metaspec.JSToken) (val string, isLit bool, ok bool) {
	if len(toks) != 1 || toks[0].Kind != metaspec.JSTokLiteral {
		return "", false, false
	}
	raw := toks[0].Text
	if len(raw) >= 2 && (raw[0] == '"' || raw[0] == '\'') && raw[len(raw)-1] == raw[0] {
		s, err := unquoteJSString(raw)
		return s, true, err == nil
	}
	if len(raw) >= 2 && raw[0] == '`' && raw[len(raw)-1] == '`' {
		// Plain template literal without interpolation
		s, err := unquoteJSString(raw)
		return s, true, err == nil
	}
	return "", false, false
}

func unquoteJSString(raw string) (string, error) {
	if len(raw) < 2 {
		return "", errors.New("short string literal")
	}
	body := raw[1 : len(raw)-1]
	var b strings.Builder
	b.Grow(len(body))
	for i := 0; i < len(body); i++ {
		c := body[i]
		if c != '\\' {
			b.WriteByte(c)
			continue
		}
		i++
		if i >= len(body) {
			return "", errors.New("trailing backslash")
		}
		switch body[i] {
		case 'n':
			b.WriteByte('\n')
		case 'r':
			b.WriteByte('\r')
		case 't':
			b.WriteByte('\t')
		case 'b':
			b.WriteByte('\b')
		case 'f':
			b.WriteByte('\f')
		case 'v':
			b.WriteByte('\v')
		case '0':
			b.WriteByte(0)
		case '\\', '\'', '"', '`', '$':
			b.WriteByte(body[i])
		case '\n':
			// Escaped line continuation
		case '\r':
			if i+1 < len(body) && body[i+1] == '\n' {
				i++
			}
		case 'x':
			if i+2 >= len(body) {
				return "", errors.New("invalid \\x escape")
			}
			v, err := strconv.ParseUint(body[i+1:i+3], 16, 8)
			if err != nil {
				return "", err
			}
			b.WriteByte(byte(v))
			i += 2
		case 'u':
			if i+1 < len(body) && body[i+1] == '{' {
				end := strings.IndexByte(body[i+2:], '}')
				if end < 0 {
					return "", errors.New("unclosed \\u{...} escape")
				}
				v, err := strconv.ParseUint(body[i+2:i+2+end], 16, 32)
				if err != nil || v > unicode.MaxRune {
					return "", errors.New("invalid unicode escape")
				}
				b.WriteRune(rune(v))
				i += 2 + end
			} else {
				if i+4 >= len(body) {
					return "", errors.New("invalid \\u escape")
				}
				v, err := strconv.ParseUint(body[i+1:i+5], 16, 32)
				if err != nil {
					return "", err
				}
				b.WriteRune(rune(v))
				i += 4
			}
		default:
			b.WriteByte(body[i])
		}
	}
	return b.String(), nil
}

func literalNumber(toks []metaspec.JSToken) (val float64, isNum bool, ok bool) {
	sign := 1.0
	idx := 0
	if len(toks) == 2 && toks[0].Kind == metaspec.JSTokPunct && (toks[0].Text == "-" || toks[0].Text == "+") {
		if toks[0].Text == "-" {
			sign = -1.0
		}
		idx = 1
	} else if len(toks) != 1 {
		return 0, false, false
	}
	if toks[idx].Kind == metaspec.JSTokIdent {
		switch toks[idx].Text {
		case "NaN":
			return math.NaN(), true, true
		case "Infinity":
			return sign * math.Inf(1), true, true
		}
		return 0, false, false
	}
	if toks[idx].Kind != metaspec.JSTokLiteral {
		return 0, false, false
	}
	raw := toks[idx].Text
	if raw == "" || raw[0] == '\'' || raw[0] == '"' || raw[0] == '`' || raw[0] == '/' {
		return 0, false, false
	}
	cleaned := strings.ReplaceAll(raw, "_", "")
	if strings.HasPrefix(cleaned, "0x") || strings.HasPrefix(cleaned, "0X") {
		u, err := strconv.ParseUint(cleaned[2:], 16, 64)
		if err != nil {
			return 0, true, false
		}
		return sign * float64(u), true, true
	}
	f, err := strconv.ParseFloat(cleaned, 64)
	if err != nil {
		return 0, true, false
	}
	return sign * f, true, true
}

func isDefinitelyNonStringLiteral(toks []metaspec.JSToken) bool {
	if _, isNum, _ := literalNumber(toks); isNum {
		return true
	}
	if isObjectLiteral(toks) || isArrayLiteral(toks) {
		return true
	}
	if len(toks) == 1 && toks[0].Kind == metaspec.JSTokIdent {
		switch toks[0].Text {
		case "null", "undefined", "true", "false":
			return true
		}
	}
	return false
}

func isDefinitelyNonObjectLiteral(toks []metaspec.JSToken) bool {
	if _, isStr, _ := literalString(toks); isStr {
		return true
	}
	if _, isNum, _ := literalNumber(toks); isNum {
		return true
	}
	if isArrayLiteral(toks) {
		return true
	}
	if len(toks) == 1 && toks[0].Kind == metaspec.JSTokIdent {
		switch toks[0].Text {
		case "null", "undefined", "true", "false":
			return true
		}
	}
	return false
}

func isDefinitelyInvalidIntervalLiteral(toks []metaspec.JSToken) bool {
	if isObjectLiteral(toks) || isArrayLiteral(toks) {
		return true
	}
	if len(toks) == 1 && toks[0].Kind == metaspec.JSTokIdent {
		switch toks[0].Text {
		case "null", "undefined", "true", "false":
			return true
		}
	}
	return false
}

func isNonCallableLiteral(toks []metaspec.JSToken) bool {
	if len(toks) == 0 {
		return true
	}
	if _, isStr, _ := literalString(toks); isStr {
		return true
	}
	if _, isNum, _ := literalNumber(toks); isNum {
		return true
	}
	if isArrayLiteral(toks) {
		return true
	}
	if len(toks) == 1 && toks[0].Kind == metaspec.JSTokIdent {
		switch toks[0].Text {
		case "null", "undefined", "true", "false":
			return true
		}
	}
	return false
}

func isArrayLiteral(toks []metaspec.JSToken) bool {
	return len(toks) >= 2 &&
		toks[0].Kind == metaspec.JSTokPunct && toks[0].Text == "[" &&
		toks[len(toks)-1].Kind == metaspec.JSTokPunct && toks[len(toks)-1].Text == "]"
}

func tokenSliceLine(src string, toks []metaspec.JSToken, fallback int) int {
	if len(toks) == 0 {
		return fallback
	}
	return lineAtOffset(src, toks[0].Start)
}

func lexErrorLine(src string, toks []metaspec.JSToken) int {
	if len(toks) == 0 {
		return 1
	}
	last := toks[len(toks)-1]
	return lineAtOffset(src, last.Start)
}

func lineAtOffset(src string, offset int) int {
	if offset <= 0 {
		return 1
	}
	if offset > len(src) {
		offset = len(src)
	}
	return 1 + strings.Count(src[:offset], "\n")
}
