package helper

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/ironpark/mako/internal/sys/safeexec"
	"github.com/ironpark/mako/internal/wire/agentcli"
)

const (
	agyDeliverTimeout    = 10 * time.Second
	sidecarMaxUnauthTry  = 3
	sidecarUnauthBackoff = 200 * time.Millisecond
)

var (
	errSidecarUnauthorized      = errors.New("unauthorized sidecar subscription")
	errSidecarDeliveryUncertain = errors.New("delivery uncertain after process start")
)

type sidecarDeliverFunc func(ctx context.Context, conversationID, title, text string, env map[string]string) error

type sidecarRetryPolicy struct {
	initial        time.Duration
	max            time.Duration
	maxMissing     time.Duration
	unauthBackoff  time.Duration
	maxUnauthRetry int
}

// RunAgySidecar runs inside Antigravity's sidecar supervisor, bridging Mako
// messages from agent-cli.sock into agy conversations via `agy agentapi send-message`.
func RunAgySidecar(args []string, stderr io.Writer) error {
	if len(args) != 1 || args[0] == "" {
		return errors.New("expected agent CLI socket path")
	}
	return runAgySidecarLoop(context.Background(), args[0], deliverAgyMessage, stderr, sidecarRetryPolicy{
		initial:        2 * time.Second,
		max:            30 * time.Second,
		maxMissing:     60 * time.Second,
		unauthBackoff:  sidecarUnauthBackoff,
		maxUnauthRetry: sidecarMaxUnauthTry,
	})
}

func runAgySidecarLoop(ctx context.Context, socket string, deliver sidecarDeliverFunc, stderr io.Writer, policy sidecarRetryPolicy) error {
	if policy.initial <= 0 {
		policy.initial = 2 * time.Second
	}
	if policy.max < policy.initial {
		policy.max = policy.initial
	}
	if policy.unauthBackoff <= 0 {
		policy.unauthBackoff = sidecarUnauthBackoff
	}
	if policy.maxUnauthRetry <= 0 {
		policy.maxUnauthRetry = sidecarMaxUnauthTry
	}
	backoff := policy.initial
	var missingSince time.Time
	unauthRetries := 0

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		progressed, permErr, err := runAgySidecarOnce(socket, deliver)
		if permErr {
			fmt.Fprintln(stderr, "mako agy-sidecar:", err)
			return err
		}
		if errors.Is(err, errSidecarUnauthorized) {
			if unauthRetries < policy.maxUnauthRetry {
				unauthRetries++
				timer := time.NewTimer(policy.unauthBackoff)
				select {
				case <-ctx.Done():
					timer.Stop()
					return ctx.Err()
				case <-timer.C:
				}
				continue
			}
			fmt.Fprintln(stderr, "mako agy-sidecar:", err)
			return err
		}
		unauthRetries = 0
		if progressed {
			backoff = policy.initial
			missingSince = time.Time{}
		} else if err != nil {
			fmt.Fprintln(stderr, "mako agy-sidecar:", err)
			if isSidecarSocketMissing(socket, err) {
				if missingSince.IsZero() {
					missingSince = time.Now()
				}
				if policy.maxMissing > 0 && time.Since(missingSince) >= policy.maxMissing {
					return fmt.Errorf("sidecar socket unavailable for %s: %w", policy.maxMissing, err)
				}
			} else {
				missingSince = time.Time{}
			}
		}

		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		if !progressed {
			backoff = min(backoff*2, policy.max)
		}
	}
}

func isSidecarSocketMissing(socket string, err error) bool {
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOENT) {
		return true
	}
	_, statErr := os.Stat(socket)
	return errors.Is(statErr, os.ErrNotExist)
}

func runAgySidecarOnce(socket string, deliver sidecarDeliverFunc) (progressed bool, permErr bool, err error) {
	tokenPath := filepath.Join(filepath.Dir(socket), agentcli.SidecarTokenFile)
	tokenBytes, err := os.ReadFile(tokenPath)
	if errors.Is(err, os.ErrPermission) {
		return false, true, fmt.Errorf("%w: read sidecar token: %w", errSidecarUnauthorized, err)
	}
	if err != nil {
		return false, false, fmt.Errorf("read sidecar token: %w", err)
	}
	conn, err := net.DialTimeout("unix", socket, 3*time.Second)
	if err != nil {
		return false, false, err
	}
	defer conn.Close()
	enc := json.NewEncoder(conn)
	if err := enc.Encode(agentcli.Request{Op: "sidecar_subscribe", Token: strings.TrimSpace(string(tokenBytes))}); err != nil {
		return false, false, err
	}
	dec := json.NewDecoder(bufio.NewReader(conn))
	for {
		var frame agentcli.SidecarFrame
		if err := dec.Decode(&frame); err != nil {
			return progressed, false, err
		}
		if frame.Error != "" && frame.ID == 0 && frame.ConversationID == "" {
			return false, false, fmt.Errorf("%w: %s", errSidecarUnauthorized, frame.Error)
		}
		progressed = true
		var env map[string]string
		if frame.Home != "" {
			env = map[string]string{"HOME": frame.Home}
		}
		derr := deliver(context.Background(), frame.ConversationID, frame.Title, frame.Text, env)
		ack := agentcli.SidecarAck{ID: frame.ID, OK: derr == nil}
		if derr != nil {
			ack.Error = derr.Error()
			ack.Uncertain = errors.Is(derr, errSidecarDeliveryUncertain)
		}
		if err := enc.Encode(ack); err != nil {
			return progressed, false, err
		}
	}
}

func deliverAgyMessage(ctx context.Context, conversationID, title, text string, env map[string]string) error {
	if strings.TrimSpace(conversationID) == "" {
		return errors.New("agy: missing conversation ID")
	}
	bin := resolveAgentAPI(env)
	var args []string
	if filepath.Base(bin) == "agentapi" {
		args = append(args, "send-message")
	} else {
		args = append(args, "agentapi", "send-message")
	}
	if title != "" {
		args = append(args, "--title="+title)
	}
	args = append(args, conversationID, text)

	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	tctx, cancel := context.WithTimeout(ctx, agyDeliverTimeout)
	defer cancel()
	cmd := exec.CommandContext(tctx, bin, args...)
	if len(env) > 0 {
		cmd.Env = mergeEnv(os.Environ(), env)
	}
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := safeexec.Start(cmd); err != nil {
		return fmt.Errorf("agy agentapi send-message: %w", err)
	}
	if err := cmd.Wait(); err != nil {
		msg := strings.TrimSpace(out.String())
		// Once the child process started, a timeout or cancellation means
		// agentapi may already have accepted the message before it was killed.
		if tctx.Err() != nil {
			if msg != "" {
				return fmt.Errorf("agy agentapi send-message: %w: %w: %s", errSidecarDeliveryUncertain, tctx.Err(), msg)
			}
			return fmt.Errorf("agy agentapi send-message: %w: %w", errSidecarDeliveryUncertain, tctx.Err())
		}
		if msg != "" {
			return fmt.Errorf("agy agentapi send-message: %w: %s", err, msg)
		}
		return fmt.Errorf("agy agentapi send-message: %w", err)
	}
	return nil
}

func resolveAgentAPI(env map[string]string) string {
	home := env["HOME"]
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	if home != "" {
		wrapper := filepath.Join(home, ".gemini", "antigravity-cli", "bin", "agentapi")
		if fi, err := os.Stat(wrapper); err == nil && !fi.IsDir() && fi.Mode()&0o111 != 0 {
			return wrapper
		}
	}
	if p, err := safeexec.FindBinary("agy"); err == nil {
		return p
	}
	return "agy"
}

func mergeEnv(base []string, overrides map[string]string) []string {
	m := make(map[string]string, len(base)+len(overrides))
	for _, kv := range base {
		if k, v, ok := strings.Cut(kv, "="); ok {
			m[k] = v
		}
	}
	maps.Copy(m, overrides)
	out := make([]string, 0, len(m))
	for _, k := range slices.Sorted(maps.Keys(m)) {
		out = append(out, k+"="+m[k])
	}
	return out
}
