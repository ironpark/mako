package metaprompt

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ironpark/qngg"
)

const (
	hostWallTimeout = 5 * time.Minute

	// MaxUseDepth bounds nested {@use} / mako.use meta prompt calls.
	MaxUseDepth = 4

	// DefaultGitDiffMaxBytes is the default output size limit for mako.git.diff.
	DefaultGitDiffMaxBytes = 128 << 10

	// DefaultGitLogLimit and MaxGitLogLimit bound mako.git.log commit counts.
	DefaultGitLogLimit = 10
	MaxGitLogLimit     = 100

	// DefaultFSReadMaxBytes, MaxFSReadBytes, and MaxFSGlobResults bound mako.fs calls.
	DefaultFSReadMaxBytes = 256 << 10
	MaxFSReadBytes        = 1 << 20
	MaxFSGlobResults      = 500

	// DefaultSessionRecentLimit and MaxSessionRecentLimit bound mako.session.recent calls.
	DefaultSessionRecentLimit = 6
	MaxSessionRecentLimit     = 30
)

var (
	errScriptCPU  = errors.New("its JavaScript ran too long")
	errScriptWall = errors.New("its meta prompt script ran too long")
)

type useStackKey struct{}

// UseStack returns a copy of the active meta-prompt use call stack stored in ctx.
func UseStack(ctx context.Context) []string {
	if ctx == nil {
		return nil
	}
	stack, _ := ctx.Value(useStackKey{}).([]string)
	if len(stack) == 0 {
		return nil
	}
	return slices.Clone(stack)
}

// UseDepth returns the current nesting depth of meta-prompt use calls in ctx.
func UseDepth(ctx context.Context) int {
	if ctx == nil {
		return 0
	}
	stack, _ := ctx.Value(useStackKey{}).([]string)
	return len(stack)
}

// WithUseFrame pushes name onto the meta-prompt use stack in ctx, rejecting
// cycles (a -> b -> a) and nesting depths >= MaxUseDepth.
func WithUseFrame(ctx context.Context, name string) (context.Context, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, errors.New("meta prompt use: name is required")
	}
	stack := UseStack(ctx)
	if slices.Contains(stack, name) {
		chain := append(stack, name)
		return nil, fmt.Errorf("meta prompt use cycle detected: %s", strings.Join(chain, " -> "))
	}
	if len(stack) >= MaxUseDepth {
		return nil, fmt.Errorf("meta prompt use depth limit (%d) exceeded calling %q (stack: %s)", MaxUseDepth, name, strings.Join(stack, " -> "))
	}
	next := make([]string, len(stack)+1)
	copy(next, stack)
	next[len(stack)] = name
	return context.WithValue(ctx, useStackKey{}, next), nil
}

// AgentCatalog lists agents, profiles, and models available on the node.
type AgentCatalog struct {
	NodeID string       `json:"nodeId"`
	Agents []AgentEntry `json:"agents"`
}

// AgentEntry describes an agent available to meta prompt scripts.
type AgentEntry struct {
	Name            string         `json:"name"`
	Command         string         `json:"command,omitempty"`
	Profiles        []ProfileEntry `json:"profiles"`
	Models          []ModelEntry   `json:"models"`
	Yolo            bool           `json:"yolo"`
	SupportsYolo    bool           `json:"supportsYolo"`
	SupportsModel   bool           `json:"supportsModel"`
	SupportsEffort  bool           `json:"supportsEffort"`
	SupportsOneShot bool           `json:"supportsOneShot"`
	SupportsSpawn   bool           `json:"supportsSpawn"`
	AllowAgent      bool           `json:"allowAgent"`
	AllowMetaPrompt bool           `json:"allowMetaPrompt"`
}

// ProfileEntry describes one configured profile of an agent.
type ProfileEntry struct {
	Name            string `json:"name"`
	Description     string `json:"description,omitempty"`
	Model           string `json:"model,omitempty"`
	Effort          string `json:"effort,omitempty"`
	Yolo            bool   `json:"yolo"`
	Spawnable       bool   `json:"spawnable"`
	AllowAgent      bool   `json:"allowAgent"`
	AllowMetaPrompt bool   `json:"allowMetaPrompt"`
}

// ModelEntry describes a model offered by an agent and its supported efforts.
type ModelEntry struct {
	ID      string   `json:"id"`
	Name    string   `json:"name,omitempty"`
	Efforts []string `json:"efforts,omitempty"`
}

// SpawnRequest configures a Mako sub-agent session launched from a meta prompt.
type SpawnRequest struct {
	Target  string `json:"target,omitempty"`
	Agent   string `json:"agent,omitempty"`
	Profile string `json:"profile,omitempty"`
	Model   string `json:"model,omitempty"`
	Effort  string `json:"effort,omitempty"`
	Yolo    *bool  `json:"yolo,omitempty"`
	Name    string `json:"name,omitempty"`
	Project string `json:"project,omitempty"`
	Prompt  string `json:"prompt"`
}

// SpawnResult describes the child Mako session started by Spawn.
type SpawnResult struct {
	SessionID string `json:"sessionId"`
	Agent     string `json:"agent"`
	Profile   string `json:"profile,omitempty"`
	Name      string `json:"name,omitempty"`
	Project   string `json:"project,omitempty"`
}

// AskRequest configures a single non-interactive agent prompt execution.
type AskRequest struct {
	Target  string `json:"target,omitempty"`
	Agent   string `json:"agent,omitempty"`
	Profile string `json:"profile,omitempty"`
	Model   string `json:"model,omitempty"`
	Effort  string `json:"effort,omitempty"`
	Yolo    *bool  `json:"yolo,omitempty"`
	Project string `json:"project,omitempty"`
	Prompt  string `json:"prompt"`
	Format  string `json:"format,omitempty"` // "text" or "json"
	Schema  any    `json:"schema,omitempty"`
}

// AskResult returns the output from a one-off prompt call.
type AskResult struct {
	Output string `json:"output"`
	Format string `json:"format"`
}

// GitStatus summarizes repository branch, HEAD, cleanliness, and changed files.
type GitStatus struct {
	Branch string          `json:"branch"`
	Head   string          `json:"head"`
	Clean  bool            `json:"clean"`
	Files  []GitFileStatus `json:"files"`
}

// GitFileStatus describes one changed path in GitStatus.
type GitFileStatus struct {
	Path     string `json:"path"`
	Index    string `json:"index"`
	Worktree string `json:"worktree"`
}

// GitDiffRequest configures mako.git.diff.
type GitDiffRequest struct {
	Staged   bool     `json:"staged,omitempty"`
	Base     string   `json:"base,omitempty"`
	Paths    []string `json:"paths,omitempty"`
	MaxBytes int      `json:"maxBytes,omitempty"`
}

// GitLogRequest configures mako.git.log.
type GitLogRequest struct {
	Limit int    `json:"limit,omitempty"`
	Base  string `json:"base,omitempty"`
	Path  string `json:"path,omitempty"`
}

// GitCommit describes one commit entry returned by mako.git.log.
type GitCommit struct {
	Hash      string `json:"hash"`
	ShortHash string `json:"shortHash"`
	Author    string `json:"author"`
	Date      string `json:"date"`
	Subject   string `json:"subject"`
}

// SessionContext describes the active Mako session invoking a meta prompt.
type SessionContext struct {
	SessionID string `json:"sessionId"`
	NodeID    string `json:"nodeId"`
	Agent     string `json:"agent"`
	Profile   string `json:"profile,omitempty"`
	Model     string `json:"model,omitempty"`
	Project   string `json:"project,omitempty"`
	Branch    string `json:"branch,omitempty"`
}

// SessionTurn represents one recent conversation turn in the active session.
type SessionTurn struct {
	Role string `json:"role"`
	Text string `json:"text"`
}

// Host connects meta prompt JavaScript (`mako.*`) to a live Mako node.
type Host interface {
	Agents(ctx context.Context, agentName string, refresh bool) (AgentCatalog, error)
	Spawn(ctx context.Context, req SpawnRequest) (SpawnResult, error)
	Ask(ctx context.Context, req AskRequest) (AskResult, error)
	Decide(ctx context.Context, rawJSON []byte) ([]byte, error)

	GitStatus(ctx context.Context) (GitStatus, error)
	GitDiff(ctx context.Context, req GitDiffRequest) (string, error)
	GitLog(ctx context.Context, req GitLogRequest) ([]GitCommit, error)

	FSRead(ctx context.Context, path string, maxBytes int) (string, error)
	FSGlob(ctx context.Context, pattern string) ([]string, error)

	SessionInfo(ctx context.Context) (SessionContext, error)
	SessionRecent(ctx context.Context, limit int) ([]SessionTurn, error)

	Use(ctx context.Context, name string, args map[string]any) (string, error)
	Status(ctx context.Context, message string)
	Tool(ctx context.Context, name string, args map[string]any) (any, error)
}

// SplitTarget resolves "agent:profile" shorthand across target, agentName, and profile.
func SplitTarget(target, agentName, profile string) (string, string) {
	if target != "" {
		a, p, hasColon := strings.Cut(target, ":")
		if agentName == "" {
			agentName = a
		}
		if hasColon && profile == "" {
			profile = p
		}
	}
	if profile == "" && strings.Contains(agentName, ":") {
		a, p, _ := strings.Cut(agentName, ":")
		agentName, profile = a, p
	}
	return strings.TrimSpace(agentName), strings.TrimSpace(profile)
}

// SchemaJSON normalizes an AskRequest.Schema value (string or JSON object) to a JSON string.
func SchemaJSON(schema any) (string, error) {
	if schema == nil {
		return "", nil
	}
	switch s := schema.(type) {
	case string:
		return strings.TrimSpace(s), nil
	default:
		b, err := json.Marshal(s)
		if err != nil {
			return "", fmt.Errorf("schema: %w", err)
		}
		return string(b), nil
	}
}

type scriptBudget struct {
	parent   context.Context
	done     chan struct{}
	deadline time.Time

	mu       sync.Mutex
	err      error
	released bool
	left     time.Duration
	started  time.Time
	paused   int
	timer    *time.Timer
	wall     *time.Timer
	stop     func() bool
}

func newBudget(parent context.Context, cpu, wall time.Duration) *scriptBudget {
	if parent == nil {
		parent = context.Background()
	}
	deadline := time.Now().Add(wall)
	if pd, ok := parent.Deadline(); ok && pd.Before(deadline) {
		deadline = pd
	}
	b := &scriptBudget{parent: parent, done: make(chan struct{}), deadline: deadline, left: cpu, started: time.Now()}
	if err := parent.Err(); err != nil {
		b.end(err)
	}
	b.timer = time.AfterFunc(cpu, b.endCPU)
	b.wall = time.AfterFunc(wall, func() { b.end(errScriptWall) })
	b.stop = context.AfterFunc(parent, func() { b.end(parent.Err()) })
	return b
}

func (b *scriptBudget) endCPU() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.paused > 0 || b.err != nil {
		return
	}
	b.err = errScriptCPU
	close(b.done)
}

func (b *scriptBudget) end(err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.err != nil {
		return
	}
	b.err = err
	close(b.done)
}

func (b *scriptBudget) pause() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.paused++
	if b.paused == 1 && b.err == nil && !b.released {
		b.timer.Stop()
		b.left -= time.Since(b.started)
	}
}

func (b *scriptBudget) resume() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.paused--
	if b.paused > 0 || b.err != nil || b.released {
		return
	}
	b.started = time.Now()
	if b.left <= 0 {
		b.err = errScriptCPU
		close(b.done)
		return
	}
	b.timer.Reset(b.left)
}

func (b *scriptBudget) release() {
	b.mu.Lock()
	b.released = true
	b.mu.Unlock()
	b.timer.Stop()
	b.wall.Stop()
	b.stop()
}

func (b *scriptBudget) exceeded() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if errors.Is(b.err, errScriptCPU) || errors.Is(b.err, errScriptWall) {
		return b.err
	}
	return nil
}

// cancelled is the caller's context error the budget ended with, or nil
// when it has not ended, or ran out of time on its own.
func (b *scriptBudget) cancelled() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.err == nil || errors.Is(b.err, errScriptCPU) || errors.Is(b.err, errScriptWall) {
		return nil
	}
	return b.err
}

func (b *scriptBudget) Deadline() (time.Time, bool) { return b.deadline, true }
func (b *scriptBudget) Done() <-chan struct{}       { return b.done }
func (b *scriptBudget) Value(key any) any           { return b.parent.Value(key) }

func (b *scriptBudget) Err() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.err == nil {
		return nil
	}
	if errors.Is(b.err, errScriptCPU) || errors.Is(b.err, errScriptWall) {
		return context.DeadlineExceeded
	}
	return b.err
}

const makoPreludeJS = `const mako = (() => {
  const __call = globalThis.__makoCall;
  delete globalThis.__makoCall;
  const __status = globalThis.__makoStatus;
  delete globalThis.__makoStatus;

  function normalizeSpawnOrAsk(arg0, arg1, extra) {
    let opts;
    if (typeof arg0 === "string") {
      if (typeof arg1 === "string") {
        opts = Object.assign({}, extra || {}, { target: arg0, prompt: arg1 });
      } else if (arg1 && typeof arg1 === "object") {
        opts = Object.assign({ target: arg0 }, arg1, extra || {});
      } else {
        opts = { prompt: arg0 };
      }
    } else if (arg0 && typeof arg0 === "object") {
      opts = Object.assign({}, arg0);
    } else {
      throw new TypeError("expected prompt string or options object");
    }
    return opts;
  }

  async function agents(arg) {
    let opts = {};
    if (typeof arg === "string") {
      opts = { agent: arg };
    } else if (arg && typeof arg === "object") {
      opts = arg;
    }
    return JSON.parse(await __call("agents", JSON.stringify(opts)));
  }

  async function spawn(arg0, arg1, extra) {
    const opts = normalizeSpawnOrAsk(arg0, arg1, extra);
    return JSON.parse(await __call("spawn", JSON.stringify(opts)));
  }

  async function ask(arg0, arg1, extra) {
    const opts = normalizeSpawnOrAsk(arg0, arg1, extra);
    if (!opts.format && opts.schema !== undefined && opts.schema !== null) {
      opts.format = "json";
    }
    const res = JSON.parse(await __call("ask", JSON.stringify(opts)));
    if (res.format === "json") {
      return JSON.parse(res.output);
    }
    return res.output;
  }

  async function decide(opts) {
    if (!opts || typeof opts !== "object") {
      throw new TypeError("mako.decide expects an options object");
    }
    return JSON.parse(await __call("decide", JSON.stringify(opts)));
  }

  decide.choice = async (state, optionsOrCriteria, extra) => {
    const req = Object.assign({}, extra || {}, { type: "choice", state });
    if (Array.isArray(optionsOrCriteria)) {
      req.options = optionsOrCriteria;
    } else {
      req.criteria = optionsOrCriteria;
    }
    const res = await decide(req);
    return res.choice;
  };

  decide.yes = async (state, instructionsOrExtra, extra) => {
    let req;
    if (instructionsOrExtra && typeof instructionsOrExtra === "object") {
      req = Object.assign({}, instructionsOrExtra, { type: "noul", state });
    } else {
      req = Object.assign({}, extra || {}, { type: "noul", state, instructions: instructionsOrExtra });
    }
    const res = await decide(req);
    return Boolean(res.yes);
  };

  decide.noul = decide.yes;

  decide.score = async (state, levelsOrCriteria, extra) => {
    const req = Object.assign({}, extra || {}, { type: "score", state });
    if (Array.isArray(levelsOrCriteria)) {
      req.levels = levelsOrCriteria;
    } else {
      req.criteria = levelsOrCriteria;
    }
    return decide(req);
  };

  const git = Object.freeze({
    async status() {
      return JSON.parse(await __call("git.status", "{}"));
    },
    async diff(opts) {
      let req = {};
      if (opts !== undefined && opts !== null) {
        if (typeof opts !== "object" || Array.isArray(opts)) {
          throw new TypeError("mako.git.diff expects an options object");
        }
        req = opts;
      }
      return JSON.parse(await __call("git.diff", JSON.stringify(req)));
    },
    async log(opts) {
      let req = {};
      if (typeof opts === "number") {
        req = { limit: opts };
      } else if (opts !== undefined && opts !== null) {
        if (typeof opts !== "object" || Array.isArray(opts)) {
          throw new TypeError("mako.git.log expects a limit number or options object");
        }
        req = opts;
      }
      return JSON.parse(await __call("git.log", JSON.stringify(req)));
    },
  });

  const fs = Object.freeze({
    async read(path, opts) {
      if (typeof path !== "string") {
        throw new TypeError("mako.fs.read expects a path string");
      }
      let req = { path };
      if (typeof opts === "number") {
        req.maxBytes = opts;
      } else if (opts !== undefined && opts !== null) {
        if (typeof opts !== "object" || Array.isArray(opts)) {
          throw new TypeError("mako.fs.read expects maxBytes or an options object");
        }
        req = Object.assign({}, opts, { path });
      }
      return JSON.parse(await __call("fs.read", JSON.stringify(req)));
    },
    async glob(pattern) {
      if (typeof pattern !== "string") {
        throw new TypeError("mako.fs.glob expects a pattern string");
      }
      return JSON.parse(await __call("fs.glob", JSON.stringify({ pattern })));
    },
  });

  const session = Object.freeze({
    async info() {
      return JSON.parse(await __call("session.info", "{}"));
    },
    async recent(limit) {
      let req = {};
      if (typeof limit === "number") {
        req = { limit };
      } else if (limit !== undefined && limit !== null) {
        if (typeof limit !== "object" || Array.isArray(limit)) {
          throw new TypeError("mako.session.recent expects a limit number or options object");
        }
        req = limit;
      }
      return JSON.parse(await __call("session.recent", JSON.stringify(req)));
    },
  });

  async function use(name, args) {
    if (typeof name !== "string") {
      throw new TypeError("mako.use expects a meta prompt name string");
    }
    let argObj = {};
    if (args !== undefined && args !== null) {
      if (typeof args !== "object" || Array.isArray(args)) {
        throw new TypeError("mako.use expects an args object");
      }
      argObj = args;
    }
    return JSON.parse(await __call("use", JSON.stringify({ name, args: argObj })));
  }

  function status(message) {
    __status(message === undefined || message === null ? "" : String(message));
    return Promise.resolve();
  }

  async function tool(name, args) {
    if (typeof name !== "string") {
      throw new TypeError("mako.tool expects a tool name string");
    }
    let argObj = {};
    if (args !== undefined && args !== null) {
      if (typeof args !== "object" || Array.isArray(args)) {
        throw new TypeError("mako.tool expects an args object");
      }
      argObj = args;
    }
    return JSON.parse(await __call("tool", JSON.stringify({ name, args: argObj })));
  }

  return Object.freeze({
    agents,
    spawn,
    ask,
    decide: Object.freeze(decide),
    git,
    fs,
    session,
    use,
    status,
    tool,
  });
})();
`

func evalMetaPromptJS(b *scriptBudget, m *MetaPrompt, program string, raw map[string]string, typed map[string]any, builtins map[string]string, host Host) (_ string, err error) {
	defer trappedScript(&err)

	b.pause()
	resumed := false
	resume := func() {
		if !resumed {
			resumed = true
			b.resume()
		}
	}
	defer resume()

	rt, err := newJSRuntime()
	if err != nil {
		return "", fmt.Errorf("JavaScript: %w", err)
	}
	defer closeQuietly(rt)

	if raw == nil {
		raw = map[string]string{}
	}
	if typed == nil {
		typed = map[string]any{}
	}
	if builtins == nil {
		builtins = map[string]string{}
	}
	for name, v := range map[string]any{"args": typed, "vars": builtins, "__raw": raw} {
		if err := rt.Set(name, v); err != nil {
			return "", err
		}
	}
	sem := make(chan struct{}, maxConcurrentHostCalls)
	if err := rt.Set("__makoCall", qngg.Async(func(ctx context.Context, op, payload string) (string, error) {
		if host == nil {
			return "", fmt.Errorf("mako.%s requires an active Mako session", op)
		}
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			return "", ctx.Err()
		}
		defer func() { <-sem }()
		b.pause()
		defer b.resume()

		out, callErr := dispatchHostCall(ctx, host, op, []byte(payload))
		if callErr != nil {
			return "", callErr
		}
		return string(out), nil
	})); err != nil {
		return "", err
	}
	if err := rt.Set("__makoStatus", func(msg string) {
		if host == nil {
			return
		}
		b.pause()
		defer b.resume()
		host.Status(b, msg)
	}); err != nil {
		return "", err
	}

	if initV, err := rt.Eval(b, "mako-prelude.js", makoPreludeJS); err != nil {
		return "", scriptErrorWithBudget(b, err)
	} else {
		initV.Free()
	}

	resume()
	v, err := rt.Eval(b, m.Name+".md", program, qngg.TopLevelAwait())
	if err != nil {
		return "", scriptErrorWithBudget(b, err)
	}
	defer v.Free()
	return strings.TrimRight(v.String(), "\n"), nil
}

func dispatchHostCall(ctx context.Context, host Host, op string, raw []byte) ([]byte, error) {
	switch op {
	case "agents":
		var in struct {
			Agent   string `json:"agent"`
			Refresh bool   `json:"refresh"`
		}
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &in); err != nil {
				return nil, fmt.Errorf("mako.agents: %w", err)
			}
		}
		res, err := host.Agents(ctx, strings.TrimSpace(in.Agent), in.Refresh)
		if err != nil {
			return nil, err
		}
		if res.Agents == nil {
			res.Agents = []AgentEntry{}
		} else {
			agents := slices.Clone(res.Agents)
			for i := range agents {
				if agents[i].Profiles == nil {
					agents[i].Profiles = []ProfileEntry{}
				}
				if agents[i].Models == nil {
					agents[i].Models = []ModelEntry{}
				}
			}
			res.Agents = agents
		}
		return json.Marshal(res)
	case "spawn":
		var req SpawnRequest
		if err := json.Unmarshal(raw, &req); err != nil {
			return nil, fmt.Errorf("mako.spawn: %w", err)
		}
		res, err := host.Spawn(ctx, req)
		if err != nil {
			return nil, err
		}
		return json.Marshal(res)
	case "ask":
		var req AskRequest
		if err := json.Unmarshal(raw, &req); err != nil {
			return nil, fmt.Errorf("mako.ask: %w", err)
		}
		res, err := host.Ask(ctx, req)
		if err != nil {
			return nil, err
		}
		return json.Marshal(res)
	case "decide":
		return host.Decide(ctx, raw)
	case "git.status":
		res, err := host.GitStatus(ctx)
		if err != nil {
			return nil, err
		}
		if res.Files == nil {
			res.Files = []GitFileStatus{}
		}
		return json.Marshal(res)
	case "git.diff":
		var req GitDiffRequest
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &req); err != nil {
				return nil, fmt.Errorf("mako.git.diff: %w", err)
			}
		}
		if req.MaxBytes <= 0 {
			req.MaxBytes = DefaultGitDiffMaxBytes
		} else if req.MaxBytes > MaxFSReadBytes {
			req.MaxBytes = MaxFSReadBytes
		}
		res, err := host.GitDiff(ctx, req)
		if err != nil {
			return nil, err
		}
		return json.Marshal(res)
	case "git.log":
		var req GitLogRequest
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &req); err != nil {
				return nil, fmt.Errorf("mako.git.log: %w", err)
			}
		}
		if req.Limit <= 0 {
			req.Limit = DefaultGitLogLimit
		} else if req.Limit > MaxGitLogLimit {
			req.Limit = MaxGitLogLimit
		}
		res, err := host.GitLog(ctx, req)
		if err != nil {
			return nil, err
		}
		if res == nil {
			res = []GitCommit{}
		}
		return json.Marshal(res)
	case "fs.read":
		var in struct {
			Path     string `json:"path"`
			MaxBytes int    `json:"maxBytes"`
		}
		if err := json.Unmarshal(raw, &in); err != nil {
			return nil, fmt.Errorf("mako.fs.read: %w", err)
		}
		maxBytes := in.MaxBytes
		if maxBytes <= 0 {
			maxBytes = DefaultFSReadMaxBytes
		} else if maxBytes > MaxFSReadBytes {
			maxBytes = MaxFSReadBytes
		}
		res, err := host.FSRead(ctx, in.Path, maxBytes)
		if err != nil {
			return nil, err
		}
		return json.Marshal(res)
	case "fs.glob":
		var in struct {
			Pattern string `json:"pattern"`
		}
		if err := json.Unmarshal(raw, &in); err != nil {
			return nil, fmt.Errorf("mako.fs.glob: %w", err)
		}
		res, err := host.FSGlob(ctx, in.Pattern)
		if err != nil {
			return nil, err
		}
		if res == nil {
			res = []string{}
		} else if len(res) > MaxFSGlobResults {
			res = res[:MaxFSGlobResults]
		}
		return json.Marshal(res)
	case "session.info":
		res, err := host.SessionInfo(ctx)
		if err != nil {
			return nil, err
		}
		return json.Marshal(res)
	case "session.recent":
		var in struct {
			Limit int `json:"limit"`
		}
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &in); err != nil {
				return nil, fmt.Errorf("mako.session.recent: %w", err)
			}
		}
		limit := in.Limit
		if limit <= 0 {
			limit = DefaultSessionRecentLimit
		} else if limit > MaxSessionRecentLimit {
			limit = MaxSessionRecentLimit
		}
		res, err := host.SessionRecent(ctx, limit)
		if err != nil {
			return nil, err
		}
		if res == nil {
			res = []SessionTurn{}
		}
		return json.Marshal(res)
	case "use":
		var in struct {
			Name string         `json:"name"`
			Args map[string]any `json:"args"`
		}
		if err := json.Unmarshal(raw, &in); err != nil {
			return nil, fmt.Errorf("mako.use: %w", err)
		}
		name := strings.TrimSpace(in.Name)
		if name == "" {
			return nil, errors.New("mako.use: meta prompt name is required")
		}
		res, err := host.Use(ctx, name, in.Args)
		if err != nil {
			return nil, err
		}
		return json.Marshal(res)
	case "tool":
		var in struct {
			Name string         `json:"name"`
			Args map[string]any `json:"args"`
		}
		if err := json.Unmarshal(raw, &in); err != nil {
			return nil, fmt.Errorf("mako.tool: %w", err)
		}
		name := strings.TrimSpace(in.Name)
		if name == "" {
			return nil, errors.New("mako.tool: tool name is required")
		}
		res, err := host.Tool(ctx, name, in.Args)
		if err != nil {
			return nil, err
		}
		return json.Marshal(res)
	default:
		return nil, fmt.Errorf("unknown mako call %q", op)
	}
}

func scriptErrorWithBudget(b *scriptBudget, err error) error {
	if over := b.exceeded(); over != nil {
		return over
	}
	if cause := b.cancelled(); cause != nil {
		// The caller's context ended, and a mako call the script awaited
		// failed with it. The script saw that as a JavaScript error, which
		// is only text: the error keeps the cause for errors.Is.
		return &causedError{err: scriptError(err), cause: cause}
	}
	return scriptError(err)
}

// causedError says err and unwraps to cause, the caller's context error the
// script failed after.
type causedError struct {
	err   error
	cause error
}

func (e *causedError) Error() string   { return e.err.Error() }
func (e *causedError) Unwrap() []error { return []error{e.err, e.cause} }

func trappedScript(err *error) {
	if r := recover(); r != nil {
		*err = fmt.Errorf("JavaScript runtime trapped: %v", r)
	}
}

func closeQuietly(rt *qngg.Runtime) {
	defer func() { _ = recover() }()
	if err := rt.Close(); err != nil && onJSCloseErr != nil {
		onJSCloseErr(err)
	}
}
