package helper

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"strings"
	"time"

	"github.com/ironpark/mako/internal/wire/agentcli"
)

const (
	maxAgentMessage   = 32 << 10
	readAgentTurns    = 3
	readAgentMaxTurns = 20
)

// RunAgentMsg implements the `mako-msg` CLI for background message waiting and
// messaging from any agent's shell.
func RunAgentMsg(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) < 2 {
		fmt.Fprintln(stderr, "usage: mako-msg <wait|read|send|list|profiles|inspect> [flags]")
		return 2
	}
	socket := args[0]
	sub := args[1]
	rest := args[2:]

	sessionID, token := agentCLICredentials(socket)
	if sessionID == "" || token == "" {
		fmt.Fprintln(stderr, "mako-msg: missing AGENT_MAKO_SESSION or session token")
		return 1
	}

	req := agentcli.Request{Session: sessionID, Token: token, Op: sub}
	switch sub {
	case "wait":
		fs := flag.NewFlagSet("mako-msg wait", flag.ContinueOnError)
		fs.SetOutput(stderr)
		after := fs.Uint64("after", 0, "only return messages with id > after")
		from := fs.String("from", "", "only wake on messages from this session ID")
		watch := fs.String("session", "", "also wake when these child session ID(s) finish, wait, or exit (comma-separated)")
		allChildren := fs.Bool("all-children", false, "also wake when any running child session spawned by this session finishes, waits, or exits")
		timeout := fs.Int("timeout", 600, "timeout in seconds (0 waits indefinitely)")
		noAck := fs.Bool("no-ack", false, "do not acknowledge returned messages")
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		req.AfterID = *after
		req.From = strings.TrimSpace(*from)
		for part := range strings.SplitSeq(*watch, ",") {
			if id := strings.TrimSpace(part); id != "" {
				req.WatchIDs = append(req.WatchIDs, id)
			}
		}
		req.WatchChildren = *allChildren
		req.TimeoutSec = *timeout
		req.NoTimeout = *timeout == 0
		req.Ack = !*noAck
		return runAgentMsgWait(socket, req, stdout, stderr)

	case "read":
		fs := flag.NewFlagSet("mako-msg read", flag.ContinueOnError)
		fs.SetOutput(stderr)
		after := fs.Uint64("after", 0, "return messages with id > after")
		ack := fs.Uint64("ack", 0, "acknowledge pending inbox messages through this ID (pending inbox only)")
		limit := fs.Int("limit", 50, "maximum messages to return (1..100)")
		includeHistory := fs.Bool("include-history", false, "read session-scoped message history (including delivered and uncertain messages) instead of only pending inbox")
		state := fs.String("state", "", "filter history by comma-separated delivery state (pending, delivered, uncertain, acknowledged, relayed, removed, all; implies --include-history)")
		includeSent := fs.Bool("include-sent", false, "include messages sent by this session when reading history (implies --include-history)")
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		req.AfterID = *after
		req.AckThrough = *ack
		req.Limit = *limit
		req.IncludeHistory = *includeHistory
		req.State = strings.TrimSpace(*state)
		req.IncludeSent = *includeSent

	case "send":
		if len(rest) < 1 {
			fmt.Fprintln(stderr, "usage: mako-msg send <to-session-id> <text...>")
			return 2
		}
		req.To = rest[0]
		if len(rest) == 1 || (len(rest) == 2 && rest[1] == "-") {
			b, err := io.ReadAll(io.LimitReader(stdin, maxAgentMessage+1))
			if err != nil {
				fmt.Fprintln(stderr, "mako-msg send:", err)
				return 1
			}
			req.Text = string(b)
		} else {
			req.Text = strings.Join(rest[1:], " ")
		}

	case "list":
		fs := flag.NewFlagSet("mako-msg list", flag.ContinueOnError)
		fs.SetOutput(stderr)
		others := fs.Bool("other-projects", false, "also list the agents of other projects that take messages, on this node and others")
		pos, err := parseInterleavedAgentFlags(fs, rest)
		if err != nil {
			return 2
		}
		if len(pos) != 0 {
			fmt.Fprintln(stderr, "usage: mako-msg list [--other-projects]")
			return 2
		}
		req.OtherProjects = *others

	case "inspect":
		fs := flag.NewFlagSet("mako-msg inspect", flag.ContinueOnError)
		fs.SetOutput(stderr)
		turns := fs.Int("turns", readAgentTurns, fmt.Sprintf("latest conversation turns to show, 0 to %d (0 shows the session alone)", readAgentMaxTurns))
		pos, err := parseInterleavedAgentFlags(fs, rest)
		if err != nil {
			return 2
		}
		if len(pos) != 1 {
			fmt.Fprintln(stderr, "usage: mako-msg inspect [--turns <n>] <session-id>")
			return 2
		}
		req.Inspect = pos[0]
		req.Turns = turns

	case "profiles":
		fs := flag.NewFlagSet("mako-msg profiles", flag.ContinueOnError)
		fs.SetOutput(stderr)
		node := fs.String("node", "", "inspect spawnable profiles on another node of this project")
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		req.Node = strings.TrimSpace(*node)

	default:
		fmt.Fprintf(stderr, "mako-msg: unknown subcommand %q (expected wait, read, send, list, profiles, inspect)\n", sub)
		return 2
	}

	resp, err := dialAgentCLI(socket, req)
	if err != nil {
		fmt.Fprintln(stderr, "mako-msg:", err)
		return 1
	}
	if !resp.OK {
		fmt.Fprintln(stderr, "mako-msg:", resp.Error)
		return 1
	}
	out, _ := json.MarshalIndent(resp, "", "  ")
	_, _ = stdout.Write(append(out, '\n'))
	return 0
}

func runAgentMsgWait(socket string, req agentcli.Request, stdout, stderr io.Writer) int {
	var deadline time.Time
	if !req.NoTimeout {
		sec := req.TimeoutSec
		if sec <= 0 {
			sec = 600
		}
		deadline = time.Now().Add(time.Duration(sec) * time.Second)
	}

	backoff := 100 * time.Millisecond
	maxBackoff := 2 * time.Second
	if req.NoTimeout {
		maxBackoff = 5 * time.Second
	}

	connectedOnce := false
	var lastErr error

	sleepWait := func() bool {
		wait := backoff
		if !req.NoTimeout {
			rem := time.Until(deadline)
			if rem <= 0 {
				return false
			}
			wait = min(wait, rem)
		}
		time.Sleep(wait)
		backoff = min(backoff*2, maxBackoff)
		return true
	}

	for {
		attemptReq := req
		if !req.NoTimeout {
			rem := time.Until(deadline)
			if rem <= 0 {
				if connectedOnce {
					resp := agentcli.Response{OK: true, Reason: "timeout", Messages: []agentcli.Message{}}
					out, _ := json.MarshalIndent(resp, "", "  ")
					_, _ = stdout.Write(append(out, '\n'))
					return 0
				}
				if lastErr != nil {
					fmt.Fprintln(stderr, "mako-msg:", lastErr)
				} else {
					fmt.Fprintln(stderr, "mako-msg: timeout")
				}
				return 1
			}
			attemptReq.TimeoutSec = max(1, int(math.Ceil(rem.Seconds())))
		}

		if os.Getenv(agentcli.AgentMCPTokenEnv) == "" {
			if refreshed := agentcli.ReadAgentToken(socket, attemptReq.Session); refreshed != "" {
				attemptReq.Token = refreshed
			}
		}

		conn, err := net.DialTimeout("unix", socket, 3*time.Second)
		if err != nil {
			lastErr = err
			if !isTransientDialErr(err) || !sleepWait() {
				if connectedOnce && !req.NoTimeout && time.Until(deadline) <= 0 {
					resp := agentcli.Response{OK: true, Reason: "timeout", Messages: []agentcli.Message{}}
					out, _ := json.MarshalIndent(resp, "", "  ")
					_, _ = stdout.Write(append(out, '\n'))
					return 0
				}
				fmt.Fprintln(stderr, "mako-msg:", err)
				return 1
			}
			continue
		}

		connectedOnce = true
		if err := json.NewEncoder(conn).Encode(attemptReq); err != nil {
			_ = conn.Close()
			lastErr = err
			if !isBrokenConnErr(err) || !sleepWait() {
				fmt.Fprintln(stderr, "mako-msg:", err)
				return 1
			}
			continue
		}

		if !req.NoTimeout {
			_ = conn.SetReadDeadline(deadline.Add(2 * time.Second))
		}

		var resp agentcli.Response
		err = json.NewDecoder(conn).Decode(&resp)
		_ = conn.Close()
		if err != nil {
			lastErr = err
			if isBrokenConnErr(err) || isTransientDialErr(err) {
				backoff = 100 * time.Millisecond
				if !sleepWait() {
					continue
				}
				continue
			}
			var netErr net.Error
			if !req.NoTimeout && errorsIsTimeout(err, &netErr) && time.Until(deadline) <= 0 {
				continue
			}
			fmt.Fprintln(stderr, "mako-msg:", err)
			return 1
		}

		if !resp.OK {
			fmt.Fprintln(stderr, "mako-msg:", resp.Error)
			return 1
		}
		out, _ := json.MarshalIndent(resp, "", "  ")
		_, _ = stdout.Write(append(out, '\n'))
		return 0
	}
}

func errorsIsTimeout(err error, target *net.Error) bool {
	if netErr, ok := err.(net.Error); ok {
		*target = netErr
		return netErr.Timeout()
	}
	return false
}
