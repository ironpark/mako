// Command secretagent stands in for claude, codex and agy in the e2e test
// of secrets (secrets_e2e_test.go). Installed under an agent's program
// name, it does what the agent would do with what mako hands it: it
// starts the MCP server named canaryServer as its driver's configuration
// says (the agent-mcp-exec launcher), and, as claude, asks for a secret
// with request_secret and hands it to a command with mako-secret exec.
// It writes what it saw into $MAKO_E2E_OUT for the test to read.
//
// As "secretagent mcp-server" it is that MCP server: it writes the
// digest of the secret it was given, never the secret. As "secretagent
// echo <n>" it is the command mako-secret exec runs: it writes the digest
// of what it reads on stdin, as echo-<n>.json, and prints it, raw and
// encoded, for mako-secret to mask.
package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	// canaryServer is the MCP server whose command env names the secret
	// reference.
	canaryServer = "canary-srv"
	// canaryEnv is the variable it reads the secret from.
	canaryEnv = "E2E_TOKEN"
	// goFile, in the out folder, is the test's word that a window that
	// takes secrets watches the session.
	goFile = "go"
)

// launcher is how a driver's configuration says to start a server.
type launcher struct {
	Command string            `json:"command"`
	Args    []string          `json:"args"`
	Env     map[string]string `json:"env,omitempty"`
}

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "mcp-server":
			serveCanary()
			return
		case "echo":
			echo()
			return
		}
	}
	// The daemon probes its agents (--help, app-server --help, ...)
	// outside any session: answer nothing.
	if os.Getenv("AGENT_MAKO_SESSION") == "" || os.Getenv("MAKO_E2E_OUT") == "" {
		return
	}
	out := os.Getenv("MAKO_E2E_OUT")
	name := strings.TrimSuffix(filepath.Base(os.Args[0]), filepath.Ext(os.Args[0]))
	if err := run(out, name); err != nil {
		_ = os.WriteFile(filepath.Join(out, name+"-error.txt"), []byte(err.Error()), 0o600)
		fmt.Println("secretagent:", err)
	}
	_ = os.WriteFile(filepath.Join(out, name+"-done"), nil, 0o600)
	fmt.Println("secretagent: done")
	// An agent waits at its prompt until its session ends.
	for {
		time.Sleep(time.Hour)
	}
}

func run(out, name string) error {
	writeJSON(out, name+"-argv.json", os.Args)
	writeJSON(out, name+"-env.json", os.Environ())

	servers, err := configuredServers(name)
	if err != nil {
		return fmt.Errorf("read the MCP servers given: %w", err)
	}
	writeJSON(out, name+"-servers.json", servers)
	l, ok := servers[canaryServer]
	if !ok {
		return fmt.Errorf("no %s server given", canaryServer)
	}
	cmd := exec.Command(l.Command, l.Args...)
	cmd.Env = append(os.Environ(), "MAKO_E2E_AGENT="+name)
	for k, v := range l.Env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	if b, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("start %s: %w: %s", canaryServer, err, b)
	}
	if name == "claude" {
		return askSecret(out, name)
	}
	return nil
}

// configuredServers are the stdio MCP servers name's driver handed it:
// claude's --mcp-config file, codex's -c overrides, agy's global
// mcp_config.json.
func configuredServers(name string) (map[string]launcher, error) {
	switch name {
	case "claude":
		for _, a := range os.Args[1:] {
			if path, ok := strings.CutPrefix(a, "--mcp-config="); ok {
				return readServersFile(path)
			}
		}
		return nil, errors.New("no --mcp-config")
	case "agy":
		return readServersFile(filepath.Join(os.Getenv("HOME"), ".gemini", "config", "mcp_config.json"))
	case "codex":
		return codexServers(os.Args[1:])
	}
	return nil, fmt.Errorf("unknown agent %q", name)
}

func readServersFile(path string) (map[string]launcher, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var doc struct {
		Servers map[string]json.RawMessage `json:"mcpServers"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		return nil, err
	}
	out := map[string]launcher{}
	for id, raw := range doc.Servers {
		var l launcher
		if json.Unmarshal(raw, &l) == nil && l.Command != "" {
			out[id] = l
		}
	}
	return out, nil
}

// codexServers reads the -c mcp_servers.<id>.{command,args,env}=<value>
// overrides codex's driver gives, the values JSON, or for env a TOML
// inline table of JSON strings.
func codexServers(args []string) (map[string]launcher, error) {
	out := map[string]launcher{}
	for i := 0; i+1 < len(args); i++ {
		if args[i] != "-c" {
			continue
		}
		kv := args[i+1]
		rest, ok := strings.CutPrefix(kv, "mcp_servers.")
		if !ok {
			continue
		}
		key, value, ok := strings.Cut(rest, "=")
		if !ok {
			continue
		}
		dot := strings.LastIndex(key, ".")
		if dot < 0 {
			continue
		}
		id, field := strings.Trim(key[:dot], `"`), key[dot+1:]
		l := out[id]
		var err error
		switch field {
		case "command":
			err = json.Unmarshal([]byte(value), &l.Command)
		case "args":
			err = json.Unmarshal([]byte(value), &l.Args)
		case "env":
			l.Env, err = tomlInlineTable(value)
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", kv, err)
		}
		out[id] = l
	}
	return out, nil
}

func tomlInlineTable(v string) (map[string]string, error) {
	body, ok := strings.CutPrefix(v, "{")
	if body, ok = strings.CutSuffix(body, "}"); !ok {
		return nil, fmt.Errorf("not an inline table: %s", v)
	}
	out := map[string]string{}
	if body == "" {
		return out, nil
	}
	for pair := range strings.SplitSeq(body, ",") {
		k, val, ok := strings.Cut(pair, "=")
		if !ok {
			return nil, fmt.Errorf("not a pair: %s", pair)
		}
		var ks, vs string
		if err := json.Unmarshal([]byte(k), &ks); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(val), &vs); err != nil {
			return nil, err
		}
		out[ks] = vs
	}
	return out, nil
}

// askSecret calls request_secret on mako's own MCP server, as claude's
// --mcp-config gives it, once the test says a window watches, then runs
// a command with the secret through mako-secret exec.
func askSecret(out, name string) error {
	var mcpURL, auth string
	for _, a := range os.Args[1:] {
		if path, ok := strings.CutPrefix(a, "--mcp-config="); ok {
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			var doc struct {
				Servers map[string]struct {
					URL     string            `json:"url"`
					Headers map[string]string `json:"headers"`
				} `json:"mcpServers"`
			}
			if err := json.Unmarshal(b, &doc); err != nil {
				return err
			}
			mcpURL, auth = doc.Servers["mako"].URL, doc.Servers["mako"].Headers["Authorization"]
		}
	}
	if mcpURL == "" || auth == "" {
		return errors.New("no mako MCP server over HTTP given")
	}
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(filepath.Join(out, goFile)); err == nil {
			break
		}
		if time.Now().After(deadline) {
			return errors.New("the test never said go")
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	client := sdk.NewClient(&sdk.Implementation{Name: "secretagent", Version: "1"}, nil)
	cs, err := client.Connect(ctx, &sdk.StreamableClientTransport{
		Endpoint:   mcpURL,
		HTTPClient: &http.Client{Transport: authTransport{auth}},
	}, nil)
	if err != nil {
		return fmt.Errorf("connect to mako's MCP server: %w", err)
	}
	defer cs.Close()
	self, err := os.Executable()
	if err != nil {
		return err
	}
	// Twice: the test answers one as the desktop does (AnswerApproval) and
	// one through the session's host (SessionAction).
	var execOut []byte
	for i := 1; i <= 2; i++ {
		res, err := cs.CallTool(ctx, &sdk.CallToolParams{Name: "request_secret", Arguments: map[string]any{
			"name": fmt.Sprintf("E2E canary %d", i), "prompt": "to check that no plaintext is left behind", "env": "E2E_SECRET", "ttl_seconds": 600,
		}})
		if err != nil {
			return fmt.Errorf("request_secret: %w", err)
		}
		writeJSON(out, fmt.Sprintf("%s-tool-result-%d.json", name, i), res)
		if res.IsError {
			return fmt.Errorf("request_secret refused: %s", contentText(res))
		}
		var got struct {
			ID string `json:"id"`
		}
		if b, err := json.Marshal(res.StructuredContent); err == nil {
			_ = json.Unmarshal(b, &got)
		}
		if got.ID == "" {
			_ = json.Unmarshal([]byte(contentText(res)), &got)
		}
		if got.ID == "" {
			return errors.New("request_secret gave no id")
		}
		b, err := exec.Command("mako-secret", "exec", "--stdin", got.ID, "--", self, "echo", strconv.Itoa(i)).CombinedOutput()
		execOut = append(execOut, b...)
		_ = os.WriteFile(filepath.Join(out, name+"-exec.txt"), execOut, 0o600)
		// The agent's terminal shows what the command printed.
		_, _ = os.Stdout.Write(b)
		if err != nil {
			return fmt.Errorf("mako-secret exec: %w: %s", err, b)
		}
	}
	return nil
}

func contentText(res *sdk.CallToolResult) string {
	var parts []string
	for _, c := range res.Content {
		if t, ok := c.(*sdk.TextContent); ok {
			parts = append(parts, t.Text)
		}
	}
	return strings.Join(parts, "\n")
}

type authTransport struct{ auth string }

func (t authTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", t.auth)
	return http.DefaultTransport.RoundTrip(r)
}

// serveCanary is the MCP server the launcher becomes: it notes the
// digest of the secret it was given and whether the reference reached
// it unread, then ends.
func serveCanary() {
	out, agent := os.Getenv("MAKO_E2E_OUT"), os.Getenv("MAKO_E2E_AGENT")
	if out == "" || agent == "" {
		os.Exit(2)
	}
	v := os.Getenv(canaryEnv)
	sum := sha256.Sum256([]byte(v))
	writeJSON(out, agent+"-server.json", map[string]any{
		"sha256": hex.EncodeToString(sum[:]),
		"argv":   os.Args,
	})
}

// echo notes the digest of what it reads on stdin, for the test to tell
// it was handed the secret, and prints it as a careless command would:
// raw, base64 and URL-encoded.
func echo() {
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		os.Exit(1)
	}
	v := strings.TrimSuffix(line, "\n")
	if out := os.Getenv("MAKO_E2E_OUT"); out != "" && len(os.Args) > 2 {
		sum := sha256.Sum256([]byte(v))
		writeJSON(out, "echo-"+os.Args[2]+".json", map[string]any{"sha256": hex.EncodeToString(sum[:])})
	}
	fmt.Printf("raw: %s\n", v)
	fmt.Printf("b64: %s\n", base64.StdEncoding.EncodeToString([]byte(v)))
	fmt.Printf("url: %s\n", url.QueryEscape(v))
	fmt.Fprintf(os.Stderr, "stderr: %s\n", v)
}

func writeJSON(dir, name string, v any) {
	b, _ := json.MarshalIndent(v, "", "  ")
	_ = os.WriteFile(filepath.Join(dir, name), b, 0o600)
}
