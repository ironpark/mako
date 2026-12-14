package daemonctl

import (
	"bytes"
	"context"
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
	MakoDir             string // target MAKO_HOME (defaults to <HomeDir>/.mako)
	XDGConfigHome       string // optional XDG_CONFIG_HOME on Linux
	UID                 int    // numeric UID on macOS (for launchctl gui/<uid>)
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
	// GOOS overrides runtime.GOOS for local operations (used in cross-OS tests).
	GOOS string
	// UID overrides os.Getuid() on macOS (used in tests). Negative uses os.Getuid().
	UID int
	// MaxSessions forwards -max-sessions into the installed service when > 0.
	MaxSessions int
	// MaxDetachedLogBytes forwards -max-detached-log-bytes into the installed service when > 0.
	MaxDetachedLogBytes int64
	// WindowsMode selects "auto" (default), "service" (sc.exe), or "task" (schtasks.exe).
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

func isCustomMakoDir(goos, homeDir, makoDir string) bool {
	makoDir = strings.TrimSpace(makoDir)
	if makoDir == "" {
		return false
	}
	if strings.TrimSpace(homeDir) == "" {
		return true
	}
	def := targetJoin(goos, homeDir, ".mako")
	if goos == "windows" {
		norm := func(p string) string {
			p = strings.ReplaceAll(strings.TrimSpace(p), "/", `\`)
			return strings.ToLower(strings.TrimRight(p, `\`))
		}
		return norm(makoDir) != norm(def)
	}
	return path.Clean(makoDir) != path.Clean(def)
}

func buildDaemonFlags(env ServiceTargetEnv, includeWinSvcFlag, includeMakoHomeFlag bool) []string {
	var args []string
	if includeWinSvcFlag {
		args = append(args, "-windows-service")
	}
	if includeMakoHomeFlag && isCustomMakoDir(env.OS, env.HomeDir, env.MakoDir) {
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
	bin := strings.TrimSpace(env.Binary)
	if bin == "" {
		return ServicePlan{}, errors.New("makod binary path is required to install service")
	}
	if strings.ContainsAny(bin, "\r\n\x00") {
		return ServicePlan{}, errors.New("makod binary path contains invalid control characters")
	}
	home := strings.TrimSpace(env.HomeDir)
	makoDir := strings.TrimSpace(env.MakoDir)
	if makoDir == "" && home != "" {
		makoDir = targetJoin(goos, home, ".mako")
	}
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
		content, err := renderSystemdUnit(bin, args, home, makoDir)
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
				{Argv: []string{"systemctl", "--user", "enable", "--now", SystemdUnitName}},
			},
		}, nil

	case "darwin":
		if home == "" {
			return ServicePlan{}, errors.New("home directory is required to resolve launchd LaunchAgent path")
		}
		unitPath := targetJoin("darwin", home, "Library", "LaunchAgents", LaunchdLabel+".plist")
		logPath := targetJoin("darwin", makoDir, LogFileName)
		args := buildDaemonFlags(env, false, false)
		content, err := renderLaunchdPlist(bin, args, home, makoDir, logPath)
		if err != nil {
			return ServicePlan{}, err
		}
		domain := fmt.Sprintf("gui/%d", max(env.UID, 0))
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
		useSCM := winMode == WindowsModeService || (winMode == WindowsModeAuto && env.WindowsAdmin)
		logPath := ""
		if makoDir != "" {
			logPath = targetJoin("windows", makoDir, LogFileName)
		}
		if useSCM {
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
					{Argv: []string{"sc.exe", "stop", WindowsServiceName}, IgnoreError: true},
					{Argv: []string{"sc.exe", "delete", WindowsServiceName}, IgnoreError: true},
					{Argv: []string{"sc.exe", "create", WindowsServiceName, "binPath=", cmdLine, "start=", "auto", "DisplayName=", "Mako Daemon"}},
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
		domain := fmt.Sprintf("gui/%d", max(env.UID, 0))
		return ServicePlan{
			Action:      "uninstall",
			OS:          "darwin",
			Manager:     ServiceManagerLaunchd,
			ServiceName: LaunchdLabel,
			UnitPath:    unitPath,
			Commands: []ServiceCommand{
				{
					Argv:        []string{"launchctl", "bootout", domain, unitPath},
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
			manager := ServiceManagerSchtasks
			svcName := WindowsTaskName
			if env.WindowsAdmin {
				manager = ServiceManagerWinSCM
				svcName = WindowsServiceName
			}
			var cmds []ServiceCommand
			if env.WindowsAdmin {
				cmds = append(cmds,
					ServiceCommand{Argv: []string{"sc.exe", "stop", WindowsServiceName}, IgnoreError: true},
					ServiceCommand{Argv: []string{"sc.exe", "delete", WindowsServiceName}, IgnoreError: true},
				)
			}
			cmds = append(cmds,
				ServiceCommand{Argv: []string{"schtasks.exe", "/End", "/TN", WindowsTaskName}, IgnoreError: true},
				ServiceCommand{Argv: []string{"schtasks.exe", "/Delete", "/F", "/TN", WindowsTaskName}, IgnoreError: true},
			)
			return ServicePlan{
				Action:      "uninstall",
				OS:          "windows",
				Manager:     manager,
				ServiceName: svcName,
				Commands:    cmds,
			}, nil
		}

	default:
		return ServicePlan{}, fmt.Errorf("OS service uninstallation is not supported on %q (supported: linux, darwin, windows)", env.OS)
	}
}

func quoteSystemdToken(s string) (string, error) {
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

func renderSystemdUnit(binary string, args []string, homeDir, makoDir string) (string, error) {
	tokens := make([]string, 0, 1+len(args))
	qBin, err := quoteSystemdToken(binary)
	if err != nil {
		return "", err
	}
	tokens = append(tokens, qBin)
	for _, a := range args {
		qa, err := quoteSystemdToken(a)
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
	if isCustomMakoDir("linux", homeDir, makoDir) {
		qEnv, err := quoteSystemdToken("MAKO_HOME=" + makoDir)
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

func renderLaunchdPlist(binary string, args []string, homeDir, makoDir, logPath string) (string, error) {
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
	if isCustomMakoDir("darwin", homeDir, makoDir) {
		escHome, err := xmlEscapeString(makoDir)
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

func resolveLocalServiceEnv(opts ServiceOptions, needBinary bool) (ServiceTargetEnv, error) {
	goos := strings.TrimSpace(opts.GOOS)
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
	makoDir := strings.TrimSpace(opts.Dir)
	if makoDir == "" {
		if resolved, err := ResolveDir(""); err == nil {
			makoDir = resolved
		} else {
			makoDir = filepath.Join(home, ".mako")
		}
	}
	xdg := strings.TrimSpace(opts.XDGConfigHome)
	if xdg == "" && opts.HomeDir == "" {
		xdg = strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME"))
	}
	uid := opts.UID
	if uid < 0 {
		uid = os.Getuid()
	}
	winAdmin := isCurrentProcessWindowsAdmin()
	if opts.WindowsAdminSet {
		winAdmin = opts.WindowsAdmin
	}

	bin := strings.TrimSpace(opts.Binary)
	if bin == "" && needBinary {
		found, _, err := FindExecutable(StartOptions{SelfExe: opts.SelfExe})
		if err != nil {
			return ServiceTargetEnv{}, err
		}
		bin = found
	}
	if bin != "" && filepath.IsAbs(bin) {
		bin = filepath.Clean(bin)
	}

	return ServiceTargetEnv{
		OS:                  goos,
		HomeDir:             home,
		MakoDir:             makoDir,
		XDGConfigHome:       xdg,
		UID:                 uid,
		Binary:              bin,
		MaxSessions:         opts.MaxSessions,
		MaxDetachedLogBytes: opts.MaxDetachedLogBytes,
		WindowsMode:         opts.WindowsMode,
		WindowsAdmin:        winAdmin,
	}, nil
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
	if runner == nil {
		runner = defaultLocalRunner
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

	if err := runLocalPlanCommands(ctx, runner, plan.Commands); err != nil {
		// On Windows in auto mode, if sc.exe failed even when elevation was reported,
		// fall back cleanly to a user-level schtasks ONLOGON task.
		winMode, _ := NormalizeWindowsServiceMode(opts.WindowsMode)
		if plan.OS == "windows" && plan.Manager == ServiceManagerWinSCM && winMode == WindowsModeAuto {
			env.WindowsMode = WindowsModeTask
			fallbackPlan, ferr := BuildInstallPlan(env)
			if ferr == nil {
				if rerr := runLocalPlanCommands(ctx, runner, fallbackPlan.Commands); rerr == nil {
					return fallbackPlan, nil
				}
			}
		}
		return plan, err
	}
	return plan, nil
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
		fmt.Fprintf(&b, `_mb=%s; %s; printf 'MAKOD_EXPLICIT=%%s\n' "$_mb"; [ -f "$_mb" ] && [ -x "$_mb" ] && printf 'MAKOD=%%s\n' "$_mb"`,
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

func remoteProbeWindowsPowerShell(explicitBin string) string {
	var ps strings.Builder
	ps.WriteString(`$ErrorActionPreference='SilentlyContinue'; `)
	ps.WriteString(`Write-Output 'OS=windows'; `)
	ps.WriteString(`Write-Output ('HOME=' + $env:USERPROFILE); `)
	ps.WriteString(`Write-Output ('MAKO_HOME=' + $env:MAKO_HOME); `)
	ps.WriteString(`$p = New-Object Security.Principal.WindowsPrincipal([Security.Principal.WindowsIdentity]::GetCurrent()); `)
	ps.WriteString(`if ($p.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) { Write-Output 'ADMIN=1' } else { Write-Output 'ADMIN=0' }; `)
	if bin := strings.TrimSpace(explicitBin); bin != "" {
		escaped := strings.ReplaceAll(bin, "'", "''")
		fmt.Fprintf(&ps, `$b = '%s'; if ($b.StartsWith('~/') -or $b.StartsWith('~\')) { $b = Join-Path $env:USERPROFILE $b.Substring(2) }; Write-Output ('MAKOD_EXPLICIT=' + $b); if (Test-Path -LiteralPath $b -PathType Leaf) { Write-Output ('MAKOD=' + $b) }`, escaped)
	} else {
		ps.WriteString(`$cands = @( (Join-Path $env:USERPROFILE '.mako\bin\makod.exe'), (Join-Path $env:USERPROFILE '.local\bin\makod.exe') ); `)
		ps.WriteString(`$gc = Get-Command makod.exe -ErrorAction SilentlyContinue; if ($gc -and $gc.Source) { $cands += $gc.Source }; `)
		ps.WriteString(`$cands += (Join-Path $env:USERPROFILE 'go\bin\makod.exe'); `)
		ps.WriteString(`foreach ($c in $cands) { if ($c -and (Test-Path -LiteralPath $c -PathType Leaf)) { Write-Output ('MAKOD=' + $c); break } }`)
	}
	return `powershell -NoProfile -NonInteractive -Command "` + strings.ReplaceAll(ps.String(), `"`, `\"`) + `"`
}

func probeRemoteServiceEnv(ctx context.Context, host config.SSHHost, opts ServiceOptions, runner RemoteSSHRunner, needBinary bool) (ServiceTargetEnv, error) {
	if err := host.Validate(); err != nil {
		return ServiceTargetEnv{}, err
	}
	explicitBin := strings.TrimSpace(opts.Binary)
	if explicitBin == "" {
		explicitBin = strings.TrimSpace(host.RemoteBinary)
	}

	out, err := runner(ctx, host, remoteProbePOSIXScript(explicitBin), nil, false)
	parsed := parseRemoteServiceProbe(string(out))
	if err != nil || parsed.OS == "" || parsed.OS == "windows" {
		// Fall back to Windows OpenSSH PowerShell probe.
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

func buildWindowsRemotePowerShell(cmds []ServiceCommand) string {
	var lines []string
	lines = append(lines, "$ErrorActionPreference = 'Stop'")
	for _, step := range cmds {
		quoted := make([]string, len(step.Argv))
		for i, a := range step.Argv {
			quoted[i] = "'" + strings.ReplaceAll(a, "'", "''") + "'"
		}
		call := "& " + quoted[0]
		if len(quoted) > 1 {
			call += " " + strings.Join(quoted[1:], " ")
		}
		if step.IgnoreError {
			lines = append(lines, fmt.Sprintf("try { %s | Out-Null } catch {}; $global:LASTEXITCODE = 0", call))
		} else {
			lines = append(lines, fmt.Sprintf("%s; if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }", call))
		}
	}
	script := strings.Join(lines, "; ")
	return `powershell -NoProfile -NonInteractive -Command "` + strings.ReplaceAll(script, `"`, `\"`) + `"`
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
		if _, err := runner(ctx, host, buildWindowsRemotePowerShell(plan.Commands), nil, true); err != nil {
			winMode, _ := NormalizeWindowsServiceMode(opts.WindowsMode)
			if plan.Manager == ServiceManagerWinSCM && winMode == WindowsModeAuto {
				env.WindowsMode = WindowsModeTask
				if fallbackPlan, ferr := BuildInstallPlan(env); ferr == nil {
					fallbackPlan.Host = host.DisplayAddr()
					if _, rerr := runner(ctx, host, buildWindowsRemotePowerShell(fallbackPlan.Commands), nil, true); rerr == nil {
						return fallbackPlan, nil
					}
				}
			}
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
	script.WriteString(buildPOSIXCommandScript(plan.Commands))

	if _, err := runner(ctx, host, script.String(), strings.NewReader(plan.Content), false); err != nil {
		return plan, fmt.Errorf("remote service install on %s: %w", host.DisplayAddr(), err)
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
		if _, err := runner(ctx, host, buildWindowsRemotePowerShell(plan.Commands), nil, true); err != nil {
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
