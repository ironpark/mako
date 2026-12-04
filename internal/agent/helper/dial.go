package helper

import (
	"cmp"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"net"
	"os"
	"strings"
	"syscall"
	"time"

	"github.com/ironpark/mako/internal/wire/agentcli"
)

const defaultDialRetryWindow = 3 * time.Second

// agentCLICredentials resolves the calling session's ID and bearer token from
// an explicit MAKO_AGENT_MCP_TOKEN override or from the session's 0600 token
// file beside socket.
func agentCLICredentials(socket string) (sessionID, token string) {
	sessionID = cmp.Or(os.Getenv("AGENT_MAKO_SESSION"), os.Getenv("MAKO_SESSION"))
	if sessionID == "" {
		return "", ""
	}
	token = cmp.Or(os.Getenv(agentcli.AgentMCPTokenEnv), agentcli.ReadAgentToken(socket, sessionID))
	return sessionID, token
}

// isTransientDialErr reports whether err indicates a socket restart or
// transient refusal where retrying Dial is safe.
func isTransientDialErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, os.ErrNotExist) ||
		errors.Is(err, syscall.ENOENT) ||
		errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.EAGAIN) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "connection refused") ||
		strings.Contains(msg, "connection reset") ||
		strings.Contains(msg, "no such file or directory")
}

// isBrokenConnErr reports whether err indicates a connection closed or reset
// by the remote peer.
func isBrokenConnErr(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, net.ErrClosed) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.EPIPE)
}

// dialUnixWithRetry dials a Unix domain socket, retrying transient dial errors
// with exponential backoff up to maxWait.
func dialUnixWithRetry(socket string, dialTimeout, maxWait time.Duration) (net.Conn, error) {
	if dialTimeout <= 0 {
		dialTimeout = 3 * time.Second
	}
	deadline := time.Now().Add(maxWait)
	backoff := 100 * time.Millisecond
	for {
		conn, err := net.DialTimeout("unix", socket, dialTimeout)
		if err == nil {
			return conn, nil
		}
		if maxWait <= 0 || !isTransientDialErr(err) {
			return nil, err
		}
		rem := time.Until(deadline)
		if rem <= 0 {
			return nil, err
		}
		wait := min(backoff, rem)
		time.Sleep(wait)
		backoff = min(backoff*2, time.Second)
	}
}

// dialAgentCLI sends req to socket and decodes the response. Transient Dial
// failures are retried up to defaultDialRetryWindow BEFORE sending req; errors
// after sending req are returned immediately without retrying.
func dialAgentCLI(socket string, req agentcli.Request) (agentcli.Response, error) {
	return dialAgentCLIWithRetry(socket, req, defaultDialRetryWindow)
}

func dialAgentCLIWithRetry(socket string, req agentcli.Request, dialRetryMax time.Duration) (agentcli.Response, error) {
	conn, err := dialUnixWithRetry(socket, 3*time.Second, dialRetryMax)
	if err != nil {
		return agentcli.Response{}, err
	}
	defer conn.Close()

	// Refresh file-based token right before sending if not explicitly pinned in env.
	if os.Getenv(agentcli.AgentMCPTokenEnv) == "" && req.Session != "" {
		if refreshed := agentcli.ReadAgentToken(socket, req.Session); refreshed != "" {
			req.Token = refreshed
		}
	}

	if err := json.NewEncoder(conn).Encode(req); err != nil {
		return agentcli.Response{}, err
	}
	var resp agentcli.Response
	if err := json.NewDecoder(conn).Decode(&resp); err != nil {
		return agentcli.Response{}, err
	}
	return resp, nil
}

// parseInterleavedAgentFlags allows flags before or after positional arguments.
func parseInterleavedAgentFlags(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for len(args) > 0 {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		rem := fs.Args()
		if len(rem) == 0 {
			break
		}
		if rem[0] == "--" {
			pos = append(pos, rem[1:]...)
			break
		}
		pos = append(pos, rem[0])
		args = rem[1:]
	}
	return pos, nil
}
