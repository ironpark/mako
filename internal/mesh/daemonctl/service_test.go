package daemonctl

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/wire/config"
)

func TestBuildServicePlansAcrossPlatforms(t *testing.T) {
	t.Run("linux systemd user unit with custom MAKO_HOME and limits", func(t *testing.T) {
		plan, err := BuildInstallPlan(ServiceTargetEnv{
			OS:                  "linux",
			HomeDir:             "/home/alice",
			MakoDir:             "/srv/mako data/home%1",
			Binary:              "/home/alice/.local/bin/makod",
			MaxSessions:         16,
			MaxDetachedLogBytes: 2 << 20,
		})
		if err != nil {
			t.Fatalf("BuildInstallPlan(linux): %v", err)
		}
		if plan.Manager != ServiceManagerSystemd || plan.UnitPath != "/home/alice/.config/systemd/user/makod.service" {
			t.Fatalf("unexpected linux plan: %+v", plan)
		}
		for _, snippet := range []string{
			`ExecStart="/home/alice/.local/bin/makod" "-max-sessions" "16" "-max-detached-log-bytes" "2097152"`,
			`KillMode=process`,
			`Restart=on-failure`,
			`Environment="MAKO_HOME=/srv/mako data/home%%1"`,
			`WantedBy=default.target`,
		} {
			if !strings.Contains(plan.Content, snippet) {
				t.Errorf("systemd unit missing %q:\n%s", snippet, plan.Content)
			}
		}
		if len(plan.Commands) != 2 ||
			!slices.Equal(plan.Commands[0].Argv, []string{"systemctl", "--user", "daemon-reload"}) ||
			!slices.Equal(plan.Commands[1].Argv, []string{"systemctl", "--user", "enable", "--now", "makod.service"}) {
			t.Fatalf("unexpected linux commands: %+v", plan.Commands)
		}

		// Default MAKO_HOME omits Environment=MAKO_HOME.
		defPlan, err := BuildInstallPlan(ServiceTargetEnv{
			OS:      "linux",
			HomeDir: "/home/alice",
			MakoDir: "/home/alice/.mako",
			Binary:  "/usr/local/bin/makod",
		})
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(defPlan.Content, "MAKO_HOME=") {
			t.Errorf("default MAKO_HOME should not emit Environment=:\n%s", defPlan.Content)
		}

		unPlan, err := BuildUninstallPlan(ServiceTargetEnv{OS: "linux", HomeDir: "/home/alice"})
		if err != nil {
			t.Fatal(err)
		}
		if unPlan.UnitPath != "/home/alice/.config/systemd/user/makod.service" || len(unPlan.Commands) != 2 {
			t.Fatalf("unexpected linux uninstall plan: %+v", unPlan)
		}
	})

	t.Run("darwin launchd LaunchAgent with fallback and custom MAKO_HOME", func(t *testing.T) {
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
	})

	t.Run("windows SCM service vs non-elevated schtasks logon task", func(t *testing.T) {
		scmPlan, err := BuildInstallPlan(ServiceTargetEnv{
			OS:                  "windows",
			HomeDir:             `C:\Users\Alice`,
			MakoDir:             `D:\Mako Data`,
			Binary:              `C:\Program Files\Mako\makod.exe`,
			MaxSessions:         24,
			MaxDetachedLogBytes: 4194304,
			WindowsMode:         WindowsModeAuto,
			WindowsAdmin:        true,
		})
		if err != nil {
			t.Fatalf("BuildInstallPlan(windows admin): %v", err)
		}
		if scmPlan.Manager != ServiceManagerWinSCM || scmPlan.ServiceName != WindowsServiceName {
			t.Fatalf("expected Windows SCM plan, got %+v", scmPlan)
		}
		if !strings.Contains(scmPlan.Content, `-windows-service`) || !strings.Contains(scmPlan.Content, `-mako-home "D:\Mako Data"`) {
			t.Fatalf("unexpected SCM command line: %s", scmPlan.Content)
		}

		taskPlan, err := BuildInstallPlan(ServiceTargetEnv{
			OS:           "windows",
			HomeDir:      `C:\Users\Alice`,
			MakoDir:      `C:\Users\Alice\.mako`,
			Binary:       `C:\Users\Alice\.mako\bin\makod.exe`,
			MaxSessions:  4,
			WindowsMode:  WindowsModeAuto,
			WindowsAdmin: false,
		})
		if err != nil {
			t.Fatalf("BuildInstallPlan(windows user): %v", err)
		}
		if taskPlan.Manager != ServiceManagerSchtasks || taskPlan.ServiceName != WindowsTaskName {
			t.Fatalf("expected schtasks plan, got %+v", taskPlan)
		}
		if strings.Contains(taskPlan.Content, "-windows-service") || strings.Contains(taskPlan.Content, "-mako-home") {
			t.Fatalf("unexpected flags in user task command line: %s", taskPlan.Content)
		}
	})
}

func TestLocalInstallAndUninstallHermeticRunner(t *testing.T) {
	home := t.TempDir()
	makoHome := filepath.Join(home, ".mako")
	t.Setenv("HOME", home)
	t.Setenv("MAKO_HOME", makoHome)

	fakeBin := filepath.Join(home, "bin", "makod")
	if err := os.MkdirAll(filepath.Dir(fakeBin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fakeBin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. Dry-run writes no files and runs no commands.
	var ran [][]string
	runner := func(_ context.Context, argv []string) ([]byte, error) {
		ran = append(ran, slices.Clone(argv))
		return nil, nil
	}
	dryPlan, err := InstallService(t.Context(), ServiceOptions{
		GOOS:        "linux",
		HomeDir:     home,
		Dir:         makoHome,
		Binary:      fakeBin,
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
	if _, err := os.Stat(filepath.FromSlash(dryPlan.UnitPath)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dry-run wrote unit file %s", dryPlan.UnitPath)
	}

	// 2. Linux install writes unit file and runs daemon-reload + enable --now; uninstall cleans up.
	plan, err := InstallService(t.Context(), ServiceOptions{
		GOOS:        "linux",
		HomeDir:     home,
		Dir:         makoHome,
		Binary:      fakeBin,
		MaxSessions: 10,
		LocalRunner: runner,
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
	if len(ran) != 2 || ran[0][2] != "daemon-reload" || ran[1][2] != "enable" {
		t.Fatalf("unexpected linux runner calls: %v", ran)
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

	// 3. macOS launchctl bootstrap failure falls back to `launchctl load -w`.
	ran = nil
	macRunner := func(_ context.Context, argv []string) ([]byte, error) {
		ran = append(ran, slices.Clone(argv))
		if len(argv) >= 2 && argv[0] == "launchctl" && argv[1] == "bootstrap" {
			return []byte("bootstrap not supported"), errors.New("exit 1")
		}
		return nil, nil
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

	// 4. Windows auto mode falls back from sc.exe to schtasks.exe if sc.exe create is denied.
	ran = nil
	winFallbackRunner := func(_ context.Context, argv []string) ([]byte, error) {
		ran = append(ran, slices.Clone(argv))
		if len(argv) >= 2 && argv[0] == "sc.exe" && argv[1] == "create" {
			return []byte("Access is denied."), errors.New("exit 5")
		}
		return nil, nil
	}
	winPlan, err := InstallService(t.Context(), ServiceOptions{
		GOOS:            "windows",
		HomeDir:         `C:\Users\Test`,
		Dir:             `C:\Users\Test\.mako`,
		Binary:          `C:\Users\Test\.mako\bin\makod.exe`,
		WindowsAdmin:    true,
		WindowsAdminSet: true,
		LocalRunner:     winFallbackRunner,
	})
	if err != nil {
		t.Fatalf("InstallService(windows fallback): %v", err)
	}
	if winPlan.Manager != ServiceManagerSchtasks {
		t.Fatalf("expected fallback manager schtasks, got %s", winPlan.Manager)
	}
}

func TestRemoteSSHInstallAndUninstallAcrossPlatforms(t *testing.T) {
	t.Run("remote linux discovers ~/.local/bin/makod and uploads systemd unit", func(t *testing.T) {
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
			return nil, nil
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
		if !strings.Contains(uploaded, `ExecStart="/home/ci/.local/bin/makod" "-max-sessions" "32" "-max-detached-log-bytes" "8388608"`) {
			t.Fatalf("uploaded unit = %s", uploaded)
		}
		if len(scripts) != 2 || !strings.Contains(scripts[1], "'systemctl' '--user' 'enable' '--now' 'makod.service'") {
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

	t.Run("remote windows OpenSSH fallback via PowerShell", func(t *testing.T) {
		host := config.SSHHost{Host: "winbox.example.com", User: "dev"}
		var rawCalls []string
		sshRunner := func(_ context.Context, _ config.SSHHost, script string, _ io.Reader, raw bool) ([]byte, error) {
			if !raw {
				return nil, errors.New("sh is not recognized")
			}
			rawCalls = append(rawCalls, script)
			if strings.Contains(script, "Write-Output 'OS=windows'") {
				return []byte("OS=windows\r\nHOME=C:\\Users\\dev\r\nADMIN=0\r\nMAKOD=C:\\Users\\dev\\.local\\bin\\makod.exe\r\n"), nil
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
		if plan.OS != "windows" || plan.Manager != ServiceManagerSchtasks || plan.Binary != `C:\Users\dev\.local\bin\makod.exe` {
			t.Fatalf("unexpected remote windows plan: %+v", plan)
		}
		if len(rawCalls) != 2 || !strings.Contains(rawCalls[1], "schtasks.exe") {
			t.Fatalf("unexpected remote windows calls: %v", rawCalls)
		}
	})
}
