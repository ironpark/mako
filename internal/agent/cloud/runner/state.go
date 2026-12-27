package runner

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"

	"github.com/ironpark/mako/internal/sys/textutil"
	"github.com/ironpark/mako/pkg/fsutil"
)

// state is the cloud session a mako session is for, kept on disk so that
// running the program again, as after a restart, comes back to it rather
// than start another.
type state struct {
	ID string `json:"id,omitempty"`
	// Starting is set while claude is asked for the session. Found on disk,
	// it was cut short, and the session may or may not have been made.
	Starting bool `json:"starting,omitempty"`

	path string // "" keeps it nowhere
}

func (s *state) url() string { return "https://claude.ai/code/" + s.ID }

var validSession = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// loadState reads the state of mako session id in dir.
func loadState(dir, id string) (*state, error) {
	s := &state{}
	if dir == "" || !validSession.MatchString(id) {
		return s, nil
	}
	path := filepath.Join(dir, id+".json")
	b, err := os.ReadFile(path)
	if err == nil {
		err = json.Unmarshal(b, s)
	} else if errors.Is(err, fs.ErrNotExist) {
		err = nil
	}
	s.path = path
	return s, err
}

func (s *state) save() error {
	if s.path == "" {
		return nil
	}
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	return fsutil.WriteMode(s.path, b, 0o600)
}

// created finds the session claude says it created, in the command it
// prints to resume it or the link to it. What comes before is not read:
// it may quote the user. The spaces may be cursor moves, which are gone.
var created = regexp.MustCompile(`(?s)Created\s*cloud\s*session.*?(?:claude\.ai/code/|--teleport\s*)((?:session|cse)_[A-Za-z0-9]+)`)

// createdID is the ID in what claude printed, "" for none.
func createdID(output []byte) string {
	m := created.FindStringSubmatch(textutil.StripANSI(string(output)))
	if m == nil {
		return ""
	}
	return m[1]
}
