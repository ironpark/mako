package runner

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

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
	// Mode is the permission mode the session was created in, until a copy
	// of it shows whether it is.
	Mode string `json:"permission_mode,omitempty"`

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
// session" is ignored, as is the rest of that line, the session's title, which
// may quote another session: claude stopped short of the lines below it has
// named none. When multiple IDs appear, the last --teleport match wins, falling
// back to the last claude.ai/code/ match.
var (
	createdMarker   = regexp.MustCompile(`Created\s*cloud\s*session`)
	createdTeleport = regexp.MustCompile(`--teleport\s*((?:session|cse)_[A-Za-z0-9_-]+)`)
	createdLink     = regexp.MustCompile(`claude\.ai/code/((?:session|cse)_[A-Za-z0-9_-]+)`)
)

// What claude prints of a permission mode, without its spaces, which may be
// cursor moves: that it is about one at all, and that a session it created
// is in another. The session's title, which the task gives it and which may hold
// a link itself, is left out, with all up to where claude names the session.
var (
	aboutMode    = regexp.MustCompile(`permission-?mode|automode`)
	otherMode    = regexp.MustCompile(`didnotapply|wasn.tapplied|couldnotberequested|notamodeacloudsession`)
	createdTitle = regexp.MustCompile(`createdcloudsession.*(?:claude\.ai/code/|--teleport)`)
	spaces       = regexp.MustCompile(`\s+`)
)

func withoutSpaces(output []byte) string {
	return strings.ToLower(spaces.ReplaceAllString(textutil.StripANSI(string(output)), ""))
}

// namesMode reports whether claude, which created no session, gave the
// permission mode as the reason.
func namesMode(output []byte) bool { return aboutMode.MatchString(withoutSpaces(output)) }

// startedInOtherMode reports whether claude said that the session it created
// is not in the permission mode asked for.
func startedInOtherMode(output []byte) bool {
	return otherMode.MatchString(createdTitle.ReplaceAllString(withoutSpaces(output), ""))
}

// createdID is the ID in what claude printed, "" for none.
func createdID(output []byte) string {
	plain := textutil.StripANSI(string(output))
	loc := createdMarker.FindStringIndex(plain)
	if loc == nil {
		return ""
	}
	_, tail, _ := strings.Cut(plain[loc[1]:], "\n")
	if all := createdTeleport.FindAllStringSubmatch(tail, -1); len(all) > 0 {
		return all[len(all)-1][1]
	}
	if all := createdLink.FindAllStringSubmatch(tail, -1); len(all) > 0 {
		return all[len(all)-1][1]
	}
	return ""
}
