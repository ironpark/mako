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
	"strings"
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

	dim, bold, red, reset = "\x1b[2m", "\x1b[1m", "\x1b[31m", "\x1b[0m"
)

// errNotStarted is claude ending without a cloud session, as when the user
// tells it not to upload the repository.
var errNotStarted = errors.New("no cloud session was started")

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
	st, err := loadState(args[0], os.Getenv("AGENT_MAKO_SESSION"))
	if err != nil {
		// Starting afresh could make a second session of the same task.
		fmt.Fprintln(os.Stderr, agentcli.CloudProgram+": can't tell which cloud session this is for:", err)
		return 1
	}
	home, _ := os.UserHomeDir()
	project, _ := os.Getwd()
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

	r := &runner{
		in: in, out: out, claude: claude, st: st, noContext: *noContext, input: make(chan []byte),
		home: home, project: project, dir: filepath.Join(args[0], "copies"),
		configDir: cmp.Or(os.Getenv("CLAUDE_CONFIG_DIR"), filepath.Join(home, ".claude")),
		f:         follower{log: log, copies: make(chan copied, 1), timer: time.NewTimer(time.Hour), at: turnWorking},
	}
	r.f.timer.Stop()
	go r.read()
	return r.run(strings.TrimSpace(*prompt))
}

type runner struct {
	in, out   *os.File
	claude    string
	st        *state
	noContext bool
	// input is what is typed, which claude gets while it runs in the
	// terminal and the editor otherwise.
	input chan []byte
	ed    editor

	// configDir is Claude Code's, and dir an empty folder to copy sessions in.
	home, project, configDir, dir string

	f follower
}

func (r *runner) read() {
	defer close(r.input)
	for {
		b := make([]byte, 4096)
		n, err := r.in.Read(b)
		if n > 0 {
			r.input <- b[:n]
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
	fmt.Fprint(r.out, "\x1b]7501;"+body+"\x1b\\")
}

func (r *runner) run(prompt string) int {
	r.say("%sClaude Code in the cloud%s", bold, reset)
	switch {
	case r.st.ID != "":
		r.showSession()
		r.report(osc7501.StateIdle, "")
		r.f.newsAt, r.f.at = time.Now(), turnDone
		r.follow(0)
	case r.st.Starting:
		const cut = "Starting this cloud session was cut short, so it may already be running."
		r.say("%s%s%s\nLook at https://claude.ai/code first. A message sent here starts a new one.", red, cut, reset)
		r.tell(cut + " Look at [claude.ai](https://claude.ai/code) first. A message sent here starts a new one.")
		r.report(osc7501.StateIdle, "")
	case prompt != "":
		r.start(prompt)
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
	for {
		select {
		case b, ok := <-r.input:
			if !ok || r.typed(b) {
				return 0
			}
			r.prompt()
		case <-r.f.timer.C:
			r.copy()
		case c := <-r.f.copies:
			r.take(c)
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
	r.say("%s› %s%s", dim, firstLine(text), reset)
	uuid := r.wrote(text)
	if text == "/open" {
		answer := "No cloud session yet."
		if r.st.ID != "" {
			answer = "Opened " + r.st.url()
			if err := openURL(r.st.url()); err != nil {
				answer = "Could not open " + r.st.url() + ": " + err.Error()
			}
		}
		r.failed(uuid, answer)
		return
	}
	r.report(osc7501.StateWorking, "")
	if err := r.send(text); err != nil {
		r.failed(uuid, "Not sent: "+err.Error())
		r.rest()
		return
	}
	r.say("%sSent.%s", dim, reset)
	r.sent()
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

// rest reports the program at rest, unless the cloud still works on an
// earlier message.
func (r *runner) rest() {
	if r.st.ID == "" || !r.f.log.on() || r.f.at != turnWorking {
		r.report(osc7501.StateIdle, "")
	}
}

// sent follows a message the cloud session has, or rests when it can't be.
func (r *runner) sent() {
	if r.f.off || !r.f.log.on() {
		r.report(osc7501.StateIdle, "")
		return
	}
	r.expect()
}

// start has claude create the cloud session with task.
func (r *runner) start(task string) {
	msg := task
	if !r.noContext {
		c := collectContext(r.configDir, r.home, r.project)
		msg = c.message(task)
		if c.files > 0 {
			r.say("%sSending your CLAUDE.md and memory along: %d files, %d KB.%s", dim, c.files, (len(c.text)+1023)>>10, reset)
		}
		if n := len(c.omitted); n > 0 {
			r.say("%s%d memory files did not fit: %s%s", dim, n, strings.Join(c.omitted, ", "), reset)
		}
	}
	r.say("%s› %s%s", dim, firstLine(task), reset)
	uuid := r.wrote(task)
	r.report(osc7501.StateWorking, "")
	r.st.Starting = true
	if err := r.st.save(); err != nil {
		r.st.Starting = false
		r.failed(uuid, "Not started: "+err.Error())
		r.rest()
		return
	}
	id, err := r.create(msg)
	r.st.ID, r.st.Starting = id, false
	if serr := r.st.save(); serr != nil {
		r.say("%sThis cloud session could not be remembered: %v%s", red, serr, reset)
	}
	if err != nil {
		r.failed(uuid, "Not started: "+err.Error()+". Send a message to try again.")
		r.rest()
		return
	}
	r.showSession()
	r.tell("Working in the cloud. You can also follow it on [claude.ai](" + r.st.url() + ").")
	r.sent()
}

// create runs claude in a terminal of its own, shown in this one, as it may
// ask whether to trust the folder or upload the repository.
func (r *runner) create(msg string) (string, error) {
	cmd := exec.Command(r.claude, "--cloud="+msg)
	size, err := pty.GetsizeFull(r.out)
	if err != nil {
		size = &pty.Winsize{Cols: 80, Rows: 24}
	}
	tty, err := pty.StartWithSize(cmd, size)
	if err != nil {
		return "", err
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
	for output != nil {
		select {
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
				_ = cmd.Process.Signal(syscall.SIGHUP)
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
	if id := createdID(tail); id != "" {
		return id, nil
	}
	return "", cmp.Or(err, errNotStarted)
}

// question is the line below what claude asks. Its spaces may be cursor
// moves, which are gone.
var question = regexp.MustCompile(`to\s*confirm`)

func asks(output []byte) bool {
	return question.MatchString(textutil.StripANSI(string(output)))
}

// send passes text on to the cloud session.
func (r *runner) send(text string) error {
	ctx, cancel := context.WithTimeout(context.Background(), sendTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, r.claude, "-p", "--cloud="+r.st.ID, "--output-format=json")
	cmd.Stdin = strings.NewReader(text)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if ctx.Err() != nil {
		return errors.New("Claude Code did not answer in time, so it may have arrived; check the page before sending it again")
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
	return cmp.Or(err, errors.New("Claude Code did not say it was sent"))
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
