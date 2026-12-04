// Package osc7501 implements the Program Status Protocol (OSC 7501, rev 0.4):
// streaming detection, parsing, stripping, and hierarchical record tracking
// for terminal programs reporting idle, working, blocked, done, error, or clear.
package osc7501

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// Standard Program Status Protocol states.
const (
	StateIdle    = "idle"
	StateWorking = "working"
	StateDone    = "done"
	StateBlocked = "blocked"
	StateError   = "error"
	StateClear   = "clear"
)

// Standard blocked kinds.
const (
	KindPermission = "permission"
	KindQuestion   = "question"
	KindAuth       = "auth"
)

// Feature-detection query and reply sequences.
const (
	Query      = "\x1b]7501;?\x1b\\"
	QueryReply = "\x1b]7501;?:states=idle,working,done,blocked,error:kinds=permission,question,auth\x1b\\"
)

// Hard limits defined by OSC 7501 rev 0.4.
const (
	MaxSequenceBytes     = 4096
	MaxBodyBytes         = 4088
	MaxKeyBytes          = 16
	MaxIDBytes           = 128
	MaxIDLevels          = 8
	MaxSegmentBytes      = 32
	MaxAppBytes          = 32
	MaxTitleEncodedBytes = 256
	MaxTitleDecodedBytes = 192
	MaxMsgEncodedBytes   = 2732
	MaxMsgDecodedBytes   = 2048
	MaxRecords           = 256
)

// Parse errors.
var (
	ErrNoState      = errors.New("osc7501: missing state")
	ErrUnknownState = errors.New("osc7501: unknown state")
	ErrLimit        = errors.New("osc7501: limit exceeded")
	ErrInvalidID    = errors.New("osc7501: invalid id")
	ErrInvalidApp   = errors.New("osc7501: invalid app")
	ErrInvalidText  = errors.New("osc7501: invalid text")
)

// Report is a single parsed OSC 7501 status report.
type Report struct {
	State       string
	ID          string
	Kind        string
	App         string
	Title       string
	Message     string
	Progress    int  // 0..100 when HasProgress is true, -1 otherwise
	HasProgress bool
}

// Parse parses the body of an OSC 7501 sequence (the bytes between "7501;" and
// the terminator). A non-nil error means the entire report must be discarded.
func Parse(body []byte) (Report, error) {
	if len(body) > MaxBodyBytes {
		return Report{}, fmt.Errorf("%w: body is %d bytes, max %d", ErrLimit, len(body), MaxBodyBytes)
	}
	rep := Report{Progress: -1}
	for part := range bytes.SplitSeq(body, []byte{':'}) {
		if len(part) == 0 {
			continue
		}
		eq := bytes.IndexByte(part, '=')
		if eq <= 0 {
			continue // malformed pair without key=value is skipped
		}
		key := part[:eq]
		val := part[eq+1:]
		if len(key) > MaxKeyBytes {
			return Report{}, fmt.Errorf("%w: key is %d bytes, max %d", ErrLimit, len(key), MaxKeyBytes)
		}
		if !isLowerAlpha(key) || !isValidValue(val) {
			continue // malformed pair is skipped
		}
		switch string(key) {
		case "state":
			s := string(val)
			switch s {
			case StateIdle, StateWorking, StateDone, StateBlocked, StateError, StateClear:
				rep.State = s
			default:
				return Report{}, fmt.Errorf("%w: %q", ErrUnknownState, s)
			}
		case "id":
			id := string(val)
			if err := validateID(id); err != nil {
				return Report{}, err
			}
			rep.ID = id
		case "app":
			app := string(val)
			if err := validateApp(app); err != nil {
				return Report{}, err
			}
			rep.App = app
		case "kind":
			switch k := string(val); k {
			case KindPermission, KindQuestion, KindAuth:
				rep.Kind = k
			default:
				rep.Kind = ""
			}
		case "progress":
			if p, ok := parseProgress(val); ok {
				rep.Progress = p
				rep.HasProgress = true
			} else {
				rep.Progress = -1
				rep.HasProgress = false
			}
		case "title":
			txt, err := decodeText(val, "title", MaxTitleEncodedBytes, MaxTitleDecodedBytes)
			if err != nil {
				return Report{}, err
			}
			rep.Title = txt
		case "msg":
			txt, err := decodeText(val, "msg", MaxMsgEncodedBytes, MaxMsgDecodedBytes)
			if err != nil {
				return Report{}, err
			}
			rep.Message = txt
		default:
			// Unknown keys are skipped.
		}
	}
	if rep.State == "" {
		return Report{}, ErrNoState
	}
	if rep.State != StateBlocked {
		rep.Kind = ""
	}
	if rep.State != StateWorking && rep.State != StateBlocked {
		rep.Progress = -1
		rep.HasProgress = false
	}
	if rep.State == StateClear {
		rep.App = ""
		rep.Title = ""
		rep.Message = ""
	}
	return rep, nil
}

func isLowerAlpha(b []byte) bool {
	if len(b) == 0 {
		return false
	}
	for _, c := range b {
		if c < 'a' || c > 'z' {
			return false
		}
	}
	return true
}

func isValidValue(b []byte) bool {
	for _, c := range b {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case c == '_' || c == '.' || c == ',' || c == '+' || c == '/' || c == '=' || c == '-':
		default:
			return false
		}
	}
	return true
}

func isIdentSegment(s string) bool {
	if len(s) == 0 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case c == '_' || c == '.' || c == '+' || c == '-':
		default:
			return false
		}
	}
	return true
}

func validateID(id string) error {
	if len(id) == 0 {
		return fmt.Errorf("%w: empty id", ErrInvalidID)
	}
	if len(id) > MaxIDBytes {
		return fmt.Errorf("%w: id is %d bytes, max %d", ErrLimit, len(id), MaxIDBytes)
	}
	levels := 0
	for seg := range strings.SplitSeq(id, "/") {
		levels++
		if levels > MaxIDLevels {
			return fmt.Errorf("%w: id has more than %d levels", ErrLimit, MaxIDLevels)
		}
		if len(seg) > MaxSegmentBytes {
			return fmt.Errorf("%w: id segment is %d bytes, max %d", ErrLimit, len(seg), MaxSegmentBytes)
		}
		if !isIdentSegment(seg) {
			return fmt.Errorf("%w: segment %q", ErrInvalidID, seg)
		}
	}
	return nil
}

func validateApp(app string) error {
	if len(app) == 0 {
		return fmt.Errorf("%w: empty app", ErrInvalidApp)
	}
	if len(app) > MaxAppBytes {
		return fmt.Errorf("%w: app is %d bytes, max %d", ErrLimit, len(app), MaxAppBytes)
	}
	if !isIdentSegment(app) {
		return fmt.Errorf("%w: %q", ErrInvalidApp, app)
	}
	return nil
}

func parseProgress(b []byte) (int, bool) {
	if len(b) == 0 || len(b) > 3 {
		return -1, false
	}
	n := 0
	for _, c := range b {
		if c < '0' || c > '9' {
			return -1, false
		}
		n = n*10 + int(c-'0')
	}
	if n < 0 || n > 100 {
		return -1, false
	}
	return n, true
}

func decodeText(encoded []byte, field string, maxEncoded, maxDecoded int) (string, error) {
	if len(encoded) > maxEncoded {
		return "", fmt.Errorf("%w: %s encoded is %d bytes, max %d", ErrLimit, field, len(encoded), maxEncoded)
	}
	if len(encoded) == 0 {
		return "", nil
	}
	// Spec rev 0.4: standard base64 alphabet, padding is optional.
	// Reject misplaced padding or invalid length before decoding.
	trimmed := bytes.TrimRight(encoded, "=")
	padCount := len(encoded) - len(trimmed)
	if padCount > 2 || bytes.IndexByte(trimmed, '=') >= 0 {
		return "", fmt.Errorf("%w: %s invalid base64 padding", ErrInvalidText, field)
	}
	if padCount > 0 && len(encoded)%4 != 0 {
		return "", fmt.Errorf("%w: %s invalid padded base64 length", ErrInvalidText, field)
	}
	dst := make([]byte, base64.RawStdEncoding.DecodedLen(len(trimmed)))
	n, err := base64.RawStdEncoding.Decode(dst, trimmed)
	if err != nil {
		return "", fmt.Errorf("%w: %s base64: %v", ErrInvalidText, field, err)
	}
	dst = dst[:n]
	if len(dst) > maxDecoded {
		return "", fmt.Errorf("%w: %s decoded is %d bytes, max %d", ErrLimit, field, len(dst), maxDecoded)
	}
	if !utf8.Valid(dst) {
		return "", fmt.Errorf("%w: %s is not valid UTF-8", ErrInvalidText, field)
	}
	for _, r := range string(dst) {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			return "", fmt.Errorf("%w: %s contains control character U+%04X", ErrInvalidText, field, r)
		}
	}
	return string(dst), nil
}

// scannerState tracks streaming OSC 7501 framing across arbitrary chunk splits.
type scannerState uint8

const (
	scanGround scannerState = iota
	scanESC
	scanOSCParam
	scanOSCBody
	scanOSCBodyESC
	scanOSCDiscard
	scanOSCDiscardESC
)

const oscPrefix = "7501;"

// Scanner inspects a byte stream for OSC 7501 reports and feature-detection
// queries without modifying the stream. Sequences may be split across Feed
// calls at any byte boundary and terminated by BEL (\x07) or ST (\x1b\\).
type Scanner struct {
	OnReport func(Report)
	OnQuery  func()

	state  scannerState
	prefix int
	body   []byte
}

// Reset clears any partially buffered escape sequence.
func (s *Scanner) Reset() {
	s.state = scanGround
	s.prefix = 0
	s.body = s.body[:0]
}

// Feed processes the next chunk of terminal output bytes.
func (s *Scanner) Feed(chunk []byte) {
	for _, b := range chunk {
		switch s.state {
		case scanGround:
			if b == 0x1b {
				s.state = scanESC
			}
		case scanESC:
			switch b {
			case ']':
				s.state = scanOSCParam
				s.prefix = 0
			case 0x1b:
				s.state = scanESC
			default:
				s.state = scanGround
			}
		case scanOSCParam:
			switch {
			case b == oscPrefix[s.prefix]:
				s.prefix++
				if s.prefix == len(oscPrefix) {
					s.state = scanOSCBody
					s.body = s.body[:0]
				}
			case b == 0x1b:
				s.state = scanESC
			default:
				s.state = scanGround
			}
		case scanOSCBody:
			switch b {
			case 0x07: // BEL
				s.emitBody()
				s.state = scanGround
			case 0x1b: // ESC (potential ST)
				s.state = scanOSCBodyESC
			case 0x18, 0x1a: // CAN / SUB aborts sequence
				s.body = s.body[:0]
				s.state = scanGround
			default:
				if len(s.body) < MaxBodyBytes {
					s.body = append(s.body, b)
				} else {
					// Exceeded max body length; discard until terminator.
					s.body = s.body[:0]
					s.state = scanOSCDiscard
				}
			}
		case scanOSCBodyESC:
			switch b {
			case '\\': // ST
				s.emitBody()
				s.state = scanGround
			case ']': // aborted previous OSC, starting a new OSC
				s.body = s.body[:0]
				s.state = scanOSCParam
				s.prefix = 0
			case 0x1b:
				s.body = s.body[:0]
				s.state = scanESC
			default:
				s.body = s.body[:0]
				s.state = scanGround
			}
		case scanOSCDiscard:
			switch b {
			case 0x07, 0x18, 0x1a:
				s.state = scanGround
			case 0x1b:
				s.state = scanOSCDiscardESC
			}
		case scanOSCDiscardESC:
			switch b {
			case '\\':
				s.state = scanGround
			case ']':
				s.state = scanOSCParam
				s.prefix = 0
			case 0x1b:
				s.state = scanESC
			default:
				s.state = scanGround
			}
		}
	}
}

func (s *Scanner) emitBody() {
	body := s.body
	s.body = s.body[:0]
	if len(body) == 1 && body[0] == '?' {
		if s.OnQuery != nil {
			s.OnQuery()
		}
		return
	}
	if s.OnReport == nil {
		return
	}
	if rep, err := Parse(body); err == nil {
		s.OnReport(rep)
	}
}

// Stripper removes OSC 7501 sequences from a byte stream while leaving all
// other bytes and escape sequences intact. Call Flush at end-of-stream to
// release any trailing bytes held for an incomplete prefix.
type Stripper struct {
	state  scannerState
	prefix int
	held   []byte
	bodyN  int
}

// Reset clears internal buffering state.
func (s *Stripper) Reset() {
	s.state = scanGround
	s.prefix = 0
	s.held = s.held[:0]
	s.bodyN = 0
}

// Strip removes complete OSC 7501 sequences from chunk and returns the remaining bytes.
func (s *Stripper) Strip(chunk []byte) []byte {
	out := make([]byte, 0, len(chunk))
	for _, b := range chunk {
		switch s.state {
		case scanGround:
			if b == 0x1b {
				s.state = scanESC
				s.held = append(s.held[:0], b)
			} else {
				out = append(out, b)
			}
		case scanESC:
			switch b {
			case ']':
				s.state = scanOSCParam
				s.prefix = 0
				s.held = append(s.held, b)
			case 0x1b:
				out = append(out, s.held...)
				s.held = append(s.held[:0], b)
			default:
				out = append(out, s.held...)
				out = append(out, b)
				s.held = s.held[:0]
				s.state = scanGround
			}
		case scanOSCParam:
			switch {
			case b == oscPrefix[s.prefix]:
				s.held = append(s.held, b)
				s.prefix++
				if s.prefix == len(oscPrefix) {
					s.state = scanOSCBody
					s.held = s.held[:0]
					s.bodyN = 0
				}
			case b == 0x1b:
				out = append(out, s.held...)
				s.held = append(s.held[:0], b)
				s.state = scanESC
			default:
				out = append(out, s.held...)
				out = append(out, b)
				s.held = s.held[:0]
				s.state = scanGround
			}
		case scanOSCBody:
			switch b {
			case 0x07, 0x18, 0x1a:
				s.state = scanGround
				s.bodyN = 0
			case 0x1b:
				s.state = scanOSCBodyESC
			default:
				s.bodyN++
				if s.bodyN > MaxBodyBytes {
					s.state = scanOSCDiscard
				}
			}
		case scanOSCBodyESC:
			switch b {
			case '\\':
				s.state = scanGround
				s.bodyN = 0
			case ']':
				s.state = scanOSCParam
				s.prefix = 0
				s.held = append(s.held[:0], 0x1b, ']')
			case 0x1b:
				s.state = scanESC
				s.held = append(s.held[:0], b)
			default:
				out = append(out, 0x1b, b)
				s.state = scanGround
			}
		case scanOSCDiscard:
			switch b {
			case 0x07, 0x18, 0x1a:
				s.state = scanGround
			case 0x1b:
				s.state = scanOSCDiscardESC
			}
		case scanOSCDiscardESC:
			switch b {
			case '\\':
				s.state = scanGround
			case ']':
				s.state = scanOSCParam
				s.prefix = 0
				s.held = append(s.held[:0], 0x1b, ']')
			case 0x1b:
				s.state = scanESC
				s.held = append(s.held[:0], b)
			default:
				out = append(out, 0x1b, b)
				s.state = scanGround
			}
		}
	}
	return out
}

// Flush returns any bytes held for an unterminated prefix at end-of-stream.
func (s *Stripper) Flush() []byte {
	if len(s.held) == 0 {
		s.Reset()
		return nil
	}
	out := append([]byte(nil), s.held...)
	s.Reset()
	return out
}

// Record is an active OSC 7501 status record stored by Tracker.
type Record struct {
	Report
	UpdatedAt time.Time
	order     uint64 // monotonic insertion/update order for tie-breaking & LRU
}

// Tracker maintains the active hierarchical OSC 7501 records for one terminal
// session, enforcing the 256-record cap with LRU eviction, ancestor app
// inheritance, subtree clear semantics, and urgency-based effective selection.
// It is not safe for concurrent use; its session's lock guards it.
type Tracker struct {
	records map[string]Record
	clock   uint64
}

// Reset removes all tracked records.
func (t *Tracker) Reset() {
	t.records = nil
	t.clock = 0
}

// Len returns the number of active records.
func (t *Tracker) Len() int {
	return len(t.records)
}

// Apply applies a parsed OSC 7501 report at time now.
func (t *Tracker) Apply(rep Report, now time.Time) {
	if rep.State == StateClear {
		if len(t.records) == 0 {
			return
		}
		if rep.ID == "" {
			clear(t.records)
			return
		}
		prefix := rep.ID + "/"
		for id := range t.records {
			if id == rep.ID || strings.HasPrefix(id, prefix) {
				delete(t.records, id)
			}
		}
		return
	}
	if t.records == nil {
		t.records = make(map[string]Record)
	}
	if _, exists := t.records[rep.ID]; !exists && len(t.records) >= MaxRecords {
		t.evictOldest()
	}
	t.clock++
	t.records[rep.ID] = Record{
		Report:    rep,
		UpdatedAt: now,
		order:     t.clock,
	}
}

func (t *Tracker) evictOldest() {
	var oldestID string
	var oldestOrder uint64
	first := true
	for id, rec := range t.records {
		if first || rec.order < oldestOrder {
			oldestID = id
			oldestOrder = rec.order
			first = false
		}
	}
	if !first {
		delete(t.records, oldestID)
	}
}

// Effective returns the single most pressing active record, resolving inherited
// app names from nearest ancestors when absent on the winning record.
// Returns (Record{}, false) when no records are active.
func (t *Tracker) Effective() (Record, bool) {
	if len(t.records) == 0 {
		return Record{}, false
	}
	var best Record
	bestRank := -1
	for _, rec := range t.records {
		rank := stateUrgency(rec.State)
		if rank > bestRank || (rank == bestRank && rec.order > best.order) {
			best = rec
			bestRank = rank
		}
	}
	if best.App == "" && best.ID != "" {
		best.App = t.inheritedApp(best.ID)
	}
	return best, true
}

func (t *Tracker) inheritedApp(id string) string {
	cur := id
	for {
		idx := strings.LastIndexByte(cur, '/')
		if idx < 0 {
			if root, ok := t.records[""]; ok && root.App != "" {
				return root.App
			}
			return ""
		}
		cur = cur[:idx]
		if parent, ok := t.records[cur]; ok && parent.App != "" {
			return parent.App
		}
	}
}

// stateUrgency ranks states from least to most pressing for Effective selection.
func stateUrgency(state string) int {
	switch state {
	case StateIdle:
		return 1
	case StateDone:
		return 2
	case StateWorking:
		return 3
	case StateError:
		return 4
	case StateBlocked:
		return 5
	default:
		return 0
	}
}
