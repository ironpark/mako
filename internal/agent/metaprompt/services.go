package metaprompt

import (
	"context"
	"fmt"
)

// UnimplementedHost implements Host by returning ErrUnsupported for every
// operation (and treating Status as a no-op). Partial hosts and test doubles
// can embed it to implement only the domains they need.
type UnimplementedHost struct{}

var _ Host = UnimplementedHost{}

func (UnimplementedHost) Agents(context.Context, string, bool) (AgentCatalog, error) {
	return AgentCatalog{}, fmt.Errorf("mako.agents: %w", ErrUnsupported)
}

func (UnimplementedHost) Spawn(context.Context, SpawnRequest) (SpawnResult, error) {
	return SpawnResult{}, fmt.Errorf("mako.spawn: %w", ErrUnsupported)
}

func (UnimplementedHost) Ask(context.Context, AskRequest) (AskResult, error) {
	return AskResult{}, fmt.Errorf("mako.ask: %w", ErrUnsupported)
}

func (UnimplementedHost) Decide(context.Context, []byte) ([]byte, error) {
	return nil, fmt.Errorf("mako.decide: %w", ErrUnsupported)
}

func (UnimplementedHost) GitStatus(context.Context) (GitStatus, error) {
	return GitStatus{}, fmt.Errorf("mako.git.status: %w", ErrUnsupported)
}

func (UnimplementedHost) GitDiff(context.Context, GitDiffRequest) (string, error) {
	return "", fmt.Errorf("mako.git.diff: %w", ErrUnsupported)
}

func (UnimplementedHost) GitLog(context.Context, GitLogRequest) ([]GitCommit, error) {
	return nil, fmt.Errorf("mako.git.log: %w", ErrUnsupported)
}

func (UnimplementedHost) FSRead(context.Context, string, int) (string, error) {
	return "", fmt.Errorf("mako.fs.read: %w", ErrUnsupported)
}

func (UnimplementedHost) FSGlob(context.Context, string) ([]string, error) {
	return nil, fmt.Errorf("mako.fs.glob: %w", ErrUnsupported)
}

func (UnimplementedHost) FSGrep(context.Context, FSGrepRequest) (FSGrepResult, error) {
	return FSGrepResult{}, fmt.Errorf("mako.fs.grep: %w", ErrUnsupported)
}

func (UnimplementedHost) SessionInfo(context.Context) (SessionContext, error) {
	return SessionContext{}, fmt.Errorf("mako.session.info: %w", ErrUnsupported)
}

func (UnimplementedHost) SessionRecent(context.Context, int) ([]SessionTurn, error) {
	return nil, fmt.Errorf("mako.session.recent: %w", ErrUnsupported)
}

func (UnimplementedHost) Use(context.Context, string, map[string]any) (string, error) {
	return "", fmt.Errorf("mako.use: %w", ErrUnsupported)
}

func (UnimplementedHost) Status(context.Context, string) {}

func (UnimplementedHost) Tool(context.Context, string, map[string]any) (any, error) {
	return nil, fmt.Errorf("mako.tool: %w", ErrUnsupported)
}

// Services composes independent domain hosts into a Host. Any nil domain falls
// back to UnimplementedHost.
type Services struct {
	Agent   AgentHost
	Git     GitHost
	FS      FSHost
	Session SessionHost
	Runtime RuntimeHost
}

var _ Host = Services{}

func (s Services) Agents(ctx context.Context, agentName string, refresh bool) (AgentCatalog, error) {
	if s.Agent == nil {
		return UnimplementedHost{}.Agents(ctx, agentName, refresh)
	}
	return s.Agent.Agents(ctx, agentName, refresh)
}

func (s Services) Spawn(ctx context.Context, req SpawnRequest) (SpawnResult, error) {
	if s.Agent == nil {
		return UnimplementedHost{}.Spawn(ctx, req)
	}
	return s.Agent.Spawn(ctx, req)
}

func (s Services) Ask(ctx context.Context, req AskRequest) (AskResult, error) {
	if s.Agent == nil {
		return UnimplementedHost{}.Ask(ctx, req)
	}
	return s.Agent.Ask(ctx, req)
}

func (s Services) Decide(ctx context.Context, rawJSON []byte) ([]byte, error) {
	if s.Agent == nil {
		return UnimplementedHost{}.Decide(ctx, rawJSON)
	}
	return s.Agent.Decide(ctx, rawJSON)
}

func (s Services) GitStatus(ctx context.Context) (GitStatus, error) {
	if s.Git == nil {
		return UnimplementedHost{}.GitStatus(ctx)
	}
	return s.Git.GitStatus(ctx)
}

func (s Services) GitDiff(ctx context.Context, req GitDiffRequest) (string, error) {
	if s.Git == nil {
		return UnimplementedHost{}.GitDiff(ctx, req)
	}
	return s.Git.GitDiff(ctx, req)
}

func (s Services) GitLog(ctx context.Context, req GitLogRequest) ([]GitCommit, error) {
	if s.Git == nil {
		return UnimplementedHost{}.GitLog(ctx, req)
	}
	return s.Git.GitLog(ctx, req)
}

func (s Services) FSRead(ctx context.Context, path string, maxBytes int) (string, error) {
	if s.FS == nil {
		return UnimplementedHost{}.FSRead(ctx, path, maxBytes)
	}
	return s.FS.FSRead(ctx, path, maxBytes)
}

func (s Services) FSGlob(ctx context.Context, pattern string) ([]string, error) {
	if s.FS == nil {
		return UnimplementedHost{}.FSGlob(ctx, pattern)
	}
	return s.FS.FSGlob(ctx, pattern)
}

func (s Services) FSGrep(ctx context.Context, req FSGrepRequest) (FSGrepResult, error) {
	if s.FS == nil {
		return UnimplementedHost{}.FSGrep(ctx, req)
	}
	return s.FS.FSGrep(ctx, req)
}

func (s Services) SessionInfo(ctx context.Context) (SessionContext, error) {
	if s.Session == nil {
		return UnimplementedHost{}.SessionInfo(ctx)
	}
	return s.Session.SessionInfo(ctx)
}

func (s Services) SessionRecent(ctx context.Context, limit int) ([]SessionTurn, error) {
	if s.Session == nil {
		return UnimplementedHost{}.SessionRecent(ctx, limit)
	}
	return s.Session.SessionRecent(ctx, limit)
}

func (s Services) Use(ctx context.Context, name string, args map[string]any) (string, error) {
	if s.Runtime == nil {
		return UnimplementedHost{}.Use(ctx, name, args)
	}
	return s.Runtime.Use(ctx, name, args)
}

func (s Services) Status(ctx context.Context, message string) {
	if s.Runtime == nil {
		return
	}
	s.Runtime.Status(ctx, message)
}

func (s Services) Tool(ctx context.Context, name string, args map[string]any) (any, error) {
	if s.Runtime == nil {
		return UnimplementedHost{}.Tool(ctx, name, args)
	}
	return s.Runtime.Tool(ctx, name, args)
}
