// Package migrate implements agent-home isolation inspection and transactional
// migration of agent configuration files, transcripts, and history records.
package migrate

import (
	"errors"
	"fmt"
	"os"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// SessionRecord is a snapshot of a saved agent session tracked by the daemon.
type SessionRecord struct {
	ID             string
	Agent          string
	ConversationID string
	TranscriptPath string
}

// SessionStore exposes the daemon's session state while its session lock is held.
type SessionStore interface {
	RunningCount(agent string) int
	SavedSessions(agent string) []SessionRecord
	SetTranscriptPath(id, path string)
	Save() error
}

// Host abstracts the daemon's per-agent homeGate exclusion and persistence boundary.
type Host interface {
	// WithHomeLock runs fn for agents. When exclusive is true (migration), the
	// host acquires exclusive per-agent homeGate locks preventing concurrent
	// session starts/runs for those agents for the full duration of fn. When
	// exclusive is false (inspection), read-only access is used.
	WithHomeLock(agents []string, exclusive bool, fn func(SessionStore) error) error
}

// Options configures a single-agent or global home migration.
type Options struct {
	Agent        string
	Isolate      bool
	CopyConfig   bool
	MoveSessions bool
}

// Inspect reports home-isolation status, paths, session counts, and config
// presence for a single agent or (when agentName is empty) across all
// isolatable agents.
func Inspect(host Host, agentName string, isolate bool) (*protocol.AgentHomeInfo, error) {
	if agentName == "" {
		return inspectGlobal(host, isolate)
	}
	if !agentspec.SupportsHomeIsolation(agentName) {
		return &protocol.AgentHomeInfo{Supported: false}, nil
	}
	fromDir, err := agentspec.AgentDataDir(agentName, !isolate)
	if err != nil {
		return nil, err
	}
	toDir, err := agentspec.AgentDataDir(agentName, isolate)
	if err != nil {
		return nil, err
	}
	var running, saved int
	if err := host.WithHomeLock([]string{agentName}, false, func(store SessionStore) error {
		running = store.RunningCount(agentName)
		saved = len(store.SavedSessions(agentName))
		return nil
	}); err != nil {
		return nil, err
	}
	return &protocol.AgentHomeInfo{
		Supported:       true,
		FromDir:         fromDir,
		ToDir:           toDir,
		RunningSessions: int32(running),
		SavedSessions:   int32(saved),
		HasConfig:       HasAgentConfig(agentName, fromDir),
	}, nil
}

func inspectGlobal(host Host, isolate bool) (*protocol.AgentHomeInfo, error) {
	isoBase, err := agentspec.IsolatedHomeBase()
	if err != nil {
		return nil, err
	}
	userHome, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	fromDir, toDir := userHome, isoBase
	if !isolate {
		fromDir, toDir = isoBase, userHome
	}
	targets := agentspec.IsolatableAgents()
	var running, saved int
	if err := host.WithHomeLock(targets, false, func(store SessionStore) error {
		for _, name := range targets {
			running += store.RunningCount(name)
			saved += len(store.SavedSessions(name))
		}
		return nil
	}); err != nil {
		return nil, err
	}

	hasConfig := false
	for _, name := range targets {
		if dir, err := agentspec.AgentDataDir(name, !isolate); err == nil && HasAgentConfig(name, dir) {
			hasConfig = true
			break
		}
	}
	return &protocol.AgentHomeInfo{
		Supported:       len(targets) > 0,
		FromDir:         fromDir,
		ToDir:           toDir,
		RunningSessions: int32(running),
		SavedSessions:   int32(saved),
		HasConfig:       hasConfig,
	}, nil
}

// Run executes an agent-home migration for a single agent or (when opts.Agent
// is empty) across all isolatable agents, rolling back filesystem and session
// changes on failure.
func Run(host Host, opts Options) (*protocol.AgentHomeMigrated, error) {
	if opts.Agent == "" {
		return runGlobal(host, opts)
	}
	name := opts.Agent
	if !agentspec.SupportsHomeIsolation(name) {
		return nil, fmt.Errorf("agent %q does not support home isolation", name)
	}
	var res *protocol.AgentHomeMigrated
	err := host.WithHomeLock([]string{name}, true, func(store SessionStore) error {
		if running := store.RunningCount(name); running > 0 {
			return fmt.Errorf("stop %d running %s session(s) before changing its home directory", running, name)
		}
		j := &journal{}
		defer j.cleanup()
		rollback := func(err error) error {
			if rbErr := j.rollback(); rbErr != nil {
				return errors.Join(err, fmt.Errorf("rollback: %w", rbErr))
			}
			return err
		}
		copied, moved, err := migrateOneAgent(j, store, name, opts.Isolate, opts.CopyConfig, opts.MoveSessions)
		if err != nil {
			return rollback(err)
		}
		if opts.MoveSessions {
			if err := store.Save(); err != nil {
				return rollback(err)
			}
		}
		res = &protocol.AgentHomeMigrated{MovedSessions: int32(moved), CopiedConfig: copied}
		return nil
	})
	return res, err
}

func runGlobal(host Host, opts Options) (*protocol.AgentHomeMigrated, error) {
	targets := agentspec.IsolatableAgents()
	var res *protocol.AgentHomeMigrated
	err := host.WithHomeLock(targets, true, func(store SessionStore) error {
		running := 0
		for _, name := range targets {
			running += store.RunningCount(name)
		}
		if running > 0 {
			return fmt.Errorf("stop %d running agent session(s) before changing Mako home", running)
		}
		j := &journal{}
		defer j.cleanup()
		rollback := func(err error) error {
			if rbErr := j.rollback(); rbErr != nil {
				return errors.Join(err, fmt.Errorf("rollback: %w", rbErr))
			}
			return err
		}
		if opts.Isolate {
			base, err := agentspec.IsolatedHomeBase()
			if err != nil {
				return err
			}
			if err := j.mkdirAll(base, 0o700); err != nil {
				return rollback(err)
			}
		}

		copiedAny := false
		movedTotal := 0
		anyMoveSess := false
		for _, name := range targets {
			fromDir, err := agentspec.AgentDataDir(name, !opts.Isolate)
			if err != nil {
				continue
			}
			hasCfg := opts.CopyConfig && HasAgentConfig(name, fromDir)
			hasSess := opts.MoveSessions && len(store.SavedSessions(name)) > 0
			if !hasCfg && !hasSess {
				continue
			}
			if hasSess {
				anyMoveSess = true
			}
			copied, moved, err := migrateOneAgent(j, store, name, opts.Isolate, hasCfg, hasSess)
			if err != nil {
				return rollback(fmt.Errorf("%s: %w", name, err))
			}
			if copied {
				copiedAny = true
			}
			movedTotal += moved
		}
		if anyMoveSess {
			if err := store.Save(); err != nil {
				return rollback(err)
			}
		}
		res = &protocol.AgentHomeMigrated{MovedSessions: int32(movedTotal), CopiedConfig: copiedAny}
		return nil
	})
	return res, err
}

func migrateOneAgent(j *journal, store SessionStore, name string, isolate, copyCfg, moveSess bool) (bool, int, error) {
	fromDir, err := agentspec.AgentDataDir(name, !isolate)
	if err != nil {
		return false, 0, err
	}
	toDir, err := agentspec.AgentDataDir(name, isolate)
	if err != nil {
		return false, 0, err
	}
	if name == "agy" && isolate {
		isoRoot, err := agentspec.IsolatedHomeDir(name)
		if err != nil {
			return false, 0, err
		}
		if err := j.ensureAgyIsolatedHome(isoRoot); err != nil {
			return false, 0, err
		}
	} else {
		if err := j.mkdirAll(toDir, 0o700); err != nil {
			return false, 0, err
		}
	}
	copied := false
	if copyCfg {
		copied, err = copyAgentConfig(j, name, fromDir, toDir)
		if err != nil {
			return false, 0, fmt.Errorf("copy config: %w", err)
		}
	}
	moved := 0
	if moveSess {
		moved, err = moveAgentSessions(j, store, name, fromDir, toDir)
		if err != nil {
			return copied, moved, fmt.Errorf("move sessions: %w", err)
		}
	}
	return copied, moved, nil
}
