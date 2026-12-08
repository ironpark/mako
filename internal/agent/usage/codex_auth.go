package usage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/sys/safeexec"
)

// CodexSignIn is how Codex says it is signed in. mako asks Codex rather
// than reading its auth files: where Codex keeps its sign-in (auth.json, a
// keyring, memory alone), which kinds it honours and in what order are
// Codex's to decide, and change with it.
type CodexSignIn struct {
	// Known is whether Codex said; a CodexSignIn that is not known asserts
	// nothing, either way.
	Known bool
	// NoAccount, when Known, is that Codex signs in with something that has
	// no ChatGPT plan behind it (an API key, Amazon Bedrock, Vertex AI, an
	// agent access token), so it spends no plan quota.
	NoAccount bool
	// Via names what it signs in with, for a NoAccount: "an API key".
	Via string
}

// detail says why a NoAccount sign-in has no plan usage to show.
func (s CodexSignIn) detail() string {
	return "Codex signs in with " + s.Via + ", which has no ChatGPT plan quota"
}

// CodexSignInFromAccountRead reads a Codex app-server's account/read result
// (codex-rs app-server-protocol v2 GetAccountResponse): the sign-in of the
// very process that reports a session's limits.
func CodexSignInFromAccountRead(raw json.RawMessage) CodexSignIn {
	var res struct {
		Account *struct {
			Type string `json:"type"`
		} `json:"account"`
	}
	if json.Unmarshal(raw, &res) != nil || res.Account == nil {
		return CodexSignIn{}
	}
	switch res.Account.Type {
	case "chatgpt":
		return CodexSignIn{Known: true}
	case "apiKey":
		return CodexSignIn{Known: true, NoAccount: true, Via: "an API key"}
	case "amazonBedrock":
		return CodexSignIn{Known: true, NoAccount: true, Via: "Amazon Bedrock"}
	case "gcp":
		return CodexSignIn{Known: true, NoAccount: true, Via: "Vertex AI"}
	default:
		return CodexSignIn{}
	}
}

// CodexSignInFromAuthMode reads the auth mode a Codex app-server says it
// switched to (account/updated's authMode), as Codex itself tells one with
// a ChatGPT account from one without (codex-rs protocol/src/auth.rs,
// AuthMode::has_chatgpt_account, rust-v0.174.0).
func CodexSignInFromAuthMode(mode string) CodexSignIn {
	switch mode {
	case "chatgpt", "chatgptAuthTokens", "personalAccessToken":
		return CodexSignIn{Known: true}
	case "apikey":
		return CodexSignIn{Known: true, NoAccount: true, Via: "an API key"}
	case "bedrockApiKey", "bedrockAccessKeys":
		return CodexSignIn{Known: true, NoAccount: true, Via: "Amazon Bedrock"}
	case "agentIdentity", "headers":
		return CodexSignIn{Known: true, NoAccount: true, Via: "an agent access token"}
	default:
		return CodexSignIn{}
	}
}

// codexSignInFromLoginStatus reads what `codex login status` prints
// (codex-rs cli/src/login.rs, run_login_status, rust-v0.174.0). Its words
// are all there is to go by; any it does not know assert nothing, and so
// does "Not logged in": a session can sign in where the command cannot
// see it (cli_auth_credentials_store = "ephemeral").
func codexSignInFromLoginStatus(out string) CodexSignIn {
	line, _, _ := strings.Cut(strings.TrimSpace(out), "\n")
	line = strings.TrimSpace(line)
	switch {
	case line == "Logged in using ChatGPT", line == "Logged in using personal access token":
		return CodexSignIn{Known: true}
	case strings.HasPrefix(line, "API key configured"):
		return CodexSignIn{Known: true, NoAccount: true, Via: "an API key"}
	case strings.HasPrefix(line, "Logged in using Amazon Bedrock"):
		return CodexSignIn{Known: true, NoAccount: true, Via: "Amazon Bedrock"}
	case line == "Logged in using access token":
		return CodexSignIn{Known: true, NoAccount: true, Via: "an agent access token"}
	default:
		return CodexSignIn{}
	}
}

const (
	// codexLoginStatusTimeout bounds `codex login status`, which answers
	// from its config and credential store in some tens of milliseconds.
	codexLoginStatusTimeout = 3 * time.Second
	// codexSignInTTL is how long one answer stands for a Codex home, so a
	// switch of sign-in shows within it.
	codexSignInTTL = 30 * time.Second
)

type codexSignInEntry struct {
	signIn CodexSignIn
	at     time.Time
}

// CodexSignInOf asks program, the Codex an agent runs, launched with env
// (its configured or session overrides), how it signs in: `codex login
// status`, run with the environment the agent gets, its answer kept a
// while for the Codex home and program it is for. With no program there
// is no one to ask, and nothing is known.
func (c *Collector) CodexSignInOf(ctx context.Context, program string, env map[string]string) CodexSignIn {
	if program == "" {
		return CodexSignIn{}
	}
	key := program + "\x00" + codexHome(env)
	if agent.LookupChildEnv(env, "CODEX_ACCESS_TOKEN") != "" {
		key += "\x00access-token"
	}
	now := c.now()
	c.mu.Lock()
	if e, ok := c.codexSignIns[key]; ok && now.Sub(e.at) < codexSignInTTL {
		c.mu.Unlock()
		return e.signIn
	}
	c.mu.Unlock()

	ctx, cancel := context.WithTimeout(ctx, codexLoginStatusTimeout)
	defer cancel()
	out, err := c.codexLoginStatus(ctx, program, env)
	if err != nil && ctx.Err() != nil {
		return CodexSignIn{} // no answer, which is not one to keep
	}
	signIn := codexSignInFromLoginStatus(out)

	c.mu.Lock()
	if c.codexSignIns == nil {
		c.codexSignIns = map[string]codexSignInEntry{}
	}
	c.codexSignIns[key] = codexSignInEntry{signIn: signIn, at: now}
	c.mu.Unlock()
	return signIn
}

// codexLoginStatus runs `program login status`, which says how it signs in
// on stderr and exits 1 when it is not signed in.
func (c *Collector) codexLoginStatus(ctx context.Context, program string, env map[string]string) (string, error) {
	if c.CodexLoginStatus != nil {
		return c.CodexLoginStatus(ctx, program, env)
	}
	cmd := exec.CommandContext(ctx, program, "login", "status")
	cmd.Env = agent.BuildChildEnv(os.Environ(), env)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := safeexec.Run(cmd)
	if _, exited := errors.AsType[*exec.ExitError](err); exited {
		err = nil
	}
	return out.String(), err
}

// codexHome is the directory Codex keeps its home in, launched with env:
// CODEX_HOME when it is set, else ~/.codex (codex-rs utils/home-dir,
// find_codex_home), never one in place of the other.
func codexHome(env map[string]string) string {
	if dir := envLookup(env, "CODEX_HOME"); dir != "" {
		return dir
	}
	if home := userHome(env); home != "" {
		return filepath.Join(home, ".codex")
	}
	return ""
}
