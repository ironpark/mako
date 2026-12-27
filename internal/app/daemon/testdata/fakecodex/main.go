package main

import (
	"bufio"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"
)

const wsGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

func main() {
	if len(os.Args) >= 3 && os.Args[1] == "app-server" && os.Args[2] == "--help" {
		fmt.Println("codex app-server --listen <addr>")
		return
	}
	if len(os.Args) >= 2 && os.Args[1] == "--help" {
		fmt.Println("codex --remote <addr>")
		return
	}
	if len(os.Args) < 2 || os.Args[1] != "app-server" {
		// Act as a dummy TUI process if invoked without app-server.
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
		<-sigCh
		return
	}

	var listenAddr, tokFile string
	for i := 2; i < len(os.Args); i++ {
		switch os.Args[i] {
		case "--listen":
			if i+1 < len(os.Args) {
				listenAddr = os.Args[i+1]
				i++
			}
		case "--ws-token-file":
			if i+1 < len(os.Args) {
				tokFile = os.Args[i+1]
				i++
			}
		}
	}

	var expectedTok string
	if tokFile != "" {
		if b, err := os.ReadFile(tokFile); err == nil {
			expectedTok = strings.TrimSpace(string(b))
		}
	}

	var ln net.Listener
	var err error
	if strings.HasPrefix(listenAddr, "unix://") {
		sockPath := strings.TrimPrefix(listenAddr, "unix://")
		ln, err = net.Listen("unix", sockPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "listen unix failed: %v\n", err)
			os.Exit(1)
		}
	} else {
		addr := strings.TrimPrefix(listenAddr, "ws://")
		if addr == "" {
			addr = "127.0.0.1:0"
		}
		ln, err = net.Listen("tcp", addr)
		if err != nil {
			fmt.Fprintf(os.Stderr, "listen tcp failed: %v\n", err)
			os.Exit(1)
		}
		fmt.Fprintf(os.Stderr, "listening on ws://%s\n", ln.Addr().String())
	}
	fmt.Fprintln(os.Stderr, "fake codex app-server booted")
	defer ln.Close()

	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		go serveConn(conn, expectedTok)
	}
}

func appendRPCRecord(method string, params json.RawMessage) {
	logPath := os.Getenv("MAKO_FAKE_CODEX_LOG")
	if logPath == "" {
		return
	}
	rec, _ := json.Marshal(map[string]any{
		"method": method,
		"params": json.RawMessage(params),
	})
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	_, _ = f.Write(append(rec, '\n'))
	_ = f.Close()
}

func serveConn(conn net.Conn, expectedTok string) {
	defer conn.Close()
	br := bufio.NewReader(conn)
	req, err := http.ReadRequest(br)
	if err != nil {
		return
	}
	if expectedTok != "" && req.Header.Get("Authorization") != "Bearer "+expectedTok {
		_, _ = io.WriteString(conn, "HTTP/1.1 401 Unauthorized\r\nConnection: close\r\n\r\n")
		return
	}
	key := req.Header.Get("Sec-WebSocket-Key")
	if key == "" {
		_, _ = io.WriteString(conn, "HTTP/1.1 400 Bad Request\r\nConnection: close\r\n\r\n")
		return
	}
	h := sha1.Sum([]byte(key + wsGUID))
	accept := base64.StdEncoding.EncodeToString(h[:])
	resp := "HTTP/1.1 101 Switching Protocols\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Accept: " + accept + "\r\n\r\n"
	if _, err := io.WriteString(conn, resp); err != nil {
		return
	}

	var writeMu sync.Mutex
	sendJSON := func(v any) error {
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		writeMu.Lock()
		defer writeMu.Unlock()
		return writeWSText(conn, b)
	}

	threadID := os.Getenv("MAKO_FAKE_CODEX_THREAD")
	if threadID == "" {
		threadID = "th-core-1"
	}
	threadStatus := os.Getenv("MAKO_FAKE_CODEX_STATUS")
	if threadStatus == "" {
		threadStatus = "waitingOnApproval"
	}
	resumeErrMsg := os.Getenv("MAKO_FAKE_CODEX_RESUME_ERR")
	emitOnResume := os.Getenv("MAKO_FAKE_CODEX_EMIT_ON_RESUME") == "1"
	triggerFile := os.Getenv("MAKO_FAKE_CODEX_TRIGGER_FILE")

	for {
		opcode, payload, err := readWSFrame(br)
		if err != nil {
			return
		}
		if opcode == 0x8 {
			return
		}
		if opcode == 0x9 {
			writeMu.Lock()
			_ = writeWSFrame(conn, 0xA, payload)
			writeMu.Unlock()
			continue
		}
		if opcode != 0x1 && opcode != 0x2 {
			continue
		}
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if json.Unmarshal(payload, &msg) != nil {
			continue
		}
		appendRPCRecord(msg.Method, msg.Params)
		if len(msg.ID) == 0 || string(msg.ID) == "null" {
			continue
		}

		switch msg.Method {
		case "initialize":
			_ = sendJSON(map[string]any{
				"id": msg.ID,
				"result": map[string]any{
					"userAgent":      "fake-codex/1.0",
					"platformFamily": "unix",
				},
			})
		case "getAuthStatus":
			authMode := os.Getenv("MAKO_FAKE_CODEX_AUTH_MODE")
			if authMode == "" {
				_ = sendJSON(map[string]any{"id": msg.ID, "result": map[string]any{}})
				continue
			}
			if authMode == "none" {
				_ = sendJSON(map[string]any{"id": msg.ID, "result": map[string]any{"authMethod": nil, "requiresOpenaiAuth": true}})
				continue
			}
			_ = sendJSON(map[string]any{"id": msg.ID, "result": map[string]any{"authMethod": authMode, "requiresOpenaiAuth": true}})
		case "account/read":
			acctID := os.Getenv("MAKO_FAKE_CODEX_ACCOUNT_ID")
			res := map[string]any{
				"account":            map[string]any{"type": "chatgpt", "planType": "pro"},
				"requiresOpenaiAuth": true,
			}
			if acctID != "" {
				res["workspaceRouting"] = map[string]any{"chatgptAccountId": acctID}
			}
			_ = sendJSON(map[string]any{"id": msg.ID, "result": res})
		case "account/rateLimits/read":
			_ = sendJSON(map[string]any{
				"id": msg.ID,
				"result": map[string]any{
					"rateLimits": map[string]any{
						"limitId": "codex",
						"primary": map[string]any{
							"usedPercent":        12.0,
							"windowDurationMins": 300,
							"resetsAt":           1700000000,
						},
					},
				},
			})
		case "config/read":
			_ = sendJSON(map[string]any{
				"id": msg.ID,
				"result": map[string]any{
					"config": map[string]any{"service_tier": "fast"},
				},
			})
		case "thread/loaded/list":
			_ = sendJSON(map[string]any{
				"id":     msg.ID,
				"result": map[string]any{"data": []string{threadID}},
			})
		case "thread/read":
			var activeFlags []string
			statusType := "active"
			switch threadStatus {
			case "waitingOnApproval":
				activeFlags = []string{"waitingOnApproval"}
			case "idle":
				statusType = "idle"
			}
			_ = sendJSON(map[string]any{
				"id": msg.ID,
				"result": map[string]any{
					"serviceTier": "priority",
					"thread": map[string]any{
						"id":              threadID,
						"model":           "gpt-6.2-sol",
						"reasoningEffort": "high",
						"status": map[string]any{
							"type":        statusType,
							"activeFlags": activeFlags,
						},
						"goal": map[string]any{
							"threadId":  threadID,
							"objective": "ship phase 1",
							"status":    "active",
							"updatedAt": 1781690000,
						},
					},
				},
			})
			if resumeErrMsg != "" && emitOnResume {
				go func() {
					_ = sendJSON(map[string]any{
						"method": "turn/completed",
						"params": map[string]any{
							"threadId": threadID,
							"turn":     map[string]any{"id": "turn-live", "status": "completed"},
						},
					})
				}()
			}
		case "thread/turns/list":
			_ = sendJSON(map[string]any{
				"id": msg.ID,
				"result": map[string]any{"data": []map[string]any{
					{"id": "turn-live", "status": "inProgress"},
					{"id": "turn-0", "status": "completed"},
				}},
			})
		case "thread/resume":
			if resumeErrMsg != "" {
				_ = sendJSON(map[string]any{
					"id":    msg.ID,
					"error": map[string]any{"code": -32600, "message": resumeErrMsg},
				})
				continue
			}
			_ = sendJSON(map[string]any{
				"id": msg.ID,
				"result": map[string]any{
					"model":           "gpt-6.2-sol",
					"reasoningEffort": "high",
					"serviceTier":     "priority",
					"thread": map[string]any{
						"id": threadID,
						"status": map[string]any{
							"type":        "active",
							"activeFlags": []string{"waitingOnApproval"},
						},
					},
				},
			})
			if emitOnResume {
				go func() {
					// Wait until triggerFile exists if configured, else emit immediately.
					if triggerFile != "" {
						for {
							if _, err := os.Stat(triggerFile); err == nil {
								break
							}
							time.Sleep(10 * time.Millisecond)
						}
					}
					_ = sendJSON(map[string]any{
						"method": "thread/status/changed",
						"params": map[string]any{
							"threadId": threadID,
							"status":   map[string]any{"type": "active", "activeFlags": []string{}},
						},
					})
					_ = sendJSON(map[string]any{
						"method": "item/agentMessage/delta",
						"params": map[string]any{
							"threadId": threadID, "turnId": "turn-live", "itemId": "msg-1", "delta": "resumed live!",
						},
					})
					_ = sendJSON(map[string]any{
						"method": "turn/completed",
						"params": map[string]any{
							"threadId": threadID,
							"turn":     map[string]any{"id": "turn-live", "status": "completed"},
						},
					})
				}()
			}
		case "thread/backgroundTerminals/list":
			_ = sendJSON(map[string]any{
				"id":     msg.ID,
				"result": map[string]any{"data": []any{}},
			})
		default:
			_ = sendJSON(map[string]any{
				"id":     msg.ID,
				"result": map[string]any{},
			})
		}
	}
}

func readWSFrame(r *bufio.Reader) (byte, []byte, error) {
	var hdr [2]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	opcode := hdr[0] & 0x0f
	masked := hdr[1]&0x80 != 0
	length := uint64(hdr[1] & 0x7f)
	switch length {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(r, ext[:]); err != nil {
			return 0, nil, err
		}
		length = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(r, ext[:]); err != nil {
			return 0, nil, err
		}
		length = binary.BigEndian.Uint64(ext[:])
	}
	var mask [4]byte
	if masked {
		if _, err := io.ReadFull(r, mask[:]); err != nil {
			return 0, nil, err
		}
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(r, payload); err != nil {
		return 0, nil, err
	}
	if masked {
		for i := range payload {
			payload[i] ^= mask[i%4]
		}
	}
	return opcode, payload, nil
}

func writeWSText(w io.Writer, payload []byte) error {
	return writeWSFrame(w, 0x1, payload)
}

func writeWSFrame(w io.Writer, opcode byte, payload []byte) error {
	var hdr [10]byte
	hdr[0] = 0x80 | (opcode & 0x0f)
	n := len(payload)
	var hlen int
	switch {
	case n < 126:
		hdr[1] = byte(n)
		hlen = 2
	case n <= 0xffff:
		hdr[1] = 126
		binary.BigEndian.PutUint16(hdr[2:4], uint16(n))
		hlen = 4
	default:
		hdr[1] = 127
		binary.BigEndian.PutUint64(hdr[2:10], uint64(n))
		hlen = 10
	}
	if _, err := w.Write(hdr[:hlen]); err != nil {
		return err
	}
	if n > 0 {
		if _, err := w.Write(payload); err != nil {
			return err
		}
	}
	return nil
}
