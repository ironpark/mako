package resume

import (
	"encoding/json"
	"strings"
	"time"
	"unicode"
)

// MaxPayloadBytes bounds the buffered OSC 7577 payload size so an unterminated
// or hostile escape sequence cannot cause unbounded memory growth.
const MaxPayloadBytes = 16 * 1024

type oscState uint8

const (
	stateGround oscState = iota
	stateESC
	stateOSCNum
	stateOSCPayload
	stateOSCESC
	stateOSCIgnore
	stateOSCIgnoreESC
)

// Parser is a streaming-safe OSC 7577 parser that extracts Program Resume
// Protocol hints from raw PTY output chunks. It is not safe for concurrent use;
// the owning session's mutex guards it.
type Parser struct {
	state   oscState
	numBuf  [8]byte
	numLen  int
	payload []byte
	hint    *Hint
}

// Reset clears both the streaming state machine and any stored resume hint.
func (p *Parser) Reset() {
	p.state = stateGround
	p.numLen = 0
	p.payload = p.payload[:0]
	p.hint = nil
}

// Hint returns a copy of the latest active OSC 7577 resume hint, or nil.
func (p *Parser) Hint() *Hint {
	return p.hint.Clone()
}

// Seed initializes the parser's tracked hint (for example when a session is
// started or reattached with an already-persisted hint) so a subsequent OSC
// 7577 clear sequence is reported as a change.
func (p *Parser) Seed(h *Hint) {
	p.hint = h.Clone()
}

// Feed consumes a raw PTY output chunk and updates the stored resume hint
// whenever a valid OSC 7577 sequence completes. It returns changed=true if the
// active hint was updated or cleared by this chunk, along with a clone of the
// current hint (nil if cleared).
func (p *Parser) Feed(chunk []byte, now time.Time) (changed bool, hint *Hint) {
	for _, b := range chunk {
		switch p.state {
		case stateGround:
			if b == 0x1b {
				p.state = stateESC
			}

		case stateESC:
			switch b {
			case ']':
				p.numLen = 0
				p.state = stateOSCNum
			case 0x1b:
				// Stay in stateESC.
			default:
				p.state = stateGround
			}

		case stateOSCNum:
			switch {
			case b >= '0' && b <= '9':
				if p.numLen < len(p.numBuf) {
					p.numBuf[p.numLen] = b
					p.numLen++
				} else {
					p.state = stateOSCIgnore
				}
			case b == ';':
				if p.is7577() {
					p.payload = p.payload[:0]
					p.state = stateOSCPayload
				} else {
					p.state = stateOSCIgnore
				}
			case b == 0x07:
				if p.is7577() {
					p.payload = p.payload[:0]
					if p.applyPayload(now) {
						changed = true
					}
				}
				p.state = stateGround
			case b == 0x1b:
				if p.is7577() {
					p.payload = p.payload[:0]
					p.state = stateOSCESC
				} else {
					p.state = stateOSCIgnoreESC
				}
			case b == 0x18 || b == 0x1a: // CAN / SUB
				p.state = stateGround
			default:
				p.state = stateOSCIgnore
			}

		case stateOSCPayload:
			switch b {
			case 0x07: // BEL
				if p.applyPayload(now) {
					changed = true
				}
				p.payload = p.payload[:0]
				p.state = stateGround
			case 0x1b:
				p.state = stateOSCESC
			case 0x18, 0x1a: // CAN / SUB aborts sequence
				p.payload = p.payload[:0]
				p.state = stateGround
			default:
				if len(p.payload) < MaxPayloadBytes {
					p.payload = append(p.payload, b)
				} else {
					// Overlong payload: drop and ignore until terminator.
					p.payload = p.payload[:0]
					p.state = stateOSCIgnore
				}
			}

		case stateOSCESC:
			switch b {
			case '\\': // ST
				if p.applyPayload(now) {
					changed = true
				}
				p.payload = p.payload[:0]
				p.state = stateGround
			case ']': // New OSC interrupts previous unterminated OSC.
				p.payload = p.payload[:0]
				p.numLen = 0
				p.state = stateOSCNum
			case 0x1b:
				p.payload = p.payload[:0]
				p.state = stateESC
			default:
				p.payload = p.payload[:0]
				p.state = stateGround
			}

		case stateOSCIgnore:
			switch b {
			case 0x07, 0x18, 0x1a:
				p.state = stateGround
			case 0x1b:
				p.state = stateOSCIgnoreESC
			}

		case stateOSCIgnoreESC:
			switch b {
			case '\\':
				p.state = stateGround
			case ']':
				p.numLen = 0
				p.state = stateOSCNum
			case 0x1b:
				// Stay in stateOSCIgnoreESC.
			default:
				p.state = stateGround
			}
		}
	}
	if changed {
		return true, p.hint.Clone()
	}
	return false, nil
}

func (p *Parser) is7577() bool {
	return p.numLen == 4 &&
		p.numBuf[0] == '7' &&
		p.numBuf[1] == '5' &&
		p.numBuf[2] == '7' &&
		p.numBuf[3] == '7'
}

func (p *Parser) applyPayload(now time.Time) bool {
	argv, cwd, clear, ok := ParsePayload(string(p.payload))
	if !ok {
		return false
	}
	if clear {
		if p.hint == nil {
			return false
		}
		p.hint = nil
		return true
	}
	next := &Hint{
		Argv:      argv,
		CWD:       cwd,
		Source:    SourceOSC7577,
		UpdatedAt: now,
	}
	if p.hint != nil && p.hint.Equal(next) {
		p.hint.UpdatedAt = now
		return false
	}
	p.hint = next
	return true
}

// ParsePayload parses the payload body of an OSC 7577 sequence (after "7577;").
// Supported formats:
//   - Clear/reset: "", "clear", "reset", "-"
//   - JSON object: {"argv":["nvim","-S","session.vim"],"cwd":"/work"}
//     (also accepts "command"/"cmd" as []string or string, "dir", and "clear":true)
//   - Key=value pairs: v=1;cwd=/work;cmd=nvim -S session.vim (or argv=[...], clear=1)
//   - Plain command line: nvim -S session.vim (quote-aware, rejecting shell metacharacters)
func ParsePayload(raw string) (argv []string, cwd string, clear bool, ok bool) {
	trimmed := strings.TrimSpace(raw)
	switch strings.ToLower(trimmed) {
	case "", "clear", "reset", "-":
		return nil, "", true, true
	}

	if strings.HasPrefix(trimmed, "{") {
		return parseJSONPayload(trimmed)
	}

	if argv, cwd, clear, matched, valid := parseKVPayload(trimmed); matched {
		return argv, cwd, clear, valid
	}

	args, valid := splitSafeArgs(trimmed)
	if !valid || len(args) == 0 {
		return nil, "", false, false
	}
	return args, "", false, true
}

func parseJSONPayload(raw string) (argv []string, cwd string, clear bool, ok bool) {
	var msg struct {
		Argv    []string        `json:"argv"`
		Command json.RawMessage `json:"command"`
		Cmd     json.RawMessage `json:"cmd"`
		CWD     string          `json:"cwd"`
		Dir     string          `json:"dir"`
		Clear   bool            `json:"clear"`
		Action  string          `json:"action"`
	}
	if err := json.Unmarshal([]byte(raw), &msg); err != nil {
		return nil, "", false, false
	}
	if msg.Clear || strings.EqualFold(strings.TrimSpace(msg.Action), "clear") || strings.EqualFold(strings.TrimSpace(msg.Action), "reset") {
		return nil, "", true, true
	}
	cwd = strings.TrimSpace(msg.CWD)
	if cwd == "" {
		cwd = strings.TrimSpace(msg.Dir)
	}
	if cwd != "" && hasControlChars(cwd) {
		return nil, "", false, false
	}

	switch {
	case len(msg.Argv) > 0:
		argv = msg.Argv
	case len(msg.Command) > 0:
		var okCmd bool
		argv, okCmd = decodeJSONCommand(msg.Command)
		if !okCmd {
			return nil, "", false, false
		}
	case len(msg.Cmd) > 0:
		var okCmd bool
		argv, okCmd = decodeJSONCommand(msg.Cmd)
		if !okCmd {
			return nil, "", false, false
		}
	default:
		return nil, "", false, false
	}

	if !validateArgv(argv) {
		return nil, "", false, false
	}
	return argv, cwd, false, true
}

func decodeJSONCommand(raw json.RawMessage) ([]string, bool) {
	var list []string
	if err := json.Unmarshal(raw, &list); err == nil {
		return list, len(list) > 0
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return splitSafeArgs(s)
	}
	return nil, false
}

func parseKVPayload(raw string) (argv []string, cwd string, clear bool, matched bool, ok bool) {
	parts := splitSemicolonRespectingQuotes(raw)
	if len(parts) == 0 {
		return nil, "", false, false, false
	}
	// Only treat as key=value if the first part is a recognized key=value pair.
	firstKey, _, hasEq := strings.Cut(parts[0], "=")
	if !hasEq || !isKnownKVKey(strings.ToLower(strings.TrimSpace(firstKey))) {
		return nil, "", false, false, false
	}
	matched = true
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		k, v, eq := strings.Cut(part, "=")
		if !eq {
			return nil, "", false, true, false
		}
		k = strings.ToLower(strings.TrimSpace(k))
		v = strings.TrimSpace(v)
		switch k {
		case "v", "version":
			// Accepted metadata.
		case "clear", "reset":
			if v == "" || v == "1" || strings.EqualFold(v, "true") {
				clear = true
			}
		case "action":
			if strings.EqualFold(v, "clear") || strings.EqualFold(v, "reset") {
				clear = true
			}
		case "cwd", "dir":
			if hasControlChars(v) {
				return nil, "", false, true, false
			}
			cwd = v
		case "argv":
			switch {
			case strings.HasPrefix(v, "["):
				var list []string
				if err := json.Unmarshal([]byte(v), &list); err != nil {
					return nil, "", false, true, false
				}
				argv = list
			case strings.ContainsRune(v, '\x1f'):
				argv = strings.Split(v, "\x1f")
			default:
				var valid bool
				argv, valid = splitSafeArgs(v)
				if !valid {
					return nil, "", false, true, false
				}
			}
		case "cmd", "command":
			var valid bool
			argv, valid = splitSafeArgs(v)
			if !valid {
				return nil, "", false, true, false
			}
		default:
			// Ignore unknown forward-compatible keys.
		}
	}
	if clear {
		return nil, "", true, true, true
	}
	if !validateArgv(argv) {
		return nil, "", false, true, false
	}
	return argv, cwd, false, true, true
}

func isKnownKVKey(k string) bool {
	switch k {
	case "v", "version", "clear", "reset", "action", "cwd", "dir", "argv", "cmd", "command":
		return true
	default:
		return false
	}
}

func splitSemicolonRespectingQuotes(s string) []string {
	var parts []string
	var cur strings.Builder
	var inSingle, inDouble, escaped bool
	bracketDepth := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if escaped {
			cur.WriteByte(c)
			escaped = false
			continue
		}
		if c == '\\' && !inSingle {
			cur.WriteByte(c)
			escaped = true
			continue
		}
		if c == '\'' && !inDouble {
			inSingle = !inSingle
			cur.WriteByte(c)
			continue
		}
		if c == '"' && !inSingle {
			inDouble = !inDouble
			cur.WriteByte(c)
			continue
		}
		if !inSingle && !inDouble {
			switch c {
			case '[', '{':
				bracketDepth++
			case ']', '}':
				if bracketDepth > 0 {
					bracketDepth--
				}
			case ';':
				if bracketDepth == 0 {
					parts = append(parts, cur.String())
					cur.Reset()
					continue
				}
			}
		}
		cur.WriteByte(c)
	}
	parts = append(parts, cur.String())
	return parts
}

// splitSafeArgs splits a command string into argv tokens with basic POSIX
// single/double quoting and backslash escaping, rejecting unquoted shell
// metacharacters and control characters.
func splitSafeArgs(s string) ([]string, bool) {
	if hasControlChars(s) {
		return nil, false
	}
	var args []string
	var cur strings.Builder
	var inSingle, inDouble, escaped, hasToken bool

	for i := 0; i < len(s); i++ {
		c := s[i]
		if escaped {
			cur.WriteByte(c)
			escaped = false
			hasToken = true
			continue
		}
		if inSingle {
			if c == '\'' {
				inSingle = false
			} else {
				cur.WriteByte(c)
			}
			continue
		}
		if inDouble {
			switch c {
			case '"':
				inDouble = false
			case '\\':
				escaped = true
			case '`':
				return nil, false
			case '$':
				if i+1 < len(s) && s[i+1] == '(' {
					return nil, false
				}
				cur.WriteByte(c)
			default:
				cur.WriteByte(c)
			}
			continue
		}
		switch c {
		case ' ', '\t':
			if hasToken {
				args = append(args, cur.String())
				cur.Reset()
				hasToken = false
			}
		case '\'':
			inSingle = true
			hasToken = true
		case '"':
			inDouble = true
			hasToken = true
		case '\\':
			escaped = true
			hasToken = true
		case ';', '|', '&', '<', '>', '`':
			return nil, false
		case '$':
			if i+1 < len(s) && s[i+1] == '(' {
				return nil, false
			}
			cur.WriteByte(c)
			hasToken = true
		default:
			cur.WriteByte(c)
			hasToken = true
		}
	}
	if inSingle || inDouble || escaped {
		return nil, false
	}
	if hasToken {
		args = append(args, cur.String())
	}
	if !validateArgv(args) {
		return nil, false
	}
	return args, true
}

func validateArgv(argv []string) bool {
	if len(argv) == 0 {
		return false
	}
	if strings.TrimSpace(argv[0]) == "" || strings.ContainsAny(argv[0], "\t\r\n\x00") {
		return false
	}
	for _, arg := range argv {
		if hasControlChars(arg) {
			return false
		}
	}
	return true
}

func hasControlChars(s string) bool {
	for _, r := range s {
		if r == 0 || (r < 0x20 && r != '\t') || r == 0x7f || unicode.Is(unicode.Cc, r) && r != '\t' {
			return true
		}
	}
	return false
}
