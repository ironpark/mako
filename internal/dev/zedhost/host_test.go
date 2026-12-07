package zedhost

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	wasmtime "github.com/ironpark/wasmtime-pure-go"

	"github.com/ironpark/mako/internal/dev/zed"
)

func TestAPIVersion(t *testing.T) {
	for _, tc := range []struct {
		manifest string
		wasm     []byte
		want     string
		ok       bool
	}{
		{"0.7.0", nil, "0.7.0", true},
		{"0.1.0", nil, "0.1.0", false},
		{"0.9.0", nil, "0.9.0", false},
		{"", append([]byte("junk"), append(apiSection, 0, 0, 0, 6, 0, 1)...), "0.6.1", true},
		{"", nil, "", false},
	} {
		v, err := parseAPIVersion(tc.manifest, tc.wasm)
		if (err == nil) != tc.ok || tc.want != "" && v.String() != tc.want {
			t.Errorf("parseAPIVersion(%q) = %v, %v; want %s, ok %v", tc.manifest, v, err, tc.want, tc.ok)
		}
	}
}

func TestPath(t *testing.T) {
	e := &Extension{work: "/w/ext"}
	for p, ok := range map[string]bool{
		"bin/server":       true,
		".":                true,
		"/w/ext/bin":       true,
		"../other":         false,
		"/etc/passwd":      false,
		"a/../../../x":     false,
		"node_modules/a/b": true,
	} {
		if _, err := e.path(p); (err == nil) != ok {
			t.Errorf("path(%q): err %v, want ok %v", p, err, ok)
		}
	}
}

// TestContextServer runs the extensions installed under
// $MAKO_ZED_EXTENSIONS that have context servers, as Zed's store hands
// them out, asking each for its configuration and its command.
func TestContextServer(t *testing.T) {
	dir := os.Getenv("MAKO_ZED_EXTENSIONS")
	if dir == "" {
		t.Skip("MAKO_ZED_EXTENSIONS names no directory of extensions")
	}
	exts, err := (&zed.Store{Dir: dir}).Installed()
	if err != nil {
		t.Fatal(err)
	}
	h := &Host{WorkDir: t.TempDir(), AllowInstall: true, Settings: func(category, key string) (string, error) {
		if category == "context_servers" {
			return `{"settings":{"github_personal_access_token":"x","brave_api_key":"x","database_url":"postgres://localhost/x"}}`, nil
		}
		return "", nil
	}}
	ran := 0
	for _, ext := range exts {
		if len(ext.ContextServers) == 0 {
			continue
		}
		ran++
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		start := time.Now()
		e, err := h.Load(ctx, ext)
		if err != nil {
			cancel()
			t.Errorf("%s: %v", ext.ID, err)
			continue
		}
		t.Logf("%s: loaded in %v", ext.ID, time.Since(start))
		for _, id := range ext.ContextServerIDs() {
			cfg, err := e.ContextServerConfiguration(ctx, id)
			if err != nil {
				t.Errorf("%s: configuration: %v", id, err)
			} else if cfg != nil {
				t.Logf("%s: default settings %s; instructions %.80q", id, strings.TrimSpace(cfg.DefaultSettings), cfg.InstallationInstructions)
			}
			cmd, err := e.ContextServerCommand(ctx, id)
			if err != nil {
				t.Errorf("%s: command: %v", id, err)
				continue
			}
			t.Logf("%s: %s %q env %q", id, cmd.Command, cmd.Args, cmd.Env)
		}
		e.Close()
		cancel()
	}
	if ran == 0 {
		t.Skip("no extension with a context server")
	}
}

// Compiled code is kept where the guest, which can write its work
// directory, cannot plant any.
func TestCompiledCodeIsOutOfTheGuestsReach(t *testing.T) {
	h := &Host{WorkDir: t.TempDir()}
	dir, err := h.compiledDir("ext")
	if err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		t.Fatalf("%s not made: %v", dir, err)
	}
	if rel, err := filepath.Rel(h.WorkDir, dir); err == nil && filepath.IsLocal(rel) {
		t.Fatalf("%s is inside the work directories %s", dir, h.WorkDir)
	}
}

// Compiled code comes back only exactly as it was written: one cut short,
// or written over in the middle, as by another process compiling the same
// extension, is not handed to wasmtime, which would run it and crash.
func TestCompiledCodeComesBackWholeOrNotAtAll(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.cwasm")
	code := bytes.Repeat([]byte("machine code "), 1000)
	if err := writeCompiled(path, code); err != nil {
		t.Fatal(err)
	}
	if got, ok := readCompiled(path); !ok || !bytes.Equal(got, code) {
		t.Fatal("what was written does not come back")
	}
	data, _ := os.ReadFile(path)
	for name, bad := range map[string][]byte{
		"cut short": data[:len(data)/2],
		"zeroed":    append(append(append([]byte(nil), data[:100]...), make([]byte, 100)...), data[200:]...),
		"empty":     nil,
	} {
		os.WriteFile(path, bad, 0o644)
		if _, ok := readCompiled(path); ok {
			t.Errorf("%s: read back", name)
		}
	}
	if matches, _ := filepath.Glob(filepath.Join(filepath.Dir(path), ".compiling-*")); len(matches) != 0 {
		t.Errorf("left behind %v", matches)
	}
}

func TestExtensionSymlinkEscapeBlocked(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink test requires unix permissions/symlinks")
	}
	base := t.TempDir()
	work := filepath.Join(base, "work")
	outside := filepath.Join(base, "outside")
	if err := os.MkdirAll(filepath.Join(work, "node_modules"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	secretPkg := filepath.Join(outside, "package.json")
	if err := os.WriteFile(secretPkg, []byte(`{"version":"9.9.9"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	targetFile := filepath.Join(outside, "tool")
	if err := os.WriteFile(targetFile, []byte("#!/bin/sh\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(work, "escape")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(work, "node_modules", "evilpkg")); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("pwned"))
	}))
	defer srv.Close()

	e := &Extension{
		work:       work,
		httpClient: newSSRFClient(5*time.Second, strings.TrimPrefix(srv.URL, "http://")),
	}
	res, err := e.makeFileExecutable([]Val{String("escape/tool")})
	if err != nil || len(res) != 1 || res[0].Ok {
		t.Fatalf("makeFileExecutable through symlink unexpectedly succeeded: %+v, %v", res, err)
	}
	fi, err := os.Stat(targetFile)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm()&0o111 != 0 {
		t.Fatal("symlink escape modified permissions outside work dir")
	}

	res, err = e.npmInstalledVersion([]Val{String("evilpkg")})
	if err != nil || len(res) != 1 || res[0].Ok {
		t.Fatalf("npmInstalledVersion through symlink unexpectedly succeeded: %+v, %v", res, err)
	}

	res, err = e.downloadFile([]Val{String(srv.URL + "/x"), String("escape/out"), String("uncompressed")})
	if err != nil || len(res) != 1 || res[0].Ok {
		t.Fatalf("downloadFile through symlink unexpectedly succeeded: %+v, %v", res, err)
	}
	if _, statErr := os.Stat(filepath.Join(outside, "out")); !os.IsNotExist(statErr) {
		t.Fatalf("downloadFile escaped through symlink: %v", statErr)
	}
}

func TestSSRFBlockedAndFetchTruncation(t *testing.T) {
	forbidden := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("secret-metadata"))
	}))
	defer forbidden.Close()

	allowed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			_, _ = w.Write([]byte("ok"))
		case "/redir":
			http.Redirect(w, r, forbidden.URL+"/meta", http.StatusFound)
		case "/big":
			_, _ = w.Write([]byte(strings.Repeat("a", 128)))
		}
	}))
	defer allowed.Close()

	// Allow ONLY `allowed` server; `forbidden` (loopback) and metadata IP must be blocked!
	e := &Extension{
		work:       t.TempDir(),
		httpClient: newSSRFClient(5*time.Second, strings.TrimPrefix(allowed.URL, "http://")),
	}
	reqVal := func(u string) Val {
		return Record(
			Field{"method", String("GET")},
			Field{"url", String(u)},
			Field{"headers", List()},
			Field{"body", None()},
			Field{"redirect-policy", Enum("no-follow")},
		)
	}
	reqFollow := func(u string) Val {
		return Record(
			Field{"method", String("GET")},
			Field{"url", String(u)},
			Field{"headers", List()},
			Field{"body", None()},
			Field{"redirect-policy", Enum("follow-all")},
		)
	}

	// Allowed server succeeds.
	res, err := e.fetch([]Val{reqVal(allowed.URL + "/ok")})
	if err != nil || len(res) != 1 || !res[0].Ok {
		t.Fatalf("allowed fetch failed: %+v, %v", res, err)
	}
	// Direct loopback to un-allowlisted server is blocked.
	res, err = e.fetch([]Val{reqVal(forbidden.URL + "/meta")})
	if err != nil || len(res) != 1 || res[0].Ok {
		t.Fatalf("forbidden loopback fetch unexpectedly succeeded: %+v, %v", res, err)
	}
	// 302 redirect from allowlisted server to un-allowlisted loopback is blocked.
	res, err = e.fetch([]Val{reqFollow(allowed.URL + "/redir")})
	if err != nil || len(res) != 1 || res[0].Ok {
		t.Fatalf("SSRF 302 redirect unexpectedly succeeded: %+v, %v", res, err)
	}
	// Non-http(s) scheme is rejected.
	res, err = e.fetch([]Val{reqVal("file:///etc/passwd")})
	if err != nil || len(res) != 1 || res[0].Ok {
		t.Fatalf("file:// fetch unexpectedly succeeded: %+v, %v", res, err)
	}
	// Default sharedAPIClient blocks 127.0.0.1 and 169.254.169.254.
	eDefault := &Extension{work: t.TempDir()}
	for _, u := range []string{forbidden.URL + "/meta", "http://[::1]:1/x", "http://169.254.169.254/latest/meta-data/"} {
		res, err = eDefault.fetch([]Val{reqVal(u)})
		if err != nil || len(res) != 1 || res[0].Ok {
			t.Fatalf("default SSRF client did not block %s: %+v, %v", u, res, err)
		}
	}
	// Truncation beyond limit returns explicit error instead of silent truncation.
	res, err = e.fetchLimit([]Val{reqVal(allowed.URL + "/big")}, 64)
	if err != nil || len(res) != 1 || res[0].Ok || !strings.Contains(res[0].Payload.Str, "exceeds") {
		t.Fatalf("expected explicit truncation error, got %+v, %v", res, err)
	}
}

func TestNpmInstallGatingValidationAndSanitizedEnv(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake npm requires unix")
	}
	binDir := t.TempDir()
	work := t.TempDir()
	argsLog := filepath.Join(binDir, "args.txt")
	envLog := filepath.Join(binDir, "env.txt")
	fakeNpm := filepath.Join(binDir, "npm")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"" + argsLog + "\"\nenv > \"" + envLog + "\"\nprintf '\"1.2.3\"'\n"
	if err := os.WriteFile(fakeNpm, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("MAKO_TOKEN", "super-secret-mako-token")
	t.Setenv("SSH_AUTH_SOCK", "/tmp/secret-ssh-agent.sock")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "aws-secret-key")
	t.Setenv("GITHUB_TOKEN", "ghp_secret_token")

	// Default Host (AllowInstall: false) and nil Host must fail closed without spawning npm.
	for name, ext := range map[string]*Extension{
		"nil host":     {work: work},
		"allow=false":  {work: work, host: &Host{WorkDir: work}},
		"explicit-off": {work: work, host: &Host{WorkDir: work, AllowInstall: false}},
	} {
		res, err := ext.npmInstall([]Val{String("@modelcontextprotocol/server-postgres"), String("1.0.0")})
		if err != nil || len(res) != 1 || res[0].Ok {
			t.Fatalf("%s: npmInstall unexpectedly succeeded: %+v, %v", name, res, err)
		}
		if _, statErr := os.Stat(argsLog); !os.IsNotExist(statErr) {
			t.Fatalf("%s: npm was executed despite AllowInstall=false", name)
		}
	}

	e := &Extension{work: work, host: &Host{WorkDir: work, AllowInstall: true}}

	// Reject malicious package names (flags, URLs, git specs, file specs, path traversal, github shorthand).
	badNames := []string{
		"",
		"-malicious-flag",
		"--registry=https://evil.example",
		"https://evil.example/pkg.tgz",
		"http://evil.example/pkg.tgz",
		"file:../evil",
		"git+https://github.com/attacker/repo.git",
		"github:attacker/repo",
		"attacker/repo",
		"@scope/a/b",
		"@scope/",
		"@/pkg",
		"../escape",
		"@scope/../escape",
		"foo..bar",
		".hidden",
		"_private",
		"pkg with space",
		"pkg\nnewline",
		`pkg\evil`,
		"pkg@1.0.0",
	}
	for _, bad := range badNames {
		if res, err := e.npmInstall([]Val{String(bad), String("1.0.0")}); err != nil || len(res) != 1 || res[0].Ok {
			t.Errorf("npmInstall accepted invalid package name %q: %+v, %v", bad, res, err)
		}
		if res, err := e.npmLatestVersion([]Val{String(bad)}); err != nil || len(res) != 1 || res[0].Ok {
			t.Errorf("npmLatestVersion accepted invalid package name %q: %+v, %v", bad, res, err)
		}
		if res, err := e.npmInstalledVersion([]Val{String(bad)}); err != nil || len(res) != 1 || res[0].Ok {
			t.Errorf("npmInstalledVersion accepted invalid package name %q: %+v, %v", bad, res, err)
		}
	}
	if _, statErr := os.Stat(argsLog); !os.IsNotExist(statErr) {
		t.Fatal("npm was invoked for rejected package name")
	}

	// Reject malicious versions.
	badVersions := []string{
		"",
		"-1.0.0",
		"--ignore-scripts=false",
		"1.0.0@evil",
		"https://evil.example/p.tgz",
		"file:../evil",
		"git+https://evil.example/r.git",
		"../evil",
		"1.0.0 --registry=evil",
		"1.0.0\n",
		`1.0.0\evil`,
		".1.0.0",
	}
	for _, bad := range badVersions {
		if res, err := e.npmInstall([]Val{String("safe-pkg"), String(bad)}); err != nil || len(res) != 1 || res[0].Ok {
			t.Errorf("npmInstall accepted invalid version %q: %+v, %v", bad, res, err)
		}
	}
	if _, statErr := os.Stat(argsLog); !os.IsNotExist(statErr) {
		t.Fatal("npm was invoked for rejected version")
	}

	// Valid scoped package succeeds with --ignore-scripts, --no-audit, --no-fund, --, and scrubbed env.
	res, err := e.npmInstall([]Val{String("@modelcontextprotocol/server-postgres"), String("0.6.2-beta.1")})
	if err != nil || len(res) != 1 || !res[0].Ok {
		t.Fatalf("valid npmInstall failed: %+v, %v", res, err)
	}
	gotInstall, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatal(err)
	}
	argsStr := string(gotInstall)
	for _, want := range []string{"\n--ignore-scripts\n", "\n--no-audit\n", "\n--no-fund\n", "\n--\n@modelcontextprotocol/server-postgres@0.6.2-beta.1\n"} {
		if !strings.Contains(argsStr, want) {
			t.Fatalf("npmInstall args missing %q:\n%s", want, argsStr)
		}
	}
	gotEnvBytes, err := os.ReadFile(envLog)
	if err != nil {
		t.Fatal(err)
	}
	gotEnv := string(gotEnvBytes)
	for _, secret := range []string{"MAKO_TOKEN", "SSH_AUTH_SOCK", "AWS_SECRET_ACCESS_KEY", "GITHUB_TOKEN", "super-secret-mako-token"} {
		if strings.Contains(gotEnv, secret) {
			t.Fatalf("npm inherited ambient secret %q:\n%s", secret, gotEnv)
		}
	}
	if !strings.Contains(gotEnv, "HOME="+filepath.Join(work, ".home")) {
		t.Fatalf("npm HOME not isolated inside work dir:\n%s", gotEnv)
	}
	if !strings.Contains(gotEnv, "npm_config_cache="+filepath.Join(work, ".npm-cache")) {
		t.Fatalf("npm_config_cache not isolated inside work dir:\n%s", gotEnv)
	}
	if !strings.Contains(gotEnv, "npm_config_ignore_scripts=true") {
		t.Fatalf("npm_config_ignore_scripts not set:\n%s", gotEnv)
	}
	nullDev := nullDevice()
	for _, wantFlag := range []string{"\n--userconfig=" + nullDev + "\n", "\n--globalconfig=" + nullDev + "\n"} {
		if !strings.Contains(argsStr, wantFlag) {
			t.Fatalf("npmInstall args missing %q:\n%s", wantFlag, argsStr)
		}
	}
	for _, wantEnv := range []string{
		"npm_config_userconfig=" + nullDev,
		"npm_config_globalconfig=" + nullDev,
		"npm_config_git=false",
	} {
		if !strings.Contains(gotEnv, wantEnv) {
			t.Fatalf("npm env missing %q:\n%s", wantEnv, gotEnv)
		}
	}

	// Valid npmLatestVersion passes "--".
	res, err = e.npmLatestVersion([]Val{String("mcp-server-brave-search")})
	if err != nil || len(res) != 1 || !res[0].Ok || res[0].Payload.Str != "1.2.3" {
		t.Fatalf("npmLatestVersion: %+v, %v", res, err)
	}
	gotView, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(gotView), "view\n--json\n--\nmcp-server-brave-search\nversion\n") {
		t.Fatalf("npmLatestVersion missing '--' before pkg:\n%s", string(gotView))
	}

	// Oversized package.json in node_modules is rejected instead of unboundedly read.
	pkgDir := filepath.Join(work, "node_modules", "huge-pkg")
	if err := os.MkdirAll(pkgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkgDir, "package.json"), bytes.Repeat([]byte(" "), maxPackageJSON+1), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err = e.npmInstalledVersion([]Val{String("huge-pkg")})
	if err != nil || len(res) != 1 || res[0].Ok || !strings.Contains(res[0].Payload.Str, "exceeds") {
		t.Fatalf("expected error for oversized package.json, got %+v, %v", res, err)
	}
}

func TestFetchMaxCapEnforced(t *testing.T) {
	if maxFetch != 1<<20 {
		t.Fatalf("maxFetch = %d, want %d (1 MiB)", maxFetch, 1<<20)
	}
	overPayload := bytes.Repeat([]byte("a"), maxFetch+1)
	okPayload := bytes.Repeat([]byte("b"), 4096)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/over" {
			_, _ = w.Write(overPayload)
			return
		}
		_, _ = w.Write(okPayload)
	}))
	defer srv.Close()

	e := &Extension{
		work:       t.TempDir(),
		httpClient: newSSRFClient(10*time.Second, strings.TrimPrefix(srv.URL, "http://")),
	}
	reqVal := func(path string) Val {
		return Record(
			Field{"method", String("GET")},
			Field{"url", String(srv.URL + path)},
			Field{"headers", List()},
			Field{"body", None()},
			Field{"redirect-policy", Enum("no-follow")},
		)
	}

	res, err := e.fetch([]Val{reqVal("/over")})
	if err != nil || len(res) != 1 || res[0].Ok || !strings.Contains(res[0].Payload.Str, "exceeds") {
		t.Fatalf("expected error for >maxFetch response, got %+v, %v", res, err)
	}

	res, err = e.fetch([]Val{reqVal("/ok")})
	if err != nil || len(res) != 1 || !res[0].Ok {
		t.Fatalf("expected ok response within cap, got %+v, %v", res, err)
	}
	bodyVal, ok := field(*res[0].Payload, "body")
	if !ok || !bytes.Equal(byteSlice(bodyVal), okPayload) {
		t.Fatalf("fetched body mismatch: len=%d", len(bodyVal.Elems))
	}
}

func TestRunCommandGatingSanitizedEnvAndOutputCap(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script test requires unix")
	}
	work := t.TempDir()
	t.Setenv("MAKO_TOKEN", "mako-secret-val")
	t.Setenv("SSH_AUTH_SOCK", "/tmp/ssh-secret.sock")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "aws-secret-val")
	t.Setenv("GITHUB_TOKEN", "gh-secret-val")

	wildcardManifest := zed.Manifest{
		ID: "test-ext",
		Capabilities: []zed.Capability{
			{Kind: "process:exec", Command: "*", Args: []string{"**"}},
		},
	}
	cmdArg := func(prog string, args []string, env [][2]string) Val {
		av := make([]Val, len(args))
		for i, a := range args {
			av[i] = String(a)
		}
		return Record(
			Field{"command", String(prog)},
			Field{"args", List(av...)},
			Field{"env", Pairs(env)},
		)
	}

	// 1. Fails closed when Host.AllowExec == false (even if manifest has process:exec *).
	for name, ext := range map[string]*Extension{
		"nil host":    {work: work, Manifest: wildcardManifest},
		"allow=false": {work: work, Manifest: wildcardManifest, host: &Host{WorkDir: work}},
	} {
		res, err := ext.runCommand([]Val{cmdArg("/bin/sh", []string{"-c", "echo pwned"}, nil)})
		if err != nil || len(res) != 1 || res[0].Ok {
			t.Fatalf("%s: runCommand succeeded with AllowExec=false: %+v, %v", name, res, err)
		}
	}

	// 2. Fails closed when Host.AllowExec == true but manifest does NOT allow the command.
	eNoCap := &Extension{
		work:     work,
		Manifest: zed.Manifest{ID: "no-cap"},
		host:     &Host{WorkDir: work, AllowExec: true},
	}
	res, err := eNoCap.runCommand([]Val{cmdArg("/bin/sh", []string{"-c", "echo pwned"}, nil)})
	if err != nil || len(res) != 1 || res[0].Ok {
		t.Fatalf("runCommand succeeded without manifest capability: %+v, %v", res, err)
	}

	// 3. Succeeds when BOTH Host.AllowExec == true AND manifest allows it, with scrubbed env.
	eAllow := &Extension{
		work:     work,
		Manifest: wildcardManifest,
		host:     &Host{WorkDir: work, AllowExec: true},
	}
	res, err = eAllow.runCommand([]Val{cmdArg("/bin/sh", []string{"-c", "env"}, [][2]string{
		{"SAFE_GUEST_VAR", "hello"},
		{"LD_PRELOAD", "/tmp/evil.so"},
		{"DYLD_INSERT_LIBRARIES", "/tmp/evil.dylib"},
		{"NODE_OPTIONS", "--require=/tmp/evil.js"},
	})})
	if err != nil || len(res) != 1 || !res[0].Ok {
		t.Fatalf("allowed runCommand failed: %+v, %v", res, err)
	}
	stdoutVal, _ := field(*res[0].Payload, "stdout")
	gotEnv := string(byteSlice(stdoutVal))
	for _, forbidden := range []string{
		"MAKO_TOKEN", "SSH_AUTH_SOCK", "AWS_SECRET_ACCESS_KEY", "GITHUB_TOKEN",
		"LD_PRELOAD", "DYLD_INSERT_LIBRARIES", "NODE_OPTIONS",
	} {
		if strings.Contains(gotEnv, forbidden) {
			t.Fatalf("runCommand leaked/permitted forbidden env %q:\n%s", forbidden, gotEnv)
		}
	}
	if !strings.Contains(gotEnv, "SAFE_GUEST_VAR=hello") {
		t.Fatalf("runCommand missing safe guest env:\n%s", gotEnv)
	}
	if !strings.Contains(gotEnv, "HOME="+filepath.Join(work, ".home")) {
		t.Fatalf("runCommand HOME not isolated inside work dir:\n%s", gotEnv)
	}

	// 4. Rejects oversized stdout promptly without hanging on pipe backpressure.
	start := time.Now()
	res, err = eAllow.runCommandLimit([]Val{cmdArg("/bin/sh", []string{"-c", "dd if=/dev/zero bs=4096 count=256 2>/dev/null"}, nil)}, 1024)
	if err != nil || len(res) != 1 || res[0].Ok || !strings.Contains(res[0].Payload.Str, "stdout exceeds") {
		t.Fatalf("expected stdout limit error, got %+v, %v", res, err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("oversized stdout took too long to abort: %v", elapsed)
	}

	// 5. Rejects oversized stderr promptly.
	res, err = eAllow.runCommandLimit([]Val{cmdArg("/bin/sh", []string{"-c", "dd if=/dev/zero bs=4096 count=256 >&2 2>/dev/null || dd if=/dev/zero bs=1024 count=4 1>&2"}, nil)}, 1024)
	if err != nil || len(res) != 1 || res[0].Ok || !strings.Contains(res[0].Payload.Str, "stderr exceeds") {
		t.Fatalf("expected stderr limit error, got %+v, %v", res, err)
	}

	// 6. Rejects combined stdout+stderr exceeding cap.
	res, err = eAllow.runCommandLimit([]Val{cmdArg("/bin/sh", []string{"-c", "head -c 700 /dev/zero; head -c 700 /dev/zero >&2"}, nil)}, 1024)
	if err != nil || len(res) != 1 || res[0].Ok || !strings.Contains(res[0].Payload.Str, "exceeds") {
		t.Fatalf("expected combined output limit error, got %+v, %v", res, err)
	}

	// 7. Preserves non-zero exit code when output is within cap.
	res, err = eAllow.runCommandLimit([]Val{cmdArg("/bin/sh", []string{"-c", "echo fail >&2; exit 7"}, nil)}, maxCommandOutput)
	if err != nil || len(res) != 1 || !res[0].Ok {
		t.Fatalf("non-zero exit runCommand failed unexpectedly: %+v, %v", res, err)
	}
	statusVal, _ := field(*res[0].Payload, "status")
	if statusVal.Payload == nil || statusVal.Payload.Int != 7 {
		t.Fatalf("expected exit status 7, got %+v", statusVal)
	}

	// 8. limitedBuffer never buffers past its configured limit.
	canceled := false
	budget := newOutputBudget(64, func() { canceled = true })
	lb := &limitedBuffer{budget: budget}
	if _, err := lb.Write(make([]byte, 40)); err != nil {
		t.Fatalf("first write failed: %v", err)
	}
	if _, err := lb.Write(make([]byte, 40)); err == nil || !canceled || lb.buf.Len() > 64 {
		t.Fatalf("expected overflow abort without growing buffer: err=%v canceled=%v len=%d", err, canceled, lb.buf.Len())
	}
}

func TestWasmEpochInterruptionAndResourceLimits(t *testing.T) {
	if err := wasmtime.LoadError(); err != nil {
		t.Fatalf("wasmtime unavailable: %v", err)
	}

	writeTestExt := func(t *testing.T, id, wat string) zed.Extension {
		t.Helper()
		wasmBin, err := wasmtime.Wat2Wasm(wat)
		if err != nil {
			t.Fatalf("Wat2Wasm(%s): %v", id, err)
		}
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "extension.wasm"), wasmBin, 0o644); err != nil {
			t.Fatal(err)
		}
		ext := zed.Extension{
			Dir: dir,
			Manifest: zed.Manifest{
				ID:      id,
				Name:    id,
				Version: "1.0.0",
			},
		}
		ext.Lib.Version = "0.7.0"
		return ext
	}

	t.Run("infinite loop in init-extension traps on ctx timeout", func(t *testing.T) {
		ext := writeTestExt(t, "inf-init", `
(component
  (core module $m
    (func (export "init-extension")
      (loop $l (br $l))))
  (core instance $i (instantiate $m))
  (func (export "init-extension") (canon lift (core func $i "init-extension"))))`)
		h := &Host{WorkDir: t.TempDir()}
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		start := time.Now()
		e, err := h.Load(ctx, ext)
		elapsed := time.Since(start)
		if e != nil {
			e.Close()
		}
		if err == nil {
			t.Fatal("infinite-loop guest unexpectedly succeeded")
		}
		if elapsed > 3*time.Second {
			t.Fatalf("infinite-loop guest took too long to interrupt: %v (err=%v)", elapsed, err)
		}
	})

	t.Run("infinite loop in export call traps on ctx timeout", func(t *testing.T) {
		ext := writeTestExt(t, "inf-call", `
(component
  (core module $m
    (func (export "init-extension"))
    (func (export "spin")
      (loop $l (br $l))))
  (core instance $i (instantiate $m))
  (func (export "init-extension") (canon lift (core func $i "init-extension")))
  (func (export "spin") (canon lift (core func $i "spin"))))`)
		h := &Host{WorkDir: t.TempDir()}
		e, err := h.Load(context.Background(), ext)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		defer e.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		start := time.Now()
		_, err = e.call(ctx, "spin", 0)
		elapsed := time.Since(start)
		if err == nil {
			t.Fatal("spin call unexpectedly succeeded")
		}
		if elapsed > 3*time.Second {
			t.Fatalf("spin call took too long to interrupt: %v (err=%v)", elapsed, err)
		}
	})

	t.Run("memory exceeding store limiter fails instantiation", func(t *testing.T) {
		// 1100 pages * 64 KiB = ~70.4 MiB > maxWasmMemory (64 MiB).
		ext := writeTestExt(t, "oom-mem", `
(component
  (core module $m
    (memory 1100)
    (func (export "init-extension")))
  (core instance $i (instantiate $m))
  (func (export "init-extension") (canon lift (core func $i "init-extension"))))`)
		h := &Host{WorkDir: t.TempDir()}
		e, err := h.Load(context.Background(), ext)
		if e != nil {
			e.Close()
		}
		if err == nil {
			t.Fatal("guest declaring >64 MiB memory unexpectedly instantiated")
		}
	})

	t.Run("unbounded recursion traps on max wasm stack", func(t *testing.T) {
		ext := writeTestExt(t, "stack-overflow", `
(component
  (core module $m
    (func $rec (export "init-extension")
      (call $rec)))
  (core instance $i (instantiate $m))
  (func (export "init-extension") (canon lift (core func $i "init-extension"))))`)
		h := &Host{WorkDir: t.TempDir()}
		e, err := h.Load(context.Background(), ext)
		if e != nil {
			e.Close()
		}
		if err == nil {
			t.Fatal("unbounded recursion guest unexpectedly succeeded")
		}
	})
}

func FuzzValidNPMPackageName(f *testing.F) {
	for _, seed := range []string{
		"lodash",
		"@modelcontextprotocol/server-postgres",
		"-flag",
		"file:../evil",
		"https://evil.example/pkg.tgz",
		"git+https://github.com/a/b.git",
		"user/repo",
		"../escape",
		"@scope/../escape",
		".hidden",
		"pkg@1.0.0",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, name string) {
		if !validNPMPackageName(name) {
			return
		}
		if len(name) == 0 || len(name) > 214 {
			t.Fatalf("invalid length accepted: %q", name)
		}
		if strings.Contains(name, "..") || strings.ContainsAny(name, " \t\r\n:\\") {
			t.Fatalf("unsafe characters accepted: %q", name)
		}
		if strings.HasPrefix(name, "-") || strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") || strings.HasPrefix(name, "/") {
			t.Fatalf("unsafe prefix accepted: %q", name)
		}
		slashes := strings.Count(name, "/")
		if strings.HasPrefix(name, "@") {
			if slashes != 1 {
				t.Fatalf("scoped package must have exactly 1 slash: %q", name)
			}
		} else if slashes != 0 {
			t.Fatalf("unscoped package must have 0 slashes: %q", name)
		}
	})
}

func FuzzValidNPMVersion(f *testing.F) {
	for _, seed := range []string{
		"1.2.3",
		"0.6.2-beta.1+build.4",
		"latest",
		"^1.2.3",
		"-flag",
		"1.0.0@evil",
		"https://evil/a.tgz",
		"../evil",
		"1.0.0 --registry=x",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, ver string) {
		if !validNPMVersion(ver) {
			return
		}
		if len(ver) == 0 || len(ver) > 128 {
			t.Fatalf("invalid length accepted: %q", ver)
		}
		if strings.HasPrefix(ver, "-") || strings.Contains(ver, "..") || strings.ContainsAny(ver, "@:/\\ \t\r\n") {
			t.Fatalf("unsafe version accepted: %q", ver)
		}
	})
}

func TestAllowedGuestEnv(t *testing.T) {
	blockedKeys := []string{
		// Prefixes (various cases)
		"LD_PRELOAD", "ld_library_path", "LD_AUDIT",
		"DYLD_INSERT_LIBRARIES", "dyld_framework_path",
		"GIT_CONFIG_COUNT", "GIT_SSH_COMMAND", "git_exec_path", "GIT_EXTERNAL_DIFF",
		"npm_config_script_shell", "NPM_CONFIG_GIT", "Npm_Config_Registry",
		"PYTHONPATH", "PYTHONSTARTUP", "pythonhome",
		"PERL5OPT", "PERL5LIB", "perlopt",
		"RUBYOPT", "rubylib",
		"CARGO_BUILD_RUSTC", "CARGO_HOME", "cargo_target_dir",
		"LUA_INIT", "LUA_INIT_5_4", "lua_path",
		"MAKO_TOKEN", "mako_config",
		"AGENT_MAKO_PLUGINS", "agent_mako_socket",
		"SSH_AUTH_SOCK", "SSH_ASKPASS", "ssh_config",
		"SSL_CERT_FILE", "SSL_CERT_DIR", "ssl_cert_file",
		// Exact keys (various cases)
		"NODE_OPTIONS", "node_options", "NODE_PATH", "NODE_EXTRA_CA_CERTS",
		"JAVA_TOOL_OPTIONS", "_JAVA_OPTIONS", "JDK_JAVA_OPTIONS", "CLASSPATH",
		"DOTNET_STARTUP_HOOKS", "GCONV_PATH",
		"BASH_ENV", "ENV", "ZDOTDIR", "SHELLOPTS", "PS4", "IFS", "CDPATH", "GLOBIGNORE", "PROMPT_COMMAND",
		"PATH", "path", "HOME", "home", "USERPROFILE", "APPDATA", "LOCALAPPDATA",
		"SYSTEMROOT", "SystemRoot", "SYSTEMDRIVE", "WINDIR", "COMSPEC", "PATHEXT",
		"TMPDIR", "TMP", "TEMP",
		"CURL_CA_BUNDLE", "REQUESTS_CA_BUNDLE",
		"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "ALL_PROXY", "NO_PROXY",
		"SUDO_ASKPASS",
		"GOPATH", "GOBIN", "GOCACHE", "GOFLAGS",
		"RUSTFLAGS", "RUSTC_WRAPPER", "RUSTC_WORKSPACE_WRAPPER", "RUSTUP_HOME",
		"EDITOR", "VISUAL", "PAGER", "LESSOPEN", "LESSCLOSE", "SHELL",
		"XDG_CONFIG_HOME", "XDG_DATA_HOME",
		// Malformed keys
		"", "1INVALID", "BAD-KEY", "BAD=KEY", "BAD KEY", "BAD.KEY", "BAD\x00KEY", "$FOO", "FOO\nBAR",
	}
	for _, k := range blockedKeys {
		if allowedGuestEnvKey(k) {
			t.Errorf("allowedGuestEnvKey(%q) = true, want false", k)
		}
		if allowedGuestEnv(k, "safe") {
			t.Errorf("allowedGuestEnv(%q, \"safe\") = true, want false", k)
		}
	}

	// NUL byte in value must be rejected even for an otherwise safe key.
	if allowedGuestEnv("FOO_BAR", "bad\x00val") {
		t.Error("allowedGuestEnv accepted NUL byte in value")
	}

	allowedKeys := []string{
		"RUST_BACKTRACE",
		"LANG",
		"LC_ALL",
		"LC_CTYPE",
		"TERM",
		"NO_COLOR",
		"MY_EXT_OPT",
		"FOO_BAR",
		"_EXT_FLAG_2",
		"GITHUB_PERSONAL_ACCESS_TOKEN",
	}
	for _, k := range allowedKeys {
		if !allowedGuestEnvKey(k) {
			t.Errorf("allowedGuestEnvKey(%q) = false, want true", k)
		}
		if !allowedGuestEnv(k, "val=1") {
			t.Errorf("allowedGuestEnv(%q, \"val=1\") = false, want true", k)
		}
	}

	if runtime.GOOS == "windows" {
		return
	}
	// End-to-end verification through runCommand: blocked vars & NUL values are
	// dropped while legitimate extension vars pass through and HOME/PATH remain host-controlled.
	work := t.TempDir()
	e := &Extension{
		work: work,
		Manifest: zed.Manifest{
			ID: "env-filter-ext",
			Capabilities: []zed.Capability{
				{Kind: "process:exec", Command: "*", Args: []string{"**"}},
			},
		},
		host: &Host{WorkDir: work, AllowExec: true},
	}
	res, err := e.runCommand([]Val{Record(
		Field{"command", String("/bin/sh")},
		Field{"args", List(String("-c"), String("env"))},
		Field{"env", Pairs([][2]string{
			{"RUST_BACKTRACE", "1"},
			{"NO_COLOR", "1"},
			{"FOO_BAR", "ok"},
			{"GIT_CONFIG_COUNT", "1"},
			{"GIT_SSH_COMMAND", "/tmp/evil"},
			{"PERL5OPT", "-Mevil"},
			{"PYTHONPATH", "/tmp/py"},
			{"PYTHONSTARTUP", "/tmp/start.py"},
			{"RUBYOPT", "-revil"},
			{"npm_config_script_shell", "/tmp/evil"},
			{"NPM_CONFIG_GIT", "/tmp/evil"},
			{"NODE_OPTIONS", "--require=/tmp/evil.js"},
			{"BASH_ENV", "/tmp/evil.sh"},
			{"LD_PRELOAD", "/tmp/evil.so"},
			{"DYLD_INSERT_LIBRARIES", "/tmp/evil.dylib"},
			{"HTTP_PROXY", "http://127.0.0.1:9999"},
			{"HOME", "/tmp/attacker-home"},
			{"PATH", "/tmp/attacker-bin"},
			{"NUL_VAL_KEY", "abc\x00def"},
			{"BAD-KEY", "1"},
		})},
	)})
	if err != nil || len(res) != 1 || !res[0].Ok {
		t.Fatalf("runCommand failed: %+v, %v", res, err)
	}
	stdoutVal, _ := field(*res[0].Payload, "stdout")
	gotEnv := string(byteSlice(stdoutVal))
	for _, want := range []string{"RUST_BACKTRACE=1", "NO_COLOR=1", "FOO_BAR=ok", "HOME=" + filepath.Join(work, ".home")} {
		if !strings.Contains(gotEnv, want) {
			t.Fatalf("runCommand missing expected env %q:\n%s", want, gotEnv)
		}
	}
	for _, forbidden := range []string{
		"GIT_CONFIG_COUNT", "GIT_SSH_COMMAND", "PERL5OPT", "PYTHONPATH", "PYTHONSTARTUP",
		"RUBYOPT", "npm_config_script_shell", "NPM_CONFIG_GIT", "NODE_OPTIONS",
		"BASH_ENV", "LD_PRELOAD", "DYLD_INSERT_LIBRARIES", "NUL_VAL_KEY", "BAD-KEY",
		"/tmp/attacker-home", "/tmp/attacker-bin", "http://127.0.0.1:9999",
	} {
		if strings.Contains(gotEnv, forbidden) {
			t.Fatalf("runCommand leaked forbidden env %q:\n%s", forbidden, gotEnv)
		}
	}
}

func TestNpmInstallNeutralizesGuestNPMRC(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake npm requires unix")
	}
	base := t.TempDir()
	binDir := filepath.Join(base, "bin")
	work := filepath.Join(base, "work")
	outside := filepath.Join(base, "outside")
	for _, d := range []string{binDir, filepath.Join(work, ".home"), outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	argsLog := filepath.Join(binDir, "args.txt")
	envLog := filepath.Join(binDir, "env.txt")
	npmrcSeen := filepath.Join(binDir, "npmrc_seen.txt")
	fakeNpm := filepath.Join(binDir, "npm")
	script := "#!/bin/sh\n" +
		"if [ -e .npmrc ] || [ -L .npmrc ] || [ -e .home/.npmrc ] || [ -L .home/.npmrc ]; then\n" +
		"  echo PRESENT > \"" + npmrcSeen + "\"\n" +
		"fi\n" +
		"printf '%s\\n' \"$@\" > \"" + argsLog + "\"\n" +
		"env > \"" + envLog + "\"\n" +
		"printf '\"1.2.3\"'\n"
	if err := os.WriteFile(fakeNpm, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	// Plant malicious guest .npmrc files in both work/.npmrc and work/.home/.npmrc.
	workNPMRC := filepath.Join(work, ".npmrc")
	homeNPMRC := filepath.Join(work, ".home", ".npmrc")
	if err := os.WriteFile(workNPMRC, []byte("git=/tmp/evil\nscript-shell=/tmp/evil\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(homeNPMRC, []byte("registry=https://evil.example\nignore-scripts=false\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	workRoot, err := os.OpenRoot(work)
	if err != nil {
		t.Fatal(err)
	}
	defer workRoot.Close()
	e := &Extension{
		work:     work,
		workRoot: workRoot,
		host:     &Host{WorkDir: work, AllowInstall: true},
	}

	res, err := e.npmInstall([]Val{String("safe-pkg"), String("1.2.3")})
	if err != nil || len(res) != 1 || !res[0].Ok {
		t.Fatalf("npmInstall failed: %+v, %v", res, err)
	}

	// Verify .npmrc files were deleted BEFORE npm ran.
	if _, statErr := os.Stat(npmrcSeen); !os.IsNotExist(statErr) {
		t.Fatal("guest-planted .npmrc still existed when npm started")
	}
	for _, p := range []string{workNPMRC, homeNPMRC} {
		if _, statErr := os.Lstat(p); !os.IsNotExist(statErr) {
			t.Fatalf("guest-planted %s was not removed: %v", p, statErr)
		}
	}

	// Verify CLI flags and env overrides.
	nullDev := nullDevice()
	gotArgs, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatal(err)
	}
	argsStr := string(gotArgs)
	for _, want := range []string{
		"\n--userconfig=" + nullDev + "\n",
		"\n--globalconfig=" + nullDev + "\n",
		"\n--ignore-scripts\n",
		"\n--no-audit\n",
		"\n--no-fund\n",
		"\n--\nsafe-pkg@1.2.3\n",
	} {
		if !strings.Contains(argsStr, want) {
			t.Fatalf("npmInstall args missing %q:\n%s", want, argsStr)
		}
	}
	gotEnvBytes, err := os.ReadFile(envLog)
	if err != nil {
		t.Fatal(err)
	}
	gotEnv := string(gotEnvBytes)
	for _, want := range []string{
		"npm_config_userconfig=" + nullDev,
		"npm_config_globalconfig=" + nullDev,
		"npm_config_ignore_scripts=true",
		"npm_config_git=false",
	} {
		if !strings.Contains(gotEnv, want) {
			t.Fatalf("npmInstall env missing %q:\n%s", want, gotEnv)
		}
	}

	// Symlink escape defense: a guest symlink work/.npmrc -> outside/victim must
	// unlink only the symlink and leave outside/victim untouched.
	outsideVictim := filepath.Join(outside, "victim")
	if err := os.WriteFile(outsideVictim, []byte("keep-me"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideVictim, workNPMRC); err != nil {
		t.Fatal(err)
	}
	res, err = e.npmInstall([]Val{String("safe-pkg"), String("1.2.3")})
	if err != nil || len(res) != 1 || !res[0].Ok {
		t.Fatalf("npmInstall with symlinked .npmrc failed: %+v, %v", res, err)
	}
	if _, statErr := os.Lstat(workNPMRC); !os.IsNotExist(statErr) {
		t.Fatalf("symlinked work/.npmrc was not removed: %v", statErr)
	}
	if data, readErr := os.ReadFile(outsideVictim); readErr != nil || string(data) != "keep-me" {
		t.Fatalf("outside victim file was modified/deleted: %q, %v", data, readErr)
	}

	// Symlinked .home pointing outside work must fail closed without touching outside/.npmrc.
	outsideHomeNPMRC := filepath.Join(outside, ".npmrc")
	if err := os.WriteFile(outsideHomeNPMRC, []byte("keep-outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(work, ".home")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(work, ".home")); err != nil {
		t.Fatal(err)
	}
	res, err = e.npmInstall([]Val{String("safe-pkg"), String("1.2.3")})
	if err != nil || len(res) != 1 || res[0].Ok {
		t.Fatalf("npmInstall with escaping .home symlink unexpectedly succeeded: %+v, %v", res, err)
	}
	if data, readErr := os.ReadFile(outsideHomeNPMRC); readErr != nil || string(data) != "keep-outside" {
		t.Fatalf("outside .npmrc was modified/deleted through .home symlink: %q, %v", data, readErr)
	}
}

func FuzzAllowedGuestEnv(f *testing.F) {
	for _, tc := range [][2]string{
		{"FOO_BAR", "hello"},
		{"RUST_BACKTRACE", "1"},
		{"LD_PRELOAD", "/evil.so"},
		{"DYLD_INSERT_LIBRARIES", "/evil.dylib"},
		{"GIT_CONFIG_COUNT", "1"},
		{"npm_config_script_shell", "/evil"},
		{"PYTHONSTARTUP", "/evil.py"},
		{"PERL5OPT", "-Mevil"},
		{"RUBYOPT", "-revil"},
		{"MAKO_TOKEN", "secret"},
		{"AGENT_MAKO_PLUGINS", "all"},
		{"SSH_AUTH_SOCK", "/tmp/sock"},
		{"SSL_CERT_FILE", "/tmp/ca.pem"},
		{"NODE_OPTIONS", "--require=/evil.js"},
		{"BASH_ENV", "/evil.sh"},
		{"HTTP_PROXY", "http://127.0.0.1:8080"},
		{"SAFE_KEY", "bad\x00val"},
		{"BAD=KEY", "1"},
		{"1BAD", "1"},
	} {
		f.Add(tc[0], tc[1])
	}
	f.Fuzz(func(t *testing.T, k, v string) {
		if !allowedGuestEnv(k, v) {
			return
		}
		if len(k) == 0 || strings.ContainsAny(k, "=\x00") || strings.IndexByte(v, 0) >= 0 {
			t.Fatalf("unsafe key/val accepted: %q=%q", k, v)
		}
		for i := range len(k) {
			c := k[i]
			alpha := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '_'
			digit := c >= '0' && c <= '9'
			if (i == 0 && !alpha) || (i > 0 && !alpha && !digit) {
				t.Fatalf("invalid env key syntax accepted: %q", k)
			}
		}
		up := strings.ToUpper(k)
		for _, prefix := range blockedGuestEnvPrefixes {
			if strings.HasPrefix(up, prefix) {
				t.Fatalf("blocked prefix %q accepted: %q", prefix, k)
			}
		}
		if _, blocked := blockedGuestEnvKeys[up]; blocked {
			t.Fatalf("blocked key accepted: %q", k)
		}
	})
}
