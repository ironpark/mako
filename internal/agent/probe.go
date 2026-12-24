package agent

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ironpark/mako/internal/sys/safeexec"
)

// ProbeStatus reports whether a probed CLI or driver capability is supported.
type ProbeStatus uint8

const (
	// SupportedUnknown means capability support could not be conclusively
	// determined (for example, the binary is missing, the probe timed out or
	// failed to start, or a custom build printed an unparseable version).
	SupportedUnknown ProbeStatus = iota
	// SupportedTrue means the probe positively verified support.
	SupportedTrue
	// SupportedFalse means the probe positively determined lack of support.
	SupportedFalse
)

// String returns a human-readable representation of s.
func (s ProbeStatus) String() string {
	switch s {
	case SupportedTrue:
		return "true"
	case SupportedFalse:
		return "false"
	default:
		return "unknown"
	}
}

// MarshalText encodes s as "true", "false", or "unknown" so JSON and text
// marshalers emit readable status strings instead of numeric enum values.
func (s ProbeStatus) MarshalText() ([]byte, error) {
	return []byte(s.String()), nil
}

// Supported reports whether s is SupportedTrue.
func (s ProbeStatus) Supported() bool { return s == SupportedTrue }

// Standard capability probe IDs shared by drivers, daemon runtime gating, and
// diagnostics (`mako doctor`).
const (
	// ProbeCodexHooks checks whether Codex's `features list` enables `hooks`.
	ProbeCodexHooks = "codex_hooks"
	// ProbeAppServer checks whether Codex supports managed app-server mode
	// (`app-server --help` with `--listen` and `--help` with `--remote`).
	ProbeAppServer = "app_server"
	// ProbeLiveReplies checks whether a driver's CLI supports Mako's live
	// reply streaming mod/protocol (e.g. Claude `plugin validate <dir>`).
	ProbeLiveReplies = "live_replies"
	// ProbeSettingsFlag checks whether a CLI accepts `--settings`.
	ProbeSettingsFlag = "settings_flag"
	// ProbeInterruptHook checks whether a CLI knows the hook event
	// InterruptHooks registers.
	ProbeInterruptHook = "interrupt_hook"
	// ProbePreToolHooks checks whether agy's CLI meets the minimum version
	// (>= 1.5.25) required for Mako's PreToolUse hook contract.
	ProbePreToolHooks = "pretool_hooks"
	// ProbePreToolForceAsk checks whether agy's CLI enforces PreToolUse
	// `force_ask` under YOLO (unsupported on <= 1.5.25; unverified on newer).
	ProbePreToolForceAsk = "pretool_force_ask"
	// ProbeACP checks whether the CLI exposes an `acp` subcommand.
	ProbeACP = "acp"
	// ProbeMCPURLKey reports the driver's expected HTTP MCP URL schema key
	// (e.g. `serverUrl` in agy's mcp_config.json).
	ProbeMCPURLKey = "mcp_url_key"
	// ProbeRPCMode checks whether OMP's CLI supports `--mode rpc`.
	ProbeRPCMode = "rpc_mode"
)

const (
	// DefaultProbeTimeout bounds a single CLI capability probe subprocess.
	DefaultProbeTimeout = 3 * time.Second
	maxProbeOutputBytes = 1 << 20  // 1 MiB cap per stream
	maxProbeDigestBytes = 32 << 20 // 32 MiB cap for SHA-256 binary content digest
)

// probeRelevantEnvKeys are environment variables that can change binary
// resolution or CLI capability probe behavior (such as config directories).
// Kept sorted for deterministic hashing.
var probeRelevantEnvKeys = []string{
	"AGY_HOME",
	"ANTIGRAVITY_HOME",
	"APPDATA",
	"CLAUDE_CONFIG_DIR",
	"CODEX_HOME",
	"HOME",
	"HOMEDRIVE",
	"HOMEPATH",
	"LOCALAPPDATA",
	"OMP_HOME",
	"PATH",
	"PATHEXT",
	"PI_CODING_AGENT_DIR",
	"USERPROFILE",
	"XDG_CACHE_HOME",
	"XDG_CONFIG_HOME",
	"XDG_DATA_HOME",
	"XDG_STATE_HOME",
}

// ProbeRequest provides runtime inputs for executing a driver capability probe.
type ProbeRequest struct {
	// Program is the executable name or path to probe. When empty, ProbeCache
	// falls back to Driver.Info().Command[0].
	Program string
	// ModDir is an optional pre-materialized live-mod directory (used by
	// ProbeLiveReplies so daemon launch validates its exact run-dir mod).
	ModDir string
	// Args supplies optional extra arguments for parameterized probes.
	Args []string
	// Env supplies optional environment overrides merged on top of sanitized
	// process environment variables.
	Env map[string]string
}

// ProbeResult is the outcome of running one capability probe.
type ProbeResult struct {
	ID       string            `json:"id"`
	Status   ProbeStatus       `json:"status"`
	Version  string            `json:"version,omitempty"`
	Detail   string            `json:"detail,omitempty"`
	Metadata map[string]string `json:"metadata,omitempty"`
	Binary   string            `json:"binary,omitempty"`
	Cached   bool              `json:"cached,omitempty"`
}

func (r ProbeResult) clone() ProbeResult {
	if r.Metadata != nil {
		r.Metadata = maps.Clone(r.Metadata)
	}
	return r
}

// ProbeOutput holds the raw result of one CLI probe subprocess invocation.
type ProbeOutput struct {
	Stdout   string
	Stderr   string
	ExitCode int   // 0 on success, >0 on exit error, <0 on start/timeout/signal error
	Err      error // nil on exit 0; *exec.ExitError on non-zero/signal exit; other error on start/timeout
}

// Combined returns stdout and stderr joined when both are non-empty, or
// whichever stream is non-empty. Useful for CLIs (such as Go flag-based tools)
// that print --help usage to stderr.
func (o ProbeOutput) Combined() string {
	switch {
	case o.Stdout == "":
		return o.Stderr
	case o.Stderr == "":
		return o.Stdout
	default:
		return o.Stdout + "\n" + o.Stderr
	}
}

// StartOrTimeout reports whether the probe command failed before starting, was
// canceled, exceeded its deadline, or was terminated by a signal (meaning
// capability support could not be conclusively determined and must not be
// cached as unsupported).
func (o ProbeOutput) StartOrTimeout() bool {
	if o.Err == nil {
		return false
	}
	if errors.Is(o.Err, context.DeadlineExceeded) || errors.Is(o.Err, context.Canceled) {
		return true
	}
	if o.ExitCode < 0 {
		return true
	}
	if o.ExitCode > 0 {
		return false
	}
	return safeexec.IsStartError(o.Err)
}

// ProbeRunner executes CLI subprocesses on behalf of ProbeSpec implementations.
type ProbeRunner interface {
	Run(ctx context.Context, program string, args []string, timeout time.Duration, env map[string]string) ProbeOutput
}

// ProbeRunnerFunc adapts a function to ProbeRunner.
type ProbeRunnerFunc func(ctx context.Context, program string, args []string, timeout time.Duration, env map[string]string) ProbeOutput

// Run implements ProbeRunner.
func (f ProbeRunnerFunc) Run(ctx context.Context, program string, args []string, timeout time.Duration, env map[string]string) ProbeOutput {
	return f(ctx, program, args, timeout, env)
}

// ProbeSpec declares a single capability probe offered by a driver.
type ProbeSpec struct {
	// ID uniquely identifies the probe within a driver (e.g. ProbeAppServer).
	ID string
	// Description is a short human-readable summary for diagnostics.
	Description string
	// GateHook marks this probe as the runtime hook-support gate evaluated by
	// the daemon before attaching hooks for the driver.
	GateHook bool
	// Static marks a declarative driver schema/contract probe that does not
	// depend on executing an external CLI binary.
	Static bool
	// CacheKey optionally returns an additional cache key discriminator for
	// probes whose outcome depends on external state beyond the binary and
	// environment (for example, a CLI's config.toml file).
	CacheKey func(req ProbeRequest) string
	// Run executes the probe using runner and returns its ProbeResult.
	Run func(ctx context.Context, runner ProbeRunner, req ProbeRequest) ProbeResult
}

// DriverProber is an optional capability for drivers that declare runtime CLI
// capability probes for daemon feature gating and diagnostics (`mako doctor`).
type DriverProber interface {
	ProbeSpecs() []ProbeSpec
}

// BinaryIdentity uniquely identifies an executable on disk by resolved path
// (effective PATH lookup + EvalSymlinks), file (ModTime, Size), and SHA-256
// content digest (for files <= 32 MiB), so upgrading a CLI binary, replacing a
// same-size/same-mtime shim, or repointing a symlink immediately invalidates
// cached probe results.
type BinaryIdentity struct {
	Program  string
	Resolved string
	ModTime  int64
	Size     int64
	Digest   string
	Known    bool
}

// ResolveBinary resolves program against the current sanitized process
// environment and stats/hashes the target file.
func ResolveBinary(program string) BinaryIdentity {
	return ResolveBinaryWithEnv(program, nil)
}

// ResolveBinaryWithEnv resolves program using PATH from the effective child
// environment (BuildChildEnv(os.Environ(), env)), evaluates symlinks, stats the
// target file, and computes a SHA-256 content digest when Size <= 32 MiB.
func ResolveBinaryWithEnv(program string, env map[string]string) BinaryIdentity {
	effectiveEnv := BuildChildEnv(os.Environ(), env)
	return resolveBinaryWithEffectiveEnv(program, effectiveEnv)
}

func resolveBinaryWithEffectiveEnv(program string, effectiveEnv []string) BinaryIdentity {
	program = strings.TrimSpace(program)
	if program == "" {
		return BinaryIdentity{}
	}
	path, err := lookPathWithEnv(program, effectiveEnv)
	if err != nil {
		return BinaryIdentity{Program: program}
	}
	if realPath, err := filepath.EvalSymlinks(path); err == nil {
		path = realPath
	}
	fi, err := os.Stat(path)
	if err != nil || fi.IsDir() {
		return BinaryIdentity{Program: program, Resolved: path}
	}
	var digest string
	if fi.Size() <= maxProbeDigestBytes {
		digest = fileSHA256Hex(path, maxProbeDigestBytes)
	}
	return BinaryIdentity{
		Program:  program,
		Resolved: path,
		ModTime:  fi.ModTime().UnixNano(),
		Size:     fi.Size(),
		Digest:   digest,
		Known:    true,
	}
}

func fileSHA256Hex(path string, maxBytes int64) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, maxBytes+1))
	if err != nil || n > maxBytes {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
}

func lookPathWithEnv(program string, effectiveEnv []string) (string, error) {
	program = strings.TrimSpace(program)
	if program == "" {
		return "", &exec.Error{Name: program, Err: exec.ErrNotFound}
	}
	if strings.ContainsAny(program, `/\`) {
		if abs, err := filepath.Abs(program); err == nil {
			return abs, nil
		}
		return program, nil
	}
	pathVal, _ := lookupEnvSlice(effectiveEnv, "PATH")
	if pathVal == "" {
		return "", &exec.Error{Name: program, Err: exec.ErrNotFound}
	}
	names := candidateProgramNames(program, effectiveEnv)
	for _, dir := range filepath.SplitList(pathVal) {
		if dir == "" {
			continue
		}
		for _, name := range names {
			candidate := filepath.Join(dir, name)
			if isExecutableCandidate(candidate) {
				if abs, err := filepath.Abs(candidate); err == nil {
					return abs, nil
				}
				return candidate, nil
			}
		}
	}
	return "", &exec.Error{Name: program, Err: exec.ErrNotFound}
}

func candidateProgramNames(program string, effectiveEnv []string) []string {
	if runtime.GOOS != "windows" {
		return []string{program}
	}
	pathext, _ := lookupEnvSlice(effectiveEnv, "PATHEXT")
	if pathext == "" {
		pathext = ".COM;.EXE;.BAT;.CMD"
	}
	var exts []string
	for ext := range strings.SplitSeq(pathext, ";") {
		ext = strings.TrimSpace(ext)
		if ext == "" {
			continue
		}
		if ext[0] != '.' {
			ext = "." + ext
		}
		exts = append(exts, strings.ToLower(ext))
	}
	var names []string
	if filepath.Ext(program) != "" {
		names = append(names, program)
	}
	for _, ext := range exts {
		names = append(names, program+ext)
	}
	if len(names) == 0 {
		return []string{program}
	}
	return names
}

func isExecutableCandidate(path string) bool {
	fi, err := os.Stat(path)
	if err != nil || fi.IsDir() {
		return false
	}
	if runtime.GOOS == "windows" {
		return true
	}
	return fi.Mode().IsRegular() && fi.Mode()&0o111 != 0
}

func lookupEnvSlice(environ []string, key string) (string, bool) {
	caseInsensitive := runtime.GOOS == "windows"
	var (
		val   string
		found bool
	)
	for _, kv := range environ {
		k, v, ok := cutEnv(kv)
		if !ok {
			continue
		}
		if envName(k, caseInsensitive) == envName(key, caseInsensitive) {
			val = v
			found = true
		}
	}
	return val, found
}

func probeEnvDigest(effectiveEnv []string, overrides map[string]string) [32]byte {
	h := sha256.New()
	writeKV := func(tag, k string, present bool, v string) {
		fmt.Fprintf(h, "%s:%d:%s:%t:%d:%s;", tag, len(k), k, present, len(v), v)
	}
	relevant := make(map[string]bool, len(probeRelevantEnvKeys))
	for _, k := range probeRelevantEnvKeys {
		relevant[k] = true
		v, ok := lookupEnvSlice(effectiveEnv, k)
		writeKV("r", k, ok, v)
	}
	if len(overrides) > 0 {
		caseInsensitive := runtime.GOOS == "windows"
		for _, k := range slices.Sorted(maps.Keys(overrides)) {
			if relevant[envName(k, caseInsensitive)] {
				continue
			}
			writeKV("o", k, true, overrides[k])
		}
	}
	var sum [32]byte
	h.Sum(sum[:0])
	return sum
}

type probeCacheKey struct {
	driver   string
	probeID  string
	scopeKey string
	resolved string
	modNano  int64
	size     int64
	digest   string
	envHash  [32]byte
	argsKey  string
	specKey  string
}

type probeFlight struct {
	done    chan struct{}
	res     ProbeResult
	waiters int
	cancel  context.CancelFunc
}

// ProbeCache caches capability probe results keyed by resolved binary path,
// file (ModTime, Size, SHA-256 digest), effective probe environment digest,
// driver/probe ID, request arguments, and optional spec-defined cache key.
// Concurrent requests for the same key are deduplicated via per-key
// singleflight without holding c.mu while subprocesses run.
// The zero value is ready for concurrent use with the default safeexec runner.
type ProbeCache struct {
	mu       sync.Mutex
	gen      uint64
	entries  map[probeCacheKey]ProbeResult
	inflight map[probeCacheKey]*probeFlight
	runner   ProbeRunner
}

// NewProbeCache returns a new ProbeCache using the default safeexec runner.
func NewProbeCache() *ProbeCache { return &ProbeCache{} }

// NewProbeCacheWithRunner returns a ProbeCache that executes CLI probes with
// runner (useful for deterministic unit tests without spawning real binaries).
func NewProbeCacheWithRunner(runner ProbeRunner) *ProbeCache {
	return &ProbeCache{runner: runner}
}

func (c *ProbeCache) getRunner() ProbeRunner {
	if c == nil {
		return defaultProbeRunner{}
	}
	c.mu.Lock()
	r := c.runner
	c.mu.Unlock()
	if r != nil {
		return r
	}
	return defaultProbeRunner{}
}

// SetRunner installs runner as c's subprocess executor and clears cached
// entries. Intended for deterministic tests embedding ProbeCache by value.
func (c *ProbeCache) SetRunner(runner ProbeRunner) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.runner = runner
	c.gen++
	clear(c.entries)
	clear(c.inflight)
	c.mu.Unlock()
}

// RunCommand executes a single probe command through c's configured ProbeRunner
// (or defaultProbeRunner when c is nil or has no custom runner). Callers that
// wrap probe argv inside a sandbox can delegate subprocess execution here.
func (c *ProbeCache) RunCommand(ctx context.Context, program string, args []string, timeout time.Duration, env map[string]string) ProbeOutput {
	return c.getRunner().Run(ctx, program, args, timeout, env)
}

// Clear drops all cached probe entries and detaches any in-flight probes so
// subsequent callers re-probe fresh state.
func (c *ProbeCache) Clear() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.gen++
	clear(c.entries)
	clear(c.inflight)
	c.mu.Unlock()
}

// runSingleflight looks up key in c, coalesces concurrent misses onto a single
// shared probe execution outside c.mu, and caches definitive (non-Unknown,
// non-transient) outcomes. An individual canceled waiter returns immediately
// without canceling the shared probe while other live waiters remain; if the
// last waiter cancels, the shared probe context is canceled cleanly.
func (c *ProbeCache) runSingleflight(
	ctx context.Context,
	id string,
	key probeCacheKey,
	fn func(context.Context) (ProbeResult, bool),
) ProbeResult {
	if ctx.Err() != nil {
		return ProbeResult{ID: id, Status: SupportedUnknown, Detail: ctx.Err().Error()}
	}

	c.mu.Lock()
	if hit, ok := c.entries[key]; ok {
		c.mu.Unlock()
		res := hit.clone()
		res.Cached = true
		return res
	}
	flight, joined := c.inflight[key]
	if joined {
		flight.waiters++
		c.mu.Unlock()
	} else {
		startGen := c.gen
		flightCtx, flightCancel := context.WithCancel(context.WithoutCancel(ctx))
		flight = &probeFlight{
			done:    make(chan struct{}),
			waiters: 1,
			cancel:  flightCancel,
		}
		if c.inflight == nil {
			c.inflight = map[probeCacheKey]*probeFlight{}
		}
		c.inflight[key] = flight
		c.mu.Unlock()

		go func() {
			var (
				res     ProbeResult
				storeOK bool
			)
			defer func() {
				flight.res = res
				ctxOK := flightCtx.Err() == nil
				flightCancel()
				c.mu.Lock()
				if c.inflight[key] == flight {
					delete(c.inflight, key)
				}
				if storeOK && ctxOK && res.Status != SupportedUnknown && c.gen == startGen {
					if c.entries == nil {
						c.entries = map[probeCacheKey]ProbeResult{}
					}
					stored := res.clone()
					stored.Cached = false
					c.entries[key] = stored
				}
				c.mu.Unlock()
				close(flight.done)
			}()
			res, storeOK = fn(flightCtx)
		}()
	}

	select {
	case <-flight.done:
		res := flight.res.clone()
		res.Cached = false
		return res
	case <-ctx.Done():
		c.mu.Lock()
		flight.waiters--
		shouldCancel := false
		if flight.waiters == 0 {
			if c.inflight[key] == flight {
				delete(c.inflight, key)
			}
			shouldCancel = true
		}
		c.mu.Unlock()
		if shouldCancel {
			flight.cancel()
		}
		return ProbeResult{ID: id, Status: SupportedUnknown, Detail: ctx.Err().Error()}
	}
}

// ProbeDriver runs the named probe declared by driver, caching definitive
// (SupportedTrue / SupportedFalse) results in c keyed by resolved binary
// identity, effective environment digest, probe ID, request args, and any
// spec-defined cache key. SupportedUnknown is never cached.
func (c *ProbeCache) ProbeDriver(ctx context.Context, driver Driver, probeID string, req ProbeRequest) ProbeResult {
	return c.ProbeDriverWithRunner(ctx, driver, probeID, req, nil, "")
}

// ProbeDriverWithRunner behaves like ProbeDriver, but executes subprocesses
// through runner (when non-nil) and isolates cache entries under scopeKey
// (for example, a workspace sandbox mode). This guarantees sandboxed capability
// probes never run unconfined on the host or cross-contaminate cache entries.
func (c *ProbeCache) ProbeDriverWithRunner(ctx context.Context, driver Driver, probeID string, req ProbeRequest, runner ProbeRunner, scopeKey string) ProbeResult {
	if driver == nil {
		return ProbeResult{ID: probeID, Status: SupportedUnknown, Detail: "nil driver"}
	}
	prober, ok := driver.(DriverProber)
	if !ok {
		return ProbeResult{ID: probeID, Status: SupportedUnknown, Detail: "driver declares no probes"}
	}
	var spec *ProbeSpec
	for _, s := range prober.ProbeSpecs() {
		if s.ID == probeID {
			cp := s
			spec = &cp
			break
		}
	}
	if spec == nil || spec.Run == nil {
		return ProbeResult{ID: probeID, Status: SupportedUnknown, Detail: "probe not declared by driver"}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	info := driver.Info()
	if req.Program == "" && len(info.Command) > 0 {
		req.Program = info.Command[0]
	}
	// Strip Mako session-scoped tokens/IDs from probe subprocesses so probes
	// never leak per-session credentials or bust cache keys across sessions.
	if len(req.Env) > 0 {
		req.Env = SanitizeEnvMap(req.Env)
	}

	var (
		bin          BinaryIdentity
		effectiveEnv []string
	)
	if !spec.Static {
		effectiveEnv = BuildChildEnv(os.Environ(), req.Env)
		bin = resolveBinaryWithEffectiveEnv(req.Program, effectiveEnv)
	}
	cacheable := c != nil && (spec.Static || bin.Known)

	innerRunner := runner
	if innerRunner == nil {
		innerRunner = c.getRunner()
	}
	runProbe := func(runCtx context.Context) (ProbeResult, bool) {
		tr := &transientTrackingRunner{inner: innerRunner}
		res := spec.Run(runCtx, tr, req)
		res.ID = spec.ID
		if res.Binary == "" && !spec.Static {
			res.Binary = bin.Resolved
		}
		res.Cached = false
		storeOK := runCtx.Err() == nil && !tr.transient.Load() && res.Status != SupportedUnknown
		return res, storeOK
	}

	if !cacheable {
		if ctx.Err() != nil {
			return ProbeResult{ID: spec.ID, Status: SupportedUnknown, Detail: ctx.Err().Error()}
		}
		res, _ := runProbe(ctx)
		return res.clone()
	}

	key := probeCacheKey{
		driver:   info.Name,
		probeID:  spec.ID,
		scopeKey: scopeKey,
		resolved: bin.Resolved,
		modNano:  bin.ModTime,
		size:     bin.Size,
		digest:   bin.Digest,
		argsKey:  encodeProbeRequestKey(req),
	}
	if !spec.Static {
		key.envHash = probeEnvDigest(effectiveEnv, req.Env)
	}
	if spec.CacheKey != nil {
		key.specKey = spec.CacheKey(req)
	}
	return c.runSingleflight(ctx, spec.ID, key, runProbe)
}

// ProbeAll runs every ProbeSpec declared by driver in declaration order.
func (c *ProbeCache) ProbeAll(ctx context.Context, driver Driver, req ProbeRequest) []ProbeResult {
	if driver == nil {
		return nil
	}
	prober, ok := driver.(DriverProber)
	if !ok {
		return nil
	}
	specs := prober.ProbeSpecs()
	out := make([]ProbeResult, 0, len(specs))
	for _, spec := range specs {
		out = append(out, c.ProbeDriver(ctx, driver, spec.ID, req))
	}
	return out
}

// ProbeHookSupport evaluates the driver's hook-gating probe(s) (ProbeSpec with
// GateHook == true). Drivers without a hook-gating probe return SupportedTrue.
func (c *ProbeCache) ProbeHookSupport(ctx context.Context, driver Driver, req ProbeRequest) ProbeResult {
	if driver == nil {
		return ProbeResult{ID: "hooks", Status: SupportedFalse, Detail: "nil driver"}
	}
	if prober, ok := driver.(DriverProber); ok {
		var (
			lastRes ProbeResult
			found   bool
		)
		for _, spec := range prober.ProbeSpecs() {
			if !spec.GateHook {
				continue
			}
			found = true
			res := c.ProbeDriver(ctx, driver, spec.ID, req)
			if !res.Status.Supported() {
				return res
			}
			lastRes = res
		}
		if found {
			return lastRes
		}
	}
	return ProbeResult{ID: "hooks", Status: SupportedTrue}
}

// ProbeFlag checks whether req.Program's `--help` output advertises flag (with
// token-boundary matching), cached by resolved binary identity, effective env,
// and flag name.
func (c *ProbeCache) ProbeFlag(ctx context.Context, req ProbeRequest, flag string) ProbeResult {
	if strings.TrimSpace(req.Program) == "" || strings.TrimSpace(flag) == "" {
		return ProbeResult{ID: "flag:" + flag, Status: SupportedFalse}
	}
	return c.ProbeCommand(ctx, "flag:"+flag, req, []string{"--help"}, 2*time.Second, func(out ProbeOutput) ProbeResult {
		if out.StartOrTimeout() {
			return ProbeResult{Status: SupportedUnknown, Detail: out.Err.Error()}
		}
		if out.Err != nil {
			return ProbeResult{Status: SupportedUnknown, Detail: out.Err.Error()}
		}
		if ContainsToken(out.Combined(), flag, false) {
			return ProbeResult{Status: SupportedTrue}
		}
		return ProbeResult{Status: SupportedFalse, Detail: fmt.Sprintf("%s not listed in --help", flag)}
	})
}

// ProbeCommand executes an ad-hoc CLI capability probe and caches definitive
// (SupportedTrue / SupportedFalse) outcomes by probe ID, resolved binary
// identity, effective environment digest, and command args. SupportedUnknown
// is never cached.
func (c *ProbeCache) ProbeCommand(
	ctx context.Context,
	id string,
	req ProbeRequest,
	args []string,
	timeout time.Duration,
	eval func(ProbeOutput) ProbeResult,
) ProbeResult {
	if strings.TrimSpace(req.Program) == "" || eval == nil {
		return ProbeResult{ID: id, Status: SupportedUnknown, Detail: "invalid probe invocation"}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if len(req.Env) > 0 {
		req.Env = SanitizeEnvMap(req.Env)
	}
	effectiveEnv := BuildChildEnv(os.Environ(), req.Env)
	bin := resolveBinaryWithEffectiveEnv(req.Program, effectiveEnv)
	cacheable := c != nil && bin.Known

	runCmd := func(runCtx context.Context) (ProbeResult, bool) {
		out := c.getRunner().Run(runCtx, req.Program, args, timeout, req.Env)
		res := eval(out)
		res.ID = id
		if res.Binary == "" {
			res.Binary = bin.Resolved
		}
		res.Cached = false
		storeOK := runCtx.Err() == nil && !out.StartOrTimeout() && res.Status != SupportedUnknown
		return res, storeOK
	}

	if !cacheable {
		if ctx.Err() != nil {
			return ProbeResult{ID: id, Status: SupportedUnknown, Detail: ctx.Err().Error()}
		}
		res, _ := runCmd(ctx)
		return res.clone()
	}

	key := probeCacheKey{
		probeID:  id,
		resolved: bin.Resolved,
		modNano:  bin.ModTime,
		size:     bin.Size,
		digest:   bin.Digest,
		envHash:  probeEnvDigest(effectiveEnv, req.Env),
		argsKey:  encodeStringsKey(args),
	}
	return c.runSingleflight(ctx, id, key, runCmd)
}

func encodeProbeRequestKey(req ProbeRequest) string {
	var b strings.Builder
	writeField := func(tag, val string) {
		b.WriteString(tag)
		b.WriteByte(':')
		b.WriteString(strconv.Itoa(len(val)))
		b.WriteByte(':')
		b.WriteString(val)
		b.WriteByte(';')
	}
	if req.ModDir != "" {
		writeField("m", req.ModDir)
	}
	for _, a := range req.Args {
		writeField("a", a)
	}
	return b.String()
}

func encodeStringsKey(args []string) string {
	var b strings.Builder
	for _, a := range args {
		b.WriteString(strconv.Itoa(len(a)))
		b.WriteByte(':')
		b.WriteString(a)
		b.WriteByte(';')
	}
	return b.String()
}

// transientTrackingRunner records whether any subprocess invocation inside a
// ProbeSpec failed to start, was canceled, timed out, or was killed by a signal
// so ProbeCache does not permanently cache transient failures.
type transientTrackingRunner struct {
	inner     ProbeRunner
	transient atomic.Bool
}

func (r *transientTrackingRunner) Run(ctx context.Context, program string, args []string, timeout time.Duration, env map[string]string) ProbeOutput {
	out := r.inner.Run(ctx, program, args, timeout, env)
	if out.StartOrTimeout() {
		r.transient.Store(true)
	}
	return out
}

// defaultProbeRunner executes CLI probe commands via safeexec with sanitized
// effective environment, effective-PATH binary resolution, bounded output
// capture, process-group timeout termination, and per-probe timeout.
type defaultProbeRunner struct{}

func (defaultProbeRunner) Run(ctx context.Context, program string, args []string, timeout time.Duration, env map[string]string) ProbeOutput {
	if ctx == nil {
		ctx = context.Background()
	}
	if timeout <= 0 {
		timeout = DefaultProbeTimeout
	}
	effectiveEnv := BuildChildEnv(os.Environ(), env)
	execPath, err := lookPathWithEnv(program, effectiveEnv)
	if err != nil {
		return ProbeOutput{ExitCode: -1, Err: err}
	}

	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, execPath, args...)
	cmd.WaitDelay = 250 * time.Millisecond
	configureProbeCmd(cmd)
	cmd.Env = effectiveEnv
	stdout := &boundedBuffer{limit: maxProbeOutputBytes}
	stderr := &boundedBuffer{limit: maxProbeOutputBytes}
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	err = safeexec.Run(cmd)
	exitCode := 0
	if err != nil {
		if runCtx.Err() != nil {
			err = runCtx.Err()
			exitCode = -1
		} else if errors.Is(err, exec.ErrWaitDelay) && cmd.ProcessState != nil && cmd.ProcessState.ExitCode() == 0 {
			err = nil
			exitCode = 0
		} else if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = -1
		}
	}
	return ProbeOutput{
		Stdout:   stdout.String(),
		Stderr:   stderr.String(),
		ExitCode: exitCode,
		Err:      err,
	}
}

type boundedBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	if rem := b.limit - b.buf.Len(); rem > 0 {
		if len(p) > rem {
			b.buf.Write(p[:rem])
		} else {
			b.buf.Write(p)
		}
	}
	return len(p), nil
}

func (b *boundedBuffer) String() string { return b.buf.String() }

// ContainsToken reports whether haystack contains needle delimited by
// non-token boundaries (characters outside [A-Za-z0-9_-]), so "--settings"
// matches "--settings <file>" or "--settings=..." without matching
// "--settings-file", and "--mode" never matches "--model".
func ContainsToken(haystack, needle string, caseInsensitive bool) bool {
	if needle == "" {
		return true
	}
	if caseInsensitive {
		haystack = strings.ToLower(haystack)
		needle = strings.ToLower(needle)
	}
	offset := 0
	for offset <= len(haystack)-len(needle) {
		idx := strings.Index(haystack[offset:], needle)
		if idx < 0 {
			return false
		}
		start := offset + idx
		end := start + len(needle)
		leftOK := start == 0 || !isTokenChar(haystack[start-1])
		rightOK := end == len(haystack) || !isTokenChar(haystack[end])
		if leftOK && rightOK {
			return true
		}
		offset = start + 1
	}
	return false
}

func isTokenChar(b byte) bool {
	return (b >= 'a' && b <= 'z') ||
		(b >= 'A' && b <= 'Z') ||
		(b >= '0' && b <= '9') ||
		b == '_' || b == '-'
}

// IndicatesUnsupportedCLI reports whether CLI error output explicitly indicates
// an unknown or unrecognized subcommand, flag, or argument (as opposed to an
// unexpected runtime, configuration, or crash error).
func IndicatesUnsupportedCLI(output string) bool {
	lower := strings.ToLower(output)
	if strings.TrimSpace(lower) == "" {
		return false
	}
	for _, phrase := range unsupportedCLIPhrases {
		if strings.Contains(lower, phrase) {
			return true
		}
	}
	return false
}

var unsupportedCLIPhrases = []string{
	"unknown command",
	"unknown subcommand",
	"unrecognized command",
	"unrecognized subcommand",
	"invalid subcommand",
	"no such subcommand",
	"no such command",
	"not a valid subcommand",
	"is not a command",
	"unsupported command",
	"unsupported subcommand",
	"unknown flag",
	"unknown option",
	"unknown argument",
	"unrecognized flag",
	"unrecognized option",
	"unrecognized argument",
	"invalid flag",
	"invalid option",
	"unsupported flag",
	"unsupported option",
	"unexpected argument",
	"flag provided but not defined",
}

// ProbeHelpContains runs program with args (typically `["--help"]`) and checks
// whether combined stdout/stderr contains needle with token-boundary matching.
func ProbeHelpContains(
	ctx context.Context,
	runner ProbeRunner,
	req ProbeRequest,
	id string,
	args []string,
	needle string,
	timeout time.Duration,
) ProbeResult {
	out := runner.Run(ctx, req.Program, args, timeout, req.Env)
	if out.StartOrTimeout() {
		return ProbeResult{ID: id, Status: SupportedUnknown, Detail: out.Err.Error()}
	}
	if out.Err != nil {
		return ProbeResult{ID: id, Status: SupportedUnknown, Detail: out.Err.Error()}
	}
	if ContainsToken(out.Combined(), needle, false) {
		return ProbeResult{ID: id, Status: SupportedTrue}
	}
	return ProbeResult{ID: id, Status: SupportedFalse, Detail: fmt.Sprintf("%q not found in help output", needle)}
}

// ProbeSubcommandHelp checks whether program exposes a subcommand by running
// `<program> <subcommand> --help` and optionally verifying needle appears in
// combined output with token-boundary matching (case-insensitively when
// caseInsensitive is true). A non-zero exit whose output explicitly indicates
// an unknown/unrecognized subcommand or flag yields SupportedFalse; unexpected
// runtime errors, signal kills, and start/timeout failures yield
// SupportedUnknown.
func ProbeSubcommandHelp(
	ctx context.Context,
	runner ProbeRunner,
	req ProbeRequest,
	id string,
	subcommand string,
	needle string,
	caseInsensitive bool,
	timeout time.Duration,
) ProbeResult {
	out := runner.Run(ctx, req.Program, []string{subcommand, "--help"}, timeout, req.Env)
	if out.StartOrTimeout() {
		return ProbeResult{ID: id, Status: SupportedUnknown, Detail: out.Err.Error()}
	}
	if out.Err != nil {
		if IndicatesUnsupportedCLI(out.Combined()) {
			return ProbeResult{ID: id, Status: SupportedFalse, Detail: fmt.Sprintf("%s subcommand unavailable (%v)", subcommand, out.Err)}
		}
		return ProbeResult{ID: id, Status: SupportedUnknown, Detail: fmt.Sprintf("%s --help failed unexpectedly (%v)", subcommand, out.Err)}
	}
	if needle == "" {
		return ProbeResult{ID: id, Status: SupportedTrue}
	}
	if ContainsToken(out.Combined(), needle, caseInsensitive) {
		return ProbeResult{ID: id, Status: SupportedTrue}
	}
	return ProbeResult{ID: id, Status: SupportedFalse, Detail: fmt.Sprintf("%q not found in %s --help", needle, subcommand)}
}

// ParseFeatureEnabled reads a CLI feature listing (one feature per line:
// `<name> <stage> <true|false>`, as printed by `codex features list`) and
// reports whether feature was found and whether it is enabled.
func ParseFeatureEnabled(listing, feature string) (enabled bool, found bool) {
	for line := range strings.Lines(listing) {
		f := strings.Fields(line)
		if len(f) >= 2 && f[0] == feature {
			switch f[len(f)-1] {
			case "true":
				return true, true
			case "false":
				return false, true
			default:
				return false, false
			}
		}
	}
	return false, false
}

// SemVer represents a parsed semantic version (MAJOR.MINOR.PATCH[-PRERELEASE]).
type SemVer struct {
	Major      int
	Minor      int
	Patch      int
	Prerelease string
}

// String formats v in canonical SemVer form.
func (v SemVer) String() string {
	base := fmt.Sprintf("%d.%d.%d", v.Major, v.Minor, v.Patch)
	if v.Prerelease != "" {
		return base + "-" + v.Prerelease
	}
	return base
}

// IsZero reports whether v is 0.0.0 (commonly emitted by unversioned local/dev
// builds such as `0.0.0-dev`).
func (v SemVer) IsZero() bool {
	return v.Major == 0 && v.Minor == 0 && v.Patch == 0
}

// Compare compares v and other according to SemVer 2.0.0 precedence rules,
// returning -1, 0, or +1.
func (v SemVer) Compare(other SemVer) int {
	if c := cmp.Compare(v.Major, other.Major); c != 0 {
		return c
	}
	if c := cmp.Compare(v.Minor, other.Minor); c != 0 {
		return c
	}
	if c := cmp.Compare(v.Patch, other.Patch); c != 0 {
		return c
	}
	switch {
	case v.Prerelease == other.Prerelease:
		return 0
	case v.Prerelease == "":
		return 1 // release > prerelease
	case other.Prerelease == "":
		return -1 // prerelease < release
	}
	aParts := strings.Split(v.Prerelease, ".")
	bParts := strings.Split(other.Prerelease, ".")
	n := min(len(aParts), len(bParts))
	for i := range n {
		a, b := aParts[i], bParts[i]
		if a == b {
			continue
		}
		ai, aNum := parseSemVerInt(a)
		bi, bNum := parseSemVerInt(b)
		switch {
		case aNum && bNum:
			if c := cmp.Compare(ai, bi); c != 0 {
				return c
			}
		case aNum:
			return -1 // numeric identifiers have lower precedence than non-numeric
		case bNum:
			return 1
		default:
			if c := cmp.Compare(a, b); c != 0 {
				return c
			}
		}
	}
	return cmp.Compare(len(aParts), len(bParts))
}

// ParseSemVer extracts a valid MAJOR.MINOR.PATCH[-prerelease][+meta] semantic
// version token from CLI `--version` output, rejecting leading-zero numeric
// components and calendar-date tokens (Major >= 1900). When multiple valid
// tokens appear without a program hint (for example, `"node v22.3.0 / agy 1.2.0"`),
// it prefers the last valid semver token.
func ParseSemVer(raw string) (SemVer, bool) {
	return ParseSemVerForProgram(raw, "")
}

// ParseSemVerForProgram extracts a valid semantic version from CLI `--version`
// output, preferring a version token adjacent to program's basename (for
// example, `agy 1.2.0` or `agy/1.2.0` over `node v22.3.0`) and falling back to
// the last valid semver token in raw.
func ParseSemVerForProgram(raw, program string) (SemVer, bool) {
	var prog string
	if p := strings.TrimSpace(program); p != "" {
		prog = strings.ToLower(safeexec.ProgramName(p))
	}

	fields := strings.Fields(raw)
	var (
		hasPrevMatch bool
		prevMatch    SemVer
		hasNextMatch bool
		nextMatch    SemVer
		hasLast      bool
		last         SemVer
	)

	for i, tok := range fields {
		trimmed := strings.Trim(tok, "()[]{},;:\"'")
		if trimmed == "" {
			continue
		}
		v, prefix, ok := parseSemVerField(trimmed)
		if !ok {
			continue
		}
		last = v
		hasLast = true

		if prog == "" {
			continue
		}
		if prefix != "" && matchesProgramWord(prefix, prog) {
			prevMatch = v
			hasPrevMatch = true
			continue
		}
		if i > 0 && matchesProgramBefore(fields, i, prog) {
			prevMatch = v
			hasPrevMatch = true
			continue
		}
		if i+1 < len(fields) && matchesProgramWord(fields[i+1], prog) {
			nextMatch = v
			hasNextMatch = true
		}
	}

	if hasPrevMatch {
		return prevMatch, true
	}
	if hasNextMatch {
		return nextMatch, true
	}
	if hasLast {
		return last, true
	}
	return SemVer{}, false
}

func parseSemVerField(trimmed string) (ver SemVer, prefix string, ok bool) {
	if v, ok := parseSemVerToken(trimmed); ok {
		return v, "", true
	}
	// Support inline `<program>/<ver>`, `<program>@<ver>`, `<program>=<ver>`,
	// or `<program>:<ver>` tokens when the prefix is a simple identifier.
	for _, sep := range []byte{'/', '@', '=', ':'} {
		idx := strings.IndexByte(trimmed, sep)
		if idx <= 0 || idx == len(trimmed)-1 {
			continue
		}
		candPrefix := trimmed[:idx]
		candVer := trimmed[idx+1:]
		if !isSimpleProgramIdent(candPrefix) {
			continue
		}
		if v, ok := parseSemVerToken(candVer); ok {
			return v, candPrefix, true
		}
	}
	return SemVer{}, "", false
}

func isSimpleProgramIdent(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.') {
			return false
		}
	}
	return true
}

func matchesProgramBefore(fields []string, idx int, prog string) bool {
	if idx <= 0 {
		return false
	}
	prev := fields[idx-1]
	if matchesProgramWord(prev, prog) {
		return true
	}
	if idx >= 2 && isVersionFillerWord(prev) && matchesProgramWord(fields[idx-2], prog) {
		return true
	}
	return false
}

func isVersionFillerWord(word string) bool {
	w := strings.ToLower(strings.Trim(word, "()[]{},;:\"'"))
	return w == "version" || w == "ver" || w == "v" || w == "cli"
}

func matchesProgramWord(word, prog string) bool {
	if prog == "" {
		return false
	}
	w := strings.Trim(word, "()[]{},;:\"'")
	if w == "" {
		return false
	}
	if strings.ContainsAny(w, `/\`) {
		w = safeexec.ProgramName(w)
	}
	w = strings.ToLower(w)
	if w == prog {
		return true
	}
	return strings.HasPrefix(w, prog+"-") || strings.HasPrefix(w, prog+"_")
}

func parseSemVerToken(tok string) (SemVer, bool) {
	if len(tok) > 1 && (tok[0] == 'v' || tok[0] == 'V') && tok[1] >= '0' && tok[1] <= '9' {
		tok = tok[1:]
	}
	// Strip optional +build metadata (ignored for precedence; SemVer 2.0.0
	// allows leading zeroes in build metadata identifiers).
	if base, meta, hasMeta := strings.Cut(tok, "+"); hasMeta {
		if meta == "" || !validSemVerIdentChain(meta, false) {
			return SemVer{}, false
		}
		tok = base
	}
	var prerelease string
	if base, pre, hasPre := strings.Cut(tok, "-"); hasPre {
		if pre == "" || !validSemVerIdentChain(pre, true) {
			return SemVer{}, false
		}
		prerelease = pre
		tok = base
	}
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return SemVer{}, false
	}
	major, ok1 := parseSemVerInt(parts[0])
	minor, ok2 := parseSemVerInt(parts[1])
	patch, ok3 := parseSemVerInt(parts[2])
	if !ok1 || !ok2 || !ok3 {
		return SemVer{}, false
	}
	// Reject calendar-date tokens such as 2026.12.7 or 2026.12.07.
	if major >= 1900 {
		return SemVer{}, false
	}
	return SemVer{
		Major:      major,
		Minor:      minor,
		Patch:      patch,
		Prerelease: prerelease,
	}, true
}

// parseSemVerInt parses a SemVer 2.0.0 non-negative numeric component,
// rejecting leading zeroes (e.g. "01").
func parseSemVerInt(s string) (int, bool) {
	if s == "" || (len(s) > 1 && s[0] == '0') {
		return 0, false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
	}
	v, err := strconv.Atoi(s)
	if err != nil || v < 0 {
		return 0, false
	}
	return v, true
}

func validSemVerIdentChain(s string, rejectNumericLeadingZero bool) bool {
	for part := range strings.SplitSeq(s, ".") {
		if part == "" {
			return false
		}
		allDigits := true
		for i := range len(part) {
			c := part[i]
			if c < '0' || c > '9' {
				allDigits = false
			}
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '-') {
				return false
			}
		}
		if rejectNumericLeadingZero && allDigits && len(part) > 1 && part[0] == '0' {
			return false
		}
	}
	return true
}

// ProbeMinVersion runs `<program> --version` and compares the parsed version
// against minVersion. Known versions >= minVersion yield SupportedTrue, known
// older versions yield SupportedFalse, and unparseable or 0.0.0 custom builds
// (or execution errors) yield SupportedUnknown.
func ProbeMinVersion(
	ctx context.Context,
	runner ProbeRunner,
	req ProbeRequest,
	id string,
	minVersion SemVer,
	timeout time.Duration,
) ProbeResult {
	out := runner.Run(ctx, req.Program, []string{"--version"}, timeout, req.Env)
	if out.StartOrTimeout() {
		return ProbeResult{ID: id, Status: SupportedUnknown, Detail: out.Err.Error()}
	}
	if out.Err != nil {
		return ProbeResult{ID: id, Status: SupportedUnknown, Detail: fmt.Sprintf("--version failed: %v", out.Err)}
	}
	combined := strings.TrimSpace(out.Combined())
	ver, ok := ParseSemVerForProgram(combined, req.Program)
	if !ok || ver.IsZero() {
		return ProbeResult{
			ID:     id,
			Status: SupportedUnknown,
			Detail: fmt.Sprintf("unparseable CLI version %q", combined),
		}
	}
	if ver.Compare(minVersion) >= 0 {
		return ProbeResult{
			ID:      id,
			Status:  SupportedTrue,
			Version: ver.String(),
			Detail:  fmt.Sprintf("version %s >= %s", ver, minVersion),
		}
	}
	return ProbeResult{
		ID:      id,
		Status:  SupportedFalse,
		Version: ver.String(),
		Detail:  fmt.Sprintf("version %s < minimum %s", ver, minVersion),
	}
}
