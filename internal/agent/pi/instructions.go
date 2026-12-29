package pi

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/ironpark/mako/internal/agent"
)

const (
	appendSystemPromptFlag      = "--append-system-prompt"
	maxUserInstructionFileBytes = 512 << 10
	// Conservative caps below Linux's 128 KiB MAX_ARG_STRLEN and Windows'
	// 32,767 UTF-16 code unit CreateProcess command-line limit.
	maxUnixArgBytes        = 112 * 1024
	maxWindowsCmdLineUnits = 24 * 1024
)

// targetGOOS is runtime.GOOS; overridden in tests to exercise Windows guards on Unix.
var targetGOOS = runtime.GOOS

// InstructionDelivery reports that pi, omo, and omp accept appended system
// instructions natively via --append-system-prompt.
func (*Agent) InstructionDelivery() agent.InstructionDelivery {
	return agent.DeliverySystemAppend
}

// InstructionDeliveryDetail describes pi/omo/omp's native instruction flag.
func (*Agent) InstructionDeliveryDetail() string {
	return appendSystemPromptFlag
}

type promptSpan struct {
	start, end int
	raw        string
}

func (a *Agent) takesNextValue(name string) bool {
	return (a.PinFlag != "" && name == a.PinFlag) ||
		(a.PromptFlag != "" && name == a.PromptFlag) ||
		slices.Contains(a.Values, name) ||
		slices.Contains(a.ResumeFlags, name) ||
		slices.Contains(a.PickerValues, name) ||
		slices.Contains(a.Inputs, name)
}

// WithInstructions appends composed instructions via --append-system-prompt
// for pi, omo, and omp. If l.Command already passes --append-system-prompt
// (before "--"), the last user value is merged ahead of text (reading its
// bounded contents when it resolves to an existing regular file) and duplicate
// flags are collapsed into one.
//
// Returns false without mutating l.Command when text is empty, when launching
// through a Windows .cmd/.bat batch shim, when an existing
// --append-system-prompt flag lacks its operand or references an unreadable,
// non-regular, or oversized file, or when the resulting argument / Windows
// command line exceeds safe OS limits.
func (a *Agent) WithInstructions(l *agent.Launch, text, _ string) bool {
	if l == nil || len(l.Command) == 0 || strings.TrimSpace(text) == "" {
		return false
	}
	if targetGOOS == "windows" && isWindowsBatchShim(l.Command[0]) {
		return false
	}

	args := l.Command[1:]
	var spans []promptSpan
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		switch {
		case arg == appendSystemPromptFlag:
			if i+1 >= len(args) {
				return false
			}
			spans = append(spans, promptSpan{start: i, end: i + 2, raw: args[i+1]})
			i++
		case strings.HasPrefix(arg, appendSystemPromptFlag+"="):
			spans = append(spans, promptSpan{
				start: i,
				end:   i + 1,
				raw:   strings.TrimPrefix(arg, appendSystemPromptFlag+"="),
			})
		case strings.HasPrefix(arg, "-") && !strings.Contains(arg, "=") && a.takesNextValue(arg):
			if i+1 < len(args) {
				i++
			}
		}
	}

	merged := text
	if len(spans) > 0 {
		existing, err := resolvePiAppendPrompt(spans[len(spans)-1].raw, l.Env, l.Dir)
		if err != nil {
			return false
		}
		if strings.TrimSpace(existing) != "" {
			merged = strings.TrimRight(existing, "\r\n") + "\n\n" + text
		}
	}

	var out []string
	if len(spans) == 0 {
		out = make([]string, 0, len(l.Command)+2)
		out = append(out, l.Command[0], appendSystemPromptFlag, merged)
		out = append(out, args...)
	} else {
		out = make([]string, 0, len(l.Command)+2)
		out = append(out, l.Command[0])
		pos := 0
		for idx, sp := range spans {
			out = append(out, args[pos:sp.start]...)
			if idx == 0 {
				out = append(out, appendSystemPromptFlag, merged)
			}
			pos = sp.end
		}
		out = append(out, args[pos:]...)
	}

	if !fitsArgvLimits(out, merged) {
		return false
	}
	l.Command = out
	return true
}

// resolvePiAppendPrompt interprets an existing --append-system-prompt operand:
// if it resolves (via workDir or child HOME) to an existing regular file, it
// returns the file's bounded contents; if it does not resolve to an existing
// path, it returns raw as literal inline text. Existing non-regular files,
// unreadable files, and files exceeding maxUserInstructionFileBytes fail closed.
func resolvePiAppendPrompt(raw string, env map[string]string, workDir string) (string, error) {
	if strings.TrimSpace(raw) == "" || strings.ContainsAny(raw, "\x00\r\n") {
		return raw, nil
	}
	p := strings.TrimSpace(raw)
	if strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		home := strings.TrimSpace(agent.LookupChildEnv(env, "HOME"))
		if home == "" {
			home = strings.TrimSpace(agent.LookupChildEnv(env, "USERPROFILE"))
		}
		if home == "" {
			home, _ = os.UserHomeDir()
		}
		if home == "" {
			return raw, nil
		}
		p = filepath.Join(home, p[2:])
	}
	if !filepath.IsAbs(p) {
		if strings.TrimSpace(workDir) == "" {
			return raw, nil
		}
		p = filepath.Join(workDir, p)
	}

	info, err := os.Stat(p)
	if err != nil {
		if errors.Is(err, os.ErrPermission) {
			return "", err
		}
		return raw, nil
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("instruction file is not a regular file")
	}
	if info.Size() > maxUserInstructionFileBytes {
		return "", errors.New("instruction file exceeds size limit")
	}

	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !fi.Mode().IsRegular() {
		return "", errors.New("instruction file is not a regular file")
	}
	if fi.Size() > maxUserInstructionFileBytes {
		return "", errors.New("instruction file exceeds size limit")
	}

	body, err := io.ReadAll(io.LimitReader(f, maxUserInstructionFileBytes+1))
	if err != nil {
		return "", err
	}
	if len(body) > maxUserInstructionFileBytes {
		return "", errors.New("instruction file exceeds size limit")
	}
	body = bytes.TrimPrefix(body, []byte("\xef\xbb\xbf"))
	return string(body), nil
}

func isWindowsBatchShim(argv0 string) bool {
	p := strings.TrimSpace(argv0)
	if i := strings.LastIndexAny(p, `/\`); i >= 0 {
		p = p[i+1:]
	}
	ext := strings.ToLower(filepath.Ext(p))
	return ext == ".cmd" || ext == ".bat"
}

func fitsArgvLimits(cmd []string, encodedArg string) bool {
	if targetGOOS == "windows" {
		return windowsCmdLineUTF16Len(cmd) <= maxWindowsCmdLineUnits
	}
	return len(encodedArg) <= maxUnixArgBytes
}

func windowsCmdLineUTF16Len(args []string) int {
	total := 0
	for i, a := range args {
		if i > 0 {
			total++ // separating space
		}
		total += windowsEscapedArgUTF16Len(a)
	}
	return total
}

// windowsEscapedArgUTF16Len computes the length in UTF-16 code units of s after
// Windows CreateProcess / syscall.EscapeArg quoting.
func windowsEscapedArgUTF16Len(s string) int {
	if len(s) == 0 {
		return 2 // ""
	}
	hasSpace := strings.ContainsAny(s, " \t")
	n := 0
	if hasSpace {
		n += 2 // surrounding quotes
	}
	slashes := 0
	for _, r := range s {
		switch r {
		case '\\':
			slashes++
			n++
		case '"':
			n += slashes + 2
			slashes = 0
		default:
			slashes = 0
			if r > 0xFFFF {
				n += 2
			} else {
				n++
			}
		}
	}
	if hasSpace {
		n += slashes
	}
	return n
}
