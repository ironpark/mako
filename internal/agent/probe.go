package agent

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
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
	// ProbePreToolHooks checks whether agy's CLI meets the minimum version
	// (>= 1.5.25) required for Mako's PreToolUse hook contract.
	ProbePreToolHooks = "pretool_hooks"
	// ProbePreToolForceAsk checks whether agy's CLI meets the minimum version
	// (>= 1.5.25) for PreToolUse `force_ask` support.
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
	maxProbeOutputBytes = 1 << 20 // 1 MiB cap per stream
)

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
	if len(r.Metadata) > 0 {
		r.Metadata = maps.Clone(r.Metadata)
	}
	return r
}

// ProbeOutput holds the raw result of one CLI probe subprocess invocation.
type ProbeOutput struct {
	Stdout   string
	Stderr   string
	ExitCode int   // 0 on success, >0 on exit error, -1 on start/timeout error
	Err      error // nil on exit 0; *exec.ExitError on non-zero exit; other error on start/timeout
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
// canceled, or exceeded its deadline (meaning capability support could not be
// determined).
func (o ProbeOutput) StartOrTimeout() bool {
	if o.Err == nil {
		return false
	}
	if errors.Is(o.Err, context.DeadlineExceeded) || errors.Is(o.Err, context.Canceled) {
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
	// Run executes the probe using runner and returns its ProbeResult.
	Run func(ctx context.Context, runner ProbeRunner, req ProbeRequest) ProbeResult
}

// DriverProber is an optional capability for drivers that declare runtime CLI
// capability probes for daemon feature gating and diagnostics (`mako doctor`).
type DriverProber interface {
	ProbeSpecs() []ProbeSpec
}

// BinaryIdentity uniquely identifies an executable on disk by resolved path
// (LookPath + EvalSymlinks) and file (ModTime, Size), so upgrading a CLI binary
// or repointing a symlink immediately invalidates cached probe results.
type BinaryIdentity struct {
	Program  string
	Resolved string
	ModTime  int64
	Size     int64
	Known    bool
}

// ResolveBinary resolves program via exec.LookPath and filepath.EvalSymlinks
// (when available) and stats the target file for (ModTime, Size).
func ResolveBinary(program string) BinaryIdentity {
	program = strings.TrimSpace(program)
	if program == "" {
		return BinaryIdentity{}
	}
	path := program
	if looked, err := exec.LookPath(program); err == nil {
		path = looked
	} else if !strings.ContainsAny(program, "/\\") {
		return BinaryIdentity{Program: program}
	}
	if realPath, err := filepath.EvalSymlinks(path); err == nil {
		path = realPath
	}
	fi, err := os.Stat(path)
	if err != nil || fi.IsDir() {
		return BinaryIdentity{Program: program, Resolved: path}
	}
	return BinaryIdentity{
		Program:  program,
		Resolved: path,
		ModTime:  fi.ModTime().UnixNano(),
		Size:     fi.Size(),
		Known:    true,
	}
}

type probeCacheKey struct {
	driver   string
	probeID  string
	resolved string
	modNano  int64
	size     int64
	argsKey  string
}

// ProbeCache caches capability probe results keyed by resolved binary path,
// file (ModTime, Size), driver/probe ID, and effective probe arguments.
// The zero value is ready for concurrent use with the default safeexec runner.
type ProbeCache struct {
	mu      sync.RWMutex
	entries map[probeCacheKey]ProbeResult
	runner  ProbeRunner
}

// NewProbeCache returns a new ProbeCache using the default safeexec runner.
func NewProbeCache() *ProbeCache { return &ProbeCache{} }

// NewProbeCacheWithRunner returns a ProbeCache that executes CLI probes with
// runner (useful for deterministic unit tests without spawning real binaries).
func NewProbeCacheWithRunner(runner ProbeRunner) *ProbeCache {
	return &ProbeCache{runner: runner}
}

// DefaultProbeCache is the package-level cache used when a caller does not
// supply a dedicated ProbeCache instance.
var DefaultProbeCache = NewProbeCache()

func (c *ProbeCache) getRunner() ProbeRunner {
	if c != nil && c.runner != nil {
		return c.runner
	}
	return defaultProbeRunner{}
}

// Clear drops all cached probe entries.
func (c *ProbeCache) Clear() {
	if c == nil {
		return
	}
	c.mu.Lock()
	clear(c.entries)
	c.mu.Unlock()
}

// ProbeDriver runs the named probe declared by driver, caching the result in c
// keyed by resolved binary (Path, ModTime, Size) + probe ID + request args.
func (c *ProbeCache) ProbeDriver(ctx context.Context, driver Driver, probeID string, req ProbeRequest) ProbeResult {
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

	var bin BinaryIdentity
	if !spec.Static {
		bin = ResolveBinary(req.Program)
	}
	cacheable := c != nil && (spec.Static || bin.Known)
	var key probeCacheKey
	if cacheable {
		key = probeCacheKey{
			driver:   info.Name,
			probeID:  spec.ID,
			resolved: bin.Resolved,
			modNano:  bin.ModTime,
			size:     bin.Size,
			argsKey:  encodeProbeRequestKey(req),
		}
		if hit, ok := c.load(key); ok {
			hit.Cached = true
			return hit
		}
	}

	tr := &transientTrackingRunner{inner: c.getRunner()}
	res := spec.Run(ctx, tr, req)
	res.ID = spec.ID
	if res.Binary == "" && !spec.Static {
		res.Binary = bin.Resolved
	}
	res.Cached = false
	if cacheable && ctx.Err() == nil && !tr.transient.Load() {
		c.store(key, res)
	}
	return res.clone()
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

// ProbeHookSupport evaluates the driver's hook-gating probe (ProbeSpec with
// GateHook == true). Drivers without a hook-gating probe return SupportedTrue.
func (c *ProbeCache) ProbeHookSupport(ctx context.Context, driver Driver, program string) ProbeResult {
	if driver == nil {
		return ProbeResult{ID: "hooks", Status: SupportedFalse, Detail: "nil driver"}
	}
	if prober, ok := driver.(DriverProber); ok {
		for _, spec := range prober.ProbeSpecs() {
			if spec.GateHook {
				return c.ProbeDriver(ctx, driver, spec.ID, ProbeRequest{Program: program})
			}
		}
	}
	return ProbeResult{ID: "hooks", Status: SupportedTrue}
}

// ProbeFlag checks whether program's `--help` output advertises flag, cached
// by resolved binary identity and flag name.
func (c *ProbeCache) ProbeFlag(ctx context.Context, program, flag string) ProbeResult {
	if strings.TrimSpace(program) == "" || strings.TrimSpace(flag) == "" {
		return ProbeResult{ID: "flag:" + flag, Status: SupportedFalse}
	}
	return c.ProbeCommand(ctx, "flag:"+flag, program, []string{"--help"}, 2*time.Second, func(out ProbeOutput) ProbeResult {
		if out.StartOrTimeout() {
			return ProbeResult{Status: SupportedUnknown, Detail: out.Err.Error()}
		}
		if out.Err != nil {
			return ProbeResult{Status: SupportedUnknown, Detail: out.Err.Error()}
		}
		if strings.Contains(out.Combined(), flag) {
			return ProbeResult{Status: SupportedTrue}
		}
		return ProbeResult{Status: SupportedFalse, Detail: fmt.Sprintf("%s not listed in --help", flag)}
	})
}

// ProbeCommand executes an ad-hoc CLI capability probe and caches its outcome
// by probe ID, resolved binary (Path, ModTime, Size), and command args.
func (c *ProbeCache) ProbeCommand(
	ctx context.Context,
	id, program string,
	args []string,
	timeout time.Duration,
	eval func(ProbeOutput) ProbeResult,
) ProbeResult {
	if strings.TrimSpace(program) == "" || eval == nil {
		return ProbeResult{ID: id, Status: SupportedUnknown, Detail: "invalid probe invocation"}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	bin := ResolveBinary(program)
	cacheable := c != nil && bin.Known
	var key probeCacheKey
	if cacheable {
		key = probeCacheKey{
			probeID:  id,
			resolved: bin.Resolved,
			modNano:  bin.ModTime,
			size:     bin.Size,
			argsKey:  encodeStringsKey(args),
		}
		if hit, ok := c.load(key); ok {
			hit.Cached = true
			return hit
		}
	}
	out := c.getRunner().Run(ctx, program, args, timeout, nil)
	res := eval(out)
	res.ID = id
	if res.Binary == "" {
		res.Binary = bin.Resolved
	}
	res.Cached = false
	if cacheable && ctx.Err() == nil && !out.StartOrTimeout() {
		c.store(key, res)
	}
	return res.clone()
}

func (c *ProbeCache) load(key probeCacheKey) (ProbeResult, bool) {
	c.mu.RLock()
	res, ok := c.entries[key]
	c.mu.RUnlock()
	if !ok {
		return ProbeResult{}, false
	}
	return res.clone(), true
}

func (c *ProbeCache) store(key probeCacheKey, res ProbeResult) {
	stored := res.clone()
	stored.Cached = false
	c.mu.Lock()
	if c.entries == nil {
		c.entries = map[probeCacheKey]ProbeResult{}
	}
	c.entries[key] = stored
	c.mu.Unlock()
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
	if len(req.Env) > 0 {
		for _, k := range slices.Sorted(maps.Keys(req.Env)) {
			writeField("ek", k)
			writeField("ev", req.Env[k])
		}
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
// ProbeSpec failed to start, was canceled, or timed out so ProbeCache does not
// permanently cache transient failures.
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
// environment, bounded output capture, and per-probe timeout.
type defaultProbeRunner struct{}

func (defaultProbeRunner) Run(ctx context.Context, program string, args []string, timeout time.Duration, env map[string]string) ProbeOutput {
	if ctx == nil {
		ctx = context.Background()
	}
	if timeout <= 0 {
		timeout = DefaultProbeTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, program, args...)
	cmd.WaitDelay = 250 * time.Millisecond
	cmd.Env = probeEnv(env)
	stdout := &boundedBuffer{limit: maxProbeOutputBytes}
	stderr := &boundedBuffer{limit: maxProbeOutputBytes}
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	err := safeexec.Run(cmd)
	exitCode := 0
	if err != nil {
		if runCtx.Err() != nil {
			err = runCtx.Err()
			exitCode = -1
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

func probeEnv(overrides map[string]string) []string {
	base := SanitizeEnv(os.Environ())
	if len(overrides) == 0 {
		return base
	}
	idx := make(map[string]int, len(base))
	for i, kv := range base {
		if k, _, ok := strings.Cut(kv, "="); ok {
			idx[k] = i
		}
	}
	for _, k := range slices.Sorted(maps.Keys(overrides)) {
		entry := k + "=" + overrides[k]
		if pos, ok := idx[k]; ok {
			base[pos] = entry
		} else {
			idx[k] = len(base)
			base = append(base, entry)
		}
	}
	return base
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

// ProbeHelpContains runs program with args (typically `["--help"]`) and checks
// whether combined stdout/stderr contains needle.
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
	if strings.Contains(out.Combined(), needle) {
		return ProbeResult{ID: id, Status: SupportedTrue}
	}
	return ProbeResult{ID: id, Status: SupportedFalse, Detail: fmt.Sprintf("%q not found in help output", needle)}
}

// ProbeSubcommandHelp checks whether program exposes a subcommand by running
// `<program> <subcommand> --help` and optionally verifying needle appears in
// combined output (case-insensitively when caseInsensitive is true). A normal
// non-zero exit indicates the subcommand is unsupported (SupportedFalse),
// whereas start/timeout failures yield SupportedUnknown.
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
		return ProbeResult{ID: id, Status: SupportedFalse, Detail: fmt.Sprintf("%s subcommand unavailable (%v)", subcommand, out.Err)}
	}
	if needle == "" {
		return ProbeResult{ID: id, Status: SupportedTrue}
	}
	haystack := out.Combined()
	if caseInsensitive {
		if strings.Contains(strings.ToLower(haystack), strings.ToLower(needle)) {
			return ProbeResult{ID: id, Status: SupportedTrue}
		}
	} else if strings.Contains(haystack, needle) {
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
		ai, aNum := parseNonNegInt(a)
		bi, bNum := parseNonNegInt(b)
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

// ParseSemVer extracts the first valid MAJOR.MINOR.PATCH[-prerelease][+meta]
// semantic version token from CLI `--version` output (such as `1.5.25`,
// `v1.5.25`, `agy 1.5.25 (abc123)`, or `2.1.285 (Claude Code)`). Unparseable
// custom build strings (such as `dev`, `nightly`, `custom-build`) return false.
func ParseSemVer(raw string) (SemVer, bool) {
	for tok := range strings.FieldsSeq(raw) {
		trimmed := strings.Trim(tok, "()[]{},;:\"'")
		if trimmed == "" {
			continue
		}
		if v, ok := parseSemVerToken(trimmed); ok {
			return v, true
		}
	}
	return SemVer{}, false
}

func parseSemVerToken(tok string) (SemVer, bool) {
	if len(tok) > 1 && (tok[0] == 'v' || tok[0] == 'V') && tok[1] >= '0' && tok[1] <= '9' {
		tok = tok[1:]
	}
	// Strip optional +build metadata (ignored for precedence).
	if base, meta, hasMeta := strings.Cut(tok, "+"); hasMeta {
		if meta == "" || !validSemVerIdentChain(meta) {
			return SemVer{}, false
		}
		tok = base
	}
	var prerelease string
	if base, pre, hasPre := strings.Cut(tok, "-"); hasPre {
		if pre == "" || !validSemVerIdentChain(pre) {
			return SemVer{}, false
		}
		prerelease = pre
		tok = base
	}
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return SemVer{}, false
	}
	major, ok1 := parseNonNegInt(parts[0])
	minor, ok2 := parseNonNegInt(parts[1])
	patch, ok3 := parseNonNegInt(parts[2])
	if !ok1 || !ok2 || !ok3 {
		return SemVer{}, false
	}
	return SemVer{
		Major:      major,
		Minor:      minor,
		Patch:      patch,
		Prerelease: prerelease,
	}, true
}

func parseNonNegInt(s string) (int, bool) {
	if s == "" {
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

func validSemVerIdentChain(s string) bool {
	for part := range strings.SplitSeq(s, ".") {
		if part == "" {
			return false
		}
		for i := range len(part) {
			c := part[i]
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '-') {
				return false
			}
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
	ver, ok := ParseSemVer(combined)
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
