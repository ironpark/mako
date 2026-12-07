package zedhost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"time"

	"github.com/ironpark/mako/internal/sys/safeexec"
	wasmtime "github.com/ironpark/wasmtime-pure-go"
)

// hostFunc implements one import: it takes the call's arguments and
// returns its results. An error traps the guest; an import that fails as
// WIT says, with result<_, string>, returns Err instead.
type hostFunc func(e *Extension, args []Val) ([]Val, error)

// importSet is the functions and resources of one instance a component
// imports, or of the root.
type importSet struct {
	funcs     map[string]hostFunc
	resources map[string]uint32
}

// imports are the host's imports, by instance ("" for the world's own).
func imports() map[string]importSet {
	return map[string]importSet{
		"": {
			funcs: map[string]hostFunc{
				"get-settings":         (*Extension).getSettings,
				"download-file":        (*Extension).downloadFile,
				"make-file-executable": (*Extension).makeFileExecutable,
				"set-language-server-installation-status": (*Extension).setInstallationStatus,
				"[method]project.worktree-ids":            (*Extension).worktreeIDs,
			},
			resources: map[string]uint32{"worktree": resWorktree, "project": resProject, "key-value-store": resKeyValueStore},
		},
		"zed:extension/github": {funcs: map[string]hostFunc{
			"latest-github-release":      (*Extension).latestGitHubRelease,
			"github-release-by-tag-name": (*Extension).gitHubReleaseByTag,
		}},
		"zed:extension/platform": {funcs: map[string]hostFunc{
			"current-platform": (*Extension).currentPlatform,
		}},
		"zed:extension/nodejs": {funcs: map[string]hostFunc{
			"node-binary-path":              (*Extension).nodeBinaryPath,
			"npm-package-latest-version":    (*Extension).npmLatestVersion,
			"npm-package-installed-version": (*Extension).npmInstalledVersion,
			"npm-install-package":           (*Extension).npmInstall,
		}},
		"zed:extension/process": {funcs: map[string]hostFunc{
			"run-command": (*Extension).runCommand,
		}},
		"zed:extension/http-client": {funcs: map[string]hostFunc{
			"fetch": (*Extension).fetch,
		}},
	}
}

// componentImports lists the functions a component imports by instance,
// "" for its own, leaving out WASI's.
func componentImports(comp *wasmtime.Component) map[string][]string {
	out := map[string][]string{}
	ty := comp.Type()
	defer ty.Close()
	for i := range ty.ImportCount() {
		iname, item := ty.ImportNth(i)
		if item == nil {
			continue
		}
		switch item.Kind() {
		case wasmtime.ComponentItemKindComponentFunc:
			out[""] = append(out[""], iname)
		case wasmtime.ComponentItemKindComponentInstance:
			if strings.HasPrefix(iname, "wasi:") {
				break
			}
			it := item.InstanceType()
			var funcs []string
			for j := range it.ExportCount() {
				ename, ei := it.ExportNth(j)
				if ei == nil {
					continue
				}
				if ei.Kind() == wasmtime.ComponentItemKindComponentFunc {
					funcs = append(funcs, ename)
				}
				ei.Close()
			}
			it.Close()
			out[iname] = funcs
		}
		item.Close()
	}
	return out
}

// unsupported traps: an import the host does not implement, which a
// context server should never reach.
func unsupported(name string) hostFunc {
	return func(*Extension, []Val) ([]Val, error) {
		return nil, fmt.Errorf("mako does not support %s", name)
	}
}

// defineImports defines the host's imports, and for every other function
// the component imports outside WASI one that traps, so that it still
// instantiates. (wasmtime's define-unknown-imports-as-traps would shadow
// the WASI it already has under another patch version.)
func (e *Extension) defineImports() error {
	sets := imports()
	for inst, funcs := range componentImports(e.comp) {
		set, ok := sets[inst]
		if !ok {
			set = importSet{funcs: map[string]hostFunc{}}
			sets[inst] = set
		}
		for _, f := range funcs {
			if _, ok := set.funcs[f]; !ok {
				set.funcs[f] = unsupported(strings.TrimPrefix(inst+"#"+f, "#"))
			}
		}
	}
	root := e.linker.Root()
	defer root.Close()
	for name, set := range sets {
		li := root
		if name != "" {
			var err error
			if li, err = root.AddInstance(name); err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
		}
		err := e.defineSet(li, set)
		if name != "" {
			li.Close()
		}
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	return nil
}

func (e *Extension) defineSet(li *wasmtime.ComponentLinkerInstance, set importSet) error {
	for name, ty := range set.resources {
		if err := li.AddResource(name, ty); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	for name, fn := range set.funcs {
		err := li.AddFunc(name, func(_ *wasmtime.ComponentCaller, args []Val) ([]Val, error) {
			res, err := fn(e, args)
			if err != nil {
				e.logger().Debug("import failed", "import", name, "err", err)
			}
			return res, err
		})
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	return nil
}

func arg(args []Val, i int) Val {
	if i < len(args) {
		return args[i]
	}
	return Val{}
}

func (e *Extension) context() context.Context {
	if e.ctx != nil {
		return e.ctx
	}
	return context.Background()
}

// Settings ---------------------------------------------------------------

func (e *Extension) getSettings(args []Val) ([]Val, error) {
	category := arg(args, 1).Str
	var key string
	if k := arg(args, 2); k.Payload != nil {
		key = k.Payload.Str
	}
	if e.host != nil && e.host.Settings != nil {
		s, err := e.host.Settings(category, key)
		if err != nil {
			return []Val{Err(err.Error())}, nil
		}
		if s != "" {
			return []Val{Ok(String(s))}, nil
		}
	}
	switch category {
	case "language":
		return []Val{Ok(String(`{"tab_size":4,"hard_tabs":false,"preferred_line_length":80}`))}, nil
	case "lsp", "context_servers":
		return []Val{Ok(String(`{}`))}, nil
	}
	return []Val{Errf("unknown settings category %q", category)}, nil
}

func (e *Extension) setInstallationStatus(args []Val) ([]Val, error) {
	status := arg(args, 1)
	attrs := []any{"server", arg(args, 0).Str, "status", status.Str}
	if status.Payload != nil {
		attrs = append(attrs, "detail", status.Payload.Str)
	}
	e.logger().Debug("installation status", attrs...)
	return nil, nil
}

// worktreeIDs lists no worktrees: settings come from the node's
// configuration alone, never from a project's.
func (e *Extension) worktreeIDs(args []Val) ([]Val, error) {
	return []Val{List()}, nil
}

// Files ------------------------------------------------------------------

// relPath returns p as a clean path relative to e.work, refusing anything
// that would escape e.work.
func (e *Extension) relPath(p string) (string, error) {
	if filepath.IsAbs(p) {
		rel, err := filepath.Rel(e.work, p)
		if err != nil || (!filepath.IsLocal(rel) && rel != ".") {
			return "", fmt.Errorf("%s is outside the extension's work directory", p)
		}
		return filepath.Clean(rel), nil
	}
	p = filepath.Clean(filepath.FromSlash(p))
	if p != "." && !filepath.IsLocal(p) {
		return "", fmt.Errorf("%s is outside the extension's work directory", p)
	}
	return p, nil
}

// path is a path the guest names, in its work directory, where its "."
// is. An absolute one must be inside it already.
func (e *Extension) path(p string) (string, error) {
	rel, err := e.relPath(p)
	if err != nil {
		return "", err
	}
	return filepath.Join(e.work, rel), nil
}

func (e *Extension) openWorkRoot() (*os.Root, func(), error) {
	if e.workRoot != nil {
		return e.workRoot, func() {}, nil
	}
	root, err := openRoot(e.work)
	if err != nil {
		return nil, nil, err
	}
	return root, func() { _ = root.Close() }, nil
}

func (e *Extension) client() *http.Client {
	if e.httpClient != nil {
		return e.httpClient
	}
	return sharedAPIClient
}

func (e *Extension) downloadClient() *http.Client {
	if e.httpClient != nil {
		return e.httpClient
	}
	return sharedDownloadClient
}

func (e *Extension) logger() *slog.Logger {
	if e.log != nil {
		return e.log
	}
	return slog.New(slog.DiscardHandler)
}

func (e *Extension) makeFileExecutable(args []Val) ([]Val, error) {
	rel, err := e.relPath(arg(args, 0).Str)
	if err != nil {
		return []Val{Err(err.Error())}, nil
	}
	if runtime.GOOS == "windows" {
		return []Val{OkUnit()}, nil
	}
	root, cleanup, err := e.openWorkRoot()
	if err != nil {
		return []Val{Err(err.Error())}, nil
	}
	defer cleanup()
	f, err := root.Open(rel)
	if err != nil {
		return []Val{Err(err.Error())}, nil
	}
	defer f.Close()
	fi, err := f.Stat()
	if err == nil {
		err = f.Chmod(fi.Mode().Perm() | 0o755)
	}
	if err != nil {
		return []Val{Err(err.Error())}, nil
	}
	return []Val{OkUnit()}, nil
}

func (e *Extension) downloadFile(args []Val) ([]Val, error) {
	rawURL, kind := arg(args, 0).Str, arg(args, 2).Str
	rel, err := e.relPath(arg(args, 1).Str)
	if err != nil {
		return []Val{Err(err.Error())}, nil
	}
	root, cleanup, err := e.openWorkRoot()
	if err != nil {
		return []Val{Err(err.Error())}, nil
	}
	defer cleanup()
	e.logger().Info("downloading", "url", rawURL, "to", rel)
	if err := downloadToRootLimit(e.context(), rawURL, root, rel, kind, e.downloadClient(), e.work, maxDownload); err != nil {
		return []Val{Errf("downloading %s: %v", rawURL, err)}, nil
	}
	return []Val{OkUnit()}, nil
}

// Platform ---------------------------------------------------------------

func (e *Extension) currentPlatform(args []Val) ([]Val, error) {
	os := map[string]string{"darwin": "mac", "linux": "linux", "windows": "windows"}[runtime.GOOS]
	arch := map[string]string{"arm64": "aarch64", "amd64": "x8664", "386": "x86"}[runtime.GOARCH]
	if os == "" || arch == "" {
		return nil, fmt.Errorf("unsupported platform %s/%s", runtime.GOOS, runtime.GOARCH)
	}
	return []Val{Tuple(Enum(os), Enum(arch))}, nil
}

// Subprocess isolation & output bounds -----------------------------------

// maxCommandOutput caps combined stdout+stderr bytes captured from a
// subprocess (runCommand or npm). Because wasmtime.ComponentVal expands each
// byte of a list<u8> into a ~112 B Go struct, capping at 1 MiB bounds peak Go
// heap amplification to ~112 MiB instead of unbounded growth.
const maxCommandOutput = 1 << 20

// maxPackageJSON caps the package.json read by npmInstalledVersion.
const maxPackageJSON = 1 << 20

var errOutputLimitExceeded = errors.New("output exceeds limit")

type outputBudget struct {
	left     atomic.Int64
	exceeded atomic.Bool
	onExceed func()
}

func newOutputBudget(limit int64, onExceed func()) *outputBudget {
	b := &outputBudget{onExceed: onExceed}
	b.left.Store(limit)
	return b
}

type limitedBuffer struct {
	budget *outputBudget
	over   atomic.Bool
	buf    bytes.Buffer
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if l.budget.left.Add(-int64(len(p))) < 0 {
		l.over.Store(true)
		l.budget.exceeded.Store(true)
		if l.budget.onExceed != nil {
			l.budget.onExceed()
		}
		return 0, errOutputLimitExceeded
	}
	return l.buf.Write(p)
}

var allowedEnvVars = []string{
	"PATH",
	"TMPDIR",
	"TMP",
	"TEMP",
	"LANG",
	"LC_ALL",
	"LC_CTYPE",
	"TZ",
	"SSL_CERT_FILE",
	"SSL_CERT_DIR",
	"HTTP_PROXY",
	"HTTPS_PROXY",
	"NO_PROXY",
	"http_proxy",
	"https_proxy",
	"no_proxy",
	// Windows system variables required for process/network startup.
	"SYSTEMROOT",
	"SystemRoot",
	"COMSPEC",
	"ComSpec",
	"WINDIR",
	"windir",
	"PATHEXT",
	"SYSTEMDRIVE",
	"SystemDrive",
	"OS",
	"NUMBER_OF_PROCESSORS",
	"PROCESSOR_ARCHITECTURE",
}

type hostSubprocessPaths struct {
	hostDir     string
	homeDir     string
	cacheDir    string
	userNpmrc   string
	globalNpmrc string
}

// resolveHostDir returns a host-owned directory for subprocess state (HOME,
// npm cache, and distinct empty npmrc files) guaranteed to lie outside the
// guest-writable e.work directory.
func (e *Extension) resolveHostDir() (string, error) {
	var dir string
	switch {
	case e.hostDir != "":
		dir = e.hostDir
	case e.host != nil && e.host.WorkDir != "" && validExtID(e.Manifest.ID):
		var err error
		dir, err = e.host.hostDir(e.Manifest.ID)
		if err != nil {
			return "", err
		}
	case e.work != "":
		workAbs, err := filepath.Abs(e.work)
		if err != nil {
			return "", err
		}
		dir = workAbs + ".host"
	default:
		return "", errors.New("zedhost: no work or host directory configured")
	}
	hostAbs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	if e.work != "" {
		workAbs, err := filepath.Abs(e.work)
		if err != nil {
			return "", err
		}
		if rel, err := filepath.Rel(workAbs, hostAbs); err == nil && (rel == "." || filepath.IsLocal(rel)) {
			return "", fmt.Errorf("zedhost: host directory %s must be outside work directory %s", hostAbs, workAbs)
		}
	}
	if err := os.MkdirAll(hostAbs, 0o700); err != nil {
		return "", err
	}
	return hostAbs, nil
}

func writeEmptyFile0600(path string) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if runtime.GOOS != "windows" {
		_ = f.Chmod(0o600)
	}
	return f.Close()
}

func (e *Extension) prepareHostPaths(forNPM bool) (hostSubprocessPaths, error) {
	hostDir, err := e.resolveHostDir()
	if err != nil {
		return hostSubprocessPaths{}, err
	}
	homeDir := filepath.Join(hostDir, "home")
	if err := os.MkdirAll(homeDir, 0o700); err != nil {
		return hostSubprocessPaths{}, err
	}
	p := hostSubprocessPaths{
		hostDir: hostDir,
		homeDir: homeDir,
	}
	if forNPM {
		p.cacheDir = filepath.Join(hostDir, "npm-cache")
		if err := os.MkdirAll(p.cacheDir, 0o700); err != nil {
			return hostSubprocessPaths{}, err
		}
		p.userNpmrc = filepath.Join(hostDir, "user.npmrc")
		p.globalNpmrc = filepath.Join(hostDir, "global.npmrc")
		if err := writeEmptyFile0600(p.userNpmrc); err != nil {
			return hostSubprocessPaths{}, err
		}
		if err := writeEmptyFile0600(p.globalNpmrc); err != nil {
			return hostSubprocessPaths{}, err
		}
		_ = os.Remove(filepath.Join(homeDir, ".npmrc"))
	}
	return p, nil
}

// sanitizedEnv returns a minimal environment for extension subprocesses so
// ambient host secrets (Mako tokens, SSH agent, cloud keys, user ~/.npmrc)
// are never inherited, and HOME / npm config paths point strictly into the
// host-owned directory outside guest-writable e.work.
func sanitizedEnv(paths hostSubprocessPaths, forNPM bool) []string {
	env := make([]string, 0, len(allowedEnvVars)+8)
	seen := make(map[string]bool, len(allowedEnvVars))
	for _, k := range allowedEnvVars {
		keyNorm := k
		if runtime.GOOS == "windows" {
			keyNorm = strings.ToUpper(k)
		}
		if seen[keyNorm] {
			continue
		}
		if v, ok := os.LookupEnv(k); ok {
			seen[keyNorm] = true
			env = append(env, k+"="+v)
		}
	}
	if paths.homeDir != "" {
		env = setEnvVar(env, "HOME", paths.homeDir)
		if runtime.GOOS == "windows" {
			env = setEnvVar(env, "USERPROFILE", paths.homeDir)
		}
	}
	if forNPM {
		if paths.cacheDir != "" {
			env = setEnvVar(env, "npm_config_cache", paths.cacheDir)
		}
		if paths.userNpmrc != "" {
			env = setEnvVar(env, "npm_config_userconfig", paths.userNpmrc)
		}
		if paths.globalNpmrc != "" {
			env = setEnvVar(env, "npm_config_globalconfig", paths.globalNpmrc)
		}
		env = setEnvVar(env, "npm_config_ignore_scripts", "true")
		env = setEnvVar(env, "npm_config_git", "false")
	}
	return env
}

func configureKillCancel(cmd *exec.Cmd) {
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return cmd.Process.Kill()
	}
	cmd.WaitDelay = 500 * time.Millisecond
}

var blockedGuestEnvPrefixes = []string{
	"LD_",
	"DYLD_",
	"GIT_",
	"NPM_CONFIG_",
	"PYTHON",
	"PERL",
	"RUBY",
	"CARGO_",
	"LUA_",
	"MAKO_",
	"AGENT_MAKO_",
	"SSH_",
	"SSL_CERT_",
}

var blockedGuestEnvKeys = map[string]struct{}{
	// Node.js / JVM / .NET / glibc
	"NODE_OPTIONS":         {},
	"NODE_PATH":            {},
	"NODE_EXTRA_CA_CERTS":  {},
	"JAVA_TOOL_OPTIONS":    {},
	"_JAVA_OPTIONS":        {},
	"JDK_JAVA_OPTIONS":     {},
	"CLASSPATH":            {},
	"DOTNET_STARTUP_HOOKS": {},
	"GCONV_PATH":           {},
	// Shell startup & behavior
	"BASH_ENV":       {},
	"ENV":            {},
	"ZDOTDIR":        {},
	"SHELLOPTS":      {},
	"PS4":            {},
	"IFS":            {},
	"CDPATH":         {},
	"GLOBIGNORE":     {},
	"PROMPT_COMMAND": {},
	"SHELL":          {},
	// OS paths, runtime & temp directories
	"PATH":            {},
	"HOME":            {},
	"USERPROFILE":     {},
	"APPDATA":         {},
	"LOCALAPPDATA":    {},
	"SYSTEMROOT":      {},
	"SYSTEMDRIVE":     {},
	"WINDIR":          {},
	"COMSPEC":         {},
	"PATHEXT":         {},
	"TMPDIR":          {},
	"TMP":             {},
	"TEMP":            {},
	"XDG_CONFIG_HOME": {},
	"XDG_DATA_HOME":   {},
	// TLS & proxy
	"CURL_CA_BUNDLE":     {},
	"REQUESTS_CA_BUNDLE": {},
	"HTTP_PROXY":         {},
	"HTTPS_PROXY":        {},
	"ALL_PROXY":          {},
	"NO_PROXY":           {},
	// Privilege escalation, toolchains & editors
	"SUDO_ASKPASS":            {},
	"GOPATH":                  {},
	"GOBIN":                   {},
	"GOCACHE":                 {},
	"GOFLAGS":                 {},
	"RUSTFLAGS":               {},
	"RUSTC_WRAPPER":           {},
	"RUSTC_WORKSPACE_WRAPPER": {},
	"RUSTUP_HOME":             {},
	"EDITOR":                  {},
	"VISUAL":                  {},
	"PAGER":                   {},
	"LESSOPEN":                {},
	"LESSCLOSE":               {},
}

func validEnvKey(k string) bool {
	if len(k) == 0 {
		return false
	}
	for i := range len(k) {
		c := k[i]
		alpha := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '_'
		if i == 0 {
			if !alpha {
				return false
			}
			continue
		}
		if !alpha && (c < '0' || c > '9') {
			return false
		}
	}
	return true
}

func allowedGuestEnvKey(k string) bool {
	if !validEnvKey(k) {
		return false
	}
	up := strings.ToUpper(k)
	for _, prefix := range blockedGuestEnvPrefixes {
		if strings.HasPrefix(up, prefix) {
			return false
		}
	}
	_, blocked := blockedGuestEnvKeys[up]
	return !blocked
}

func allowedGuestEnv(k, v string) bool {
	return allowedGuestEnvKey(k) && strings.IndexByte(v, 0) < 0
}

func setEnvVar(env []string, key, val string) []string {
	prefix := key + "="
	for i, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		if k == key || (runtime.GOOS == "windows" && strings.EqualFold(k, key)) {
			env[i] = prefix + val
			return env
		}
	}
	return append(env, prefix+val)
}

func validNPMPackageName(name string) bool {
	if len(name) == 0 || len(name) > 214 || strings.Contains(name, "..") {
		return false
	}
	if strings.HasPrefix(name, "@") {
		scope, pkg, ok := strings.Cut(name[1:], "/")
		if !ok || strings.Contains(pkg, "/") {
			return false
		}
		return validNPMSegment(scope) && validNPMSegment(pkg)
	}
	if strings.Contains(name, "/") {
		return false
	}
	return validNPMSegment(name)
}

func validNPMSegment(s string) bool {
	if len(s) == 0 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		alnum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if i == 0 {
			if !alnum {
				return false
			}
			continue
		}
		if !alnum && c != '.' && c != '_' && c != '-' {
			return false
		}
	}
	return true
}

func validNPMVersion(ver string) bool {
	if len(ver) == 0 || len(ver) > 128 || strings.Contains(ver, "..") {
		return false
	}
	for i := range len(ver) {
		c := ver[i]
		alnum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if i == 0 {
			if !alnum && c != '^' && c != '~' && c != '=' && c != '<' && c != '>' && c != '*' {
				return false
			}
			continue
		}
		if !alnum && c != '.' && c != '-' && c != '_' && c != '+' && c != '^' && c != '~' && c != '=' && c != '<' && c != '>' && c != '*' {
			return false
		}
	}
	return true
}

// Node.js ----------------------------------------------------------------

func (e *Extension) nodeBinaryPath(args []Val) ([]Val, error) {
	p, err := exec.LookPath("node")
	if err != nil {
		return []Val{Err("Node.js is not installed: no node on the PATH")}, nil
	}
	return []Val{Ok(String(p))}, nil
}

// removeGuestNPMRC removes any .npmrc a WASM guest may have written into its
// WASI-writable work directory before npm is spawned.
func (e *Extension) removeGuestNPMRC() error {
	if e.work == "" {
		return nil
	}
	root, cleanup, err := e.openWorkRoot()
	if err != nil {
		return err
	}
	defer cleanup()
	if err := root.RemoveAll(".npmrc"); err != nil {
		return fmt.Errorf("removing guest .npmrc: %w", err)
	}
	return nil
}

// npmCommand builds an exec.Cmd for npm with distinct host-owned empty user
// and global npmrc files, host-owned HOME and cache outside e.work, scrubbed
// environment, and forceful cancel/wait settings.
func (e *Extension) npmCommand(ctx context.Context, npmBin string, paths hostSubprocessPaths, subcmd string, extraArgs ...string) *exec.Cmd {
	argv := make([]string, 0, 6+len(extraArgs))
	argv = append(argv,
		subcmd,
		"--userconfig="+paths.userNpmrc,
		"--globalconfig="+paths.globalNpmrc,
		"--ignore-scripts",
		"--no-audit",
		"--no-fund",
	)
	argv = append(argv, extraArgs...)
	cmd := exec.CommandContext(ctx, npmBin, argv...)
	cmd.Dir = e.work
	cmd.Env = sanitizedEnv(paths, true)
	configureKillCancel(cmd)
	return cmd
}

// npm runs npm in the work directory with a scrubbed environment, host-owned
// config/cache paths outside e.work, and bounded output capture, returning what
// it printed to stdout.
func (e *Extension) npm(subcmd string, extraArgs ...string) ([]byte, error) {
	npmBin, err := exec.LookPath("npm")
	if err != nil {
		return nil, errors.New("npm is not installed: no npm on the PATH")
	}
	if err := e.removeGuestNPMRC(); err != nil {
		return nil, err
	}
	paths, err := e.prepareHostPaths(true)
	if err != nil {
		return nil, err
	}
	ctx, cancel := withCallTimeout(e.context())
	defer cancel()
	cmd := e.npmCommand(ctx, npmBin, paths, subcmd, extraArgs...)
	budget := newOutputBudget(maxCommandOutput, cancel)
	stdout := &limitedBuffer{budget: budget}
	stderr := &limitedBuffer{budget: budget}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	err = safeexec.Run(cmd)
	if budget.exceeded.Load() {
		return nil, fmt.Errorf("npm %s: output exceeds %d bytes limit", subcmd, maxCommandOutput)
	}
	if err != nil {
		if msg := strings.TrimSpace(stderr.buf.String()); msg != "" {
			return nil, fmt.Errorf("npm %s: %v: %s", subcmd, err, msg)
		}
		return nil, fmt.Errorf("npm %s: %v", subcmd, err)
	}
	return stdout.buf.Bytes(), nil
}

func (e *Extension) npmLatestVersion(args []Val) ([]Val, error) {
	name := arg(args, 0).Str
	if !validNPMPackageName(name) {
		return []Val{Errf("invalid npm package name %q", name)}, nil
	}
	out, err := e.npm("view", "--json", "--", name, "version")
	if err != nil {
		return []Val{Err(err.Error())}, nil
	}
	var v string
	if err := json.Unmarshal(out, &v); err != nil || v == "" {
		return []Val{Errf("npm view %s: no version", name)}, nil
	}
	return []Val{Ok(String(v))}, nil
}

func (e *Extension) npmInstalledVersion(args []Val) ([]Val, error) {
	name := arg(args, 0).Str
	if !validNPMPackageName(name) {
		return []Val{Errf("invalid npm package name %q", name)}, nil
	}
	rel, err := e.relPath(filepath.Join("node_modules", filepath.FromSlash(name), "package.json"))
	if err != nil {
		return []Val{Err(err.Error())}, nil
	}
	root, cleanup, err := e.openWorkRoot()
	if err != nil {
		return []Val{Err(err.Error())}, nil
	}
	defer cleanup()
	f, err := root.Open(rel)
	if errors.Is(err, os.ErrNotExist) {
		return []Val{Ok(None())}, nil
	}
	if err != nil {
		return []Val{Err(err.Error())}, nil
	}
	b, err := io.ReadAll(io.LimitReader(f, maxPackageJSON+1))
	_ = f.Close()
	if err != nil {
		return []Val{Err(err.Error())}, nil
	}
	if int64(len(b)) > maxPackageJSON {
		return []Val{Errf("package.json exceeds %d bytes limit", maxPackageJSON)}, nil
	}
	var pkg struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(b, &pkg); err != nil || pkg.Version == "" {
		return []Val{Ok(None())}, nil
	}
	return []Val{Ok(Some(String(pkg.Version)))}, nil
}

func (e *Extension) npmInstall(args []Val) ([]Val, error) {
	if e.host == nil || !e.host.AllowInstall {
		return []Val{Err("npm-install-package is not permitted")}, nil
	}
	name, ver := arg(args, 0).Str, arg(args, 1).Str
	if !validNPMPackageName(name) {
		return []Val{Errf("invalid npm package name %q", name)}, nil
	}
	if !validNPMVersion(ver) {
		return []Val{Errf("invalid npm package version %q", ver)}, nil
	}
	spec := name + "@" + ver
	e.logger().Info("npm install", "package", spec)
	if _, err := e.npm("install", "--prefix", e.work, "--save-exact",
		"--fetch-retry-mintimeout", "2000", "--fetch-retry-maxtimeout", "5000", "--", spec); err != nil {
		return []Val{Err(err.Error())}, nil
	}
	return []Val{OkUnit()}, nil
}

// Processes --------------------------------------------------------------

func (e *Extension) runCommand(args []Val) ([]Val, error) {
	return e.runCommandLimit(args, maxCommandOutput)
}

func (e *Extension) runCommandLimit(args []Val, limit int64) ([]Val, error) {
	c := arg(args, 0)
	name, _ := field(c, "command")
	argv, _ := field(c, "args")
	env, _ := field(c, "env")
	if e.host == nil || !e.host.AllowExec {
		return []Val{Errf("the extension may not run %s: process execution is disabled", name.Str)}, nil
	}
	cmdArgs := strs(argv)
	if !e.Manifest.AllowsExec(name.Str, cmdArgs) {
		return []Val{Errf("the extension may not run %s: its manifest does not ask to", name.Str)}, nil
	}
	paths, err := e.prepareHostPaths(false)
	if err != nil {
		return []Val{Err(err.Error())}, nil
	}
	ctx, cancel := withCallTimeout(e.context())
	defer cancel()
	cmd := exec.CommandContext(ctx, name.Str, cmdArgs...)
	cmd.Dir = e.work
	cmd.Env = sanitizedEnv(paths, false)
	configureKillCancel(cmd)
	for _, kv := range pairsOf(env) {
		if !allowedGuestEnv(kv[0], kv[1]) {
			continue
		}
		cmd.Env = setEnvVar(cmd.Env, kv[0], kv[1])
	}
	budget := newOutputBudget(limit, cancel)
	stdout := &limitedBuffer{budget: budget}
	stderr := &limitedBuffer{budget: budget}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	err = safeexec.Run(cmd)
	if stdout.over.Load() {
		return []Val{Errf("command stdout exceeds %d bytes limit", limit)}, nil
	}
	if stderr.over.Load() {
		return []Val{Errf("command stderr exceeds %d bytes limit", limit)}, nil
	}
	status := None()
	var exit *exec.ExitError
	switch {
	case err == nil:
		status = Some(S32(0))
	case errors.As(err, &exit):
		if code := exit.ExitCode(); code >= 0 {
			status = Some(S32(int32(code)))
		}
	default:
		return []Val{Err(err.Error())}, nil
	}
	return []Val{Ok(Record(
		Field{"status", status},
		Field{"stdout", Bytes(stdout.buf.Bytes())},
		Field{"stderr", Bytes(stderr.buf.Bytes())},
	))}, nil
}

// HTTP -------------------------------------------------------------------

// maxFetch caps an HTTP response read whole for the guest. Because
// wasmtime.ComponentVal expands each byte of a list<u8> into a ~112 B Go
// struct, 1 MiB bounds peak Go heap amplification to ~112 MiB (down from
// ~7.17 GiB at 64 MiB) while comfortably fitting API JSON payloads; binary
// downloads use download-file, which streams directly to disk.
const maxFetch = 1 << 20

func (e *Extension) fetch(args []Val) ([]Val, error) {
	return e.fetchLimit(args, maxFetch)
}

func (e *Extension) fetchLimit(args []Val, limit int64) ([]Val, error) {
	req := arg(args, 0)
	method, _ := field(req, "method")
	rawURL, _ := field(req, "url")
	headers, _ := field(req, "headers")
	body, _ := field(req, "body")
	policy, _ := field(req, "redirect-policy")

	var rb io.Reader
	if body.Payload != nil {
		rb = bytes.NewReader(byteSlice(*body.Payload))
	}
	r, err := http.NewRequestWithContext(e.context(), strings.ToUpper(method.Str), rawURL.Str, rb)
	if err != nil {
		return []Val{Err(err.Error())}, nil
	}
	if err := checkExternalURL(r.URL); err != nil {
		return []Val{Err(err.Error())}, nil
	}
	for _, kv := range pairsOf(headers) {
		r.Header.Add(kv[0], kv[1])
	}
	base := e.client()
	client := base
	switch policy.Str {
	case "no-follow":
		client = &http.Client{
			Transport:     base.Transport,
			Timeout:       base.Timeout,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
	case "follow-limit":
		redirLimit := 0
		if policy.Payload != nil {
			redirLimit = int(policy.Payload.Int)
		}
		client = &http.Client{
			Transport: base.Transport,
			Timeout:   base.Timeout,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if err := checkExternalURL(req.URL); err != nil {
					return err
				}
				if len(via) > redirLimit {
					return fmt.Errorf("more than %d redirects", redirLimit)
				}
				return nil
			},
		}
	}
	resp, err := client.Do(r)
	if err != nil {
		return []Val{Err(err.Error())}, nil
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return []Val{Err(err.Error())}, nil
	}
	if int64(len(b)) > limit {
		return []Val{Errf("response exceeds %d bytes limit", limit)}, nil
	}
	var hs [][2]string
	for k, vs := range resp.Header {
		for _, v := range vs {
			hs = append(hs, [2]string{strings.ToLower(k), v})
		}
	}
	return []Val{Ok(Record(Field{"headers", Pairs(hs)}, Field{"body", Bytes(b)}))}, nil
}
