package safeexec

import (
	"cmp"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
)

// FindBinary locates program on PATH, then in standard per-OS installer and
// language-manager directories, and in any caller-supplied home-relative dirs
// (searched first before system/shared folders). Every candidate is verified
// with CheckExecutable so unrunnable files or broken #! scripts are skipped.
func FindBinary(program string, dirs ...string) (string, error) {
	path, err := exec.LookPath(program)
	if err == nil {
		if checkErr := CheckExecutable(path); checkErr == nil {
			return path, nil
		} else if strings.ContainsAny(program, `/\`) {
			return "", checkErr
		}
		err = exec.ErrNotFound
	} else if strings.ContainsAny(program, `/\`) {
		return "", err
	}
	home, _ := os.UserHomeDir()
	for _, dir := range installDirs(runtime.GOOS, home, os.Getenv, dirs) {
		for _, name := range programFiles(runtime.GOOS, program, os.Getenv) {
			if p := filepath.Join(dir, name); runnable(p) {
				return p, nil
			}
		}
	}
	return "", err
}

// installDirs returns the directories to search for a binary: caller dirs
// under home first, then OS-specific native/package-manager/Node paths.
func installDirs(goos, home string, env func(string) string, dirs []string) []string {
	var out []string
	under := func(base string, rel ...string) {
		if base != "" {
			out = append(out, filepath.Join(append([]string{base}, rel...)...))
		}
	}
	for _, d := range dirs {
		under(home, d)
	}
	if makoHome := env("MAKO_HOME"); makoHome != "" {
		out = append(out, filepath.Join(makoHome, "bin"))
	}
	switch goos {
	case "darwin":
		under(home, "Library", "Application Support", "mako", "bin")
	case "windows":
		under(env("APPDATA"), "mako", "bin")
	default:
		under(cmp.Or(env("XDG_CONFIG_HOME"), filepath.Join(home, ".config")), "mako", "bin")
	}
	under(home, ".mako", "bin")
	if goos == "windows" {
		under(home, ".local", "bin")
		under(env("APPDATA"), "npm")
		under(env("LOCALAPPDATA"), "pnpm")
		under(env("LOCALAPPDATA"), "Volta", "bin")
		under(home, ".bun", "bin")
		under(home, "scoop", "shims")
		under(env("ProgramData"), "chocolatey", "bin")
		under(env("LOCALAPPDATA"), "Microsoft", "WinGet", "Links")
		under(env("ProgramFiles"), "nodejs")
		under(home, ".cargo", "bin")
		return out
	}
	under(home, ".local", "bin")
	if goos == "darwin" {
		out = append(out, "/opt/homebrew/bin")
	}
	out = append(out, "/usr/local/bin")
	if goos == "linux" {
		out = append(out, "/home/linuxbrew/.linuxbrew/bin", "/snap/bin")
		under(home, ".linuxbrew", "bin")
	}
	under(home, ".bun", "bin")
	under(home, ".volta", "bin")
	under(home, ".npm-global", "bin")
	under(cmp.Or(env("PNPM_HOME"), pnpmHome(goos, home)))
	under(home, ".cargo", "bin")
	// nvm's newest Node.js, and fnm's default.
	versions, _ := filepath.Glob(filepath.Join(cmp.Or(env("NVM_DIR"), filepath.Join(home, ".nvm")), "versions", "node", "*", "bin"))
	slices.SortFunc(versions, func(a, b string) int { return slices.Compare(nodeVersion(b), nodeVersion(a)) })
	out = append(out, versions...)
	under(fnmDir(goos, home, env), "aliases", "default", "bin")
	return out
}

func pnpmHome(goos, home string) string {
	if goos == "darwin" {
		return filepath.Join(home, "Library", "pnpm")
	}
	return filepath.Join(home, ".local", "share", "pnpm")
}

func fnmDir(goos, home string, env func(string) string) string {
	if dir := env("FNM_DIR"); dir != "" {
		return dir
	}
	if goos == "darwin" {
		return filepath.Join(home, "Library", "Application Support", "fnm")
	}
	return filepath.Join(cmp.Or(env("XDG_DATA_HOME"), filepath.Join(home, ".local", "share")), "fnm")
}

func nodeVersion(bin string) []int {
	var v []int
	for part := range strings.SplitSeq(strings.TrimPrefix(filepath.Base(filepath.Dir(bin)), "v"), ".") {
		n, _ := strconv.Atoi(part)
		v = append(v, n)
	}
	return v
}

func programFiles(goos, program string, env func(string) string) []string {
	if goos != "windows" || filepath.Ext(program) != "" {
		return []string{program}
	}
	var out []string
	for ext := range strings.SplitSeq(strings.ToLower(cmp.Or(env("PATHEXT"), windowsExts)), ";") {
		if ext != "" {
			out = append(out, program+ext)
		}
	}
	return out
}

const windowsExts = ".com;.exe;.bat;.cmd"

func runnable(path string) bool {
	return CheckExecutable(path) == nil
}

// ProgramName returns program's base name without its directory or Windows
// executable extension (e.g. claude for C:\...\npm\claude.cmd).
func ProgramName(program string) string {
	base := filepath.Base(program)
	if ext := strings.ToLower(filepath.Ext(base)); ext != "" && slices.Contains(strings.Split(windowsExts+";.ps1", ";"), ext) {
		return strings.TrimSuffix(base, filepath.Ext(base))
	}
	return base
}
