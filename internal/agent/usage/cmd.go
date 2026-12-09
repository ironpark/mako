package usage

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/sys/safeexec"
)

const (
	// maxUsageSubprocessOutputBytes caps stdout and stderr individually at 1 MiB
	// to match internal/agent/probe.go.
	maxUsageSubprocessOutputBytes = 1 << 20
	usageSubprocessWaitDelay      = 250 * time.Millisecond
)

type cmdOutput struct {
	Stdout   string
	Stderr   string
	ExitCode int
	Err      error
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

// runBoundedCommand executes bin with args and child env under strict timeout,
// WaitDelay, process-group kill, and 1 MiB per-stream output bounds matching
// internal/agent/probe.go:880-944.
func runBoundedCommand(ctx context.Context, bin string, args []string, env map[string]string) cmdOutput {
	if ctx == nil {
		ctx = context.Background()
	}
	effectiveEnv := agent.BuildChildEnv(os.Environ(), env)
	execPath, err := lookPathWithEnv(bin, effectiveEnv)
	if err != nil {
		return cmdOutput{ExitCode: -1, Err: err}
	}

	cmd := exec.CommandContext(ctx, execPath, args...)
	cmd.WaitDelay = usageSubprocessWaitDelay
	configureUsageCmd(cmd)
	cmd.Env = effectiveEnv
	stdout := &boundedBuffer{limit: maxUsageSubprocessOutputBytes}
	stderr := &boundedBuffer{limit: maxUsageSubprocessOutputBytes}
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	err = safeexec.Run(cmd)
	exitCode := 0
	if err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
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
	return cmdOutput{
		Stdout:   stdout.String(),
		Stderr:   stderr.String(),
		ExitCode: exitCode,
		Err:      err,
	}
}

// lookPathWithEnv resolves program against the PATH carried in effectiveEnv
// when program contains no path separator.
func lookPathWithEnv(program string, effectiveEnv []string) (string, error) {
	if program == "" {
		return "", errors.New("usage: empty program")
	}
	if strings.ContainsRune(program, filepath.Separator) || strings.Contains(program, "/") {
		return program, nil
	}
	pathVal := ""
	for _, kv := range effectiveEnv {
		if k, v, ok := strings.Cut(kv, "="); ok && strings.EqualFold(k, "PATH") {
			pathVal = v
		}
	}
	if pathVal == "" {
		return exec.LookPath(program)
	}
	for _, dir := range filepath.SplitList(pathVal) {
		if dir == "" {
			dir = "."
		}
		candidate := filepath.Join(dir, program)
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			if found, err := exec.LookPath(candidate); err == nil {
				return found, nil
			}
		}
	}
	return exec.LookPath(program)
}
