//go:build unix

// Package runner is the program behind the claude-cloud agent (package
// cloud): it runs in a session's terminal, has Claude Code start a cloud
// session with the first message, sends it the ones after, and keeps its
// conversation in a log mako's chat reads.
package runner

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/creack/pty"
	"golang.org/x/term"

	"github.com/ironpark/mako/internal/agent/osc7501"
	"github.com/ironpark/mako/internal/sys/safeexec"
	"github.com/ironpark/mako/internal/sys/textutil"
	"github.com/ironpark/mako/internal/wire/agentcli"
)

const (
	// sendTimeout bounds passing one message on.
	sendTimeout = time.Minute
	// tailBytes is how much of claude's output is kept to find the session
	// in, which it names last.
	tailBytes = 64 << 10
	// escTimeout flushes a lone trailing ESC byte if no escape sequence follows.
	escTimeout = 50 * time.Millisecond

	dim, bold, red, reset = "\x1b[2m", "\x1b[1m", "\x1b[31m", "\x1b[0m"
)

// errNotStarted is claude ending without a cloud session, as when the user
// tells it not to upload the repository.
var errNotStarted = errors.New("no cloud session was started")

type sendResult struct {
	uuid  string
	asked bool // for the session's progress, before the message
	err   error
}

type queuedSend struct {
	uuid string
	text string
}

// Run runs the program with args, the folder for its state and then its
// flags, and returns its exit code.
func Run(args []string, in, out *os.File) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, agentcli.CloudProgram+": missing state folder")
		return 2
	}
	fs := flag.NewFlagSet(agentcli.CloudProgram, flag.ContinueOnError)
	prompt := fs.String(strings.TrimLeft(agentcli.CloudPromptFlag, "-"), "", "the cloud session's first message")
	noContext := fs.Bool(strings.TrimLeft(agentcli.CloudNoContextFlag, "-"), false, "leave your CLAUDE.md and memory out of the first message")
	conversation := fs.String(strings.TrimLeft(agentcli.CloudSessionFlag, "-"), "", "the ID mako knows the conversation by")
	var mode string
	fs.Func(strings.TrimLeft(agentcli.CloudPermissionFlag, "-"), "the permission mode the cloud session is created in", func(v string) error {
		if v != "" && !slices.Contains(agentcli.CloudPermissionModes, v) {
			return errors.New("must be one of " + strings.Join(agentcli.CloudPermissionModes, ", "))
		}
		mode = v
		return nil
	})
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	if !term.IsTerminal(int(in.Fd())) || !term.IsTerminal(int(out.Fd())) {
		fmt.Fprintln(os.Stderr, agentcli.CloudProgram+": needs a terminal")
		return 2
	}
	claude, err := safeexec.FindBinary("claude", filepath.Join(".claude", "local"))
	if err != nil {
		fmt.Fprintln(os.Stderr, agentcli.CloudProgram+": Claude Code is not installed")
		return 1
	}
	// Key cloud state by conversation ID when pinned (so agent switches or
	// fresh conversations in the same Mako session start a fresh cloud
	// session), falling back to AGENT_MAKO_SESSION when unpinned.
	stateKey := cmp.Or(strings.TrimSpace(*conversation), os.Getenv("AGENT_MAKO_SESSION"))
	st, err := loadState(args[0], stateKey)
	if err != nil {
		// Starting afresh could make a second session of the same task.
		fmt.Fprintln(os.Stderr, agentcli.CloudProgram+": can't tell which cloud session this is for:", err)
		return 1
	}
	home, _ := os.UserHomeDir()
	project, _ := os.Getwd()
	if st.Project != "" && project != "" && filepath.Clean(st.Project) != filepath.Clean(project) {
		// The session moved to a different folder/repository; start fresh
		// rather than sending messages to a cloud clone of the old repo.
		st.ID, st.Starting, st.FollowOff, st.Asked, st.Mode, st.Project = "", false, false, false, "", project
	}
	log, err := openChatLog(filepath.Join(home, filepath.FromSlash(agentcli.CloudLogs)), *conversation, project)
	if err != nil {
		fmt.Fprintln(os.Stderr, agentcli.CloudProgram+": can't read the conversation so far:", err)
		return 1
	}
	old, err := term.MakeRaw(int(in.Fd()))
	if err != nil {
		fmt.Fprintln(os.Stderr, agentcli.CloudProgram+":", err)
		return 1
	}
	defer term.Restore(int(in.Fd()), old)
	fmt.Fprint(out, "\x1b[?2004h")
	defer fmt.Fprint(out, "\x1b[?2004l")

	sigCtx, stopSig := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGHUP)
	defer stopSig()
	ctx, cancel := context.WithCancel(sigCtx)

	r := &runner{
		ctx: ctx, cancel: cancel,
		in: in, out: out, claude: claude, st: st, noContext: *noContext, mode: mode,
		input: make(chan []byte), sends: make(chan sendResult, 1),
		home: home, project: project, dir: filepath.Join(args[0], "copies"),
		configDir: cmp.Or(os.Getenv("CLAUDE_CONFIG_DIR"), filepath.Join(home, ".claude")),
		f:         follower{log: log, copies: make(chan copied, 1), timer: time.NewTimer(time.Hour), at: turnWorking},
	}
	r.f.timer.Stop()
	defer func() {
		r.cancel()
		r.f.timer.Stop()
		r.copyWG.Wait()
		r.sendWG.Wait()
		// Drain any in-flight copy result so a paid response that finished
		// during shutdown still persists FollowOff.
		select {
		case c := <-r.f.copies:
			if errors.Is(c.err, errCopyCosts) && !r.st.FollowOff {
				r.st.FollowOff = true
				_ = r.st.save()
			}
		default:
		}
		for _, q := range r.pendingSends {
			r.failed(q.uuid, "Not sent: session closed.")
		}
		r.pendingSends = nil
	}()
	go r.read()
	return r.run(strings.TrimSpace(*prompt))
}

type runner struct {
	ctx    context.Context
	cancel context.CancelFunc

	in, out   *os.File
	claude    string
	st        *state
	noContext bool
	mode      string // the permission mode to create a session in, "" for claude's own
	// input is what is typed, which claude gets while it runs in the
	// terminal and the editor otherwise.
	input chan []byte
	ed    editor

	sends        chan sendResult
	sending      bool
	sendingUUID  string
	pendingSends []queuedSend

	copyWG sync.WaitGroup
	sendWG sync.WaitGroup

	// configDir is Claude Code's, and dir an empty folder to copy sessions in.
	home, project, configDir, dir string

	// job is how far the cloud said it is, for the next report to tell.
	job string

	f follower
}

func (r *runner) read() {
	defer close(r.input)
	for {
		b := make([]byte, 4096)
		n, err := r.in.Read(b)
		if n > 0 {
			select {
			case r.input <- b[:n]:
			case <-r.ctx.Done():
				return
			}
		}
		if err != nil {
			return
		}
	}
}

// say prints a line; the terminal is raw.
func (r *runner) say(format string, args ...any) {
	s := fmt.Sprintf(format, args...)
	fmt.Fprint(r.out, "\r\x1b[2K"+strings.ReplaceAll(s, "\n", "\r\n")+"\r\n")
}

// report tells mako how the program is doing (OSC 7501): a message is
// typed into it only while it is idle.
func (r *runner) report(state, kind string) {
	body := "state=" + state
	if kind != "" {
		body += ":kind=" + kind
	}
	if r.job != "" {
		body += ":job=" + r.job
		r.job = ""
	}
	fmt.Fprint(r.out, "\x1b]7501;"+body+"\x1b\\")
}

func (r *runner) run(prompt string) int {
	r.f.off = r.st.FollowOff
	r.say("%sClaude cloud%s", bold, reset)
	switch {
	case r.st.ID != "":
		r.showSession()
		if lastSent := r.f.log.latestWaitingAt(); !lastSent.IsZero() && !r.f.off && time.Since(lastSent) <= arriveWithin {
			r.f.sentAt = lastSent
			r.f.newsAt = lastSent
			r.f.at = turnWorking
			r.report(osc7501.StateWorking, "")
		} else {
			r.f.newsAt, r.f.at = time.Now(), turnDone
			r.report(osc7501.StateIdle, "")
		}
		r.follow(0)
	case r.st.Starting:
		const cut = "Starting this cloud session was cut short, so it may already be running."
		r.say("%s%s%s\nLook at https://claude.ai/code first. A message sent here starts a new one.", red, cut, reset)
		r.tell(cut + " Look at [claude.ai](https://claude.ai/code) first. A message sent here starts a new one.")
		// Report blocked (not idle) so queued agent messages do not auto-type
		// and silently launch a duplicate cloud session before the user checks.
		r.report(osc7501.StateBlocked, osc7501.KindQuestion)
	case prompt != "":
		r.submit(prompt)
	default:
		r.say("%sYour first message starts the session, on a clone of this repository's pushed branch.%s", dim, reset)
		r.report(osc7501.StateIdle, "")
	}
	return r.loop()
}

func (r *runner) showSession() {
	r.say("Follow it at %s\n%sMessages typed here are sent to it. Its replies are in mako's chat and on that page.\n/open opens the page. To continue on this computer: claude --teleport %s%s", r.st.url(), dim, r.st.ID, reset)
}

func (r *runner) loop() int {
	r.prompt()
	escTimer := time.NewTimer(time.Hour)
	escTimer.Stop()
	defer escTimer.Stop()
	var escC <-chan time.Time
	for {
		select {
		case <-r.ctx.Done():
			return 0
		case b, ok := <-r.input:
			if !ok || r.typed(b) {
				return 0
			}
			if r.ed.hasLoneEsc() {
				escTimer.Reset(escTimeout)
				escC = escTimer.C
			} else {
				escTimer.Stop()
				escC = nil
			}
			r.prompt()
		case <-escC:
			escC = nil
			r.ed.dropLoneEsc()
		case <-r.f.timer.C:
			r.copy()
		case c := <-r.f.copies:
			r.take(c)
		case res := <-r.sends:
			r.finishSend(res)
			r.prompt()
		}
	}
}

// typed takes what is typed, and reports whether that closes the program.
func (r *runner) typed(b []byte) bool {
	for len(b) > 0 {
		var k key
		k, b = r.ed.feed(b)
		switch k {
		case keyEOF:
			r.say("")
			return true
		case keyCancel:
			if len(r.ed.text) == 0 {
				r.say("%sPress Ctrl-D to close. The cloud session keeps running.%s", dim, reset)
			}
			r.ed.text = nil
		case keySubmit:
			if text := r.ed.take(); text != "" {
				r.submit(text)
			}
		}
	}
	return false
}

func (r *runner) prompt() {
	width, _, err := term.GetSize(int(r.out.Fd()))
	if err != nil || width <= 0 {
		width = 80
	}
	fmt.Fprint(r.out, "\r\x1b[2K"+bold+"› "+reset+r.ed.line(max(width-3, 1)))
}

// submit does what the user, or an agent, says. Whatever comes of it is in
// the chat too, whose reader doesn't see the terminal.
func (r *runner) submit(text string) {
	if text != "/open" && r.st.ID == "" {
		r.start(text)
		return
	}
	if text == "/open" {
		r.say("%s› %s%s", dim, firstLine(text), reset)
		uuid := r.wrote(text)
		answer := "No cloud session yet."
		if r.st.ID != "" {
			answer = "Opened " + r.st.url()
			if err := openURL(r.st.url()); err != nil {
				answer = "Could not open " + r.st.url() + ": " + err.Error()
			}
		}
		r.failed(uuid, answer)
		if r.st.ID == "" {
			r.rest()
		}
		return
	}
	if r.sending {
		r.say("%s› %s%s", dim, firstLine(text), reset)
		uuid := r.wrote(text)
		r.pendingSends = append(r.pendingSends, queuedSend{uuid: uuid, text: text})
		return
	}
	r.say("%s› %s%s", dim, firstLine(text), reset)
	uuid := r.wrote(text)
	r.beginSend(uuid, text)
}

func (r *runner) isQueuedEcho(uuid string) bool {
	for _, q := range r.pendingSends {
		if q.uuid == uuid {
			return true
		}
	}
	return false
}

// asks reports whether the cloud session is to be asked for its progress
// before text: once, when its answers can be read, and not in front of a
// command, which would then be none.
func (r *runner) asks(text string) bool {
	return !r.st.Asked && r.f.log.on() && !r.f.off && !strings.HasPrefix(text, "/")
}

func (r *runner) beginSend(uuid, text string) {
	r.report(osc7501.StateWorking, "")
	r.sending = true
	r.sendingUUID = uuid
	id := r.st.ID
	asked := r.asks(text)
	if asked {
		text = progressNote + text
	}
	r.sendWG.Add(1)
	go func() {
		defer r.sendWG.Done()
		err := r.send(id, text)
		select {
		case r.sends <- sendResult{uuid: uuid, asked: asked, err: err}:
		case <-r.ctx.Done():
		}
	}()
}

func (r *runner) finishSend(res sendResult) {
	r.sending = false
	r.sendingUUID = ""
	if res.err != nil {
		r.failed(res.uuid, "Not sent: "+res.err.Error())
		if len(r.pendingSends) == 0 {
			r.rest()
		}
	} else {
		r.f.log.touch(res.uuid, time.Now())
		if res.asked {
			r.st.Asked = true
			if err := r.st.save(); err != nil {
				r.say("%sThis cloud session could not be remembered: %v%s", red, err, reset)
			}
		}
		r.say("%sSent.%s", dim, reset)
		r.sent()
	}
	if len(r.pendingSends) > 0 {
		next := r.pendingSends[0]
		r.pendingSends = r.pendingSends[1:]
		r.beginSend(next.uuid, next.text)
	}
}

// wrote writes text down in the chat as the user's.
func (r *runner) wrote(text string) string {
	uuid, err := r.f.log.sent(text)
	if err != nil {
		r.say("%sCould not keep the conversation: %v%s", red, err, reset)
	}
	return uuid
}

// failed answers the message uuid here, as the cloud gets none of it.
func (r *runner) failed(uuid, answer string) {
	r.say("%s%s%s", dim, answer, reset)
	if err := r.f.log.answered(uuid); err != nil {
		r.say("%sCould not keep the conversation: %v%s", red, err, reset)
	}
	r.tell(answer)
}

// rest reports the program at rest, unless a prior start was cut short
// (staying blocked until a new message starts one) or the cloud still works
// on an earlier message and replies are still being followed.
func (r *runner) rest() {
	if r.st.Starting {
		r.report(osc7501.StateBlocked, osc7501.KindQuestion)
		return
	}
	if r.st.ID == "" || !r.f.log.on() || r.f.off || r.f.at != turnWorking {
		r.report(osc7501.StateIdle, "")
	}
}

// sent follows a message the cloud session has, or rests when it can't be.
func (r *runner) sent() {
	switch {
	case !r.f.log.on() || r.f.off:
		r.f.at = turnDone
		r.report(osc7501.StateIdle, "")
	default:
		r.expect()
	}
}

// start has claude create the cloud session with task.
func (r *runner) start(task string) {
	var c userContext
	if !r.noContext {
		c = collectContext(r.configDir, r.home, r.project)
	}
	built, err := c.buildMessage(task)
	if err != nil {
		r.say("%s› %s%s", dim, firstLine(task), reset)
		uuid := r.wrote(task)
		r.failed(uuid, "Not started: "+err.Error())
		r.rest()
		return
	}
	if !r.noContext {
		if n := len(built.sentNames); n > 0 {
			r.say("%sSending your CLAUDE.md and memory along: %d files (%s), %d KB.%s", dim, n, strings.Join(built.sentNames, ", "), (built.sentBytes+1023)>>10, reset)
		}
		if n := len(built.omitted); n > 0 {
			r.say("%s%d memory files did not fit: %s%s", dim, n, strings.Join(built.omitted, ", "), reset)
		}
	}
	r.say("%s› %s%s", dim, firstLine(task), reset)
	uuid := r.wrote(task)
	r.report(osc7501.StateWorking, "")
	r.st.Starting = true
	r.st.Project = r.project
	if err := r.st.save(); err != nil {
		r.st.Starting = false
		r.failed(uuid, "Not started: "+err.Error())
		r.rest()
		return
	}
	msg, asked := built.text, false
	if r.asks(task) && len("--cloud=")+len(progressNote)+len(msg) <= maxArgBytes {
		msg, asked = progressNote+msg, true
	}
	id, output, err := r.create(msg)
	if id == "" && r.ctx.Err() != nil {
		// Interrupted by SIGTERM/SIGHUP before claude finished: keep
		// Starting=true on disk because the cloud session may have been made.
		return
	}
	r.st.ID, r.st.Starting, r.st.Asked = id, false, asked && id != ""
	refused := r.mode != "" && err == nil && startedInOtherMode(output)
	r.st.Mode = ""
	if err == nil && !refused {
		r.st.Mode = r.mode
	}
	if serr := r.st.save(); serr != nil {
		r.say("%sThis cloud session could not be remembered: %v%s", red, serr, reset)
	}
	if err != nil {
		r.failed(uuid, r.notStarted(output, err))
		r.rest()
		return
	}
	r.showSession()
	if refused {
		r.tellOtherMode(r.mode)
	}
	r.sent()
}

// notStarted says why claude, having printed output, created no session.
func (r *runner) notStarted(output []byte, err error) string {
	var exit *exec.ExitError
	if r.mode != "" && errors.As(err, &exit) {
		if namesMode(output) {
			return fmt.Sprintf("Not started: Claude Code did not accept the permission mode %q, so choose another for claude cloud in Settings ▸ Agents and start a new session.", r.mode)
		}
		return fmt.Sprintf("Not started in the permission mode %q: %v. Send a message to try again.", r.mode, err)
	}
	return "Not started: " + err.Error() + ". Send a message to try again."
}

// tellOtherMode says that the session runs, but not in mode.
func (r *runner) tellOtherMode(mode string) {
	text := fmt.Sprintf("Claude Code did not start this cloud session in the permission mode %q; see or change its mode on ", mode)
	r.say("%s%s%s%s", red, text, r.st.url(), reset)
	r.tell(text + "[claude.ai](" + r.st.url() + ").")
}

// create runs claude in a terminal of its own, shown in this one, as it may
// ask whether to trust the folder or upload the repository. It returns the
// session's ID, "" with an error for none, and the last of what claude printed.
func (r *runner) create(msg string) (string, []byte, error) {
	args := []string{"--cloud=" + msg}
	if r.mode != "" {
		args = append(args, "--permission-mode", r.mode)
	}
	cmd := exec.Command(r.claude, args...)
	size, err := pty.GetsizeFull(r.out)
	if err != nil {
		size = &pty.Winsize{Cols: 80, Rows: 24}
	}
	tty, err := pty.StartWithSize(cmd, size)
	if err != nil {
		return "", nil, err
	}
	defer tty.Close()

	resized := make(chan os.Signal, 1)
	signal.Notify(resized, syscall.SIGWINCH)
	defer signal.Stop(resized)

	output := make(chan []byte)
	go func() {
		defer close(output)
		for {
			b := make([]byte, 4096)
			n, err := tty.Read(b)
			if n > 0 {
				output <- b[:n]
			}
			if err != nil {
				return
			}
		}
	}()
	var tail []byte
	input, asking := r.input, false
	ctxDone := r.ctx.Done()
	killTimer := time.NewTimer(time.Hour)
	killTimer.Stop()
	defer killTimer.Stop()
	var killC <-chan time.Time
	terminate := func() {
		if cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGHUP)
		}
		if killC == nil {
			killTimer.Reset(2 * time.Second)
			killC = killTimer.C
		}
	}
	for output != nil {
		select {
		case <-ctxDone:
			ctxDone = nil
			terminate()
		case <-killC:
			killC = nil
			if cmd.Process != nil {
				_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			}
			_ = tty.Close()
		case b, ok := <-output:
			if !ok {
				output = nil
				break
			}
			_, _ = r.out.Write(b)
			if tail = append(tail, b...); len(tail) > tailBytes {
				tail = bytes.Clone(tail[len(tail)-tailBytes:])
			}
			if !asking && asks(tail) {
				asking = true
				r.report(osc7501.StateBlocked, osc7501.KindPermission)
			}
		case b, ok := <-input:
			if !ok {
				input = nil
				terminate()
				break
			}
			_, _ = tty.Write(b)
		case <-resized:
			_ = pty.InheritSize(r.out, tty)
		}
	}
	err = cmd.Wait()
	// claude leaves the terminal as a shell has it.
	fmt.Fprint(r.out, "\x1b[?2004h\x1b[?25h\r\n")
	// A session claude names is there, even when claude then failed, as over
	// its mode: taken for none, the next message would start a second one.
	if id := createdID(tail); id != "" {
		return id, tail, nil
	}
	return "", tail, cmp.Or(err, errNotStarted)
}

// question is the line below what claude asks. Its spaces may be cursor
// moves, which are gone.
var question = regexp.MustCompile(`to\s*confirm`)

func asks(output []byte) bool {
	return question.MatchString(textutil.StripANSI(string(output)))
}

// send passes text on to the cloud session.
func (r *runner) send(id, text string) error {
	ctx, cancel := context.WithTimeout(r.ctx, sendTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, r.claude, "-p", "--cloud="+id, "--output-format=json")
	cmd.Stdin = strings.NewReader(text)
	setCmdGroup(cmd)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if ctx.Err() != nil {
		return errors.New("claude did not answer in time, so it may have arrived; check the page before sending it again")
	}
	return sent(stdout.Bytes(), stderr.Bytes(), err)
}

// sent reads what claude says of a message it passed on.
func sent(stdout, stderr []byte, err error) error {
	var res struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if json.Unmarshal(stdout, &res) == nil {
		if res.OK {
			return nil
		}
		if res.Error != "" {
			return errors.New(res.Error)
		}
	}
	if msg := strings.TrimSpace(textutil.StripANSI(string(stderr))); msg != "" {
		return errors.New(strings.TrimPrefix(msg, "Error: "))
	}
	return cmp.Or(err, errors.New("claude did not say it was sent"))
}

func openURL(url string) error {
	program := cmp.Or(os.Getenv("BROWSER"), "xdg-open")
	if _, err := exec.LookPath("open"); err == nil && os.Getenv("BROWSER") == "" {
		program = "open"
	}
	out, err := exec.Command(program, url).CombinedOutput()
	if msg := strings.TrimSpace(string(out)); err != nil && msg != "" {
		return errors.New(msg)
	}
	return err
}

func firstLine(s string) string {
	line, rest, _ := strings.Cut(s, "\n")
	if strings.TrimSpace(rest) != "" {
		line += " …"
	}
	return line
}
