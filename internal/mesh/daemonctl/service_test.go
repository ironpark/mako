package daemonctl

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/ironpark/mako/internal/wire/config"
)

func decodeTestEncodedPowerShell(t *testing.T, cmdLine string) string {
	t.Helper()
	const prefix = "powershell.exe -NoProfile -NonInteractive -EncodedCommand "
	if !strings.HasPrefix(cmdLine, prefix) {
		t.Fatalf("command line does not use -EncodedCommand: %q", cmdLine)
	}
	b64 := strings.TrimPrefix(cmdLine, prefix)
	// Verify zero cmd.exe metacharacters or whitespace exist in the encoded payload.
	for _, r := range b64 {
		if !((r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '+' || r == '/' || r == '=') {
			t.Fatalf("unexpected character %q in -EncodedCommand payload %q", r, b64)
		}
	}
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		t.Fatalf("base64 decode -EncodedCommand: %v", err)
	}
	if len(raw)%2 != 0 {
		t.Fatalf("UTF-16LE byte length %d is odd", len(raw))
	}
	u16 := make([]uint16, len(raw)/2)
	for i := range u16 {
		u16[i] = binary.LittleEndian.Uint16(raw[i*2:])
	}
	return string(utf16.Decode(u16))
}

func TestBuildServicePlansAcrossPlatforms(t *testing.T) {
	t.Run("linux systemd user unit with XDG default vs custom MAKO_HOME, $ quoting, and enable+restart", func(t *testing.T) {
		plan, err := BuildInstallPlan(ServiceTargetEnv{
			OS:                  "linux",
			HomeDir:             "/home/alice",
			MakoDir:             "/srv/mako$data/home%1",
			Binary:              "/home/alice/.local/bin/makod$bin",
			MaxSessions:         16,
			MaxDetachedLogBytes: 4 << 20,
		})
		if err != nil {
			t.Fatalf("BuildInstallPlan(linux): %v", err)
		}
		if plan.Manager != ServiceManagerSystemd || plan.UnitPath != "/home/alice/.config/systemd/user/makod.service" {
			t.Fatalf("unexpected linux plan: %+v", plan)
		}
		for _, snippet := range []string{
			`ExecStart="/home/alice/.local/bin/makod$$bin" "-max-sessions" "16" "-max-detached-log-bytes" "4194304"`,
			`KillMode=process`,
			`Restart=on-failure`,
			`Environment="MAKO_HOME=/srv/mako$data/home%%1"`,
			`WantedBy=default.target`,
		} {
			if !strings.Contains(plan.Content, snippet) {
				t.Errorf("systemd unit missing %q:\n%s", snippet, plan.Content)
			}
		}
		if strings.Contains(plan.Content, "mako$$data") {
			t.Errorf("systemd Environment= must not double $ into $$:\n%s", plan.Content)
		}
		if len(plan.Commands) != 3 ||
			!slices.Equal(plan.Commands[0].Argv, []string{"systemctl", "--user", "daemon-reload"}) ||
			!slices.Equal(plan.Commands[1].Argv, []string{"systemctl", "--user", "enable", "makod.service"}) ||
			!slices.Equal(plan.Commands[2].Argv, []string{"systemctl", "--user", "restart", "makod.service"}) {
			t.Fatalf("unexpected linux commands: %+v", plan.Commands)
		}

		// Default MAKO_HOME (~/.config/mako) omits Environment=MAKO_HOME.
		defPlan, err := BuildInstallPlan(ServiceTargetEnv{
			OS:      "linux",
			HomeDir: "/home/alice",
			Binary:  "/usr/local/bin/makod",
		})
		if err != nil {
			t.Fatal(err)
		}
		if defPlan.LogPath != "/home/alice/.config/mako/makod.log" {
			t.Fatalf("default linux LogPath = %q, want /home/alice/.config/mako/makod.log", defPlan.LogPath)
		}
		if strings.Contains(defPlan.Content, "MAKO_HOME=") {
			t.Errorf("default MAKO_HOME (~/.config/mako) should not emit Environment=:\n%s", defPlan.Content)
		}

		// ~/.mako IS a custom MAKO_HOME (not os.UserConfigDir()/mako) and MUST emit Environment=MAKO_HOME.
		dotMakoPlan, err := BuildInstallPlan(ServiceTargetEnv{
			OS:      "linux",
			HomeDir: "/home/alice",
			MakoDir: "/home/alice/.mako",
			Binary:  "/usr/local/bin/makod",
		})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(dotMakoPlan.Content, `Environment="MAKO_HOME=/home/alice/.mako"`) {
			t.Errorf("custom ~/.mako must emit Environment=MAKO_HOME:\n%s", dotMakoPlan.Content)
		}

		// Relative binary path is rejected by BuildInstallPlan.
		if _, err := BuildInstallPlan(ServiceTargetEnv{
			OS:      "linux",
			HomeDir: "/home/alice",
			Binary:  "./makod",
		}); err == nil {
			t.Fatal("expected BuildInstallPlan to reject relative binary path")
		}

		unPlan, err := BuildUninstallPlan(ServiceTargetEnv{OS: "linux", HomeDir: "/home/alice"})
		if err != nil {
			t.Fatal(err)
		}
		if unPlan.UnitPath != "/home/alice/.config/systemd/user/makod.service" || len(unPlan.Commands) != 2 {
			t.Fatalf("unexpected linux uninstall plan: %+v", unPlan)
		}
	})

	t.Run("darwin launchd LaunchAgent default Application Support vs custom MAKO_HOME and deleted-plist bootout", func(t *testing.T) {
		defPlan, err := BuildInstallPlan(ServiceTargetEnv{
			OS:      "darwin",
			HomeDir: "/Users/alice",
			UID:     501,
			Binary:  "/Applications/Mako.app/Contents/MacOS/makod",
		})
		if err != nil {
			t.Fatalf("BuildInstallPlan(darwin default): %v", err)
		}
		if defPlan.LogPath != "/Users/alice/Library/Application Support/mako/makod.log" {
			t.Fatalf("darwin default LogPath = %q", defPlan.LogPath)
		}
		if strings.Contains(defPlan.Content, "<key>MAKO_HOME</key>") {
			t.Fatalf("default darwin MAKO_HOME should omit EnvironmentVariables:\n%s", defPlan.Content)
		}

		plan, err := BuildInstallPlan(ServiceTargetEnv{
			OS:                  "darwin",
			HomeDir:             "/Users/alice",
			MakoDir:             "/Users/alice/CustomMako",
			UID:                 501,
			Binary:              "/Applications/Mako.app/Contents/MacOS/makod",
			MaxSessions:         8,
			MaxDetachedLogBytes: 1048576,
		})
		if err != nil {
			t.Fatalf("BuildInstallPlan(darwin): %v", err)
		}
		if plan.Manager != ServiceManagerLaunchd || plan.UnitPath != "/Users/alice/Library/LaunchAgents/org.gosuda.makod.plist" {
			t.Fatalf("unexpected darwin plan: %+v", plan)
		}
		for _, snippet := range []string{
			`<string>org.gosuda.makod</string>`,
			`<string>/Applications/Mako.app/Contents/MacOS/makod</string>`,
			`<string>-max-sessions</string>`,
			`<string>8</string>`,
			`<string>-max-detached-log-bytes</string>`,
			`<string>1048576</string>`,
			`<key>RunAtLoad</key>`,
			`<key>KeepAlive</key>`,
			`<key>AbandonProcessGroup</key>`,
			`<string>/Users/alice/CustomMako/makod.log</string>`,
			`<key>MAKO_HOME</key>`,
			`<string>/Users/alice/CustomMako</string>`,
		} {
			if !strings.Contains(plan.Content, snippet) {
				t.Errorf("launchd plist missing %q:\n%s", snippet, plan.Content)
			}
		}
		if len(plan.Commands) != 2 ||
			!slices.Equal(plan.Commands[1].Argv, []string{"launchctl", "bootstrap", "gui/501", plan.UnitPath}) ||
			!slices.Equal(plan.Commands[1].Fallback, []string{"launchctl", "load", "-w", plan.UnitPath}) {
			t.Fatalf("unexpected darwin commands: %+v", plan.Commands)
		}

		// Uninstall uses service-target syntax `gui/<uid>/org.gosuda.makod` so it unloads even when plist was already deleted.
		unPlan, err := BuildUninstallPlan(ServiceTargetEnv{
			OS:      "darwin",
			HomeDir: "/Users/alice",
			UID:     501,
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(unPlan.Commands) != 1 ||
			!slices.Equal(unPlan.Commands[0].Argv, []string{"launchctl", "bootout", "gui/501/org.gosuda.makod"}) {
			t.Fatalf("expected service-target bootout, got %+v", unPlan.Commands)
		}
	})

	t.Run("windows auto defaults to per-user Scheduled Task even when elevated; explicit SCM enforces LocalService and protected path", func(t *testing.T) {
		// 1. Auto mode ALWAYS selects per-user schtasks even when WindowsAdmin is true.
		autoAdminPlan, err := BuildInstallPlan(ServiceTargetEnv{
			OS:           "windows",
			HomeDir:      `C:\Users\Alice`,
			AppData:      `C:\Users\Alice\AppData\Roaming`,
			Binary:       `C:\Users\Alice\.local\bin\makod.exe`,
			MaxSessions:  4,
			WindowsMode:  WindowsModeAuto,
			WindowsAdmin: true,
		})
		if err != nil {
			t.Fatalf("BuildInstallPlan(windows auto elevated): %v", err)
		}
		if autoAdminPlan.Manager != ServiceManagerSchtasks || autoAdminPlan.ServiceName != WindowsTaskName {
			t.Fatalf("expected schtasks in auto mode even when elevated, got %+v", autoAdminPlan)
		}
		if autoAdminPlan.LogPath != `C:\Users\Alice\AppData\Roaming\mako\makod.log` {
			t.Fatalf("unexpected windows default LogPath: %q", autoAdminPlan.LogPath)
		}
		if strings.Contains(autoAdminPlan.Content, "-windows-service") || strings.Contains(autoAdminPlan.Content, "-mako-home") {
			t.Fatalf("default %%APPDATA%%\\mako user task should omit -windows-service and -mako-home: %s", autoAdminPlan.Content)
		}

		// 2. Explicit `--windows-mode service` rejects user-writable $HOME binary paths.
		if _, err := BuildInstallPlan(ServiceTargetEnv{
			OS:           "windows",
			HomeDir:      `C:\Users\Alice`,
			Binary:       `C:\Users\Alice\.mako\bin\makod.exe`,
			WindowsMode:  WindowsModeService,
			WindowsAdmin: true,
		}); err == nil {
			t.Fatal("expected WindowsModeService to reject user-writable binary under C:\\Users\\Alice")
		}

		// 3. Explicit `--windows-mode service` with protected Program Files binary uses NT AUTHORITY\LocalService.
		scmPlan, err := BuildInstallPlan(ServiceTargetEnv{
			OS:                  "windows",
			HomeDir:             `C:\Users\Alice`,
			MakoDir:             `D:\Mako Data`,
			Binary:              `C:\Program Files\Mako\makod.exe`,
			MaxSessions:         24,
			MaxDetachedLogBytes: 4194304,
			WindowsMode:         WindowsModeService,
			WindowsAdmin:        true,
		})
		if err != nil {
			t.Fatalf("BuildInstallPlan(windows explicit service): %v", err)
		}
		if scmPlan.Manager != ServiceManagerWinSCM || scmPlan.ServiceName != WindowsServiceName {
			t.Fatalf("expected Windows SCM plan, got %+v", scmPlan)
		}
		if !strings.Contains(scmPlan.Content, `-windows-service`) || !strings.Contains(scmPlan.Content, `-mako-home "D:\Mako Data"`) {
			t.Fatalf("unexpected SCM command line: %s", scmPlan.Content)
		}
		if !slices.Contains(scmPlan.Commands[0].Argv, `NT AUTHORITY\LocalService`) {
			t.Fatalf("expected NT AUTHORITY\\LocalService account in sc.exe create: %+v", scmPlan.Commands[0].Argv)
		}
	})
}

func TestLocalInstallAndUninstallHermeticRunner(t *testing.T) {
	home := t.TempDir()
	makoHome := filepath.Join(home, "custom-mako")
	t.Setenv("HOME", home)
	t.Setenv("MAKO_HOME", makoHome)

	fakeBin := filepath.Join(home, "bin", "makod")
	if err := os.MkdirAll(filepath.Dir(fakeBin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fakeBin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. Dry-run writes no files, normalizes relative --binary with filepath.Abs, and runs no commands.
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	relBin, err := filepath.Rel(wd, fakeBin)
	if err != nil {
		relBin = fakeBin
	}
	var ran [][]string
	runner := func(_ context.Context, argv []string) ([]byte, error) {
		ran = append(ran, slices.Clone(argv))
		return nil, nil
	}
	dryPlan, err := InstallService(t.Context(), ServiceOptions{
		GOOS:        "linux",
		HomeDir:     home,
		Dir:         makoHome,
		Binary:      relBin,
		MaxSessions: 10,
		DryRun:      true,
		LocalRunner: runner,
	})
	if err != nil {
		t.Fatalf("InstallService(dry-run): %v", err)
	}
	if !dryPlan.DryRun || len(ran) != 0 {
		t.Fatalf("dry-run executed commands: %v", ran)
	}
	if dryPlan.Binary != fakeBin {
		t.Fatalf("expected relative --binary %q normalized to %q, got %q", relBin, fakeBin, dryPlan.Binary)
	}
	if _, err := os.Stat(filepath.FromSlash(dryPlan.UnitPath)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dry-run wrote unit file %s", dryPlan.UnitPath)
	}

	// 2. Linux install stops any running unmanaged makod first, writes unit file,
	// runs daemon-reload + enable + restart + is-active, and reports linger warning when linger is disabled.
	cfgJSON := `{"node_id":"unmanaged-node","name":"unmanaged","p2p":{"disabled":true},"discovery":{"mdns":false,"tailscale":false}}`
	if err := os.MkdirAll(makoHome, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(makoHome, "config.json"), []byte(cfgJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	startCtx, startCancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer startCancel()
	unmanaged, err := Start(startCtx, StartOptions{
		Dir:     makoHome,
		Binary:  exe,
		Args:    []string{"-test.run=^TestDaemonHelper$"},
		Environ: append(CleanEnv(os.Environ()), "MAKO_HOME="+makoHome, "MAKO_DAEMONCTL_HELPER=1"),
	})
	if err != nil {
		t.Fatalf("Start unmanaged daemon: %v", err)
	}
	t.Cleanup(func() {
		_, _ = Stop(context.Background(), StopOptions{Dir: makoHome, Force: true})
	})
	if held, _ := LockStatus(makoHome); !held || unmanaged.PID <= 0 {
		t.Fatalf("expected unmanaged daemon holding lock before InstallService")
	}

	linuxRunner := func(_ context.Context, argv []string) ([]byte, error) {
		// Verify unmanaged makod lock was already released BEFORE systemctl runs!
		if len(argv) > 0 && argv[0] == "systemctl" {
			if held, pid := LockStatus(makoHome); held {
				t.Errorf("unmanaged makod (pid %d) still held lock during %v", pid, argv)
			}
		}
		ran = append(ran, slices.Clone(argv))
		if len(argv) >= 2 && argv[0] == "loginctl" && argv[1] == "show-user" {
			return []byte("Linger=no\n"), nil
		}
		if len(argv) >= 2 && argv[0] == "loginctl" && argv[1] == "enable-linger" {
			return []byte("Interactive authentication required."), errors.New("exit 1")
		}
		return []byte("active\n"), nil
	}

	plan, err := InstallService(t.Context(), ServiceOptions{
		GOOS:        "linux",
		HomeDir:     home,
		Dir:         makoHome,
		UID:         1000,
		Binary:      fakeBin,
		MaxSessions: 10,
		LocalRunner: linuxRunner,
	})
	if err != nil {
		t.Fatalf("InstallService(linux): %v", err)
	}
	unitBytes, err := os.ReadFile(filepath.FromSlash(plan.UnitPath))
	if err != nil {
		t.Fatalf("read unit file: %v", err)
	}
	if !strings.Contains(string(unitBytes), `"-max-sessions" "10"`) {
		t.Fatalf("unit content = %s", string(unitBytes))
	}
	if len(plan.Warnings) != 1 || !strings.Contains(plan.Warnings[0], "enable-linger") {
		t.Fatalf("expected non-fatal linger warning, got %v", plan.Warnings)
	}
	if len(ran) < 4 || ran[0][2] != "daemon-reload" || ran[1][2] != "enable" || ran[2][2] != "restart" || ran[3][2] != "is-active" {
		t.Fatalf("unexpected linux runner calls: %v", ran)
	}

	// Immediate unit startup failure (`is-active` failing) returns an error instead of false success.
	failActiveRunner := func(_ context.Context, argv []string) ([]byte, error) {
		if len(argv) >= 3 && argv[0] == "systemctl" && argv[2] == "is-active" {
			return []byte("failed\n"), errors.New("exit 3")
		}
		return nil, nil
	}
	if _, err := InstallService(t.Context(), ServiceOptions{
		GOOS:        "linux",
		HomeDir:     home,
		Dir:         makoHome,
		Binary:      fakeBin,
		LocalRunner: failActiveRunner,
	}); err == nil || !strings.Contains(err.Error(), "failed to start") {
		t.Fatalf("expected error when makod.service fails immediately, got %v", err)
	}

	ran = nil
	if _, err := UninstallService(t.Context(), ServiceOptions{
		GOOS:        "linux",
		HomeDir:     home,
		Dir:         makoHome,
		LocalRunner: runner,
	}); err != nil {
		t.Fatalf("UninstallService(linux): %v", err)
	}
	if _, err := os.Stat(filepath.FromSlash(plan.UnitPath)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected unit file removed, stat err = %v", err)
	}
	if len(ran) != 2 || ran[0][2] != "disable" || ran[1][2] != "daemon-reload" {
		t.Fatalf("unexpected linux uninstall runner calls: %v", ran)
	}

	// 3. macOS UID zero-value uses os.Getuid() (not gui/0), while UIDSet=true UID=0 uses gui/0,
	// and launchctl bootstrap failure falls back to `launchctl load -w`.
	ran = nil
	macRunner := func(_ context.Context, argv []string) ([]byte, error) {
		ran = append(ran, slices.Clone(argv))
		if len(argv) >= 2 && argv[0] == "launchctl" && argv[1] == "bootstrap" {
			return []byte("bootstrap not supported"), errors.New("exit 1")
		}
		return nil, nil
	}
	// Omit UID (zero value without UIDSet): must resolve os.Getuid(), NOT gui/0 (unless running test as root).
	macDefaultUIDPlan, err := InstallService(t.Context(), ServiceOptions{
		GOOS:        "darwin",
		HomeDir:     home,
		Dir:         makoHome,
		Binary:      fakeBin,
		DryRun:      true,
		LocalRunner: macRunner,
	})
	if err != nil {
		t.Fatalf("InstallService(darwin default UID): %v", err)
	}
	if os.Getuid() > 0 && slices.Contains(macDefaultUIDPlan.Commands[1].Argv, "gui/0") {
		t.Fatalf("omitted ServiceOptions.UID resolved to gui/0 instead of os.Getuid()=%d: %+v", os.Getuid(), macDefaultUIDPlan.Commands)
	}
	macRootPlan, err := InstallService(t.Context(), ServiceOptions{
		GOOS:    "darwin",
		HomeDir: home,
		Dir:     makoHome,
		UID:     0,
		UIDSet:  true,
		Binary:  fakeBin,
		DryRun:  true,
	})
	if err != nil {
		t.Fatalf("InstallService(darwin root UID 0): %v", err)
	}
	if !slices.Contains(macRootPlan.Commands[1].Argv, "gui/0") {
		t.Fatalf("explicit UID=0 UIDSet=true did not produce gui/0: %+v", macRootPlan.Commands)
	}

	macPlan, err := InstallService(t.Context(), ServiceOptions{
		GOOS:        "darwin",
		HomeDir:     home,
		Dir:         makoHome,
		UID:         501,
		Binary:      fakeBin,
		LocalRunner: macRunner,
	})
	if err != nil {
		t.Fatalf("InstallService(darwin fallback): %v", err)
	}
	if _, err := os.Stat(filepath.FromSlash(macPlan.UnitPath)); err != nil {
		t.Fatalf("plist not written: %v", err)
	}
	if len(ran) != 3 || ran[1][1] != "bootstrap" || ran[2][1] != "load" {
		t.Fatalf("expected bootout -> bootstrap -> load fallback, got %v", ran)
	}

	// 4. Explicit Windows SCM mode updates in-place via `sc.exe config` on existing service,
	// and deletes newly created service if `sc.exe start` fails (no orphan service!).
	ran = nil
	scmUpdateRunner := func(_ context.Context, argv []string) ([]byte, error) {
		ran = append(ran, slices.Clone(argv))
		if len(argv) >= 2 && argv[0] == "sc.exe" && argv[1] == "create" {
			return []byte("[SC] CreateService FAILED 1073:\nThe specified service already exists."), errors.New("exit 1073")
		}
		if len(argv) >= 2 && argv[0] == "sc.exe" && argv[1] == "query" {
			return []byte("STATE : 1 STOPPED\n"), nil
		}
		return nil, nil
	}
	if _, err := InstallService(t.Context(), ServiceOptions{
		GOOS:            "windows",
		HomeDir:         `C:\Users\Test`,
		Dir:             `D:\MakoData`,
		Binary:          `C:\Program Files\Mako\makod.exe`,
		WindowsMode:     WindowsModeService,
		WindowsAdmin:    true,
		WindowsAdminSet: true,
		LocalRunner:     scmUpdateRunner,
	}); err != nil {
		t.Fatalf("InstallService(windows SCM in-place config): %v", err)
	}
	hasConfig := slices.ContainsFunc(ran, func(argv []string) bool {
		return len(argv) >= 2 && argv[0] == "sc.exe" && argv[1] == "config"
	})
	hasDelete := slices.ContainsFunc(ran, func(argv []string) bool {
		return len(argv) >= 2 && argv[0] == "sc.exe" && argv[1] == "delete"
	})
	if !hasConfig || hasDelete {
		t.Fatalf("expected in-place sc.exe config without sc.exe delete, got %v", ran)
	}

	// Fresh create + start failure MUST roll back via `sc.exe delete`.
	ran = nil
	scmStartFailRunner := func(_ context.Context, argv []string) ([]byte, error) {
		ran = append(ran, slices.Clone(argv))
		if len(argv) >= 2 && argv[0] == "sc.exe" && argv[1] == "start" {
			return []byte("[SC] StartService FAILED 1053"), errors.New("exit 1053")
		}
		return nil, nil
	}
	if _, err := InstallService(t.Context(), ServiceOptions{
		GOOS:            "windows",
		HomeDir:         `C:\Users\Test`,
		Dir:             `D:\MakoData`,
		Binary:          `C:\Program Files\Mako\makod.exe`,
		WindowsMode:     WindowsModeService,
		WindowsAdmin:    true,
		WindowsAdminSet: true,
		LocalRunner:     scmStartFailRunner,
	}); err == nil {
		t.Fatal("expected error when sc.exe start fails")
	}
	rolledBack := slices.ContainsFunc(ran, func(argv []string) bool {
		return len(argv) >= 2 && argv[0] == "sc.exe" && argv[1] == "delete"
	})
	if !rolledBack {
		t.Fatalf("expected sc.exe delete rollback after fresh create + start failure, got %v", ran)
	}
}

func TestRemoteSSHInstallUninstallAndAdversarialWindowsQuoting(t *testing.T) {
	t.Run("remote linux discovers ~/.local/bin/makod, uses ~/.config/mako default, and surfaces linger warning", func(t *testing.T) {
		host := config.SSHHost{Host: "buildbox.example.com", User: "ci"}
		var scripts []string
		var uploaded string
		sshRunner := func(_ context.Context, _ config.SSHHost, script string, stdin io.Reader, raw bool) ([]byte, error) {
			if raw {
				t.Fatalf("unexpected raw command on POSIX remote: %s", script)
			}
			scripts = append(scripts, script)
			if strings.Contains(script, "MAKOD=") {
				if !strings.Contains(script, "$HOME/.local/bin/makod") {
					t.Fatalf("probe script must check ~/.local/bin/makod:\n%s", script)
				}
				return []byte("OS=Linux\nHOME=/home/ci\nUID=1001\nXDG=\nMAKO_HOME=\nMAKOD=/home/ci/.local/bin/makod\n"), nil
			}
			if stdin != nil {
				b, _ := io.ReadAll(stdin)
				uploaded = string(b)
			}
			return []byte("MAKO_WARN=linger_disabled\n"), nil
		}

		plan, err := InstallService(t.Context(), ServiceOptions{
			SSH:                 &host,
			MaxSessions:         32,
			MaxDetachedLogBytes: 8 << 20,
			SSHRunner:           sshRunner,
		})
		if err != nil {
			t.Fatalf("remote InstallService(linux): %v", err)
		}
		if plan.Host != "ci@buildbox.example.com" || plan.Binary != "/home/ci/.local/bin/makod" {
			t.Fatalf("unexpected remote plan: %+v", plan)
		}
		if plan.LogPath != "/home/ci/.config/mako/makod.log" {
			t.Fatalf("remote linux default LogPath = %q, want /home/ci/.config/mako/makod.log", plan.LogPath)
		}
		if strings.Contains(uploaded, "MAKO_HOME=") {
			t.Fatalf("default ~/.config/mako must not emit Environment=MAKO_HOME:\n%s", uploaded)
		}
		if !strings.Contains(uploaded, `ExecStart="/home/ci/.local/bin/makod" "-max-sessions" "32" "-max-detached-log-bytes" "8388608"`) {
			t.Fatalf("uploaded unit = %s", uploaded)
		}
		if len(plan.Warnings) != 1 || !strings.Contains(plan.Warnings[0], "enable-linger") {
			t.Fatalf("expected remote linger warning, got %v", plan.Warnings)
		}
		if len(scripts) != 2 ||
			!strings.Contains(scripts[1], "'systemctl' '--user' 'enable' 'makod.service'") ||
			!strings.Contains(scripts[1], "'systemctl' '--user' 'restart' 'makod.service'") {
			t.Fatalf("unexpected remote scripts: %v", scripts)
		}

		scripts = nil
		if _, err := UninstallService(t.Context(), ServiceOptions{
			SSH:       &host,
			SSHRunner: sshRunner,
		}); err != nil {
			t.Fatalf("remote UninstallService(linux): %v", err)
		}
		if len(scripts) != 2 || !strings.Contains(scripts[1], "rm -f -- '/home/ci/.config/systemd/user/makod.service'") {
			t.Fatalf("unexpected remote uninstall scripts: %v", scripts)
		}
	})

	t.Run("POSIX remote probe explicit missing --binary has || true for dry-run and friendly error", func(t *testing.T) {
		host := config.SSHHost{Host: "macbox.example.com", User: "dev"}
		probeScript := remoteProbePOSIXScript("/opt/custom/makod")
		if !strings.HasSuffix(probeScript, "|| true") {
			t.Fatalf("explicit binary POSIX probe script must end with '|| true':\n%s", probeScript)
		}

		// Relative remote --binary is rejected upfront.
		if _, err := InstallService(t.Context(), ServiceOptions{
			SSH:    &host,
			Binary: "relative/makod",
			DryRun: true,
		}); err == nil {
			t.Fatal("expected relative remote --binary to be rejected")
		}

		rawCalled := false
		sshRunner := func(_ context.Context, _ config.SSHHost, _ string, _ io.Reader, raw bool) ([]byte, error) {
			if raw {
				rawCalled = true
				return nil, errors.New("unexpected powershell fallback")
			}
			// Simulate POSIX probe when /opt/custom/makod does not exist yet: exits 0 thanks to `|| true`.
			return []byte("OS=Darwin\nHOME=/Users/dev\nUID=501\nXDG=\nMAKO_HOME=\nMAKOD_EXPLICIT=/opt/custom/makod\n"), nil
		}

		dryPlan, err := InstallService(t.Context(), ServiceOptions{
			SSH:       &host,
			Binary:    "/opt/custom/makod",
			DryRun:    true,
			SSHRunner: sshRunner,
		})
		if err != nil {
			t.Fatalf("remote dry-run with missing explicit binary failed: %v", err)
		}
		if rawCalled || dryPlan.Binary != "/opt/custom/makod" || dryPlan.LogPath != "/Users/dev/Library/Application Support/mako/makod.log" {
			t.Fatalf("unexpected dryPlan: rawCalled=%v plan=%+v", rawCalled, dryPlan)
		}

		// Non-dry-run reports friendly "remote makod binary not found at ..." without falling back to PowerShell.
		_, err = InstallService(t.Context(), ServiceOptions{
			SSH:       &host,
			Binary:    "/opt/custom/makod",
			SSHRunner: sshRunner,
		})
		if err == nil || !strings.Contains(err.Error(), `remote makod binary not found at "/opt/custom/makod"`) || rawCalled {
			t.Fatalf("expected friendly missing-binary error without PowerShell fallback, got err=%v rawCalled=%v", err, rawCalled)
		}
	})

	t.Run("remote windows OpenSSH uses UTF-16LE -EncodedCommand, Register-ScheduledTask, and blocks cmd.exe injection", func(t *testing.T) {
		// Control characters in paths are rejected upfront.
		host := config.SSHHost{Host: "winbox.example.com", User: "dev"}
		if _, err := InstallService(t.Context(), ServiceOptions{
			SSH:    &host,
			Binary: "C:\\bad\r\nwhoami\\makod.exe",
		}); err == nil {
			t.Fatal("expected control characters in --binary to be rejected")
		}

		// Adversarial input containing cmd.exe quote escape & PowerShell metacharacters:
		adversarialBin := `C:\dir"&whoami&'$(calc)'` + "`" + `\makod.exe`
		encodedProbe := remoteProbeWindowsPowerShell(adversarialBin)
		for _, meta := range []string{`"`, `&`, `|`, `;`, `'`, `$`, "`"} {
			if strings.Contains(encodedProbe, meta) {
				t.Fatalf("encoded PowerShell command leaked raw metacharacter %q: %s", meta, encodedProbe)
			}
		}
		decodedProbe := decodeTestEncodedPowerShell(t, encodedProbe)
		if strings.Contains(decodedProbe, "whoami") {
			t.Fatalf("adversarial string should be base64-armored inside PowerShell script, got:\n%s", decodedProbe)
		}
		wantB64 := base64.StdEncoding.EncodeToString([]byte(adversarialBin))
		if !strings.Contains(decodedProbe, wantB64) {
			t.Fatalf("decoded probe script missing base64-encoded adversarial path %q:\n%s", wantB64, decodedProbe)
		}

		var rawCalls []string
		sshRunner := func(_ context.Context, _ config.SSHHost, script string, _ io.Reader, raw bool) ([]byte, error) {
			if !raw {
				return nil, errors.New("sh is not recognized")
			}
			rawCalls = append(rawCalls, script)
			decoded := decodeTestEncodedPowerShell(t, script)
			if strings.Contains(decoded, "Write-Output 'OS=windows'") {
				// Even when ADMIN=1 on Windows OpenSSH, auto mode MUST install per-user Scheduled Task with %APPDATA%\mako!
				return []byte("OS=windows\r\nHOME=C:\\Users\\dev\r\nAPPDATA=C:\\Users\\dev\\AppData\\Roaming\r\nADMIN=1\r\nMAKOD=C:\\Users\\dev\\Mako Tools\\makod.exe\r\n"), nil
			}
			return nil, nil
		}

		plan, err := InstallService(t.Context(), ServiceOptions{
			SSH:         &host,
			MaxSessions: 6,
			SSHRunner:   sshRunner,
		})
		if err != nil {
			t.Fatalf("remote InstallService(windows): %v", err)
		}
		if plan.OS != "windows" || plan.Manager != ServiceManagerSchtasks || plan.Binary != `C:\Users\dev\Mako Tools\makod.exe` {
			t.Fatalf("unexpected remote windows plan: %+v", plan)
		}
		if plan.LogPath != `C:\Users\dev\AppData\Roaming\mako\makod.log` {
			t.Fatalf("unexpected remote windows LogPath: %q", plan.LogPath)
		}
		if len(rawCalls) != 2 {
			t.Fatalf("expected 2 -EncodedCommand calls, got %d", len(rawCalls))
		}
		decodedInstall := decodeTestEncodedPowerShell(t, rawCalls[1])
		if !strings.Contains(decodedInstall, "Register-ScheduledTask") || !strings.Contains(decodedInstall, "Start-ScheduledTask") {
			t.Fatalf("expected Register-ScheduledTask / Start-ScheduledTask cmdlets in remote Windows script:\n%s", decodedInstall)
		}

		rawCalls = nil
		if _, err := UninstallService(t.Context(), ServiceOptions{
			SSH:       &host,
			SSHRunner: sshRunner,
		}); err != nil {
			t.Fatalf("remote UninstallService(windows): %v", err)
		}
		if len(rawCalls) != 2 {
			t.Fatalf("expected 2 -EncodedCommand calls on uninstall, got %d", len(rawCalls))
		}
		decodedUninstall := decodeTestEncodedPowerShell(t, rawCalls[1])
		if !strings.Contains(decodedUninstall, "Unregister-ScheduledTask") {
			t.Fatalf("expected Unregister-ScheduledTask in remote Windows uninstall script:\n%s", decodedUninstall)
		}
	})
}
