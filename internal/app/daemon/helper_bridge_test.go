package daemon

import (
	"encoding/json"
	"io"
	"net"
	"time"

	"github.com/ironpark/mako/internal/agent/helper"
	"github.com/ironpark/mako/internal/wire/agentcli"
)

const (
	redacted            = helper.Redacted
	secretFileDirPrefix = helper.SecretFileDirPrefix
)

func newScrubWriter(w io.Writer, secrets [][]byte) *helper.ScrubWriter {
	return helper.NewScrubWriter(w, secrets)
}

func readHookToken(socket, session string) string {
	return agentcli.ReadHookToken(socket, session)
}

func readAgentToken(socket, session string) string {
	return agentcli.ReadAgentToken(socket, session)
}

func runHook(args []string, stdin io.Reader, out io.Writer) {
	helper.RunHook(args, stdin, out)
}

func runStatusLine(args []string, stdin io.Reader, out io.Writer) {
	helper.RunStatusLine(args, stdin, out)
}

func namedEvent(input []byte, event string) ([]byte, error) {
	return helper.NamedEvent(input, event)
}

func runClip(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	return helper.RunClip(args, stdin, stdout, stderr)
}

func runAgentMsg(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	return helper.RunAgentMsg(args, stdin, stdout, stderr)
}

func runAgentPlugin(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	return helper.RunAgentPlugin(args, stdin, stdout, stderr)
}

func runAgentProject(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	return helper.RunAgentProject(args, stdin, stdout, stderr)
}

func runAgentSecret(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	return helper.RunAgentSecret(args, stdin, stdout, stderr)
}

func runAgentSecretAskpass(args []string, stdout, stderr io.Writer) int {
	return helper.RunAgentSecretAskpass(args, stdout, stderr)
}

func runSecretExec(args []string, stdin io.Reader, stdout, stderr io.Writer, get func(id string) ([]byte, error)) int {
	return helper.RunSecretExec(args, stdin, stdout, stderr, get)
}

func runAgentMCP(args []string, stdin io.Reader, stdout io.Writer) error {
	return helper.RunAgentMCP(args, stdin, stdout)
}

func runAgentMCPExec(args []string, stderr io.Writer) error {
	return helper.RunAgentMCPExec(args, stderr)
}

func sendHook(socket string, msg hookMessage) (net.Conn, error) {
	conn, err := net.DialTimeout("unix", socket, time.Second)
	if err != nil {
		return nil, err
	}
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	if err := json.NewEncoder(conn).Encode(msg); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

func dialAgentCLI(socket string, req agentCLIRequest) (agentCLIResponse, error) {
	conn, err := net.DialTimeout("unix", socket, 3*time.Second)
	if err != nil {
		return agentCLIResponse{}, err
	}
	defer conn.Close()
	if err := json.NewEncoder(conn).Encode(req); err != nil {
		return agentCLIResponse{}, err
	}
	var resp agentCLIResponse
	if err := json.NewDecoder(conn).Decode(&resp); err != nil {
		return agentCLIResponse{}, err
	}
	return resp, nil
}
