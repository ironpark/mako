package helper

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"time"

	"github.com/ironpark/mako/internal/wire/agentcli"
)

const (
	mcpInitialBackoff = 100 * time.Millisecond
	mcpMaxBackoff     = 10 * time.Second
)

type mcpProxyPolicy struct {
	initialBackoff time.Duration
	maxBackoff     time.Duration
	dialTimeout    time.Duration
}

type mcpEnvelope struct {
	JSONRPC string          `json:"jsonrpc,omitempty"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
}

type mcpErrorResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Error   mcpErrorBody    `json:"error"`
}

type mcpErrorBody struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

const mcpToolsListChangedNotification = `{"jsonrpc":"2.0","method":"notifications/tools/list_changed"}`

// RunAgentMCP bridges an agent's stdio MCP stream to the daemon's agents.sock.
// If agents.sock disconnects while stdin remains open (e.g. during a daemon
// restart), RunAgentMCP keeps stdin/stdout open, fails any in-flight request
// IDs with JSON-RPC error -32000, reconnects with exponential backoff, replays
// cached initialize and notifications/initialized, emits a single
// notifications/tools/list_changed notification, and resumes forwarding.
func RunAgentMCP(args []string, stdin io.Reader, stdout io.Writer) error {
	return runAgentMCPWithPolicy(args, stdin, stdout, mcpProxyPolicy{
		initialBackoff: mcpInitialBackoff,
		maxBackoff:     mcpMaxBackoff,
		dialTimeout:    2 * time.Second,
	})
}

func runAgentMCPWithPolicy(args []string, stdin io.Reader, stdout io.Writer, policy mcpProxyPolicy) error {
	if len(args) != 1 || args[0] == "" {
		return errors.New("expected the session's MCP socket and credentials")
	}
	socket := args[0]
	sessionID := cmp.Or(os.Getenv("MAKO_SESSION"), os.Getenv("AGENT_MAKO_SESSION"))
	token := cmp.Or(os.Getenv(agentcli.AgentMCPTokenEnv), agentcli.ReadAgentToken(socket, sessionID))
	if sessionID == "" || token == "" {
		return errors.New("expected the session's MCP socket and credentials")
	}

	if policy.initialBackoff <= 0 {
		policy.initialBackoff = mcpInitialBackoff
	}
	if policy.maxBackoff < policy.initialBackoff {
		policy.maxBackoff = policy.initialBackoff
	}
	if policy.dialTimeout <= 0 {
		policy.dialTimeout = 2 * time.Second
	}

	conn, connReader, err := dialAndHelloMCP(socket, sessionID, token, policy.dialTimeout)
	if err != nil {
		return err
	}

	stdinLines := make(chan []byte, 16)
	go readLines(stdin, stdinLines)

	var (
		initReq          []byte
		initIDKey        string
		initializedNotif []byte
		inFlight         = map[string]json.RawMessage{}
		inFlightOrder    []string
		pendingStdin     [][]byte
		pendingBytes     int
	)
	const maxPendingStdinBytes = 8 << 20

	recordRequest := func(line []byte) {
		var env mcpEnvelope
		if json.Unmarshal(line, &env) != nil {
			return
		}
		if env.Method == "initialize" && hasRPCID(env.ID) {
			initReq = bytes.Clone(line)
			initIDKey = canonicalRPCID(env.ID)
		} else if env.Method == "notifications/initialized" {
			initializedNotif = bytes.Clone(line)
		}
		if env.Method != "" && hasRPCID(env.ID) {
			key := canonicalRPCID(env.ID)
			if _, exists := inFlight[key]; !exists {
				inFlightOrder = append(inFlightOrder, key)
			}
			inFlight[key] = bytes.Clone(env.ID)
		}
	}

	clearResponse := func(line []byte) {
		var env mcpEnvelope
		if json.Unmarshal(line, &env) != nil {
			return
		}
		if env.Method == "" && hasRPCID(env.ID) {
			delete(inFlight, canonicalRPCID(env.ID))
			if len(inFlight) == 0 {
				inFlightOrder = inFlightOrder[:0]
			} else if len(inFlightOrder) > 64 && len(inFlightOrder) > len(inFlight)*2 {
				compacted := inFlightOrder[:0]
				for _, k := range inFlightOrder {
					if _, ok := inFlight[k]; ok {
						compacted = append(compacted, k)
					}
				}
				inFlightOrder = compacted
			}
		}
	}

	failInFlight := func() error {
		for _, key := range inFlightOrder {
			id, ok := inFlight[key]
			if !ok {
				continue
			}
			resp := mcpErrorResponse{
				JSONRPC: "2.0",
				ID:      id,
				Error: mcpErrorBody{
					Code:    -32000,
					Message: "mako daemon restarted; retry if safe",
				},
			}
			b, err := json.Marshal(resp)
			if err != nil {
				return err
			}
			if _, err := writeLine(stdout, b); err != nil {
				return err
			}
		}
		clear(inFlight)
		inFlightOrder = inFlightOrder[:0]
		return nil
	}

	for {
		connLines := make(chan []byte, 16)
		go readLines(connReader, connLines)

		// Flush any stdin lines buffered while reconnecting.
		disconnected := false
		for len(pendingStdin) > 0 {
			line := pendingStdin[0]
			pendingStdin = pendingStdin[1:]
			pendingBytes -= len(line)
			recordRequest(line)
			if _, err := writeLine(conn, line); err != nil {
				disconnected = true
				break
			}
		}

		for !disconnected {
			select {
			case line, ok := <-stdinLines:
				if !ok {
					_ = conn.Close()
					return nil
				}
				recordRequest(line)
				if _, err := writeLine(conn, line); err != nil {
					disconnected = true
				}
			case line, ok := <-connLines:
				if !ok {
					disconnected = true
					break
				}
				clearResponse(line)
				if _, err := writeLine(stdout, line); err != nil {
					_ = conn.Close()
					return err
				}
			}
		}

		_ = conn.Close()

		// Fail any requests that were in flight when the daemon disconnected.
		if err := failInFlight(); err != nil {
			return err
		}

		// Reconnect loop with exponential backoff until stdin closes or daemon returns.
		backoff := policy.initialBackoff
		for {
			// Keep a single deadline timer per attempt so incoming stdin lines
			// do not continuously reset the reconnect backoff.
			timer := time.NewTimer(backoff)
			waitReconnect := true
			for waitReconnect {
				select {
				case line, ok := <-stdinLines:
					if !ok {
						timer.Stop()
						return nil
					}
					if pendingBytes+len(line) <= maxPendingStdinBytes {
						pendingStdin = append(pendingStdin, line)
						pendingBytes += len(line)
					} else {
						// Queue full; immediately fail RPC requests instead of unbounded growth.
						recordRequest(line)
						if err := failInFlight(); err != nil {
							timer.Stop()
							return err
						}
					}
				case <-timer.C:
					waitReconnect = false
				}
			}

			// Re-read token in case a restarted daemon or caller updated it.
			if envTok := os.Getenv(agentcli.AgentMCPTokenEnv); envTok != "" {
				token = envTok
			} else if fileTok := agentcli.ReadAgentToken(socket, sessionID); fileTok != "" {
				token = fileTok
			}

			newConn, newReader, err := reconnectAndReplayMCP(socket, sessionID, token, initReq, initIDKey, initializedNotif, policy.dialTimeout)
			if err != nil {
				backoff = min(backoff*2, policy.maxBackoff)
				continue
			}

			if len(initReq) > 0 {
				if _, err := writeLine(stdout, []byte(mcpToolsListChangedNotification)); err != nil {
					_ = newConn.Close()
					return err
				}
			}
			conn = newConn
			connReader = newReader
			break
		}
	}
}

func dialAndHelloMCP(socket, sessionID, token string, timeout time.Duration) (net.Conn, *bufio.Reader, error) {
	conn, err := net.DialTimeout("unix", socket, timeout)
	if err != nil {
		return nil, nil, err
	}
	if err := json.NewEncoder(conn).Encode(agentcli.AgentMCPHello{Session: sessionID, Token: token}); err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	return conn, bufio.NewReader(conn), nil
}

func reconnectAndReplayMCP(socket, sessionID, token string, initReq []byte, initIDKey string, initializedNotif []byte, dialTimeout time.Duration) (net.Conn, *bufio.Reader, error) {
	conn, reader, err := dialAndHelloMCP(socket, sessionID, token, dialTimeout)
	if err != nil {
		return nil, nil, err
	}
	if len(initReq) == 0 {
		return conn, reader, nil
	}

	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := writeLine(conn, initReq); err != nil {
		_ = conn.Close()
		return nil, nil, err
	}

	// Consume the new daemon's synthetic initialize response internally so we
	// never leak a duplicate initialize response to stdout.
	for {
		line, err := readSingleLine(reader)
		if err != nil {
			_ = conn.Close()
			return nil, nil, err
		}
		var env mcpEnvelope
		if json.Unmarshal(line, &env) != nil {
			continue
		}
		if env.Method == "" && hasRPCID(env.ID) && canonicalRPCID(env.ID) == initIDKey {
			break
		}
	}

	if len(initializedNotif) > 0 {
		if _, err := writeLine(conn, initializedNotif); err != nil {
			_ = conn.Close()
			return nil, nil, err
		}
	}
	_ = conn.SetDeadline(time.Time{})
	return conn, reader, nil
}

func readLines(r io.Reader, out chan<- []byte) {
	defer close(out)
	br, ok := r.(*bufio.Reader)
	if !ok {
		br = bufio.NewReader(r)
	}
	for {
		line, err := readSingleLine(br)
		if len(line) > 0 {
			out <- line
		}
		if err != nil {
			return
		}
	}
}

func readSingleLine(br *bufio.Reader) ([]byte, error) {
	for {
		line, err := br.ReadBytes('\n')
		trimmed := bytes.TrimRight(line, "\r\n")
		if len(trimmed) > 0 {
			return trimmed, err
		}
		if err != nil {
			return nil, err
		}
	}
}

func writeLine(w io.Writer, line []byte) (int, error) {
	buf := make([]byte, len(line)+1)
	copy(buf, line)
	buf[len(line)] = '\n'
	return w.Write(buf)
}

func hasRPCID(id json.RawMessage) bool {
	trimmed := bytes.TrimSpace(id)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null"))
}

func canonicalRPCID(id json.RawMessage) string {
	var buf bytes.Buffer
	if json.Compact(&buf, id) == nil {
		return buf.String()
	}
	return string(bytes.TrimSpace(id))
}
