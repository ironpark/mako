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
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ironpark/mako/internal/sys/makoenv"
	"github.com/ironpark/mako/internal/sys/safeexec"
	"github.com/ironpark/mako/internal/wire/agentcli"
)

const (
	agyDeliverTimeout       = 10 * time.Second
	agyVerifyTimeout        = 3 * time.Second
	agyWakePollTimeout      = 1500 * time.Millisecond
	agyWakePollInterval     = 100 * time.Millisecond
	sidecarMaxUnauthTry     = 3
	sidecarUnauthBackoff    = 200 * time.Millisecond
	agyTargetAppDataDirEnv  = "MAKO_INTERNAL_AGY_TARGET_APP_DATA_DIR"
	maxAgyHTTPResponseBytes = 1 << 20
)

var (
	errSidecarUnauthorized = errors.New("unauthorized sidecar subscription")

	// ErrSidecarDeliveryUncertain marks a failure after send-message started
	// where the runtime may already have accepted the message.
	ErrSidecarDeliveryUncertain = errors.New("delivery uncertain after process start")
	// ErrSidecarDeliveryUnsupported marks a delivery attempt that cannot target
	// the session's Antigravity runtime (missing LS credentials, mismatched
	// HOME/runtime, or conversation not hosted by this language server).
	ErrSidecarDeliveryUnsupported = errors.New("agy native delivery unsupported for target conversation")
)

var agyAmbientEnvKeys = []string{
	"ANTIGRAVITY_LS_ADDRESS",
	"ANTIGRAVITY_CSRF_TOKEN",
	"ANTIGRAVITY_CONVERSATION_ID",
	"ANTIGRAVITY_EXECUTABLE_DATA_DIR",
}

// AgyDeliverOptions configures verified native delivery to an Antigravity
// conversation via agentapi + ConversationService.
type AgyDeliverOptions struct {
	ConversationID    string
	Title             string
	Text              string
	TargetHome        string
	TargetAppDataDir  string
	Env               map[string]string
	InheritProcessEnv bool
	WakePollTimeout   time.Duration
	WakePollInterval  time.Duration
}

type sidecarDeliverFunc func(ctx context.Context, conversationID, title, text string, env map[string]string) error

type sidecarRetryPolicy struct {
	initial        time.Duration
	max            time.Duration
	unauthBackoff  time.Duration
	maxUnauthRetry int
}

// SidecarAppDataDirFromEnv derives the Antigravity app data directory
// (for example ~/.gemini/antigravity or ~/.gemini/antigravity-cli) from
// ANTIGRAVITY_EXECUTABLE_DATA_DIR (<appDataDir>/sidecar_data/<id>/data).
func SidecarAppDataDirFromEnv(dataDir string) string {
	dataDir = strings.TrimSpace(dataDir)
	if dataDir == "" {
		return ""
	}
	cur := filepath.Clean(dataDir)
	for {
		if filepath.Base(cur) == "sidecar_data" {
			parent := filepath.Dir(cur)
			if parent == cur || parent == "." {
				return ""
			}
			return parent
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return ""
		}
		cur = parent
	}
}

// RunAgySidecar runs inside Antigravity's sidecar supervisor, bridging Mako
// messages from the daemon's agent-cli.sock into agy conversations via `agy
// agentapi send-message`. Its one argument is the daemon's configuration
// directory: the socket is found from it the way every client finds it, so
// the manifest naming it holds across daemon restarts and releases.
func RunAgySidecar(args []string, stderr io.Writer) error {
	if len(args) != 1 || args[0] == "" {
		return errors.New("expected the Mako configuration directory")
	}
	run, err := makoenv.RunDirPath(args[0])
	if err != nil {
		return err
	}
	return runAgySidecarLoop(context.Background(), filepath.Join(run, agentcli.AgentCLISock), deliverAgyMessage, stderr, sidecarRetryPolicy{
		initial:        2 * time.Second,
		max:            30 * time.Second,
		unauthBackoff:  sidecarUnauthBackoff,
		maxUnauthRetry: sidecarMaxUnauthTry,
	})
}

// runAgySidecarLoop serves socket until ctx ends or the daemon refuses the
// sidecar for good. While the daemon is down it waits for it: its supervisor
// would start it again anyway. Each failure is told once, until it changes.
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
	unauthRetries := 0
	told := ""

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
			backoff, told = policy.initial, ""
		}
		if err != nil && err.Error() != told {
			told = err.Error()
			fmt.Fprintln(stderr, "mako agy-sidecar:", err)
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
	if err := enc.Encode(agentcli.Request{
		Op:                "sidecar_subscribe",
		Token:             strings.TrimSpace(string(tokenBytes)),
		SidecarHome:       strings.TrimSpace(os.Getenv("HOME")),
		SidecarAppDataDir: SidecarAppDataDirFromEnv(os.Getenv("ANTIGRAVITY_EXECUTABLE_DATA_DIR")),
	}); err != nil {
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
		if frame.Home != "" || frame.AppDataDir != "" {
			env = map[string]string{}
			if frame.Home != "" {
				env["HOME"] = frame.Home
			}
			if frame.AppDataDir != "" {
				env[agyTargetAppDataDirEnv] = frame.AppDataDir
			}
		}
		derr := deliver(context.Background(), frame.ConversationID, frame.Title, frame.Text, env)
		ack := agentcli.SidecarAck{ID: frame.ID, OK: derr == nil}
		if derr != nil {
			ack.Error = derr.Error()
			ack.Uncertain = errors.Is(derr, ErrSidecarDeliveryUncertain)
			ack.Unsupported = errors.Is(derr, ErrSidecarDeliveryUnsupported)
		}
		if err := enc.Encode(ack); err != nil {
			return progressed, false, err
		}
	}
}

func deliverAgyMessage(ctx context.Context, conversationID, title, text string, env map[string]string) error {
	return DeliverAgyMessage(ctx, AgyDeliverOptions{
		ConversationID:    conversationID,
		Title:             title,
		Text:              text,
		TargetHome:        env["HOME"],
		TargetAppDataDir:  env[agyTargetAppDataDirEnv],
		InheritProcessEnv: true,
	})
}

// DeliverAgyMessage pushes a message to an Antigravity conversation and only
// returns nil once the target language server is verified to host the
// conversation and actually accept/wake it.
func DeliverAgyMessage(ctx context.Context, opts AgyDeliverOptions) error {
	convID := strings.TrimSpace(opts.ConversationID)
	if convID == "" {
		return fmt.Errorf("%w: missing conversation ID", ErrSidecarDeliveryUnsupported)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}

	envMap := buildAgyDeliverEnv(opts)
	if err := validateAgyRuntimeMatch(opts, envMap, convID); err != nil {
		return err
	}

	lsAddr := strings.TrimSpace(envMap["ANTIGRAVITY_LS_ADDRESS"])
	csrfToken := strings.TrimSpace(envMap["ANTIGRAVITY_CSRF_TOKEN"])
	if lsAddr == "" || csrfToken == "" {
		return fmt.Errorf("%w: ANTIGRAVITY_LS_ADDRESS or ANTIGRAVITY_CSRF_TOKEN is not set", ErrSidecarDeliveryUnsupported)
	}

	// 1. Pre-check live conversation state on the target language server before
	// invoking send-message (which exits 0 even for unknown conversation IDs).
	preState, err := fetchAgyConversationState(ctx, lsAddr, csrfToken, convID)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrSidecarDeliveryUnsupported, err)
	}

	// 2. Verify agentapi itself sees the conversation metadata on this LS.
	bin := resolveAgentAPI(envMap)
	cmdEnv := formatEnvMap(envMap)
	if err := verifyAgentAPIMetadata(ctx, bin, cmdEnv, convID); err != nil {
		return fmt.Errorf("%w: %w", ErrSidecarDeliveryUnsupported, err)
	}

	// 3. Dispatch send-message and validate its structured JSON reply.
	if err := runAgentAPISendMessage(ctx, bin, cmdEnv, convID, opts.Title, opts.Text); err != nil {
		return err
	}

	// 4. Confirm the target conversation actually accepted/woke.
	// If the conversation was already RUN_STATE_RUNNING on this LS, this LS
	// actively owns the running turn and has enqueued the message for the next
	// invocation. If it was idle (or not running), wait briefly to verify the
	// runtime transitions it to running or advances its updateTime; otherwise
	// refuse to claim DeliveryAccepted so the daemon falls back safely.
	if preState.RunState == "RUN_STATE_RUNNING" {
		return nil
	}
	wakeTimeout := opts.WakePollTimeout
	if wakeTimeout <= 0 {
		wakeTimeout = agyWakePollTimeout
	}
	wakeInterval := opts.WakePollInterval
	if wakeInterval <= 0 {
		wakeInterval = agyWakePollInterval
	}
	if err := waitForAgyConversationWake(ctx, lsAddr, csrfToken, convID, preState, wakeTimeout, wakeInterval); err != nil {
		return err
	}
	return nil
}

func buildAgyDeliverEnv(opts AgyDeliverOptions) map[string]string {
	m := make(map[string]string)
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			m[k] = v
		}
	}
	if !opts.InheritProcessEnv {
		for _, k := range agyAmbientEnvKeys {
			delete(m, k)
		}
	}
	for k, v := range opts.Env {
		if k == agyTargetAppDataDirEnv {
			continue
		}
		m[k] = v
	}
	return m
}

func validateAgyRuntimeMatch(opts AgyDeliverOptions, envMap map[string]string, convID string) error {
	if opts.InheritProcessEnv {
		procHome := strings.TrimSpace(os.Getenv("HOME"))
		targetHome := strings.TrimSpace(opts.TargetHome)
		if procHome != "" && targetHome != "" && filepath.Clean(procHome) != filepath.Clean(targetHome) {
			return fmt.Errorf("%w: target HOME %q does not match sidecar HOME %q", ErrSidecarDeliveryUnsupported, targetHome, procHome)
		}
	}
	runtimeAppDataDir := SidecarAppDataDirFromEnv(envMap["ANTIGRAVITY_EXECUTABLE_DATA_DIR"])
	targetAppDataDir := strings.TrimSpace(opts.TargetAppDataDir)
	if runtimeAppDataDir != "" && targetAppDataDir != "" && filepath.Clean(runtimeAppDataDir) != filepath.Clean(targetAppDataDir) {
		return fmt.Errorf("%w: target runtime %q does not match sidecar runtime %q", ErrSidecarDeliveryUnsupported, targetAppDataDir, runtimeAppDataDir)
	}
	if boundConv := strings.TrimSpace(envMap["ANTIGRAVITY_CONVERSATION_ID"]); boundConv != "" && boundConv != convID {
		return fmt.Errorf("%w: runtime is bound to conversation %q, not %q", ErrSidecarDeliveryUnsupported, boundConv, convID)
	}
	return nil
}

type agyConversationState struct {
	ID         string
	RunState   string
	UpdateTime string
}

var agyHTTPClient = &http.Client{
	Transport: &http.Transport{
		Proxy: nil,
	},
}

func fetchAgyConversationState(ctx context.Context, lsAddr, csrfToken, convID string) (agyConversationState, error) {
	tctx, cancel := context.WithTimeout(ctx, agyVerifyTimeout)
	defer cancel()

	baseURL := lsAddr
	if !strings.Contains(baseURL, "://") {
		baseURL = "http://" + baseURL
	}
	endpoint := strings.TrimRight(baseURL, "/") + "/product.v1.ConversationService/GetConversation"
	reqBody, err := json.Marshal(struct {
		ConversationID string `json:"conversationId"`
	}{ConversationID: convID})
	if err != nil {
		return agyConversationState{}, err
	}
	req, err := http.NewRequestWithContext(tctx, http.MethodPost, endpoint, bytes.NewReader(reqBody))
	if err != nil {
		return agyConversationState{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Connect-Protocol-Version", "1")
	req.Header.Set("x-antigravity-csrf-token", csrfToken)

	resp, err := agyHTTPClient.Do(req)
	if err != nil {
		return agyConversationState{}, fmt.Errorf("GetConversation: %w", err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxAgyHTTPResponseBytes))
	if err != nil {
		return agyConversationState{}, fmt.Errorf("GetConversation read: %w", err)
	}
	return parseAgyConversationState(resp.StatusCode, raw, convID)
}

func parseAgyConversationState(statusCode int, raw []byte, wantID string) (agyConversationState, error) {
	var envelope struct {
		ID      string `json:"id"`
		Code    string `json:"code"`
		Message string `json:"message"`
		State   struct {
			RunState   string `json:"runState"`
			UpdateTime string `json:"updateTime"`
		} `json:"state"`
		Conversation *struct {
			ID    string `json:"id"`
			State struct {
				RunState   string `json:"runState"`
				UpdateTime string `json:"updateTime"`
			} `json:"state"`
		} `json:"conversation"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(raw), &envelope); err != nil {
		return agyConversationState{}, fmt.Errorf("GetConversation HTTP %d: invalid JSON: %w", statusCode, err)
	}
	if statusCode != http.StatusOK || envelope.Code != "" {
		msg := strings.TrimSpace(envelope.Message)
		if msg == "" {
			msg = strings.TrimSpace(envelope.Code)
		}
		if msg == "" {
			msg = http.StatusText(statusCode)
		}
		return agyConversationState{}, fmt.Errorf("GetConversation HTTP %d: %s", statusCode, msg)
	}
	st := agyConversationState{
		ID:         envelope.ID,
		RunState:   envelope.State.RunState,
		UpdateTime: envelope.State.UpdateTime,
	}
	if st.ID == "" && envelope.Conversation != nil {
		st.ID = envelope.Conversation.ID
		st.RunState = envelope.Conversation.State.RunState
		st.UpdateTime = envelope.Conversation.State.UpdateTime
	}
	if st.ID != wantID {
		return agyConversationState{}, fmt.Errorf("GetConversation returned conversation %q, want %q", st.ID, wantID)
	}
	return st, nil
}

func verifyAgentAPIMetadata(ctx context.Context, bin string, cmdEnv []string, convID string) error {
	args := agentAPIArgs(bin, "get-conversation-metadata", convID)
	tctx, cancel := context.WithTimeout(ctx, agyVerifyTimeout)
	defer cancel()
	cmd := exec.CommandContext(tctx, bin, args...)
	cmd.Env = cmdEnv
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := safeexec.Start(cmd); err != nil {
		return fmt.Errorf("agy agentapi get-conversation-metadata: %w", err)
	}
	if err := cmd.Wait(); err != nil {
		detail := firstNonEmptyTrimmed(stderr.String(), stdout.String())
		if detail != "" {
			return fmt.Errorf("agy agentapi get-conversation-metadata: %w: %s", err, detail)
		}
		return fmt.Errorf("agy agentapi get-conversation-metadata: %w", err)
	}
	var parsed struct {
		Error    string `json:"error"`
		Response struct {
			ConversationMetadata json.RawMessage `json:"conversationMetadata"`
		} `json:"response"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &parsed); err != nil {
		return fmt.Errorf("agy agentapi get-conversation-metadata: invalid JSON: %w", err)
	}
	if strings.TrimSpace(parsed.Error) != "" {
		return fmt.Errorf("agy agentapi get-conversation-metadata: %s", strings.TrimSpace(parsed.Error))
	}
	meta := bytes.TrimSpace(parsed.Response.ConversationMetadata)
	if len(meta) == 0 || bytes.Equal(meta, []byte("null")) {
		return errors.New("agy agentapi get-conversation-metadata: missing conversationMetadata")
	}
	return nil
}

func runAgentAPISendMessage(ctx context.Context, bin string, cmdEnv []string, convID, title, text string) error {
	extra := make([]string, 0, 3)
	if title != "" {
		extra = append(extra, "--title="+title)
	}
	extra = append(extra, convID, text)
	args := agentAPIArgs(bin, "send-message", extra...)

	tctx, cancel := context.WithTimeout(ctx, agyDeliverTimeout)
	defer cancel()
	cmd := exec.CommandContext(tctx, bin, args...)
	cmd.Env = cmdEnv
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := safeexec.Start(cmd); err != nil {
		return fmt.Errorf("agy agentapi send-message: %w", err)
	}
	if err := cmd.Wait(); err != nil {
		msg := firstNonEmptyTrimmed(stderr.String(), stdout.String())
		// Once the child process started, a timeout or cancellation means
		// agentapi may already have accepted the message before it was killed.
		if tctx.Err() != nil {
			if msg != "" {
				return fmt.Errorf("agy agentapi send-message: %w: %w: %s", ErrSidecarDeliveryUncertain, tctx.Err(), msg)
			}
			return fmt.Errorf("agy agentapi send-message: %w: %w", ErrSidecarDeliveryUncertain, tctx.Err())
		}
		if msg != "" {
			return fmt.Errorf("agy agentapi send-message: %w: %s", err, msg)
		}
		return fmt.Errorf("agy agentapi send-message: %w", err)
	}
	return parseAgentAPISendResponse(stdout.Bytes(), convID)
}

func parseAgentAPISendResponse(raw []byte, wantConvID string) error {
	var parsed struct {
		Error    string `json:"error"`
		Response struct {
			SendMessage *struct {
				RecipientID string `json:"recipientId"`
			} `json:"sendMessage"`
		} `json:"response"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(raw), &parsed); err != nil {
		return fmt.Errorf("agy agentapi send-message: invalid JSON response: %w", err)
	}
	if strings.TrimSpace(parsed.Error) != "" {
		return fmt.Errorf("agy agentapi send-message: %s", strings.TrimSpace(parsed.Error))
	}
	if parsed.Response.SendMessage == nil || parsed.Response.SendMessage.RecipientID != wantConvID {
		return fmt.Errorf("agy agentapi send-message: response missing matching recipientId %q", wantConvID)
	}
	return nil
}

func waitForAgyConversationWake(ctx context.Context, lsAddr, csrfToken, convID string, pre agyConversationState, timeout, interval time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		post, err := fetchAgyConversationState(ctx, lsAddr, csrfToken, convID)
		if err == nil {
			if post.RunState == "RUN_STATE_RUNNING" || (post.UpdateTime != "" && post.UpdateTime != pre.UpdateTime) {
				return nil
			}
		}
		rem := time.Until(deadline)
		if rem <= 0 {
			return fmt.Errorf("agy: send-message did not wake conversation %s (runState=%q)", convID, pre.RunState)
		}
		wait := min(interval, rem)
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func agentAPIArgs(bin, sub string, extra ...string) []string {
	var args []string
	if filepath.Base(bin) == "agentapi" {
		args = append(args, sub)
	} else {
		args = append(args, "agentapi", sub)
	}
	return append(args, extra...)
}

func firstNonEmptyTrimmed(values ...string) string {
	for _, v := range values {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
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
	if p, err := safeexec.FindBinary("agentapi"); err == nil {
		return p
	}
	if p, err := safeexec.FindBinary("agy"); err == nil {
		return p
	}
	return "agy"
}

func formatEnvMap(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for _, k := range slices.Sorted(maps.Keys(m)) {
		out = append(out, k+"="+m[k])
	}
	return out
}
