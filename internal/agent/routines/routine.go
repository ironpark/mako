// Package routines defines self-hosted scheduled (cron/interval) and
// Forge-event-driven agent routines, their persistence, run history,
// deduplication state, and fenced event prompt formatting.
package routines

import (
	"cmp"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
)

// TriggerKind describes what initiates a routine execution.
type TriggerKind string

const (
	TriggerCron        TriggerKind = "cron"
	TriggerForgePR     TriggerKind = "forge_pr_opened"
	TriggerForgeCIFail TriggerKind = "forge_ci_failed"
)

// Routine is a self-hosted scheduled or event-driven agent task owned by makod.
type Routine struct {
	ID           string      `json:"id"`
	Name         string      `json:"name"`
	Enabled      bool        `json:"enabled"`
	Trigger      TriggerKind `json:"trigger"`
	Schedule     string      `json:"schedule,omitempty"`
	Project      string      `json:"project"`
	Agent        string      `json:"agent"`
	Worktree     bool        `json:"worktree,omitempty"`
	BranchPrefix string      `json:"branch_prefix,omitempty"`
	Prompt       string      `json:"prompt"`
	// AllowExternal lets a Forge trigger run for a pull request or a CI
	// run from a fork, or by an author without write access to the
	// repository. Without it only the repository's own branches and
	// members run the routine.
	AllowExternal bool `json:"allow_external,omitempty"`
	// MaxConcurrent caps the routine's sessions at work at once, its
	// schedule's and its Forge triggers'; 0 is DefaultMaxConcurrent.
	MaxConcurrent int `json:"max_concurrent,omitempty"`
	// MaxPerPoll caps the runs one poll of the forge starts; 0 is
	// DefaultMaxPerPoll.
	MaxPerPoll int `json:"max_per_poll,omitempty"`
	// Cooldown is the least time between two Forge-triggered runs, as
	// time.ParseDuration reads it: "" is DefaultCooldown, "0" none.
	Cooldown string `json:"cooldown,omitempty"`
}

// The limits a routine has when it sets none, and the most it may set.
const (
	DefaultMaxConcurrent = 1
	DefaultMaxPerPoll    = 1
	DefaultCooldown      = 10 * time.Minute
	MaxLimit             = 10
	MaxCooldown          = 24 * time.Hour
)

// ConcurrencyCap is how many of the routine's sessions may be at work at
// once.
func (r Routine) ConcurrencyCap() int {
	if r.MaxConcurrent <= 0 {
		return DefaultMaxConcurrent
	}
	return r.MaxConcurrent
}

// PollCap is how many runs one poll of the forge may start.
func (r Routine) PollCap() int {
	if r.MaxPerPoll <= 0 {
		return DefaultMaxPerPoll
	}
	return r.MaxPerPoll
}

// CooldownPeriod is the least time between two Forge-triggered runs.
func (r Routine) CooldownPeriod() time.Duration {
	if r.Cooldown == "" {
		return DefaultCooldown
	}
	d, err := time.ParseDuration(r.Cooldown)
	if err != nil {
		return DefaultCooldown
	}
	return d
}

// RunRecord captures one execution attempt of a routine.
type RunRecord struct {
	ID          string `json:"id"`
	RoutineID   string `json:"routine_id"`
	RoutineName string `json:"routine_name"`
	Trigger     string `json:"trigger"`
	SessionID   string `json:"session_id,omitempty"`
	Status      string `json:"status"` // "started", "error", or "skipped" for a trigger its limits held back
	Error       string `json:"error,omitempty"`
	StartedAt   int64  `json:"started_at"` // unix seconds
}

// NewID generates a compact random identifier for a routine or run record.
func NewID(prefix string) string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return prefix + "-" + hex.EncodeToString(b[:])
}

// Validate checks that r has valid fields before saving or scheduling.
func (r Routine) Validate() error {
	if strings.TrimSpace(r.Name) == "" {
		return errors.New("routine name cannot be empty")
	}
	if strings.TrimSpace(r.Project) == "" {
		return errors.New("routine project cannot be empty")
	}
	if strings.TrimSpace(r.Agent) == "" {
		return errors.New("routine agent cannot be empty")
	}
	if strings.TrimSpace(r.Prompt) == "" {
		return errors.New("routine prompt cannot be empty")
	}
	if err := ValidBranchPrefix(r.BranchPrefix); err != nil {
		return err
	}
	if r.MaxConcurrent < 0 || r.MaxConcurrent > MaxLimit {
		return fmt.Errorf("max concurrent sessions must be between 1 and %d", MaxLimit)
	}
	if r.MaxPerPoll < 0 || r.MaxPerPoll > MaxLimit {
		return fmt.Errorf("max runs per poll must be between 1 and %d", MaxLimit)
	}
	if r.Cooldown != "" {
		d, err := time.ParseDuration(r.Cooldown)
		if err != nil || d < 0 || d > MaxCooldown {
			return fmt.Errorf("invalid cooldown %q: a duration such as 10m, from 0 to %s", r.Cooldown, MaxCooldown)
		}
	}
	switch r.Trigger {
	case "", TriggerCron:
		sched, err := ParseSchedule(r.Schedule)
		if err != nil {
			return fmt.Errorf("invalid schedule: %w", err)
		}
		if !sched.IsInterval() && sched.Next(time.Now()).IsZero() {
			return errors.New("invalid schedule: date never occurs")
		}
	case TriggerForgePR, TriggerForgeCIFail:
		// Forge event triggers deliver untrusted metadata in the initial
		// prompt and must not target a raw shell session.
		baseAgent, _, _ := strings.Cut(strings.TrimSpace(r.Agent), ":")
		if strings.EqualFold(baseAgent, "shell") {
			return errors.New("forge-triggered routines cannot use the shell agent")
		}
	default:
		return fmt.Errorf("unknown routine trigger %q", r.Trigger)
	}
	return nil
}

// Normalized returns r with whitespace trimmed and default trigger populated.
// It does not invent a random ID on read; Save and daemon add assign one.
func (r Routine) Normalized() Routine {
	r.ID = strings.TrimSpace(r.ID)
	r.Name = strings.TrimSpace(r.Name)
	r.Project = strings.TrimSpace(r.Project)
	r.Agent = strings.TrimSpace(r.Agent)
	r.Schedule = strings.TrimSpace(r.Schedule)
	r.BranchPrefix = strings.TrimSpace(r.BranchPrefix)
	r.Prompt = strings.TrimSpace(r.Prompt)
	r.Cooldown = strings.TrimSpace(r.Cooldown)
	if r.Trigger == "" {
		r.Trigger = TriggerCron
	}
	return r
}

// BranchName is a new worktree branch for a run of r at now: its prefix,
// the time to the second, and a random suffix, so that two runs in the
// same second never take the same branch.
func (r Routine) BranchName(now time.Time) string {
	prefix := cmp.Or(r.BranchPrefix, "routine/"+r.ID)
	var b [3]byte
	_, _ = rand.Read(b[:])
	return prefix + "-" + now.Format("20060102-150405") + "-" + hex.EncodeToString(b[:])
}

// ValidBranchPrefix checks a routine's worktree branch prefix: "" is the
// default prefix, and any other must make a branch name git
// check-ref-format --branch takes once a run's suffix is added to it.
func ValidBranchPrefix(prefix string) error {
	if prefix == "" {
		return nil
	}
	bad := func(why string) error { return fmt.Errorf("invalid branch prefix %q: %s", prefix, why) }
	if strings.HasSuffix(prefix, "/") {
		return bad(`it ends with "/"`)
	}
	if why := badBranch(prefix + "-20060102-150405-000000"); why != "" {
		return bad(why)
	}
	return nil
}

// badBranch says why name is not a branch name git check-ref-format
// --branch takes, "" when it is.
func badBranch(name string) string {
	switch {
	case strings.HasPrefix(name, "-"):
		return `it begins with "-"`
	case strings.HasPrefix(name, "/"):
		return `it begins with "/"`
	case strings.HasSuffix(name, "."):
		return `it ends with "."`
	case strings.Contains(name, ".."):
		return `it contains ".."`
	case strings.Contains(name, "//"):
		return `it contains "//"`
	case strings.Contains(name, "@{"), name == "@":
		return `it contains "@{"`
	}
	for _, c := range name {
		switch {
		case c < 0x20 || c == 0x7f:
			return "it contains a control character"
		case unicode.IsSpace(c):
			return "it contains white space"
		case strings.ContainsRune(`~^:?*[\`, c):
			return fmt.Sprintf("it contains %q", c)
		}
	}
	for comp := range strings.SplitSeq(name, "/") {
		if strings.HasPrefix(comp, ".") {
			return `a part of it begins with "."`
		}
		if strings.HasSuffix(comp, ".lock") {
			return `a part of it ends with ".lock"`
		}
	}
	return ""
}
