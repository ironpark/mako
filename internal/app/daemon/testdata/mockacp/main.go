// Command mockacp is a scriptable ACP stdio peer for daemon restart tests.
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	acp "github.com/ironpark/acp-go"
	"github.com/ironpark/ggrep/regexp"
)

type object = map[string]any

type options struct {
	mode, scenario, logFile                           string
	gate, resume, ready, streamed, done, asked, wrote string
	reverseID, fsPath, fsContent                      string
	promptError                                       bool
}

func (o *options) parse() error {
	flag.StringVar(&o.mode, "mode", "v2", "v1-only, v2, or auto-v1-fallback")
	flag.StringVar(&o.mode, "protocol", "v2", "alias for --mode")
	flag.StringVar(&o.scenario, "scenario", "controls-and-commands", "stream-10k-deltas, mid-turn-disconnect, ask-permission, call-fs-read, call-fs-write, slow-prompt-orphan, or controls-and-commands")
	flag.StringVar(&o.logFile, "log-file", "", "append each inbound JSON-RPC envelope with its agent pid as JSONL")
	flag.StringVar(&o.gate, "gate-file", "", "wait for this file after the prompt reaches --ready-file")
	flag.StringVar(&o.resume, "resume-file", "", "wait for this file before completing a mid-turn-disconnect turn")
	flag.StringVar(&o.ready, "ready-file", "", "create when the prompt reaches its gate")
	flag.StringVar(&o.streamed, "streamed-file", "", "create after writing the entire offline burst")
	flag.StringVar(&o.done, "done-file", "", "create after writing the terminal prompt result or idle update")
	flag.StringVar(&o.asked, "asked-file", "", "create after writing the permission request")
	flag.StringVar(&o.wrote, "wrote-sent-file", "", "create after writing the fs/write_text_file request")
	flag.StringVar(&o.reverseID, "reverse-id", `"mock-reverse"`, "reverse RPC ID as a JSON string or integer")
	flag.StringVar(&o.fsPath, "fs-path", "mockacp.txt", "host file path, relative to the session cwd or absolute")
	flag.StringVar(&o.fsContent, "fs-content", "mockacp write\n", "content for fs/write_text_file")
	flag.BoolVar(&o.promptError, "prompt-error", false, "fail the gated slow-prompt-orphan request")
	flag.Parse()
	switch o.mode {
	case "v1-only", "v2", "auto-v1-fallback":
	default:
		return fmt.Errorf("unknown protocol %q", o.mode)
	}
	switch o.scenario {
	case "mid-turn-disconnect", "slow-prompt-orphan":
		if o.gate == "" {
			return fmt.Errorf("%s requires --gate-file", o.scenario)
		}
	case "call-fs-read", "call-fs-write":
		if o.mode == "v2" {
			return fmt.Errorf("%s requires ACP v1", o.scenario)
		}
	case "stream-10k-deltas", "ask-permission", "controls-and-commands":
	default:
		return fmt.Errorf("unknown scenario %q", o.scenario)
	}
	o.reverseID = strings.TrimSpace(o.reverseID)
	if !json.Valid([]byte(o.reverseID)) || (o.reverseID[0] != '"' && !regexp.MustCompile(`^-?[0-9]+$`).MatchString(o.reverseID)) {
		return errors.New("--reverse-id requires a JSON string or integer")
	}
	return nil
}

type envelope struct {
	Version string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *wireError      `json:"error,omitempty"`
}

type wireError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

type agent struct {
	options
	out                        *json.Encoder
	log                        *json.Encoder
	version                    int
	initialized, probeRejected bool
	sessions                   map[string]*session
	nextSession, nextTurn      int
	active                     *turn
	gatePath                   string
	onGate                     func() error
}

func main() {
	var opts options
	if err := opts.parse(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	if err := serve(opts); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func serve(opts options) error {
	a := &agent{options: opts, out: json.NewEncoder(os.Stdout), sessions: make(map[string]*session), version: 2}
	if opts.mode != "v2" {
		a.version = 1
	}
	if opts.logFile != "" {
		f, err := os.OpenFile(opts.logFile, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0600)
		if err != nil {
			return err
		}
		defer f.Close()
		a.log = json.NewEncoder(f)
	}

	// Only the input reader is concurrent. Dispatch, gates, turns and stdout
	// share one event loop so marker files unambiguously order wire writes.
	input := make(chan envelope)
	readErr := make(chan error, 1)
	go func() {
		scanner := bufio.NewScanner(os.Stdin)
		scanner.Buffer(make([]byte, 64<<10), 4<<20)
		for scanner.Scan() {
			line := bytes.TrimSpace(scanner.Bytes())
			if len(line) == 0 {
				continue
			}
			var msg envelope
			if err := json.Unmarshal(line, &msg); err != nil {
				readErr <- err
				return
			}
			input <- msg
		}
		readErr <- scanner.Err()
	}()

	for {
		var tick <-chan time.Time
		if a.onGate != nil {
			if _, err := os.Stat(a.gatePath); err == nil {
				next := a.onGate
				a.onGate = nil
				if err := next(); err != nil {
					return err
				}
				continue
			} else if !errors.Is(err, os.ErrNotExist) {
				return err
			}
			tick = time.After(5 * time.Millisecond)
		}
		select {
		case err := <-readErr:
			return err
		case <-tick:
		case msg := <-input:
			if a.log != nil {
				if err := a.log.Encode(struct {
					envelope
					PID int `json:"pid"`
				}{msg, os.Getpid()}); err != nil {
					return err
				}
			}
			if err := a.dispatch(msg); err != nil {
				return err
			}
		}
	}
}

func (a *agent) reply(id json.RawMessage, result object) error {
	return a.out.Encode(object{"jsonrpc": "2.0", "id": id, "result": result})
}

func (a *agent) reject(id json.RawMessage, err *acp.RequestError) error {
	detail := object{"code": err.Code, "message": err.Message}
	if err.Data != nil {
		detail["data"] = err.Data
	}
	return a.out.Encode(object{"jsonrpc": "2.0", "id": id, "error": detail})
}

func (a *agent) update(sid string, update object) error {
	return a.out.Encode(object{"jsonrpc": "2.0", "method": "session/update", "params": object{"sessionId": sid, "update": update}})
}

type params struct {
	ProtocolVersion uint16            `json:"protocolVersion"`
	SessionID       string            `json:"sessionId"`
	Cwd             string            `json:"cwd"`
	ModeID          string            `json:"modeId"`
	ConfigID        string            `json:"configId"`
	Value           string            `json:"value"`
	Type            string            `json:"type"`
	Prompt          []json.RawMessage `json:"prompt"`
}

func (a *agent) dispatch(msg envelope) error {
	if msg.Method == "" {
		return a.reverseResponse(msg)
	}
	var p params
	if err := json.Unmarshal(msg.Params, &p); err != nil {
		if msg.ID == nil {
			return nil
		}
		return a.reject(msg.ID, acp.InvalidParams(err.Error()))
	}
	if msg.ID == nil {
		if msg.Method == "session/cancel" && a.active != nil && a.active.sid == p.SessionID {
			return a.finish("cancelled")
		}
		return nil
	}
	if msg.Method == "initialize" {
		if int(p.ProtocolVersion) != a.version {
			a.probeRejected = a.mode == "auto-v1-fallback"
			return a.reject(msg.ID, acp.UnsupportedProtocolVersion(p.ProtocolVersion, uint16(a.version)))
		}
		if a.initialized || a.probeRejected {
			return a.reject(msg.ID, acp.InvalidRequest("initialize requires a fresh process"))
		}
		a.initialized = true
		info := object{"name": "mockacp", "version": "1"}
		result := object{"protocolVersion": a.version, "authMethods": []any{}}
		if a.version == 1 {
			result["agentInfo"] = info
			result["agentCapabilities"] = object{"loadSession": true, "sessionCapabilities": object{"list": object{}, "resume": object{}, "close": object{}}}
		} else {
			result["info"] = info
			result["capabilities"] = object{"session": object{}}
		}
		return a.reply(msg.ID, result)
	}
	if !a.initialized {
		return a.reject(msg.ID, acp.InvalidRequest("initialize first"))
	}
	return a.sessionRequest(msg, p)
}

func mark(path string) error {
	if path == "" {
		return nil
	}
	return os.WriteFile(path, nil, 0600)
}

func (a *agent) afterFile(path string, next func() error) error {
	if path == "" {
		return next()
	}
	a.gatePath, a.onGate = path, next
	return nil
}
