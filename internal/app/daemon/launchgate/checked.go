package launchgate

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"maps"
	"os"
	"slices"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/sys/sandbox"
)

// Confinement is what confines a sandboxed launch to its sandbox.Spec:
// whether this system can, and the command that runs argv confined.
type Confinement interface {
	Supported() error
	Command(spec sandbox.Spec, argv []string) ([]string, error)
}

// SystemSandbox is the system's workspace sandbox, package sandbox's.
type SystemSandbox struct{}

func (SystemSandbox) Supported() error { return sandbox.Supported() }
func (SystemSandbox) Command(spec sandbox.Spec, argv []string) ([]string, error) {
	return sandbox.Command(spec, argv)
}

// Sandboxer is the daemon-side capability that gives a validated launch its
// sandbox home and per-run sandbox and re-checks a relocated sandbox.
type Sandboxer interface {
	// SandboxHome gives a sandboxed launch of agentName its sandbox home (or
	// an unsandboxed one the isolated home) and returns that home.
	SandboxHome(agentName string, launch *agentspec.Launch) (string, error)
	// NewSandbox makes the run's sandbox (temp folder included), points l's
	// env at it, and returns its spec and what removes it.
	NewSandbox(runID, agentName, mode string, roots []string, home string, l *agent.Launch) (*sandbox.Spec, func(), error)
	// CheckSandbox refuses an unsupported workspace before anything is made for it.
	CheckSandbox(runID, agentName string, launch *agentspec.Launch, roots []string) error
}

// CheckedLaunch is the compile-time validation token (Invariant I9).
// Its fields are unexported and constructible ONLY by Issuer.Issue (held
// solely by package daemon's checkLaunchAndSandbox), and derived via Aux /
// MaterializeHome / MaterializeSandbox / RelocateDir / MutateLaunch. Every
// process and transport execution entry accepts CheckedLaunch rather than raw
// agentspec.Launch.
type CheckedLaunch struct {
	validated   bool
	agentName   string
	profile     string
	target      string
	launch      agentspec.Launch
	box         *sandbox.Spec
	sandboxHome string
	dir         string
	extraDirs   []string
	roots       []string
	origin      SandboxOrigin
	remote      bool
	confinement Confinement
}

// CloneLaunch deep-copies src's mutable fields.
func CloneLaunch(src agentspec.Launch) agentspec.Launch {
	cp := src
	cp.Command = slices.Clone(src.Command)
	cp.Shown = slices.Clone(src.Shown)
	cp.Env = maps.Clone(src.Env)
	if src.ContextServers != nil {
		cs := slices.Clone(*src.ContextServers)
		cp.ContextServers = &cs
	}
	if src.ACP != nil {
		acpCopy := *src.ACP
		cp.ACP = &acpCopy
	}
	return cp
}

func cloneSandboxSpec(src *sandbox.Spec) *sandbox.Spec {
	if src == nil {
		return nil
	}
	cp := *src
	cp.Roots = slices.Clone(src.Roots)
	cp.Hidden = slices.Clone(src.Hidden)
	cp.Readable = slices.Clone(src.Readable)
	cp.ReadOnly = slices.Clone(src.ReadOnly)
	cp.Writable = slices.Clone(src.Writable)
	cp.Sockets = slices.Clone(src.Sockets)
	cp.DenyLoopbackPorts = slices.Clone(src.DenyLoopbackPorts)
	cp.DenyPorts = slices.Clone(src.DenyPorts)
	return &cp
}

// clone deep-copies c's mutable state so derivations never alias their source.
func (c CheckedLaunch) clone() CheckedLaunch {
	next := c
	next.launch = CloneLaunch(c.launch)
	next.box = cloneSandboxSpec(c.box)
	next.extraDirs = slices.Clone(c.extraDirs)
	next.roots = slices.Clone(c.roots)
	return next
}

// Valid reports whether c was constructed by the daemon's validation gate.
func (c CheckedLaunch) Valid() bool { return c.validated }

func (c CheckedLaunch) Agent() string            { return c.agentName }
func (c CheckedLaunch) Profile() string          { return c.profile }
func (c CheckedLaunch) Target() string           { return c.target }
func (c CheckedLaunch) Sandbox() string          { return c.launch.Sandbox }
func (c CheckedLaunch) SandboxHome() string      { return c.sandboxHome }
func (c CheckedLaunch) Dir() string              { return c.dir }
func (c CheckedLaunch) ExtraDirs() []string      { return slices.Clone(c.extraDirs) }
func (c CheckedLaunch) Roots() []string          { return slices.Clone(c.roots) }
func (c CheckedLaunch) Origin() SandboxOrigin    { return c.origin }
func (c CheckedLaunch) Remote() bool             { return c.remote }
func (c CheckedLaunch) IsACP() bool              { return c.launch.IsACP() }
func (c CheckedLaunch) IsRemoteACP() bool        { return c.launch.IsRemoteACP() }
func (c CheckedLaunch) Protocol() string         { return c.launch.Protocol }
func (c CheckedLaunch) Launch() agentspec.Launch { return CloneLaunch(c.launch) }
func (c CheckedLaunch) Command() []string        { return slices.Clone(c.launch.Command) }
func (c CheckedLaunch) Shown() []string          { return slices.Clone(c.launch.Shown) }
func (c CheckedLaunch) Env() map[string]string   { return maps.Clone(c.launch.Env) }
func (c CheckedLaunch) Box() *sandbox.Spec       { return cloneSandboxSpec(c.box) }

// Aux derives a CheckedLaunch for an auxiliary helper process (e.g. Codex
// capability probe, RewindThreadStdio, OMP fork sidecar) that inherits c's
// exact validated sandbox.Spec, sandbox/isolated home, env, dir, and confinement
// without re-reading daemon config.
func (c CheckedLaunch) Aux(argv []string) CheckedLaunch {
	next := c.clone()
	next.launch.Command = slices.Clone(argv)
	next.launch.Shown = slices.Clone(argv)
	return next
}

// WrapCommand wraps argv in c's validated sandbox confinement when c is
// sandboxed, or returns a clone of argv when unsandboxed. Fails closed if c
// was not validated or if a sandboxed launch has no materialized sandbox.Spec.
func (c CheckedLaunch) WrapCommand(argv []string) ([]string, error) {
	if !c.validated {
		return nil, errors.New("unchecked launch")
	}
	if len(argv) == 0 {
		return nil, errors.New("empty command")
	}
	if c.launch.Sandbox == "" {
		return slices.Clone(argv), nil
	}
	if c.box == nil {
		return nil, errors.New("workspace sandbox: missing materialized sandbox spec")
	}
	conf := c.confinement
	if conf == nil {
		conf = SystemSandbox{}
	}
	return conf.Command(*c.box, argv)
}

// CommandArgv returns the final executable argv for c (wrapped in c's sandbox
// confinement when sandboxed).
func (c CheckedLaunch) CommandArgv() ([]string, error) {
	return c.WrapCommand(c.launch.Command)
}

// MutateLaunch clones c and applies fn to its agentspec.Launch while keeping
// the validated Sandbox mode strictly immutable (cannot be cleared or weakened).
func (c CheckedLaunch) MutateLaunch(fn func(*agentspec.Launch)) CheckedLaunch {
	next := c.clone()
	if fn != nil {
		fn(&next.launch)
	}
	// Preserve validated sandbox mode immutably.
	next.launch.Sandbox = c.launch.Sandbox
	return next
}

// WithBoxMutated clones c and applies fn to a clone of its materialized
// sandbox.Spec (no-op if c.box is nil).
func (c CheckedLaunch) WithBoxMutated(fn func(*sandbox.Spec)) CheckedLaunch {
	next := c.clone()
	if next.box != nil && fn != nil {
		fn(next.box)
	}
	return next
}

// WithSandboxSpec attaches a pre-constructed sandbox.Spec (used during crash
// reattach recovery when reusing the existing temp dir) while preserving
// CheckedLaunch invariants.
func (c CheckedLaunch) WithSandboxSpec(box *sandbox.Spec) CheckedLaunch {
	next := c.clone()
	next.box = cloneSandboxSpec(box)
	return next
}

// MaterializeHome applies isolated or sandbox home env onto a clone of c.
func (c CheckedLaunch) MaterializeHome(s Sandboxer) (CheckedLaunch, error) {
	if !c.validated {
		return CheckedLaunch{}, errors.New("unchecked launch")
	}
	next := c.clone()
	home, err := s.SandboxHome(next.agentName, &next.launch)
	if err != nil {
		return CheckedLaunch{}, err
	}
	next.sandboxHome = home
	return next, nil
}

// MaterializeSandbox creates the per-run sandbox temp directory and attaches
// the resulting *sandbox.Spec and sandbox env vars onto a clone of c.
func (c CheckedLaunch) MaterializeSandbox(s Sandboxer, runID string) (CheckedLaunch, func(), error) {
	if !c.validated {
		return CheckedLaunch{}, nil, errors.New("unchecked launch")
	}
	if c.launch.Sandbox == "" {
		return c, func() {}, nil
	}
	next := c.clone()
	spec, removeTemp, err := s.NewSandbox(runID, next.agentName, next.launch.Sandbox, next.roots, next.sandboxHome, &next.launch.Launch)
	if err != nil {
		return CheckedLaunch{}, nil, err
	}
	next.box = spec
	return next, removeTemp, nil
}

// RelocateDir updates c's working directory and extraDirs (e.g. after creating
// a worktree or moving a one-shot to a checkout) and re-checks the sandbox spec
// against the updated roots.
func (c CheckedLaunch) RelocateDir(s Sandboxer, runID, newDir string, extraDirs []string) (CheckedLaunch, error) {
	if !c.validated {
		return CheckedLaunch{}, errors.New("unchecked launch")
	}
	next := c.clone()
	next.dir = newDir
	next.launch.Dir = newDir
	next.extraDirs = slices.Clone(extraDirs)
	next.roots = Roots(newDir, extraDirs)
	if next.launch.Sandbox != "" {
		if err := s.CheckSandbox(CheckID(runID), next.agentName, &next.launch, next.roots); err != nil {
			return CheckedLaunch{}, err
		}
	}
	return next, nil
}

// Roots are the folders a session in project, with its project's other
// folders dirs, may write to: the project, and those of the others that are
// there.
func Roots(project string, dirs []string) []string {
	roots := []string{project}
	for _, dir := range dirs {
		if fi, err := os.Stat(dir); err == nil && fi.IsDir() && !slices.Contains(roots, dir) {
			roots = append(roots, dir)
		}
	}
	return roots
}

// CheckID names the throwaway sandbox a pre-flight check builds: runID when
// the launch has one, otherwise a fresh "check-<random>" id.
func CheckID(runID string) string {
	if runID != "" {
		return runID
	}
	var b [16]byte
	_, _ = rand.Read(b[:])
	return "check-" + hex.EncodeToString(b[:])
}
