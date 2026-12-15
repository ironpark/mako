package daemonctl

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/ironpark/mako/internal/mesh/sshremote"
	"github.com/ironpark/mako/internal/sys/safeexec"
	"github.com/ironpark/mako/internal/wire/config"
)

const (
	ServiceManagerSystemd  = "systemd"
	ServiceManagerLaunchd  = "launchd"
	ServiceManagerWinSCM   = "windows-service"
	ServiceManagerSchtasks = "schtasks"

	SystemdUnitName    = "makod.service"
	LaunchdLabel       = "org.gosuda.makod"
	WindowsServiceName = "makod"
	WindowsTaskName    = "MakoDaemon"

	WindowsModeAuto    = "auto"
	WindowsModeService = "service"
	WindowsModeTask    = "task"

	windowsServiceAccount = `NT AUTHORITY\LocalService`

	linuxLingerWarning = "systemd user lingering is not enabled; makod.service will stop on logout and will not start at boot until `sudo loginctl enable-linger $USER` is run"
)

// LocalCommandRunner executes a single local OS service-manager command.
type LocalCommandRunner func(ctx context.Context, argv []string) ([]byte, error)

// RemoteSSHRunner executes a command on a remote SSH host with optional stdin.
// When rawCommand is true, script is passed directly as the remote SSH command
// without wrapping in POSIX `sh -c` (used for Windows OpenSSH PowerShell probes).
type RemoteSSHRunner func(ctx context.Context, host config.SSHHost, script string, stdin io.Reader, rawCommand bool) ([]byte, error)

// ServiceTargetEnv describes the target machine environment (local or remote SSH)
// used to render OS service unit files and lifecycle commands.
type ServiceTargetEnv struct {
	OS                  string // "linux", "darwin", or "windows"
	HomeDir             string // target user's home directory
	MakoDir             string // target MAKO_HOME (defaults to os.UserConfigDir()/mako for OS)
	XDGConfigHome       string // optional XDG_CONFIG_HOME on Linux
	AppData             string // optional %APPDATA% on Windows
	ProgramFiles        string // optional %ProgramFiles% on Windows
	UID                 int    // numeric UID on macOS/Linux (for launchctl gui/<uid>)
	Binary              string // resolved makod executable path
	MaxSessions         int    // optional -max-sessions (> 0)
	MaxDetachedLogBytes int64  // optional -max-detached-log-bytes (> 0)
	WindowsMode         string // "auto", "service", or "task"
	WindowsAdmin        bool   // whether the target session runs elevated on Windows
}

// ServiceCommand describes one service manager invocation with an optional
// fallback command (e.g. launchctl bootstrap -> launchctl load -w).
type ServiceCommand struct {
	Argv        []string `json:"argv"`
	Fallback    []string `json:"fallback,omitempty"`
	IgnoreError bool     `json:"ignore_error,omitempty"`
}

// ServicePlan holds the rendered unit/plist definition and command sequence
// for installing or uninstalling makod on a local or remote host.
type ServicePlan struct {
	Action      string           `json:"action"` // "install" or "uninstall"
	OS          string           `json:"os"`
	Manager     string           `json:"manager"`
	ServiceName string           `json:"service_name"`
	UnitPath    string           `json:"unit_path,omitempty"`
	LogPath     string           `json:"log_path,omitempty"`
	Binary      string           `json:"binary,omitempty"`
	Args        []string         `json:"args,omitempty"`
	Content     string           `json:"content,omitempty"`
	Commands    []ServiceCommand `json:"commands"`
	Warnings    []string         `json:"warnings,omitempty"`
	Host        string           `json:"host,omitempty"`
	DryRun      bool             `json:"dry_run,omitempty"`
}

// ServiceOptions configures InstallService or UninstallService locally or over SSH.
type ServiceOptions struct {
	// SSH, when non-empty, installs or uninstalls on the named SSH host
	// instead of the local machine.
	SSH *config.SSHHost
	// Binary overrides automatic makod executable discovery.
	Binary string
	// SelfExe optionally hints caller executable path for local FindExecutable.
	SelfExe string
	// Dir overrides the local MAKO_HOME directory.
	Dir string
	// HomeDir overrides os.UserHomeDir() for local operations (used in tests).
	HomeDir string
	// XDGConfigHome overrides XDG_CONFIG_HOME for local Linux unit placement.
	XDGConfigHome string
	// AppData overrides APPDATA for local Windows tests.
	AppData string
	// GOOS overrides runtime.GOOS for local operations (used in cross-OS tests).
	GOOS string
	// UID overrides os.Getuid() on macOS (used in tests). Negative or unset
	// (UID == 0 && !UIDSet) uses os.Getuid(); set UIDSet=true to force UID 0.
	UID    int
	UIDSet bool
	// MaxSessions forwards -max-sessions into the installed service when > 0.
	MaxSessions int
	// MaxDetachedLogBytes forwards -max-detached-log-bytes into the installed service when > 0.
	MaxDetachedLogBytes int64
	// WindowsMode selects "auto" (default: per-user Scheduled Task), "service" (sc.exe), or "task" (schtasks.exe).
	WindowsMode string
	// WindowsAdmin overrides elevation detection on Windows when WindowsAdminSet is true.
	WindowsAdmin    bool
	WindowsAdminSet bool
	// DryRun renders and returns the ServicePlan without writing files or running commands.
	DryRun bool
	// LocalRunner overrides local command execution (never nilled out during real runs).
	LocalRunner LocalCommandRunner
	// SSHRunner overrides remote SSH command execution (used in tests).
	SSHRunner RemoteSSHRunner
}

// NormalizeWindowsServiceMode validates mode ("", "auto", "service", "task").
func NormalizeWindowsServiceMode(mode string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "", WindowsModeAuto:
		return WindowsModeAuto, nil
	case WindowsModeService, "sc":
		return WindowsModeService, nil
	case WindowsModeTask, "schtasks":
		return WindowsModeTask, nil
	default:
		return "", fmt.Errorf("invalid windows service mode %q (expected auto, service, or task)", mode)
	}
}

func validateServiceLimits(maxSessions int, maxDetachedLogBytes int64) error {
	if maxSessions < 0 {
		return fmt.Errorf("max-sessions must be >= 0 (got %d)", maxSessions)
	}
	if maxDetachedLogBytes < 0 {
		return fmt.Errorf("max-detached-log-bytes must be >= 0 (got %d)", maxDetachedLogBytes)
	}
	return nil
}

func rejectControlChars(label, val string) error {
	if strings.ContainsAny(val, "\r\n\x00") {
		return fmt.Errorf("%s contains invalid control characters", label)
	}
	return nil
}

func isWindowsDriveAbs(p string) bool {
	return len(p) >= 3 &&
		((p[0] >= 'A' && p[0] <= 'Z') || (p[0] >= 'a' && p[0] <= 'z')) &&
		p[1] == ':' &&
		(p[2] == '\\' || p[2] == '/')
}

func isWindowsUNCAbs(p string) bool {
	return len(p) >= 5 && ((p[0] == '\\' && p[1] == '\\') || (p[0] == '/' && p[1] == '/'))
}

func isTargetAbsPath(goos, p string) bool {
	if goos == "windows" {
		return isWindowsDriveAbs(p) || isWindowsUNCAbs(p)
	}
	return strings.HasPrefix(p, "/")
}

func cleanWindowsPath(p string) string {
	p = strings.ReplaceAll(strings.TrimSpace(p), "/", `\`)
	if !isWindowsDriveAbs(p) {
		return p
	}
	drive := strings.ToUpper(p[:2])
	rest := p[2:]
	parts := strings.Split(rest, `\`)
	var stack []string
	for _, seg := range parts {
		switch seg {
		case "", ".":
		case "..":
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
		default:
			stack = append(stack, seg)
		}
	}
	if len(stack) == 0 {
		return drive + `\`
	}
	return drive + `\` + strings.Join(stack, `\`)
}

func windowsPathWithin(child, parent string) bool {
	c := strings.ToLower(strings.TrimRight(cleanWindowsPath(child), `\`))
	p := strings.ToLower(strings.TrimRight(cleanWindowsPath(parent), `\`))
	if c == "" || p == "" {
		return false
	}
	return c == p || strings.HasPrefix(c, p+`\`)
}

func validateWindowsBinaryChars(bin string) error {
	if err := rejectControlChars("makod binary path", bin); err != nil {
		return err
	}
	if strings.ContainsAny(bin, `"*?<>|`) {
		return fmt.Errorf("makod binary path %q contains invalid Windows filename characters", bin)
	}
	return nil
}

// validateWindowsSCMBinaryPath refuses to register user-writable or UNC
// executables as a machine-level Windows SCM service.
func validateWindowsSCMBinaryPath(bin, homeDir, programFiles string) error {
	if err := validateWindowsBinaryChars(bin); err != nil {
		return err
	}
	if !isWindowsDriveAbs(bin) {
		return fmt.Errorf("windows SCM service requires a local drive absolute binary path (got %q)", bin)
	}
	cleaned := cleanWindowsPath(bin)
	low := strings.ToLower(cleaned)
	drive := cleaned[:2]

	if strings.TrimSpace(homeDir) != "" && windowsPathWithin(cleaned, homeDir) {
		return fmt.Errorf("refusing to register user-writable binary %q as a Windows SCM service; use default per-user scheduled task mode (`--windows-mode task`) or install makod.exe under %s\\Program Files", bin, drive)
	}
	for _, badSeg := range []string{`\users\`, `\appdata\`, `\temp\`, `\tmp\`} {
		if strings.Contains(low, badSeg) {
			return fmt.Errorf("refusing to register user/temp binary %q as a Windows SCM service; install makod.exe under %s\\Program Files or use `--windows-mode task`", bin, drive)
		}
	}

	protectedRoots := []string{
		drive + `\Program Files`,
		drive + `\Program Files (x86)`,
		drive + `\Windows`,
	}
	if pf := strings.TrimSpace(programFiles); pf != "" && isWindowsDriveAbs(pf) {
		protectedRoots = append(protectedRoots, pf)
	}
	for _, root := range protectedRoots {
		if windowsPathWithin(cleaned, root) {
			return nil
		}
	}
	return fmt.Errorf("windows SCM service requires makod.exe in a protected system directory such as %s\\Program Files (got %q); use `--windows-mode task` for per-user installs", drive, bin)
}

func targetJoin(goos string, elem ...string) string {
	if goos == "windows" {
		cleaned := make([]string, 0, len(elem))
		for i, e := range elem {
			e = strings.ReplaceAll(e, "/", `\`)
			if i > 0 {
				e = strings.TrimLeft(e, `\`)
			}
			if i < len(elem)-1 {
				e = strings.TrimRight(e, `\`)
			}
			if e != "" {
				cleaned = append(cleaned, e)
			}
		}
		return strings.Join(cleaned, `\`)
	}
	return path.Join(elem...)
}

// defaultTargetMakoDir matches makoenv.DefaultDir() (os.UserConfigDir()/mako)
// for the target OS, honoring XDG_CONFIG_HOME on Linux and APPDATA on Windows.
func defaultTargetMakoDir(env ServiceTargetEnv) string {
	goos := strings.ToLower(strings.TrimSpace(env.OS))
	home := strings.TrimSpace(env.HomeDir)
	switch goos {
	case "linux":
		if xdg := strings.TrimSpace(env.XDGConfigHome); xdg != "" {
			return targetJoin("linux", xdg, "mako")
		}
		if home != "" {
			return targetJoin("linux", home, ".config", "mako")
		}
	case "darwin":
		if home != "" {
			return targetJoin("darwin", home, "Library", "Application Support", "mako")
		}
	case "windows":
		if ad := strings.TrimSpace(env.AppData); ad != "" {
			return targetJoin("windows", ad, "mako")
		}
		if home != "" {
			return targetJoin("windows", home, "AppData", "Roaming", "mako")
		}
	default:
		if home != "" {
			return targetJoin(goos, home, ".config", "mako")
		}
	}
	return ""
}

// serviceAmbientDefaultMakoDir returns the default configuration directory that
// makod would resolve when launched by the OS service manager without an
// explicit MAKO_HOME override (systemd/launchd do not load user shell XDG vars).
func serviceAmbientDefaultMakoDir(env ServiceTargetEnv) string {
	amb := env
	amb.XDGConfigHome = ""
	return defaultTargetMakoDir(amb)
}

func isCustomMakoDir(env ServiceTargetEnv) bool {
	makoDir := strings.TrimSpace(env.MakoDir)
	if makoDir == "" {
		return false
	}
	def := serviceAmbientDefaultMakoDir(env)
	if def == "" {
		return true
	}
	if strings.EqualFold(env.OS, "windows") {
		return !strings.EqualFold(
			strings.TrimRight(cleanWindowsPath(makoDir), `\`),
			strings.TrimRight(cleanWindowsPath(def), `\`),
		)
	}
	return path.Clean(makoDir) != path.Clean(def)
}

func buildDaemonFlags(env ServiceTargetEnv, includeWinSvcFlag, includeMakoHomeFlag bool) []string {
	var args []string
	if includeWinSvcFlag {
		args = append(args, "-windows-service")
	}
	if includeMakoHomeFlag && isCustomMakoDir(env) {
		args = append(args, "-mako-home", env.MakoDir)
	}
	if env.MaxSessions > 0 {
		args = append(args, "-max-sessions", strconv.Itoa(env.MaxSessions))
	}
	if env.MaxDetachedLogBytes > 0 {
		args = append(args, "-max-detached-log-bytes", strconv.FormatInt(env.MaxDetachedLogBytes, 10))
	}
	return args
}

// BuildInstallPlan renders the platform-specific OS service install plan for env.
func BuildInstallPlan(env ServiceTargetEnv) (ServicePlan, error) {
	if err := validateServiceLimits(env.MaxSessions, env.MaxDetachedLogBytes); err != nil {
		return ServicePlan{}, err
	}
	winMode, err := NormalizeWindowsServiceMode(env.WindowsMode)
	if err != nil {
		return ServicePlan{}, err
	}
	goos := strings.ToLower(strings.TrimSpace(env.OS))
	env.OS = goos
	bin := strings.TrimSpace(env.Binary)
	if bin == "" {
		return ServicePlan{}, errors.New("makod binary path is required to install service")
	}
	for _, field := range []struct{ name, val string }{
		{"makod binary path", bin},
		{"home directory", env.HomeDir},
		{"MAKO_HOME directory", env.MakoDir},
		{"XDG_CONFIG_HOME", env.XDGConfigHome},
		{"APPDATA", env.AppData},
	} {
		if err := rejectControlChars(field.name, field.val); err != nil {
			return ServicePlan{}, err
		}
	}
	if !isTargetAbsPath(goos, bin) {
		return ServicePlan{}, fmt.Errorf("makod binary path %q must be an absolute path", bin)
	}

	home := strings.TrimSpace(env.HomeDir)
	makoDir := strings.TrimSpace(env.MakoDir)
	if makoDir == "" {
		makoDir = defaultTargetMakoDir(env)
	}
	env.HomeDir = home
	env.MakoDir = makoDir

	switch goos {
	case "linux":
		if home == "" && strings.TrimSpace(env.XDGConfigHome) == "" {
			return ServicePlan{}, errors.New("home directory is required to resolve systemd user unit path")
		}
		cfgBase := strings.TrimSpace(env.XDGConfigHome)
		if cfgBase == "" {
			cfgBase = targetJoin("linux", home, ".config")
		}
		unitPath := targetJoin("linux", cfgBase, "systemd", "user", SystemdUnitName)
		args := buildDaemonFlags(env, false, false)
		content, err := renderSystemdUnit(bin, args, env)
		if err != nil {
			return ServicePlan{}, err
		}
		return ServicePlan{
			Action:      "install",
			OS:          "linux",
			Manager:     ServiceManagerSystemd,
			ServiceName: SystemdUnitName,
			UnitPath:    unitPath,
			LogPath:     targetJoin("linux", makoDir, LogFileName),
			Binary:      bin,
			Args:        args,
			Content:     content,
			Commands: []ServiceCommand{
				{Argv: []string{"systemctl", "--user", "daemon-reload"}},
				{Argv: []string{"systemctl", "--user", "enable", SystemdUnitName}},
				{Argv: []string{"systemctl", "--user", "restart", SystemdUnitName}},
			},
		}, nil

	case "darwin":
		if home == "" {
			return ServicePlan{}, errors.New("home directory is required to resolve launchd LaunchAgent path")
		}
		unitPath := targetJoin("darwin", home, "Library", "LaunchAgents", LaunchdLabel+".plist")
		logPath := targetJoin("darwin", makoDir, LogFileName)
		args := buildDaemonFlags(env, false, false)
		content, err := renderLaunchdPlist(bin, args, env, logPath)
		if err != nil {
			return ServicePlan{}, err
		}
		uid := env.UID
		if uid < 0 {
			uid = max(os.Getuid(), 0)
		}
		domain := fmt.Sprintf("gui/%d", uid)
		return ServicePlan{
			Action:      "install",
			OS:          "darwin",
			Manager:     ServiceManagerLaunchd,
			ServiceName: LaunchdLabel,
			UnitPath:    unitPath,
			LogPath:     logPath,
			Binary:      bin,
			Args:        args,
			Content:     content,
			Commands: []ServiceCommand{
				{
					Argv:        []string{"launchctl", "bootout", domain + "/" + LaunchdLabel},
					IgnoreError: true,
				},
				{
					Argv:     []string{"launchctl", "bootstrap", domain, unitPath},
					Fallback: []string{"launchctl", "load", "-w", unitPath},
				},
			},
		}, nil

	case "windows":
		if err := validateWindowsBinaryChars(bin); err != nil {
			return ServicePlan{}, err
		}
		// Default ("auto") always uses a per-user Scheduled Task so makod runs as
		// the current user with access to %APPDATA%\mako, SSH keys, and agent tokens.
		// Windows SCM service mode is used only when explicitly requested via
		// `--windows-mode service`.
		useSCM := winMode == WindowsModeService
		logPath := ""
		if makoDir != "" {
			logPath = targetJoin("windows", makoDir, LogFileName)
		}
		if useSCM {
			if err := validateWindowsSCMBinaryPath(bin, home, env.ProgramFiles); err != nil {
				return ServicePlan{}, err
			}
			if !isCustomMakoDir(env) {
				drive := cleanWindowsPath(bin)[:2]
				logPath = targetJoin("windows", drive+`\Windows\ServiceProfiles\LocalService\AppData\Roaming\mako`, LogFileName)
			}
			args := buildDaemonFlags(env, true, true)
			cmdLine := formatWindowsCommandLine(append([]string{bin}, args...)...)
			return ServicePlan{
				Action:      "install",
				OS:          "windows",
				Manager:     ServiceManagerWinSCM,
				ServiceName: WindowsServiceName,
				LogPath:     logPath,
				Binary:      bin,
				Args:        args,
				Content:     cmdLine,
				Commands: []ServiceCommand{
					{
						Argv:     []string{"sc.exe", "create", WindowsServiceName, "binPath=", cmdLine, "obj=", windowsServiceAccount, "start=", "auto", "DisplayName=", "Mako Daemon"},
						Fallback: []string{"sc.exe", "config", WindowsServiceName, "binPath=", cmdLine, "obj=", windowsServiceAccount, "start=", "auto", "DisplayName=", "Mako Daemon"},
					},
					{Argv: []string{"sc.exe", "failure", WindowsServiceName, "reset=", "60", "actions=", "restart/2000"}, IgnoreError: true},
					{Argv: []string{"sc.exe", "start", WindowsServiceName}},
				},
			}, nil
		}
		args := buildDaemonFlags(env, false, true)
		cmdLine := formatWindowsCommandLine(append([]string{bin}, args...)...)
		return ServicePlan{
			Action:      "install",
			OS:          "windows",
			Manager:     ServiceManagerSchtasks,
			ServiceName: WindowsTaskName,
			LogPath:     logPath,
			Binary:      bin,
			Args:        args,
			Content:     cmdLine,
			Commands: []ServiceCommand{
				{Argv: []string{"schtasks.exe", "/Create", "/F", "/TN", WindowsTaskName, "/SC", "ONLOGON", "/RL", "LIMITED", "/TR", cmdLine}},
				{Argv: []string{"schtasks.exe", "/Run", "/TN", WindowsTaskName}},
			},
		}, nil

	default:
		return ServicePlan{}, fmt.Errorf("OS service installation is not supported on %q (supported: linux, darwin, windows)", env.OS)
	}
}

// BuildUninstallPlan renders the platform-specific OS service uninstall plan for env.
func BuildUninstallPlan(env ServiceTargetEnv) (ServicePlan, error) {
	winMode, err := NormalizeWindowsServiceMode(env.WindowsMode)
	if err != nil {
		return ServicePlan{}, err
	}
	goos := strings.ToLower(strings.TrimSpace(env.OS))
	home := strings.TrimSpace(env.HomeDir)
	for _, field := range []struct{ name, val string }{
		{"home directory", home},
		{"XDG_CONFIG_HOME", env.XDGConfigHome},
	} {
		if err := rejectControlChars(field.name, field.val); err != nil {
			return ServicePlan{}, err
		}
	}

	switch goos {
	case "linux":
		if home == "" && strings.TrimSpace(env.XDGConfigHome) == "" {
			return ServicePlan{}, errors.New("home directory is required to resolve systemd user unit path")
		}
		cfgBase := strings.TrimSpace(env.XDGConfigHome)
		if cfgBase == "" {
			cfgBase = targetJoin("linux", home, ".config")
		}
		unitPath := targetJoin("linux", cfgBase, "systemd", "user", SystemdUnitName)
		return ServicePlan{
			Action:      "uninstall",
			OS:          "linux",
			Manager:     ServiceManagerSystemd,
			ServiceName: SystemdUnitName,
			UnitPath:    unitPath,
			Commands: []ServiceCommand{
				{Argv: []string{"systemctl", "--user", "disable", "--now", SystemdUnitName}, IgnoreError: true},
				{Argv: []string{"systemctl", "--user", "daemon-reload"}},
			},
		}, nil

	case "darwin":
		if home == "" {
			return ServicePlan{}, errors.New("home directory is required to resolve launchd LaunchAgent path")
		}
		unitPath := targetJoin("darwin", home, "Library", "LaunchAgents", LaunchdLabel+".plist")
		uid := env.UID
		if uid < 0 {
			uid = max(os.Getuid(), 0)
		}
		domain := fmt.Sprintf("gui/%d", uid)
		return ServicePlan{
			Action:      "uninstall",
			OS:          "darwin",
			Manager:     ServiceManagerLaunchd,
			ServiceName: LaunchdLabel,
			UnitPath:    unitPath,
			Commands: []ServiceCommand{
				{
					Argv:        []string{"launchctl", "bootout", domain + "/" + LaunchdLabel},
					Fallback:    []string{"launchctl", "unload", "-w", unitPath},
					IgnoreError: true,
				},
			},
		}, nil

	case "windows":
		switch winMode {
		case WindowsModeService:
			return ServicePlan{
				Action:      "uninstall",
				OS:          "windows",
				Manager:     ServiceManagerWinSCM,
				ServiceName: WindowsServiceName,
				Commands: []ServiceCommand{
					{Argv: []string{"sc.exe", "stop", WindowsServiceName}, IgnoreError: true},
					{Argv: []string{"sc.exe", "delete", WindowsServiceName}},
				},
			}, nil
		case WindowsModeTask:
			return ServicePlan{
				Action:      "uninstall",
				OS:          "windows",
				Manager:     ServiceManagerSchtasks,
				ServiceName: WindowsTaskName,
				Commands: []ServiceCommand{
					{Argv: []string{"schtasks.exe", "/End", "/TN", WindowsTaskName}, IgnoreError: true},
					{Argv: []string{"schtasks.exe", "/Delete", "/F", "/TN", WindowsTaskName}, IgnoreError: true},
				},
			}, nil
		default:
			cmds := []ServiceCommand{
				{Argv: []string{"schtasks.exe", "/End", "/TN", WindowsTaskName}, IgnoreError: true},
				{Argv: []string{"schtasks.exe", "/Delete", "/F", "/TN", WindowsTaskName}, IgnoreError: true},
			}
			if env.WindowsAdmin {
				cmds = append(cmds,
					ServiceCommand{Argv: []string{"sc.exe", "stop", WindowsServiceName}, IgnoreError: true},
					ServiceCommand{Argv: []string{"sc.exe", "delete", WindowsServiceName}, IgnoreError: true},
				)
			}
			return ServicePlan{
				Action:      "uninstall",
				OS:          "windows",
				Manager:     ServiceManagerSchtasks,
				ServiceName: WindowsTaskName,
				Commands:    cmds,
			}, nil
		}

	default:
		return ServicePlan{}, fmt.Errorf("OS service uninstallation is not supported on %q (supported: linux, darwin, windows)", env.OS)
	}
}

// quoteSystemdExecToken quotes an argument for systemd.service(5) ExecStart=,
// escaping C escapes (\ and "), unit specifiers (% -> %%), and command-line
// environment expansion ($ -> $$).
func quoteSystemdExecToken(s string) (string, error) {
	if strings.ContainsAny(s, "\r\n\x00") {
		return "", fmt.Errorf("systemd value %q contains newline or NUL", s)
	}
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '%':
			b.WriteString(`%%`)
		case '$':
			b.WriteString(`$$`)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String(), nil
}

// quoteSystemdEnvAssignment quotes a KEY=VALUE assignment for systemd.exec(5)
// Environment=, escaping C escapes (\ and ") and unit specifiers (% -> %%)
// WITHOUT doubling $ (systemd.exec(5) does not perform $ variable expansion in
// Environment= values).
func quoteSystemdEnvAssignment(s string) (string, error) {
	if strings.ContainsAny(s, "\r\n\x00") {
		return "", fmt.Errorf("systemd environment value %q contains newline or NUL", s)
	}
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '%':
			b.WriteString(`%%`)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String(), nil
}

func renderSystemdUnit(binary string, args []string, env ServiceTargetEnv) (string, error) {
	tokens := make([]string, 0, 1+len(args))
	qBin, err := quoteSystemdExecToken(binary)
	if err != nil {
		return "", err
	}
	tokens = append(tokens, qBin)
	for _, a := range args {
		qa, err := quoteSystemdExecToken(a)
		if err != nil {
			return "", err
		}
		tokens = append(tokens, qa)
	}

	var b strings.Builder
	b.WriteString("[Unit]\n")
	b.WriteString("Description=Mako terminal agent mesh daemon (makod)\n")
	b.WriteString("After=network-online.target\n")
	b.WriteString("Wants=network-online.target\n\n")
	b.WriteString("[Service]\n")
	b.WriteString("Type=simple\n")
	b.WriteString("ExecStart=" + strings.Join(tokens, " ") + "\n")
	b.WriteString("KillMode=process\n")
	b.WriteString("Restart=on-failure\n")
	b.WriteString("RestartSec=2\n")
	if isCustomMakoDir(env) {
		qEnv, err := quoteSystemdEnvAssignment("MAKO_HOME=" + env.MakoDir)
		if err != nil {
			return "", err
		}
		b.WriteString("Environment=" + qEnv + "\n")
	}
	b.WriteString("\n[Install]\n")
	b.WriteString("WantedBy=default.target\n")
	return b.String(), nil
}

func xmlEscapeString(s string) (string, error) {
	if strings.ContainsAny(s, "\x00") {
		return "", errors.New("plist string contains NUL byte")
	}
	var buf bytes.Buffer
	if err := xml.EscapeText(&buf, []byte(s)); err != nil {
		return "", err
	}
	return buf.String(), nil
}

func renderLaunchdPlist(binary string, args []string, env ServiceTargetEnv, logPath string) (string, error) {
	escLabel, err := xmlEscapeString(LaunchdLabel)
	if err != nil {
		return "", err
	}
	escLog, err := xmlEscapeString(logPath)
	if err != nil {
		return "", err
	}

	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	b.WriteString(`<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">` + "\n")
	b.WriteString(`<plist version="1.0">` + "\n")
	b.WriteString("<dict>\n")
	fmt.Fprintf(&b, "  <key>Label</key>\n  <string>%s</string>\n", escLabel)
	b.WriteString("  <key>ProgramArguments</key>\n  <array>\n")
	for _, tok := range append([]string{binary}, args...) {
		escTok, err := xmlEscapeString(tok)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&b, "    <string>%s</string>\n", escTok)
	}
	b.WriteString("  </array>\n")
	b.WriteString("  <key>RunAtLoad</key>\n  <true/>\n")
	b.WriteString("  <key>KeepAlive</key>\n  <dict>\n    <key>SuccessfulExit</key>\n    <false/>\n  </dict>\n")
	b.WriteString("  <key>AbandonProcessGroup</key>\n  <true/>\n")
	fmt.Fprintf(&b, "  <key>StandardOutPath</key>\n  <string>%s</string>\n", escLog)
	fmt.Fprintf(&b, "  <key>StandardErrorPath</key>\n  <string>%s</string>\n", escLog)
	if isCustomMakoDir(env) {
		escHome, err := xmlEscapeString(env.MakoDir)
		if err != nil {
			return "", err
		}
		b.WriteString("  <key>EnvironmentVariables</key>\n  <dict>\n")
		fmt.Fprintf(&b, "    <key>MAKO_HOME</key>\n    <string>%s</string>\n", escHome)
		b.WriteString("  </dict>\n")
	}
	b.WriteString("</dict>\n")
	b.WriteString("</plist>\n")
	return b.String(), nil
}

func formatWindowsCommandLine(argv ...string) string {
	parts := make([]string, 0, len(argv))
	for i, arg := range argv {
		if i == 0 || arg == "" || strings.ContainsAny(arg, " \t\"") {
			parts = append(parts, quoteWindowsArg(arg))
		} else {
			parts = append(parts, arg)
		}
	}
	return strings.Join(parts, " ")
}

func quoteWindowsArg(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	backslashes := 0
	for _, r := range s {
		switch r {
		case '\\':
			backslashes++
		case '"':
			b.WriteString(strings.Repeat(`\`, backslashes*2+1))
			b.WriteByte('"')
			backslashes = 0
		default:
			if backslashes > 0 {
				b.WriteString(strings.Repeat(`\`, backslashes))
				backslashes = 0
			}
			b.WriteRune(r)
		}
	}
	if backslashes > 0 {
		b.WriteString(strings.Repeat(`\`, backslashes*2))
	}
	b.WriteByte('"')
	return b.String()
}

func defaultLocalRunner(ctx context.Context, argv []string) ([]byte, error) {
	if len(argv) == 0 {
		return nil, errors.New("empty service command")
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := safeexec.Run(cmd)
	if err != nil {
		msg := strings.TrimSpace(out.String())
		if msg != "" {
			return out.Bytes(), fmt.Errorf("%s: %w (%s)", strings.Join(argv, " "), err, msg)
		}
		return out.Bytes(), fmt.Errorf("%s: %w", strings.Join(argv, " "), err)
	}
	return out.Bytes(), nil
}

func defaultSSHRunner(ctx context.Context, host config.SSHHost, script string, stdin io.Reader, rawCommand bool) ([]byte, error) {
	if !rawCommand {
		return sshremote.RunSSHStdin(ctx, host, "", script, stdin)
	}
	args, err := sshremote.BaseArgs(host, sshremote.Options{NoControlMaster: true})
	if err != nil {
		return nil, err
	}
	args = append(args, script)
	cmd := exec.CommandContext(ctx, sshremote.SSHBinary, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if stdin != nil {
		cmd.Stdin = stdin
	}
	if err := safeexec.Run(cmd); err != nil {
		return stdout.Bytes(), fmt.Errorf("%s", sshremote.CleanSSHError(stderr.String(), err))
	}
	return stdout.Bytes(), nil
}

func expandHomeWith(p, home string) string {
	if home == "" {
		return p
	}
	if p == "~" {
		return home
	}
	if strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		return filepath.Join(home, p[2:])
	}
	return p
}

func resolveLocalServiceUID(opts ServiceOptions) int {
	if opts.UID < 0 {
		return max(os.Getuid(), 0)
	}
	if opts.UID == 0 && !opts.UIDSet {
		return max(os.Getuid(), 0)
	}
	return opts.UID
}

func resolveLocalServiceEnv(opts ServiceOptions, needBinary bool) (ServiceTargetEnv, error) {
	goos := strings.ToLower(strings.TrimSpace(opts.GOOS))
	if goos == "" {
		goos = runtime.GOOS
	}
	home := strings.TrimSpace(opts.HomeDir)
	if home == "" {
		var err error
		home, err = os.UserHomeDir()
		if err != nil {
			return ServiceTargetEnv{}, fmt.Errorf("resolve home directory: %w", err)
		}
	}
	xdg := strings.TrimSpace(opts.XDGConfigHome)
	if xdg == "" && opts.HomeDir == "" && goos == runtime.GOOS {
		xdg = strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME"))
	}
	appData := strings.TrimSpace(opts.AppData)
	if appData == "" && opts.HomeDir == "" && goos == "windows" && runtime.GOOS == "windows" {
		appData = strings.TrimSpace(os.Getenv("APPDATA"))
	}
	programFiles := ""
	if goos == "windows" && runtime.GOOS == "windows" {
		programFiles = strings.TrimSpace(os.Getenv("ProgramFiles"))
	}

	makoDir := strings.TrimSpace(opts.Dir)
	if makoDir == "" && goos == runtime.GOOS && strings.TrimSpace(opts.HomeDir) == "" {
		if resolved, err := ResolveDir(""); err == nil {
			makoDir = resolved
		}
	}

	uid := resolveLocalServiceUID(opts)
	winAdmin := isCurrentProcessWindowsAdmin()
	if opts.WindowsAdminSet {
		winAdmin = opts.WindowsAdmin
	}

	bin := strings.TrimSpace(opts.Binary)
	if bin != "" {
		if err := rejectControlChars("makod binary path", bin); err != nil {
			return ServiceTargetEnv{}, err
		}
		if goos != "windows" {
			bin = expandHomeWith(bin, home)
		} else if bin == "~" || strings.HasPrefix(bin, "~/") || strings.HasPrefix(bin, `~\`) {
			bin = targetJoin("windows", home, strings.TrimLeft(bin[1:], `/\`))
		}
		if goos == runtime.GOOS {
			absBin, err := filepath.Abs(bin)
			if err != nil {
				return ServiceTargetEnv{}, fmt.Errorf("resolve binary path %q: %w", bin, err)
			}
			bin = absBin
		} else if goos != "windows" && runtime.GOOS != "windows" && !strings.HasPrefix(bin, "/") {
			absBin, err := filepath.Abs(bin)
			if err != nil {
				return ServiceTargetEnv{}, fmt.Errorf("resolve binary path %q: %w", bin, err)
			}
			bin = absBin
		}
	} else if needBinary {
		found, _, err := FindExecutable(StartOptions{SelfExe: opts.SelfExe})
		if err != nil {
			return ServiceTargetEnv{}, err
		}
		if absFound, aerr := filepath.Abs(found); aerr == nil {
			found = absFound
		}
		bin = found
	}

	env := ServiceTargetEnv{
		OS:                  goos,
		HomeDir:             home,
		MakoDir:             makoDir,
		XDGConfigHome:       xdg,
		AppData:             appData,
		ProgramFiles:        programFiles,
		UID:                 uid,
		Binary:              bin,
		MaxSessions:         opts.MaxSessions,
		MaxDetachedLogBytes: opts.MaxDetachedLogBytes,
		WindowsMode:         opts.WindowsMode,
		WindowsAdmin:        winAdmin,
	}
	if env.MakoDir == "" {
		env.MakoDir = defaultTargetMakoDir(env)
	}
	return env, nil
}

// InstallService configures and enables makod as an OS service locally or over SSH.
func InstallService(ctx context.Context, opts ServiceOptions) (ServicePlan, error) {
	if opts.SSH != nil {
		return installServiceRemote(ctx, *opts.SSH, opts)
	}
	env, err := resolveLocalServiceEnv(opts, true)
	if err != nil {
		return ServicePlan{}, err
	}
	plan, err := BuildInstallPlan(env)
	if err != nil {
		return ServicePlan{}, err
	}
	plan.DryRun = opts.DryRun
	if opts.DryRun {
		return plan, nil
	}

	runner := opts.LocalRunner
	isRealOSRun := runner == nil
	if runner == nil {
		runner = defaultLocalRunner
	}

	// Stop any existing unmanaged local daemon holding makod.lock so the newly
	// installed/restarted OS service does not collide with ErrInUse and crash-loop.
	if err := stopExistingLocalDaemonBeforeInstall(ctx, env, isRealOSRun); err != nil {
		return plan, err
	}

	if plan.UnitPath != "" {
		unitPath := filepath.FromSlash(plan.UnitPath)
		if err := os.MkdirAll(filepath.Dir(unitPath), 0o755); err != nil {
			return plan, fmt.Errorf("create service unit directory: %w", err)
		}
		if err := writeAtomicFile(unitPath, []byte(plan.Content), 0o644); err != nil {
			return plan, fmt.Errorf("write service unit %s: %w", unitPath, err)
		}
	}
	if plan.OS == "darwin" && plan.LogPath != "" {
		_ = os.MkdirAll(filepath.Dir(filepath.FromSlash(plan.LogPath)), 0o700)
	}

	if plan.Manager == ServiceManagerWinSCM {
		if err := installWindowsSCMLocal(ctx, runner, plan, isRealOSRun); err != nil {
			return plan, err
		}
		return plan, nil
	}

	if err := runLocalPlanCommands(ctx, runner, plan.Commands); err != nil {
		return plan, err
	}

	if err := verifyLocalServiceStarted(ctx, runner, env, plan, isRealOSRun); err != nil {
		return plan, err
	}
	if plan.OS == "linux" {
		if warn := checkAndEnableLinuxLingerLocal(ctx, runner, env); warn != "" {
			plan.Warnings = append(plan.Warnings, warn)
		}
	}
	return plan, nil
}

func stopExistingLocalDaemonBeforeInstall(ctx context.Context, env ServiceTargetEnv, isRealOSRun bool) error {
	if env.MakoDir == "" {
		return nil
	}
	if !isRealOSRun {
		// In cross-OS / hermetic tests, stop a real helper daemon only if one
		// actually holds makod.lock in env.MakoDir.
		held, _ := LockStatus(env.MakoDir)
		if !held {
			return nil
		}
	} else {
		st, err := Inspect(ctx, env.MakoDir, "")
		if err != nil || !st.Running {
			return nil
		}
	}
	stopCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if _, err := Stop(stopCtx, StopOptions{Dir: env.MakoDir}); err != nil {
		return fmt.Errorf("stop existing running makod in %s before service install: %w", env.MakoDir, err)
	}
	return nil
}

func verifyLocalServiceStarted(ctx context.Context, runner LocalCommandRunner, env ServiceTargetEnv, plan ServicePlan, isRealOSRun bool) error {
	if plan.OS == "linux" {
		if !isRealOSRun {
			out, err := runner(ctx, []string{"systemctl", "--user", "is-active", SystemdUnitName})
			if err != nil {
				state := strings.TrimSpace(string(out))
				if state != "" {
					return fmt.Errorf("makod.service failed to start (state: %s): %w", state, err)
				}
				return fmt.Errorf("makod.service failed to start: %w", err)
			}
			return nil
		}
	}
	if !isRealOSRun {
		return nil
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		if plan.OS == "linux" {
			out, aerr := runner(ctx, []string{"systemctl", "--user", "is-active", SystemdUnitName})
			state := strings.TrimSpace(string(out))
			if state == "failed" {
				return fmt.Errorf("makod.service entered failed state immediately after start (%v)", aerr)
			}
		}
		if env.MakoDir != "" {
			if st, ierr := Inspect(ctx, env.MakoDir, ""); ierr == nil && st.Running {
				return nil
			}
		}
		if time.Now().After(deadline) {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(120 * time.Millisecond):
		}
	}
	return fmt.Errorf("%s service %s did not start makod in %s (check %s)", plan.Manager, plan.ServiceName, env.MakoDir, plan.LogPath)
}

func checkAndEnableLinuxLingerLocal(ctx context.Context, runner LocalCommandRunner, env ServiceTargetEnv) string {
	userArg := strconv.Itoa(max(env.UID, 0))
	out, err := runner(ctx, []string{"loginctl", "show-user", userArg, "-p", "Linger"})
	text := strings.TrimSpace(string(out))
	if err == nil {
		if text == "" || strings.Contains(strings.ToLower(text), "linger=yes") {
			return ""
		}
	}
	if _, eerr := runner(ctx, []string{"loginctl", "enable-linger", userArg}); eerr == nil {
		return ""
	}
	return linuxLingerWarning
}

// installWindowsSCMLocal installs or updates the Windows SCM service safely:
//   - creates under NT AUTHORITY\LocalService (never LocalSystem);
//   - if the service already exists, stops it, waits for STOPPED, and updates
//     in-place via `sc.exe config` (avoiding ERROR_SERVICE_MARKED_FOR_DELETE 1072);
//   - if marked for deletion from a recent uninstall, waits briefly and retries create;
//   - if a newly created service fails to start, deletes it so no orphan auto-start
//     service remains registered.
func installWindowsSCMLocal(ctx context.Context, runner LocalCommandRunner, plan ServicePlan, waitReal bool) error {
	createArgv := []string{
		"sc.exe", "create", WindowsServiceName,
		"binPath=", plan.Content,
		"obj=", windowsServiceAccount,
		"start=", "auto",
		"DisplayName=", "Mako Daemon",
	}
	configArgv := []string{
		"sc.exe", "config", WindowsServiceName,
		"binPath=", plan.Content,
		"obj=", windowsServiceAccount,
		"start=", "auto",
		"DisplayName=", "Mako Daemon",
	}

	createdNew := false
	out, err := runner(ctx, createArgv)
	if err == nil {
		createdNew = true
	} else {
		low := strings.ToLower(string(out) + " " + err.Error())
		if strings.Contains(low, "1072") || strings.Contains(low, "marked for deletion") {
			if werr := waitWindowsSCMDeletedLocal(ctx, runner, waitReal); werr != nil {
				return werr
			}
			if _, cerr := runner(ctx, createArgv); cerr != nil {
				return cerr
			}
			createdNew = true
		} else {
			_, _ = runner(ctx, []string{"sc.exe", "stop", WindowsServiceName})
			if werr := waitWindowsSCMStoppedLocal(ctx, runner, waitReal); werr != nil {
				return werr
			}
			if _, cfgErr := runner(ctx, configArgv); cfgErr != nil {
				return cfgErr
			}
		}
	}

	_, _ = runner(ctx, []string{"sc.exe", "failure", WindowsServiceName, "reset=", "60", "actions=", "restart/2000"})

	if _, serr := runner(ctx, []string{"sc.exe", "start", WindowsServiceName}); serr != nil {
		if createdNew {
			_, _ = runner(ctx, []string{"sc.exe", "stop", WindowsServiceName})
			_, _ = runner(ctx, []string{"sc.exe", "delete", WindowsServiceName})
		}
		return serr
	}

	if waitReal {
		if verr := verifyWindowsSCMRunningLocal(ctx, runner); verr != nil {
			if createdNew {
				_, _ = runner(ctx, []string{"sc.exe", "stop", WindowsServiceName})
				_, _ = runner(ctx, []string{"sc.exe", "delete", WindowsServiceName})
			}
			return verr
		}
	}
	return nil
}

func waitWindowsSCMDeletedLocal(ctx context.Context, runner LocalCommandRunner, waitReal bool) error {
	attempts := 3
	if waitReal {
		attempts = 25
	}
	for range attempts {
		out, err := runner(ctx, []string{"sc.exe", "query", WindowsServiceName})
		low := strings.ToLower(string(out))
		if err != nil || !strings.Contains(low, "state") || strings.Contains(low, "1060") {
			return nil
		}
		if waitReal {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(200 * time.Millisecond):
			}
		}
	}
	return errors.New("timed out waiting for previous makod Windows service deletion to complete")
}

func waitWindowsSCMStoppedLocal(ctx context.Context, runner LocalCommandRunner, waitReal bool) error {
	attempts := 3
	if waitReal {
		attempts = 50
	}
	for range attempts {
		out, err := runner(ctx, []string{"sc.exe", "query", WindowsServiceName})
		low := strings.ToLower(string(out))
		if err != nil || !strings.Contains(low, "state") || strings.Contains(low, "stopped") {
			return nil
		}
		if waitReal {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(200 * time.Millisecond):
			}
		}
	}
	return errors.New("timed out waiting for existing makod Windows service to stop")
}

func verifyWindowsSCMRunningLocal(ctx context.Context, runner LocalCommandRunner) error {
	deadline := time.Now().Add(5 * time.Second)
	for {
		out, err := runner(ctx, []string{"sc.exe", "query", WindowsServiceName})
		low := strings.ToLower(string(out))
		if err != nil {
			return fmt.Errorf("query makod Windows service after start: %w", err)
		}
		if strings.Contains(low, "running") {
			return nil
		}
		if strings.Contains(low, "stopped") {
			return errors.New("makod Windows service exited immediately after start")
		}
		if time.Now().After(deadline) {
			return errors.New("timed out waiting for makod Windows service to enter RUNNING state")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(150 * time.Millisecond):
		}
	}
}

// UninstallService disables and removes the makod OS service locally or over SSH.
func UninstallService(ctx context.Context, opts ServiceOptions) (ServicePlan, error) {
	if opts.SSH != nil {
		return uninstallServiceRemote(ctx, *opts.SSH, opts)
	}
	env, err := resolveLocalServiceEnv(opts, false)
	if err != nil {
		return ServicePlan{}, err
	}
	plan, err := BuildUninstallPlan(env)
	if err != nil {
		return ServicePlan{}, err
	}
	plan.DryRun = opts.DryRun
	if opts.DryRun {
		return plan, nil
	}

	runner := opts.LocalRunner
	if runner == nil {
		runner = defaultLocalRunner
	}

	switch plan.OS {
	case "linux":
		// 1. disable --now (best-effort), 2. remove unit file, 3. daemon-reload
		if len(plan.Commands) > 0 {
			_ = runLocalPlanCommands(ctx, runner, plan.Commands[:1])
		}
		if plan.UnitPath != "" {
			if err := os.Remove(filepath.FromSlash(plan.UnitPath)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return plan, fmt.Errorf("remove service unit %s: %w", plan.UnitPath, err)
			}
		}
		if len(plan.Commands) > 1 {
			if err := runLocalPlanCommands(ctx, runner, plan.Commands[1:]); err != nil {
				return plan, err
			}
		}
	case "darwin":
		if err := runLocalPlanCommands(ctx, runner, plan.Commands); err != nil {
			return plan, err
		}
		if plan.UnitPath != "" {
			if err := os.Remove(filepath.FromSlash(plan.UnitPath)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return plan, fmt.Errorf("remove LaunchAgent %s: %w", plan.UnitPath, err)
			}
		}
	default:
		if err := runLocalPlanCommands(ctx, runner, plan.Commands); err != nil {
			return plan, err
		}
	}
	return plan, nil
}

func runLocalPlanCommands(ctx context.Context, runner LocalCommandRunner, cmds []ServiceCommand) error {
	for _, step := range cmds {
		_, err := runner(ctx, step.Argv)
		if err != nil && len(step.Fallback) > 0 {
			_, err = runner(ctx, step.Fallback)
		}
		if err != nil && !step.IgnoreError {
			return err
		}
	}
	return nil
}

func writeAtomicFile(dest string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(dest)
	f, err := os.CreateTemp(dir, ".makod-service-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, werr := f.Write(data)
	cerr := f.Close()
	if werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Chmod(tmp, perm)
	}
	if werr == nil {
		werr = os.Rename(tmp, dest)
	}
	if werr != nil {
		_ = os.Remove(tmp)
	}
	return werr
}

func remoteProbePOSIXScript(explicitBin string) string {
	var b strings.Builder
	b.WriteString(sshremote.RemotePathPrelude)
	b.WriteString(`; _os="$(uname -s 2>/dev/null || true)"; printf 'OS=%s\n' "$_os"; `)
	b.WriteString(`printf 'HOME=%s\n' "$HOME"; `)
	b.WriteString(`printf 'UID=%s\n' "$(id -u 2>/dev/null || echo 0)"; `)
	b.WriteString(`printf 'XDG=%s\n' "$XDG_CONFIG_HOME"; `)
	b.WriteString(`printf 'MAKO_HOME=%s\n' "$MAKO_HOME"; `)
	if bin := strings.TrimSpace(explicitBin); bin != "" {
		fmt.Fprintf(&b, `_mb=%s; %s; printf 'MAKOD_EXPLICIT=%%s\n' "$_mb"; ([ -f "$_mb" ] && [ -x "$_mb" ] && printf 'MAKOD=%%s\n' "$_mb") || true`,
			sshremote.ShellQuote(bin), sshremote.ShellExpandRemotePath("_mb", `"$HOME"`))
		return b.String()
	}
	b.WriteString(`_mb=''; `)
	b.WriteString(`for _cand in "$HOME/.mako/bin/makod" "$HOME/.local/bin/makod" "$(command -v makod 2>/dev/null || true)" "$HOME/go/bin/makod"; do `)
	b.WriteString(`if [ -n "$_cand" ] && [ -f "$_cand" ] && [ -x "$_cand" ]; then _mb="$_cand"; break; fi; done; `)
	b.WriteString(`if [ -z "$_mb" ] && [ "$_os" = "Darwin" ]; then `)
	b.WriteString(`for _cand in "$HOME/Applications/Mako.app/Contents/MacOS/makod" "$HOME/Applications/mako.app/Contents/MacOS/makod" "/Applications/Mako.app/Contents/MacOS/makod" "/Applications/mako.app/Contents/MacOS/makod"; do `)
	b.WriteString(`if [ -f "$_cand" ] && [ -x "$_cand" ]; then _mb="$_cand"; break; fi; done; fi; `)
	b.WriteString(`[ -n "$_mb" ] && printf 'MAKOD=%s\n' "$_mb" || true`)
	return b.String()
}

// encodePowerShellCommand wraps a PowerShell script as a UTF-16LE base64
// -EncodedCommand invocation so no cmd.exe or PowerShell metacharacters can
// ever appear on the remote SSH command line.
func encodePowerShellCommand(script string) string {
	u16 := utf16.Encode([]rune(script))
	raw := make([]byte, len(u16)*2)
	for i, code := range u16 {
		binary.LittleEndian.PutUint16(raw[i*2:], code)
	}
	return "powershell.exe -NoProfile -NonInteractive -EncodedCommand " + base64.StdEncoding.EncodeToString(raw)
}

func psBase64Expr(s string) string {
	return "(_s '" + base64.StdEncoding.EncodeToString([]byte(s)) + "')"
}

const psStringHelperPrelude = "function _s([string]$b) { [Text.Encoding]::UTF8.GetString([Convert]::FromBase64String($b)) }; "

func remoteProbeWindowsPowerShell(explicitBin string) string {
	var ps strings.Builder
	ps.WriteString(`$ErrorActionPreference='SilentlyContinue'; `)
	ps.WriteString(psStringHelperPrelude)
	ps.WriteString(`Write-Output 'OS=windows'; `)
	ps.WriteString(`Write-Output ('HOME=' + $env:USERPROFILE); `)
	ps.WriteString(`Write-Output ('APPDATA=' + $env:APPDATA); `)
	ps.WriteString(`Write-Output ('PROGRAMFILES=' + $env:ProgramFiles); `)
	ps.WriteString(`Write-Output ('MAKO_HOME=' + $env:MAKO_HOME); `)
	ps.WriteString(`$p = New-Object Security.Principal.WindowsPrincipal([Security.Principal.WindowsIdentity]::GetCurrent()); `)
	ps.WriteString(`if ($p.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) { Write-Output 'ADMIN=1' } else { Write-Output 'ADMIN=0' }; `)
	if bin := strings.TrimSpace(explicitBin); bin != "" {
		fmt.Fprintf(&ps, `$b = %s; if ($b.StartsWith('~/') -or $b.StartsWith('~\')) { $b = Join-Path $env:USERPROFILE $b.Substring(2) }; Write-Output ('MAKOD_EXPLICIT=' + $b); if (Test-Path -LiteralPath $b -PathType Leaf) { Write-Output ('MAKOD=' + $b) }`, psBase64Expr(bin))
	} else {
		ps.WriteString(`$cands = @( (Join-Path $env:USERPROFILE '.mako\bin\makod.exe'), (Join-Path $env:USERPROFILE '.local\bin\makod.exe') ); `)
		ps.WriteString(`$gc = Get-Command makod.exe -ErrorAction SilentlyContinue; if ($gc -and $gc.Source) { $cands += $gc.Source }; `)
		ps.WriteString(`$cands += (Join-Path $env:USERPROFILE 'go\bin\makod.exe'); `)
		ps.WriteString(`foreach ($c in $cands) { if ($c -and (Test-Path -LiteralPath $c -PathType Leaf)) { Write-Output ('MAKOD=' + $c); break } }`)
	}
	return encodePowerShellCommand(ps.String())
}

func validateRemoteExplicitBinary(bin string) error {
	if bin == "" {
		return nil
	}
	if err := rejectControlChars("remote makod binary path", bin); err != nil {
		return err
	}
	if strings.HasPrefix(bin, "/") || strings.HasPrefix(bin, "~/") || strings.HasPrefix(bin, `~\`) || isWindowsDriveAbs(bin) || isWindowsUNCAbs(bin) {
		return nil
	}
	return fmt.Errorf("remote --binary path %q must be an absolute path (or start with ~/...)", bin)
}

func probeRemoteServiceEnv(ctx context.Context, host config.SSHHost, opts ServiceOptions, runner RemoteSSHRunner, needBinary bool) (ServiceTargetEnv, error) {
	if err := host.Validate(); err != nil {
		return ServiceTargetEnv{}, err
	}
	explicitBin := strings.TrimSpace(opts.Binary)
	if explicitBin == "" {
		explicitBin = strings.TrimSpace(host.RemoteBinary)
	}
	if err := validateRemoteExplicitBinary(explicitBin); err != nil {
		return ServiceTargetEnv{}, err
	}

	out, err := runner(ctx, host, remoteProbePOSIXScript(explicitBin), nil, false)
	parsed := parseRemoteServiceProbe(string(out))
	if err != nil || parsed.OS == "" || parsed.OS == "windows" {
		// Fall back to Windows OpenSSH PowerShell probe via UTF-16LE -EncodedCommand.
		if winOut, werr := runner(ctx, host, remoteProbeWindowsPowerShell(explicitBin), nil, true); werr == nil {
			winParsed := parseRemoteServiceProbe(string(winOut))
			if winParsed.OS == "windows" {
				parsed = winParsed
				err = nil
			}
		}
	}
	if err != nil {
		return ServiceTargetEnv{}, fmt.Errorf("probe remote host %s: %w", host.DisplayAddr(), err)
	}
	if parsed.OS == "" {
		return ServiceTargetEnv{}, fmt.Errorf("could not determine remote OS on %s", host.DisplayAddr())
	}

	bin := parsed.MakodPath
	if bin == "" && opts.DryRun && parsed.ExplicitPath != "" {
		bin = parsed.ExplicitPath
	}
	if needBinary && bin == "" {
		if explicitBin != "" {
			return ServiceTargetEnv{}, fmt.Errorf("remote makod binary not found at %q on %s", explicitBin, host.DisplayAddr())
		}
		return ServiceTargetEnv{}, fmt.Errorf("remote makod binary not found on %s (checked ~/.mako/bin/makod, ~/.local/bin/makod, and PATH; run `mako ssh install %s` first)", host.DisplayAddr(), host.DisplayAddr())
	}

	if opts.WindowsAdminSet {
		parsed.WindowsAdmin = opts.WindowsAdmin
	}
	parsed.Binary = bin
	parsed.MaxSessions = opts.MaxSessions
	parsed.MaxDetachedLogBytes = opts.MaxDetachedLogBytes
	parsed.WindowsMode = opts.WindowsMode
	if parsed.MakoDir == "" {
		parsed.MakoDir = defaultTargetMakoDir(parsed.ServiceTargetEnv)
	}
	return parsed.ServiceTargetEnv, nil
}

type remoteProbeData struct {
	ServiceTargetEnv
	MakodPath    string
	ExplicitPath string
}

func parseRemoteServiceProbe(raw string) remoteProbeData {
	var d remoteProbeData
	for line := range strings.SplitSeq(raw, "\n") {
		line = strings.TrimSpace(line)
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		v = strings.TrimSpace(v)
		switch k {
		case "OS":
			low := strings.ToLower(v)
			switch {
			case low == "linux":
				d.OS = "linux"
			case low == "darwin":
				d.OS = "darwin"
			case low == "windows" || low == "windows_nt" || strings.HasPrefix(low, "mingw") || strings.HasPrefix(low, "msys") || strings.HasPrefix(low, "cygwin"):
				d.OS = "windows"
			default:
				d.OS = low
			}
		case "HOME":
			d.HomeDir = v
		case "UID":
			if n, err := strconv.Atoi(v); err == nil {
				d.UID = n
			}
		case "XDG":
			d.XDGConfigHome = v
		case "APPDATA":
			d.AppData = v
		case "PROGRAMFILES":
			d.ProgramFiles = v
		case "MAKO_HOME":
			d.MakoDir = v
		case "ADMIN":
			d.WindowsAdmin = v == "1" || strings.EqualFold(v, "true")
		case "MAKOD":
			d.MakodPath = v
		case "MAKOD_EXPLICIT":
			d.ExplicitPath = v
		}
	}
	return d
}

func shellQuoteArgv(argv []string) string {
	quoted := make([]string, len(argv))
	for i, a := range argv {
		quoted[i] = sshremote.ShellQuote(a)
	}
	return strings.Join(quoted, " ")
}

func buildPOSIXCommandScript(cmds []ServiceCommand) string {
	var lines []string
	lines = append(lines, "set -e")
	for _, step := range cmds {
		primary := shellQuoteArgv(step.Argv)
		switch {
		case len(step.Fallback) > 0 && step.IgnoreError:
			lines = append(lines, fmt.Sprintf("(%s || %s || true)", primary, shellQuoteArgv(step.Fallback)))
		case len(step.Fallback) > 0:
			lines = append(lines, fmt.Sprintf("(%s || %s)", primary, shellQuoteArgv(step.Fallback)))
		case step.IgnoreError:
			lines = append(lines, fmt.Sprintf("(%s >/dev/null 2>&1 || true)", primary))
		default:
			lines = append(lines, primary)
		}
	}
	return strings.Join(lines, "\n")
}

func buildPOSIXStopExistingMakodSnippet(env ServiceTargetEnv, plan ServicePlan) string {
	if env.MakoDir == "" {
		return ""
	}
	var b strings.Builder
	qMakoDir := sshremote.ShellQuote(env.MakoDir)
	qBinDir := sshremote.ShellQuote(path.Dir(plan.Binary))
	fmt.Fprintf(&b, "_mhome=%s\n_bdir=%s\n", qMakoDir, qBinDir)
	if plan.OS == "linux" {
		fmt.Fprintf(&b, "(systemctl --user stop %s >/dev/null 2>&1 || true)\n", sshremote.ShellQuote(SystemdUnitName))
	}
	b.WriteString(`if [ -x "$_bdir/mako" ]; then (MAKO_HOME="$_mhome" "$_bdir/mako" daemon stop >/dev/null 2>&1 || true); `)
	b.WriteString(`elif command -v mako >/dev/null 2>&1; then (MAKO_HOME="$_mhome" mako daemon stop >/dev/null 2>&1 || true); fi` + "\n")
	b.WriteString(`if [ -f "$_mhome/makod.lock" ]; then
  _lpid="$(tr -d '[:space:]' < "$_mhome/makod.lock" 2>/dev/null || true)"
  case "$_lpid" in
    ''|*[!0-9]*) ;;
    *)
      _pcomm="$(ps -p "$_lpid" -o comm= 2>/dev/null || true)"
      case "$_pcomm" in
        *makod*)
          kill -TERM "$_lpid" 2>/dev/null || true
          _i=0
          while [ "$_i" -lt 30 ] && kill -0 "$_lpid" 2>/dev/null; do
            sleep 0.1 2>/dev/null || sleep 1
            _i=$((_i + 1))
          done
          ;;
      esac
      ;;
  esac
fi
`)
	return b.String()
}

const psStopExistingMakodHelper = `
function _stopUnmanagedMakod([string]$makoDir, [string]$makodBin) {
  if ([string]::IsNullOrWhiteSpace($makoDir)) { return }
  $binDir = Split-Path -Parent $makodBin
  $makoCli = Join-Path $binDir 'mako.exe'
  if (Test-Path -LiteralPath $makoCli -PathType Leaf) {
    $psi = New-Object System.Diagnostics.ProcessStartInfo
    $psi.FileName = $makoCli
    $psi.Arguments = 'daemon stop'
    $psi.UseShellExecute = $false
    $psi.CreateNoWindow = $true
    $psi.EnvironmentVariables['MAKO_HOME'] = $makoDir
    try {
      $p = [System.Diagnostics.Process]::Start($psi)
      if ($null -ne $p) { $null = $p.WaitForExit(5000) }
    } catch {}
  }
  $lockPath = Join-Path $makoDir 'makod.lock'
  if (Test-Path -LiteralPath $lockPath -PathType Leaf) {
    $locked = $false
    try {
      $fs = [System.IO.File]::Open($lockPath, [System.IO.FileMode]::Open, [System.IO.FileAccess]::ReadWrite, [System.IO.FileShare]::None)
      $fs.Close()
    } catch { $locked = $true }
    if ($locked) {
      $rawPid = (Get-Content -LiteralPath $lockPath -ErrorAction SilentlyContinue | Out-String).Trim()
      $parsedPid = 0
      if ([int]::TryParse($rawPid, [ref]$parsedPid) -and $parsedPid -gt 0) {
        $proc = Get-Process -Id $parsedPid -ErrorAction SilentlyContinue
        if ($null -ne $proc -and $proc.ProcessName -ieq 'makod') {
          Stop-Process -Id $parsedPid -Force -ErrorAction SilentlyContinue
          for ($i = 0; $i -lt 25; $i++) {
            if (-not (Get-Process -Id $parsedPid -ErrorAction SilentlyContinue)) { break }
            Start-Sleep -Milliseconds 150
          }
        }
      }
    }
  }
}
`

const psRunScHelper = `
function _runSc([string]$rawArgs) {
  $psi = New-Object System.Diagnostics.ProcessStartInfo
  $psi.FileName = Join-Path $env:SystemRoot 'System32\sc.exe'
  $psi.Arguments = $rawArgs
  $psi.UseShellExecute = $false
  $psi.RedirectStandardOutput = $true
  $psi.RedirectStandardError = $true
  $psi.CreateNoWindow = $true
  $p = [System.Diagnostics.Process]::Start($psi)
  $out = $p.StandardOutput.ReadToEnd() + "` + "`n" + `" + $p.StandardError.ReadToEnd()
  $p.WaitForExit()
  return @{ Code = $p.ExitCode; Output = $out }
}
`

// buildWindowsRemoteInstallPowerShell generates a UTF-16LE -EncodedCommand
// PowerShell script that installs makod without cmd.exe escaping or
// PowerShell 5.1 native-argument quote stripping.
func buildWindowsRemoteInstallPowerShell(env ServiceTargetEnv, plan ServicePlan) string {
	var ps strings.Builder
	ps.WriteString("$ErrorActionPreference = 'Stop'; ")
	ps.WriteString(psStringHelperPrelude)
	ps.WriteString(psStopExistingMakodHelper)
	fmt.Fprintf(&ps, "$bin = %s; $makoDir = %s; ", psBase64Expr(plan.Binary), psBase64Expr(env.MakoDir))

	if plan.Manager == ServiceManagerWinSCM {
		ps.WriteString(psRunScHelper)
		createArgs := formatWindowsCommandLine("create", WindowsServiceName, "binPath=", plan.Content, "obj=", windowsServiceAccount, "start=", "auto", "DisplayName=", "Mako Daemon")
		configArgs := formatWindowsCommandLine("config", WindowsServiceName, "binPath=", plan.Content, "obj=", windowsServiceAccount, "start=", "auto", "DisplayName=", "Mako Daemon")
		failureArgs := formatWindowsCommandLine("failure", WindowsServiceName, "reset=", "60", "actions=", "restart/2000")
		stopArgs := formatWindowsCommandLine("stop", WindowsServiceName)
		startArgs := formatWindowsCommandLine("start", WindowsServiceName)
		deleteArgs := formatWindowsCommandLine("delete", WindowsServiceName)

		fmt.Fprintf(&ps, "$createArgs = %s; $configArgs = %s; $failureArgs = %s; $stopArgs = %s; $startArgs = %s; $deleteArgs = %s; ",
			psBase64Expr(createArgs), psBase64Expr(configArgs), psBase64Expr(failureArgs),
			psBase64Expr(stopArgs), psBase64Expr(startArgs), psBase64Expr(deleteArgs))

		ps.WriteString(`
_stopUnmanagedMakod $makoDir $bin
$createdNew = $false
$res = _runSc $createArgs
if ($res.Code -eq 0) {
  $createdNew = $true
} elseif ($res.Code -eq 1072 -or $res.Output -match '1072') {
  for ($i = 0; $i -lt 30; $i++) {
    if (-not (Get-Service -Name 'makod' -ErrorAction SilentlyContinue)) { break }
    Start-Sleep -Milliseconds 200
  }
  $res = _runSc $createArgs
  if ($res.Code -ne 0) { throw ("sc.exe create failed (" + $res.Code + "): " + $res.Output.Trim()) }
  $createdNew = $true
} else {
  $null = _runSc $stopArgs
  for ($i = 0; $i -lt 50; $i++) {
    $svc = Get-Service -Name 'makod' -ErrorAction SilentlyContinue
    if ($null -eq $svc -or $svc.Status -eq 'Stopped') { break }
    Start-Sleep -Milliseconds 200
  }
  $cfg = _runSc $configArgs
  if ($cfg.Code -ne 0) { throw ("sc.exe config failed (" + $cfg.Code + "): " + $cfg.Output.Trim()) }
}
$null = _runSc $failureArgs
$st = _runSc $startArgs
if ($st.Code -ne 0) {
  if ($createdNew) { $null = _runSc $stopArgs; $null = _runSc $deleteArgs }
  throw ("sc.exe start failed (" + $st.Code + "): " + $st.Output.Trim())
}
for ($i = 0; $i -lt 40; $i++) {
  $svc = Get-Service -Name 'makod' -ErrorAction SilentlyContinue
  if ($null -ne $svc -and $svc.Status -eq 'Running') { exit 0 }
  if ($null -ne $svc -and $svc.Status -eq 'Stopped') { break }
  Start-Sleep -Milliseconds 150
}
if ($createdNew) { $null = _runSc $stopArgs; $null = _runSc $deleteArgs }
throw 'makod Windows service did not stay in Running state after start'
`)
		return encodePowerShellCommand(ps.String())
	}

	argStr := ""
	if len(plan.Args) > 0 {
		parts := make([]string, len(plan.Args))
		for i, a := range plan.Args {
			if a == "" || strings.ContainsAny(a, " \t\"") {
				parts[i] = quoteWindowsArg(a)
			} else {
				parts[i] = a
			}
		}
		argStr = strings.Join(parts, " ")
	}
	fmt.Fprintf(&ps, "$tn = %s; $argStr = %s; ", psBase64Expr(WindowsTaskName), psBase64Expr(argStr))
	ps.WriteString(`
$existing = Get-ScheduledTask -TaskName $tn -ErrorAction SilentlyContinue
if ($null -ne $existing) {
  Stop-ScheduledTask -TaskName $tn -ErrorAction SilentlyContinue | Out-Null
}
_stopUnmanagedMakod $makoDir $bin
$userId = [Security.Principal.WindowsIdentity]::GetCurrent().Name
$actParams = @{ Executable = $bin }
if ($argStr.Length -gt 0) { $actParams['Argument'] = $argStr }
$action = New-ScheduledTaskAction @actParams
$trigger = New-ScheduledTaskTrigger -AtLogOn -User $userId
$settings = New-ScheduledTaskSettingsSet -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries -ExecutionTimeLimit ([TimeSpan]::Zero) -RestartCount 3 -RestartInterval (New-TimeSpan -Minutes 1)
$principal = New-ScheduledTaskPrincipal -UserId $userId -LogonType Interactive -RunLevel Limited
Register-ScheduledTask -TaskName $tn -Action $action -Trigger $trigger -Settings $settings -Principal $principal -Force | Out-Null
Start-ScheduledTask -TaskName $tn
Start-Sleep -Milliseconds 300
$info = Get-ScheduledTaskInfo -TaskName $tn -ErrorAction SilentlyContinue
if ($null -ne $info -and $info.LastTaskResult -ne 0 -and $info.LastTaskResult -ne 267009) {
  throw ("Scheduled Task " + $tn + " failed immediately with result " + $info.LastTaskResult)
}
`)
	return encodePowerShellCommand(ps.String())
}

func buildWindowsRemoteUninstallPowerShell(env ServiceTargetEnv, plan ServicePlan) string {
	winMode, _ := NormalizeWindowsServiceMode(env.WindowsMode)
	var ps strings.Builder
	ps.WriteString("$ErrorActionPreference = 'Stop'; ")
	ps.WriteString(psStringHelperPrelude)

	if winMode == WindowsModeService {
		ps.WriteString(psRunScHelper)
		stopArgs := formatWindowsCommandLine("stop", WindowsServiceName)
		deleteArgs := formatWindowsCommandLine("delete", WindowsServiceName)
		fmt.Fprintf(&ps, "$stopArgs = %s; $deleteArgs = %s; ", psBase64Expr(stopArgs), psBase64Expr(deleteArgs))
		ps.WriteString(`
$null = _runSc $stopArgs
for ($i = 0; $i -lt 40; $i++) {
  $svc = Get-Service -Name 'makod' -ErrorAction SilentlyContinue
  if ($null -eq $svc -or $svc.Status -eq 'Stopped') { break }
  Start-Sleep -Milliseconds 150
}
$del = _runSc $deleteArgs
if ($del.Code -ne 0 -and $del.Code -ne 1060) {
  throw ("sc.exe delete failed (" + $del.Code + "): " + $del.Output.Trim())
}
`)
		return encodePowerShellCommand(ps.String())
	}

	fmt.Fprintf(&ps, "$tn = %s; ", psBase64Expr(WindowsTaskName))
	ps.WriteString(`
$t = Get-ScheduledTask -TaskName $tn -ErrorAction SilentlyContinue
if ($null -ne $t) {
  Stop-ScheduledTask -TaskName $tn -ErrorAction SilentlyContinue | Out-Null
  Unregister-ScheduledTask -TaskName $tn -Confirm:$false | Out-Null
}
`)
	if winMode == WindowsModeAuto && env.WindowsAdmin {
		ps.WriteString(psRunScHelper)
		stopArgs := formatWindowsCommandLine("stop", WindowsServiceName)
		deleteArgs := formatWindowsCommandLine("delete", WindowsServiceName)
		fmt.Fprintf(&ps, "$stopArgs = %s; $deleteArgs = %s; ", psBase64Expr(stopArgs), psBase64Expr(deleteArgs))
		ps.WriteString(`
if (Get-Service -Name 'makod' -ErrorAction SilentlyContinue) {
  $null = _runSc $stopArgs
  $null = _runSc $deleteArgs
}
`)
	}
	return encodePowerShellCommand(ps.String())
}

func installServiceRemote(ctx context.Context, host config.SSHHost, opts ServiceOptions) (ServicePlan, error) {
	runner := opts.SSHRunner
	if runner == nil {
		runner = defaultSSHRunner
	}
	env, err := probeRemoteServiceEnv(ctx, host, opts, runner, true)
	if err != nil {
		return ServicePlan{}, err
	}
	plan, err := BuildInstallPlan(env)
	if err != nil {
		return ServicePlan{}, err
	}
	plan.Host = host.DisplayAddr()
	plan.DryRun = opts.DryRun
	if opts.DryRun {
		return plan, nil
	}

	if plan.OS == "windows" {
		if _, err := runner(ctx, host, buildWindowsRemoteInstallPowerShell(env, plan), nil, true); err != nil {
			return plan, fmt.Errorf("remote windows service install on %s: %w", host.DisplayAddr(), err)
		}
		return plan, nil
	}

	var script strings.Builder
	script.WriteString("set -e\n")
	if plan.OS == "darwin" && plan.LogPath != "" {
		fmt.Fprintf(&script, "mkdir -p -- %s\n", sshremote.ShellQuote(path.Dir(plan.LogPath)))
	}
	if plan.UnitPath != "" {
		unitDir := path.Dir(plan.UnitPath)
		fmt.Fprintf(&script, "_unit=%s\nmkdir -p -- %s\n_tmp=\"${_unit}.tmp.$$\"\ntrap 'rm -f \"$_tmp\"' EXIT\ncat > \"$_tmp\"\nchmod 644 \"$_tmp\"\nmv -f -- \"$_tmp\" \"$_unit\"\ntrap - EXIT\n",
			sshremote.ShellQuote(plan.UnitPath), sshremote.ShellQuote(unitDir))
	}
	script.WriteString(buildPOSIXStopExistingMakodSnippet(env, plan))
	script.WriteString(buildPOSIXCommandScript(plan.Commands) + "\n")
	if plan.OS == "linux" {
		fmt.Fprintf(&script, `(sleep 0.2 2>/dev/null || sleep 1)
if ! systemctl --user is-active --quiet %s; then
  systemctl --user status --no-pager %s >&2 || true
  exit 1
fi
if command -v loginctl >/dev/null 2>&1; then
  _linger="$(loginctl show-user "$(id -un)" -p Linger 2>/dev/null || true)"
  case "$_linger" in
    *Linger=yes*) ;;
    *)
      if ! loginctl enable-linger "$(id -un)" >/dev/null 2>&1; then
        printf 'MAKO_WARN=linger_disabled\n'
      fi
      ;;
  esac
fi
`, sshremote.ShellQuote(SystemdUnitName), sshremote.ShellQuote(SystemdUnitName))
	}

	out, err := runner(ctx, host, script.String(), strings.NewReader(plan.Content), false)
	if err != nil {
		return plan, fmt.Errorf("remote service install on %s: %w", host.DisplayAddr(), err)
	}
	if strings.Contains(string(out), "MAKO_WARN=linger_disabled") {
		plan.Warnings = append(plan.Warnings, linuxLingerWarning)
	}
	return plan, nil
}

func uninstallServiceRemote(ctx context.Context, host config.SSHHost, opts ServiceOptions) (ServicePlan, error) {
	runner := opts.SSHRunner
	if runner == nil {
		runner = defaultSSHRunner
	}
	env, err := probeRemoteServiceEnv(ctx, host, opts, runner, false)
	if err != nil {
		return ServicePlan{}, err
	}
	plan, err := BuildUninstallPlan(env)
	if err != nil {
		return ServicePlan{}, err
	}
	plan.Host = host.DisplayAddr()
	plan.DryRun = opts.DryRun
	if opts.DryRun {
		return plan, nil
	}

	if plan.OS == "windows" {
		if _, err := runner(ctx, host, buildWindowsRemoteUninstallPowerShell(env, plan), nil, true); err != nil {
			return plan, fmt.Errorf("remote windows service uninstall on %s: %w", host.DisplayAddr(), err)
		}
		return plan, nil
	}

	var script strings.Builder
	script.WriteString("set -e\n")
	switch plan.OS {
	case "linux":
		if len(plan.Commands) > 0 {
			script.WriteString(buildPOSIXCommandScript(plan.Commands[:1]) + "\n")
		}
		if plan.UnitPath != "" {
			fmt.Fprintf(&script, "rm -f -- %s\n", sshremote.ShellQuote(plan.UnitPath))
		}
		if len(plan.Commands) > 1 {
			script.WriteString(buildPOSIXCommandScript(plan.Commands[1:]) + "\n")
		}
	default:
		script.WriteString(buildPOSIXCommandScript(plan.Commands) + "\n")
		if plan.UnitPath != "" {
			fmt.Fprintf(&script, "rm -f -- %s\n", sshremote.ShellQuote(plan.UnitPath))
		}
	}

	if _, err := runner(ctx, host, script.String(), nil, false); err != nil {
		return plan, fmt.Errorf("remote service uninstall on %s: %w", host.DisplayAddr(), err)
	}
	return plan, nil
}
