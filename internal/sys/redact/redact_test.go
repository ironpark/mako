package redact_test

import (
	"encoding/base64"
	"encoding/json"
	"net/url"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/ironpark/mako/internal/sys/redact"
)

func TestRegisteredSecretsAllEncodings(t *testing.T) {
	t.Parallel()

	r := redact.New()
	secretPrefix := "vault-super-secret"
	secretLonger := "vault-super-secret-extended/with+special\"chars&slash"
	tooShort := "auto"
	r.RegisterSecret(secretPrefix, secretLonger, tooShort)

	jsonEscapedBuf, err := json.Marshal(secretLonger)
	if err != nil {
		t.Fatal(err)
	}
	jsonEscaped := string(jsonEscapedBuf[1 : len(jsonEscapedBuf)-1])
	slashEscaped := strings.ReplaceAll(jsonEscaped, "/", `\/`)
	queryEscaped := url.QueryEscape(secretLonger)
	pathEscaped := url.PathEscape(secretLonger)
	b64Encoded := base64.StdEncoding.EncodeToString([]byte(secretLonger))

	corpus := strings.Join([]string{
		"raw: " + secretLonger,
		"prefix: " + secretPrefix,
		"json-escaped: " + jsonEscaped,
		"slash-escaped: " + slashEscaped,
		"query-escaped: " + queryEscaped,
		"path-escaped: " + pathEscaped,
		"base64: " + b64Encoded,
		"keep short mode=auto intact",
	}, "\n")

	got := r.RedactString(corpus)

	for _, leak := range []string{
		secretPrefix,
		secretLonger,
		"extended",
		jsonEscaped,
		slashEscaped,
		queryEscaped,
		pathEscaped,
		b64Encoded,
	} {
		if strings.Contains(got, leak) {
			t.Errorf("redacted output leaked %q:\n%s", leak, got)
		}
	}
	if !strings.Contains(got, "keep short mode=auto intact") {
		t.Errorf("short token below MinSecretLen was unexpectedly altered:\n%s", got)
	}
}

func TestSensitiveJSONConfigAndSessions(t *testing.T) {
	t.Parallel()

	rawConfig := `{
  "node_id": "node-11112222",
  "name": "workstation-pro",
  "handoff": {
    "budget_tokens": 16000
  },
  "text_model": {
    "provider": "openai",
    "model": "gpt-4.1-mini",
    "api_key_env": "OPENAI_API_KEY",
    "has_api_key": true,
    "api_key": "raw-inline-key-value",
    "apikey": "raw-apikey-2",
    "token": "tok-abc-999",
    "access_token": "acc-tok-999",
    "refresh_token": "ref-tok-999",
    "secret": "sec-val-999",
    "client_secret": "cli-sec-999",
    "password": "pw-super-secret",
    "passwd": "passwd-super-secret",
    "authorization": "Basic dXNlcjpwYXNz",
    "bearer": "eyJhbGciOiJIUzI1NiJ9",
    "private_key": "raw-priv-key-material",
    "seed": "witch collapse practice feed shame open despair creek road again ice least",
    "cookie": "session_id=xyz987654321",
    "credential": {"user": "admin", "key": "hidden"}
  },
  "agents": {
    "claude": {
      "command": ["claude"],
      "env": {
        "PLAIN_PATH": "/opt/custom/bin",
        "CUSTOM_FLAG": "arbitrary-env-value-1",
        "VAULT_REF": "op://Private/Anthropic/credential"
      },
      "profiles": [
        {
          "name": "prod",
          "env": {
            "PROFILE_VAR": "arbitrary-profile-env-value",
            "KC_REF": "keychain://my-service/my-account"
          }
        }
      ]
    }
  },
  "shell": {
    "env": {
      "SHELL_CUSTOM": "arbitrary-shell-value"
    }
  },
  "context_servers": {
    "github": {
      "command": {
        "path": "npx",
        "env": {
          "MCP_CUSTOM_ENV": "arbitrary-mcp-value"
        }
      }
    }
  },
  "sessions": [
    {
      "id": "s1",
      "env": [
        "FOO=arbitrary-array-env-value",
        "BAR=another-array-env-value"
      ]
    }
  ]
}`

	r := redact.New()
	sanitized := r.RedactJSON([]byte(rawConfig))

	mustNotContain := []string{
		"raw-inline-key-value",
		"raw-apikey-2",
		"tok-abc-999",
		"acc-tok-999",
		"ref-tok-999",
		"sec-val-999",
		"cli-sec-999",
		"pw-super-secret",
		"passwd-super-secret",
		"dXNlcjpwYXNz",
		"eyJhbGciOiJIUzI1NiJ9",
		"raw-priv-key-material",
		"witch collapse practice",
		"xyz987654321",
		"hidden",
		"/opt/custom/bin",
		"arbitrary-env-value-1",
		"op://Private/Anthropic/credential",
		"arbitrary-profile-env-value",
		"keychain://my-service/my-account",
		"arbitrary-shell-value",
		"arbitrary-mcp-value",
		"arbitrary-array-env-value",
		"another-array-env-value",
	}
	outStr := string(sanitized)
	for _, secret := range mustNotContain {
		if strings.Contains(outStr, secret) {
			t.Errorf("RedactJSON leaked %q:\n%s", secret, outStr)
		}
	}

	// Verify non-secret structural metadata survived intact.
	var parsed map[string]any
	if err := json.Unmarshal(sanitized, &parsed); err != nil {
		t.Fatalf("sanitized output must be valid JSON: %v\n%s", err, outStr)
	}
	handoff, _ := parsed["handoff"].(map[string]any)
	if got := handoff["budget_tokens"]; got != float64(16000) {
		t.Errorf("budget_tokens = %v, want 16000", got)
	}
	tm, _ := parsed["text_model"].(map[string]any)
	if tm["api_key_env"] != "OPENAI_API_KEY" {
		t.Errorf("api_key_env = %v, want OPENAI_API_KEY", tm["api_key_env"])
	}
	if tm["has_api_key"] != true {
		t.Errorf("has_api_key = %v, want true", tm["has_api_key"])
	}
}

func TestMalformedJSONFallbackAndNDJSON(t *testing.T) {
	t.Parallel()

	r := redact.New()
	r.RegisterSecret("registered-broken-json-secret")

	malformed := `{"api_key": "inline-malformed-secret", "note": "registered-broken-json-secret", TRUNCATED`
	got := string(r.RedactJSON([]byte(malformed)))
	if strings.Contains(got, "inline-malformed-secret") || strings.Contains(got, "registered-broken-json-secret") {
		t.Fatalf("malformed JSON fallback leaked secret:\n%s", got)
	}

	ndjson := "{\"event\":\"init\",\"access_token\":\"ndjson-tok-1\"}\n{\"event\":\"run\",\"env\":{\"A\":\"ndjson-env-2\"}}\n"
	gotND := string(r.RedactJSON([]byte(ndjson)))
	if strings.Contains(gotND, "ndjson-tok-1") || strings.Contains(gotND, "ndjson-env-2") {
		t.Fatalf("NDJSON redaction leaked secret:\n%s", gotND)
	}
}

func TestTOMLYAMLEnvAndLogLines(t *testing.T) {
	t.Parallel()

	input := `
# TOML configuration
client_secret = "toml-client-secret-123"
max_tokens = 4096

[agents.claude.env]
ANY_VAR = "toml-env-arbitrary-value"
UNQUOTED_VAR = plain_toml_env_val # keep comment

[other_section]
normal_field = "safe-value"

# YAML block
auth:
  refresh_token: yaml-refresh-987654
  password: "yaml-password-value"
  env:
    CUSTOM_YAML_VAR: yaml-arbitrary-env-secret
    SECOND_YAML_VAR: "yaml-second-secret"
  safe_key: keep-this-yaml-value

# .env & shell exports
export API_KEY="dotenv-exported-key"
PASSWD=dotenv-plain-passwd
COOKIE='sid=cookie-val-12345'

# Structured log & CLI lines
time=2026-12-14T16:40:00Z level=ERROR msg="request failed" authorization="Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.dozjgNryP4J3jVmNHl0w5N_XgL0n3I9PlFUP0THsR8U" url=https://deploy_user:deploy_p4ss@git.example.com/org/repo.git
exec: agent --api-key=cli-flag-eq-secret --token cli-flag-space-secret --model gpt-5
ref1=op://Engineering/ProdDB/password ref2=keychain://github.com/pat
`

	r := redact.New()
	got := r.RedactString(input)

	leaks := []string{
		"toml-client-secret-123",
		"toml-env-arbitrary-value",
		"plain_toml_env_val",
		"yaml-refresh-987654",
		"yaml-password-value",
		"yaml-arbitrary-env-secret",
		"yaml-second-secret",
		"dotenv-exported-key",
		"dotenv-plain-passwd",
		"cookie-val-12345",
		"dozjgNryP4J3jVmNHl0w5N_XgL0n3I9PlFUP0THsR8U",
		"deploy_user:deploy_p4ss",
		"cli-flag-eq-secret",
		"cli-flag-space-secret",
		"Engineering/ProdDB/password",
		"github.com/pat",
	}
	for _, leak := range leaks {
		if strings.Contains(got, leak) {
			t.Errorf("RedactString leaked %q:\n%s", leak, got)
		}
	}

	preserved := []string{
		"max_tokens = 4096",
		`normal_field = "safe-value"`,
		"safe_key: keep-this-yaml-value",
		"--model gpt-5",
	}
	for _, want := range preserved {
		if !strings.Contains(got, want) {
			t.Errorf("RedactString clobbered safe text %q:\n%s", want, got)
		}
	}
}

func TestTokenPrefixesAndPEMPrivateKeysAndCrashStacks(t *testing.T) {
	t.Parallel()

	slackBotTok := "xox" + "b-123456789012-1234567890123-AbCdEfGhIjKlMnOpQrStUvWx"
	slackUserTok := "xox" + "p-987654321098-9876543210987-ZyXwVuTsRqPoNmLkJiHgFeDc"
	ghPatClassic := "gh" + "p_1234567890abcdefABCDEF1234567890abcd"
	ghOAuthTok := "gh" + "o_abcdef1234567890ABCDEF1234567890abcd"
	ghFinePat := "github" + "_pat_11ABCDEFG0123456789_abcdefghijklmnopqrstuvwxyz"
	googleKey := "AI" + "zaSyDaGmWKa4JsXZ-fakeGoogleKey123456789"
	gitlabTok := "gl" + "pat-fakeGitLabToken1234567"
	awsKeyID := "AK" + "IAIOSFODNN7EXAMPLE"
	openaiKey := "sk" + "-proj-AbCdEfGhIjKlMnOpQrStUvWxYz123456"
	anthropicKey := "sk" + "-ant-api03-ZxCvBnMlKjHgFdSaQwErTyUiOp987654"

	crashDump := "=== mako-crash v1\n" +
		"component: makod\n" +
		"panic: provider request failed with key " + openaiKey + " and " + anthropicKey + "\n\n" +
		"goroutine 42 [running]:\n" +
		`main.connectGitHub({0x1400012, "` + ghPatClassic + `", "` + ghOAuthTok + `", "` + ghFinePat + `"})` + "\n" +
		"\t/Users/alice/src/mako/internal/dev/forge/github.go:88 +0x124\n" +
		`main.notifySlack("` + slackBotTok + `", "` + slackUserTok + `")` + "\n" +
		`main.google("` + googleKey + `", "` + gitlabTok + `", "` + awsKeyID + `")` + "\n\n" +
		"-----BEGIN OPENSSH PRIVATE KEY-----\n" +
		"b3BlbnNzaC1rZXktdjEAAAAABG5vbmUAAAAEbm9uZQAAAAAAAAABAAAAMwAAAAtzc2gtZW\n" +
		"QyNTUxOQAAACB8fakeOpenSSHPrivateKeyMaterialDoNotLeak00000000000000==\n" +
		"-----END OPENSSH PRIVATE KEY-----\n\n" +
		`escaped_pem="-----BEGIN EC PRIVATE KEY-----\nMHcCAQEEIFakeSingleLineEscapedECPrivateKeyMaterial==\n-----END EC PRIVATE KEY-----"` + "\n\n" +
		"-----BEGIN RSA PRIVATE KEY-----\n" +
		"MIIEpAIBAAKCAQEAtruncatedAtEndOfCrashTailShouldStillBeScrubbed\n"

	r := redact.New()
	r.RegisterSecret("vault-registered-in-stack-secret")
	crashDump += "\nvault=vault-registered-in-stack-secret\n"

	got := r.RedactString(crashDump)

	leaks := []string{
		openaiKey,
		anthropicKey,
		ghPatClassic,
		ghOAuthTok,
		ghFinePat[:30],
		slackBotTok[:17],
		slackUserTok[:17],
		googleKey[:18],
		gitlabTok,
		awsKeyID,
		"fakeOpenSSHPrivateKeyMaterialDoNotLeak",
		"MHcCAQEEIFakeSingleLineEscapedECPrivateKeyMaterial",
		"MIIEpAIBAAKCAQEAtruncatedAtEndOfCrashTailShouldStillBeScrubbed",
		"vault-registered-in-stack-secret",
	}
	for _, leak := range leaks {
		if strings.Contains(got, leak) {
			t.Errorf("crash dump redaction leaked %q:\n%s", leak, got)
		}
	}
	if !strings.Contains(got, "goroutine 42 [running]:") {
		t.Errorf("stack frame header lost during redaction:\n%s", got)
	}
}

func TestAnonymizeMode(t *testing.T) {
	t.Parallel()

	r := redact.NewWithOptions(redact.Options{
		Anonymize: true,
		Salt:      "bundle-salt-1",
	})
	r.RegisterPeerID("12D3KooWPeerIdentifierAlpha999", "node-uuid-secret-777")
	r.RegisterNodeName("alices-macbook-pro")
	r.RegisterHostname("prod-gpu-box.tail1234.ts.net")
	r.RegisterHomeDir("/Users/alice")

	logText := `connected to peer 12D3KooWPeerIdentifierAlpha999 (alices-macbook-pro) at abcdefghijklmnopqrstuvwxyz234567abcdefghijklmnopqrst.b32.i2p from /Users/alice/.config/mako and /home/bobwork/repo and C:\Users\charlie\AppData\Roaming\mako on prod-gpu-box.tail1234.ts.net`
	gotText := r.RedactString(logText)

	for _, ident := range []string{
		"12D3KooWPeerIdentifierAlpha999",
		"alices-macbook-pro",
		"prod-gpu-box.tail1234.ts.net",
		"abcdefghijklmnopqrstuvwxyz234567abcdefghijklmnopqrst",
		"/Users/alice",
		"/home/bobwork",
		`C:\Users\charlie`,
	} {
		if strings.Contains(gotText, ident) {
			t.Errorf("Anonymize mode leaked identifier %q:\n%s", ident, gotText)
		}
	}
	if !strings.Contains(gotText, "$HOME/.config/mako") {
		t.Errorf("expected registered home dir to rewrite to $HOME:\n%s", gotText)
	}

	rawJSON := `{"node_id":"node-uuid-secret-777","name":"alices-macbook-pro","hostname":"prod-gpu-box.tail1234.ts.net","peers":["10.0.0.42:4243"]}`
	gotJSON := string(r.RedactJSON([]byte(rawJSON)))
	for _, ident := range []string{"node-uuid-secret-777", "alices-macbook-pro", "prod-gpu-box.tail1234.ts.net", "10.0.0.42:4243"} {
		if strings.Contains(gotJSON, ident) {
			t.Errorf("Anonymize JSON leaked %q:\n%s", ident, gotJSON)
		}
	}
}

func FuzzRedactNoRegisteredSecretLeak(f *testing.F) {
	f.Add("my-secret-value-12345", `{"api_key":"my-secret-value-12345","msg":"err=%s"}`)
	f.Add("tok/with+chars&quotes\"!", "Authorization: Bearer my-secret\nurl=https://u:p@h/x?k=%s")
	f.Fuzz(func(t *testing.T, secret, template string) {
		if !utf8.ValidString(secret) || !utf8.ValidString(template) {
			return
		}
		trimmed := strings.TrimSpace(secret)
		if len(trimmed) < redact.DefaultMinSecretLen {
			return
		}
		// Avoid fuzz secrets that overlap with redaction placeholder tokens or
		// single-line KV delimiters where line redaction splits around = / :.
		if strings.Contains(secret, "REDACTED") || strings.Contains(secret, "\n") || strings.Contains(secret, "\r") {
			return
		}
		r := redact.New()
		r.RegisterSecret(secret)

		payload := strings.ReplaceAll(template, "%s", secret) + "\n" + secret
		out := r.RedactString(payload)
		if strings.Contains(out, secret) || strings.Contains(out, trimmed) {
			t.Fatalf("registered secret %q survived RedactString in %q", secret, out)
		}

		doc, err := json.Marshal(map[string]any{
			"note": payload,
			"env":  map[string]string{"K": secret},
		})
		if err == nil {
			jout := r.RedactJSON(doc)
			var decoded map[string]any
			if err := json.Unmarshal(jout, &decoded); err != nil {
				t.Fatalf("RedactJSON produced invalid JSON: %v\n%s", err, jout)
			}
			note, _ := decoded["note"].(string)
			if strings.Contains(note, secret) || strings.Contains(note, trimmed) {
				t.Fatalf("registered secret %q survived RedactJSON note in %q", secret, note)
			}
			envMap, _ := decoded["env"].(map[string]any)
			if envMap["K"] != redact.Placeholder {
				t.Fatalf("env.K = %v, want %q", envMap["K"], redact.Placeholder)
			}
		}
	})
}
