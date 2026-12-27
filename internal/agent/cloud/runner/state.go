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

// state is the cloud session a mako conversation is for, kept on disk so that
// running the program again, as after a restart, comes back to it rather
// than start another.
type state struct {
	ID string `json:"id,omitempty"`
	// Starting is set while claude is asked for the session. Found on disk,
	// it was cut short, and the session may or may not have been made.
	Starting bool `json:"starting,omitempty"`
	// Project is the working folder this cloud session was created for, so
	// moving a session to another repository starts a fresh cloud session.
	Project string `json:"project,omitempty"`
	// FollowOff remembers that copying this session incurred model cost, so
	// restarts do not keep triggering paid copies.
	FollowOff bool `json:"follow_off,omitempty"`

	// Asked is set once the session has been asked to tell its progress.
	Asked bool `json:"asked_progress,omitempty"`

	path string // "" keeps it nowhere
}

func (s *state) url() string { return "https://claude.ai/code/" + s.ID }

var validSession = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// loadState reads the state of conversation/session id in dir.
func loadState(dir, id string) (*state, error) {
	s := &state{}
	if dir == "" || !validSession.MatchString(id) {
		return s, nil
	}
	path := filepath.Join(dir, id+".json")
	b, err := os.ReadFile(path)
	if err == nil {
		err = json.Unmarshal(b, s)
		if err == nil && s.ID != "" && !validSession.MatchString(s.ID) {
			err = errors.New("invalid cloud session id")
		}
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
// prints to resume it or the link to it. What comes before "Created cloud
// session" is ignored, and when multiple IDs appear (e.g., if the session
// title quotes an earlier URL), the last --teleport match wins, falling back
// to the last claude.ai/code/ match.
var (
	createdMarker   = regexp.MustCompile(`Created\s*cloud\s*session`)
	createdTeleport = regexp.MustCompile(`--teleport\s*((?:session|cse)_[A-Za-z0-9_-]+)`)
	createdLink     = regexp.MustCompile(`claude\.ai/code/((?:session|cse)_[A-Za-z0-9_-]+)`)
)

// createdID is the ID in what claude printed, "" for none.
func createdID(output []byte) string {
	plain := textutil.StripANSI(string(output))
	loc := createdMarker.FindStringIndex(plain)
	if loc == nil {
		return ""
	}
	tail := plain[loc[1]:]
	if all := createdTeleport.FindAllStringSubmatch(tail, -1); len(all) > 0 {
		return all[len(all)-1][1]
	}
	if all := createdLink.FindAllStringSubmatch(tail, -1); len(all) > 0 {
		return all[len(all)-1][1]
	}
	return ""
}
