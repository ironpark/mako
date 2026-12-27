package redact_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/ironpark/mako/internal/sys/redact"
)

func TestRegisteredSecretsAllEncodings(t *testing.T) {
	t.Parallel()

	r := redact.New()
	secretShort := "sec678" // 6 bytes (< 12) must still scrub base64!
	secretPrefix := "vault-super-secret"
	secretLonger := "vault-super-secret-extended/with+special\"chars&slash\t<tag>"
	tooShort := "auto"
	r.RegisterSecret(secretShort, secretPrefix, secretLonger, tooShort)

	jsonEscapedBuf, err := json.Marshal(secretLonger)
	if err != nil {
		t.Fatal(err)
	}
	jsonEscaped := string(jsonEscapedBuf[1 : len(jsonEscapedBuf)-1])
	slashEscaped := strings.ReplaceAll(jsonEscaped, "/", `\/`)

	var noHTMLBuf bytes.Buffer
	enc := json.NewEncoder(&noHTMLBuf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(secretLonger); err != nil {
		t.Fatal(err)
	}
	noHTMLTrimmed := bytes.TrimSuffix(noHTMLBuf.Bytes(), []byte("\n"))
	noHTMLEscaped := string(noHTMLTrimmed[1 : len(noHTMLTrimmed)-1])

	strconvQuoted := strconv.Quote(secretLonger)
	strconvInner := strconvQuoted[1 : len(strconvQuoted)-1]

	queryEscaped := url.QueryEscape(secretLonger)
	pathEscaped := url.PathEscape(secretLonger)
	b64Encoded := base64.StdEncoding.EncodeToString([]byte(secretLonger))
	b64Short := base64.StdEncoding.EncodeToString([]byte(secretShort))

	corpus := strings.Join([]string{
		"raw: " + secretLonger,
		"prefix: " + secretPrefix,
		"short: " + secretShort,
		"short-b64: " + b64Short,
		"strconv-quote: " + strconvQuoted,
		"strconv-inner: " + strconvInner,
		"json-nohtml: " + noHTMLEscaped,
		"json-escaped: " + jsonEscaped,
		"slash-escaped: " + slashEscaped,
		"query-escaped: " + queryEscaped,
		"path-escaped: " + pathEscaped,
		"base64: " + b64Encoded,
		"keep short mode=auto intact",
	}, "\n")

	got := r.RedactString(corpus)

	for _, leak := range []string{
		secretShort,
		b64Short,
		secretPrefix,
		secretLonger,
		"extended",
		strconvInner,
		noHTMLEscaped,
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

func TestIsSensitiveKeyExpandedCoverage(t *testing.T) {
	t.Parallel()

	sensitive := []string{
		"AWS_SECRET_ACCESS_KEY",
		"aws_secret_access_key",
		"SECRET_ACCESS_KEY",
		"ENCRYPTION_KEY",
		"SIGNING_KEY",
		"MASTER_KEY",
		"JWT_KEY",
		"JWT_SECRET",
		"HMAC_KEY",
		"AUTH_KEY",
		"WEBHOOK_KEY",
		"DB_PASS",
		"smtp_pass",
		"psk",
		"PSK",
		"PRE_SHARED_KEY",
		"PRIVATE_KEY",
		"privkey",
		"--api-key",
		"--auth-token",
		"--client-secret",
	}
	for _, k := range sensitive {
		if !redact.IsSensitiveKey(k) {
			t.Errorf("IsSensitiveKey(%q) = false, want true", k)
		}
	}

	nonSensitive := []string{
		"api_key_env",
		"has_api_key",
		"is_secret",
		"secret_store",
		"secrets_note",
		"secret_pub",
		"ssh_key",
		"public_key",
		"budget_tokens",
		"max_tokens",
		"input_tokens",
		"token_count",
		"pass",
		"bypass",
	}
	for _, k := range nonSensitive {
		if redact.IsSensitiveKey(k) {
			t.Errorf("IsSensitiveKey(%q) = true, want false", k)
		}
	}
}

func TestSensitiveJSONConfigAndCLIArgArrays(t *testing.T) {
	t.Parallel()

	rawConfig := `{
  "node_id": "node-11112222",
  "name": "workstation-pro",
  "ssh_key": "~/.ssh/id_ed25519.pub",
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
    "aws_secret_access_key": "aws-sec-acc-999",
    "encryption_key": "enc-key-999",
    "signing_key": "sig-key-999",
    "psk": "psk-val-999",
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
      "command": ["claude", "--api-key", "ARG_API_KEY_SECRET", "--model", "claude-sonnet-4-5"],
      "args": [
        "--token", "ARG_TOKEN_SECRET",
        "--password", "ARG_PASSWORD_SECRET",
        "-p", "ARG_SHORT_P_SECRET",
        "--secret", "ARG_SECRET_FLAG_VAL",
        "--auth-token", "ARG_AUTH_TOKEN_VAL",
        "--bearer", "ARG_BEARER_VAL",
        "-H", "Authorization: Bearer ARG_HEADER_BEARER_SECRET",
        "--header", "X-API-Key: ARG_HEADER_XAPI_SECRET",
        "-H", "Content-Type: application/json",
        "--api-key=ARG_INLINE_EQ_SECRET"
      ],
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
        "args": ["-y", "mcp-remote", "--header", "Authorization: Bearer MCP_REMOTE_HEADER_SECRET"],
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
		"aws-sec-acc-999",
		"enc-key-999",
		"sig-key-999",
		"psk-val-999",
		"pw-super-secret",
		"passwd-super-secret",
		"dXNlcjpwYXNz",
		"eyJhbGciOiJIUzI1NiJ9",
		"raw-priv-key-material",
		"witch collapse practice",
		"xyz987654321",
		"hidden",
		"ARG_API_KEY_SECRET",
		"ARG_TOKEN_SECRET",
		"ARG_PASSWORD_SECRET",
		"ARG_SHORT_P_SECRET",
		"ARG_SECRET_FLAG_VAL",
		"ARG_AUTH_TOKEN_VAL",
		"ARG_BEARER_VAL",
		"ARG_HEADER_BEARER_SECRET",
		"ARG_HEADER_XAPI_SECRET",
		"ARG_INLINE_EQ_SECRET",
		"MCP_REMOTE_HEADER_SECRET",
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

	// Verify non-secret structural metadata and safe CLI args survived intact.
	var parsed map[string]any
	if err := json.Unmarshal(sanitized, &parsed); err != nil {
		t.Fatalf("sanitized output must be valid JSON: %v\n%s", err, outStr)
	}
	if parsed["ssh_key"] != "~/.ssh/id_ed25519.pub" {
		t.Errorf("ssh_key = %v, want ~/.ssh/id_ed25519.pub", parsed["ssh_key"])
	}
	if !strings.Contains(outStr, "claude-sonnet-4-5") || !strings.Contains(outStr, "Content-Type: application/json") {
		t.Errorf("safe CLI args were unexpectedly clobbered:\n%s", outStr)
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

func TestAllReproducedRedactionBypasses(t *testing.T) {
	t.Parallel()

	r := redact.New()

	cases := []struct {
		name     string
		input    string
		leaks    []string
		preserve []string
	}{
		{
			name:     "url_query_params_and_slog_url",
			input:    `time=2026-12-15T00:00:00Z level=ERROR url=https://api.example.com/v1/chat?a=1&api_key=URL_API_KEY_SECRET&token=URL_TOK_SECRET&sig=URL_SIG_SECRET&key=URL_RAW_KEY_SECRET&b=2`,
			leaks:    []string{"URL_API_KEY_SECRET", "URL_TOK_SECRET", "URL_SIG_SECRET", "URL_RAW_KEY_SECRET"},
			preserve: []string{"https://api.example.com/v1/chat?a=1", "&b=2"},
		},
		{
			name:     "nested_slog_quoted_kv",
			input:    `level=ERROR msg="provider error" err="upstream failed: api_key=NESTED_SLOG_SECRET status=401"`,
			leaks:    []string{"NESTED_SLOG_SECRET"},
			preserve: []string{`msg="provider error"`, "status=401"},
		},
		{
			name:     "escaped_json_in_slog",
			input:    `level=ERROR err="{\"api_key\":\"ESCAPED_JSON_SECRET\",\"args\":[\"--token\",\"ESCAPED_ARG_SECRET\"],\"code\":403}"`,
			leaks:    []string{"ESCAPED_JSON_SECRET", "ESCAPED_ARG_SECRET"},
			preserve: []string{"403"},
		},
		{
			name:     "raw_truncated_escaped_json",
			input:    `raw_fragment: {\"api_key\":\"TRUNC_ESCAPED_SECRET\", \"broken`,
			leaks:    []string{"TRUNC_ESCAPED_SECRET"},
			preserve: []string{"raw_fragment:"},
		},
		{
			name:     "bracketed_http_header_maps",
			input:    `headers=map[Accept:[application/json] Authorization:[Bearer BRACKET_BEARER_SECRET] Proxy-Authorization:[Basic BRACKET_BASIC_SECRET] X-Api-Key:[BRACKET_XAPI_SECRET] Cookie:[sid=BRACKET_COOKIE_SECRET] User-Agent:[mako/1.0]]`,
			leaks:    []string{"BRACKET_BEARER_SECRET", "BRACKET_BASIC_SECRET", "BRACKET_XAPI_SECRET", "BRACKET_COOKIE_SECRET"},
			preserve: []string{"Accept:[application/json]", "User-Agent:[mako/1.0]", "]]"},
		},
		{
			name: "mixed_quotes_and_unquoted_hash_and_inline_toml",
			input: strings.Join([]string{
				`password: "it's-my-double-quoted-secret"`,
				`client_secret: 'he said "single-quoted-secret"'`,
				`api_key: 'yaml''s-doubled-quote-secret'`,
				`password=unquoted#hash_part`,
				`passwd=unquoted"quote_part`,
				`[password=bracket_line_secret]`,
				`env = { DB_PASSWORD = "inline_toml_env_secret", CUSTOM_PLAIN = "inline_toml_plain_secret" }`,
			}, "\n"),
			leaks: []string{
				"it's-my-double-quoted-secret",
				"single-quoted-secret",
				"yaml''s-doubled-quote-secret",
				"doubled-quote-secret",
				"unquoted#hash_part",
				"#hash_part",
				`unquoted"quote_part`,
				`"quote_part`,
				"bracket_line_secret",
				"inline_toml_env_secret",
				"inline_toml_plain_secret",
			},
			preserve: []string{"DB_PASSWORD", "CUSTOM_PLAIN"},
		},
		{
			name: "headless_truncated_pem_at_start_of_log_tail",
			input: strings.Join([]string{
				"QyNTUxOQAAACB8headlessTruncatedPrivateKeyLineOneDoNotLeak00000==",
				"b3BlbnNzaC1rZXktdjEAAAAABG5vbmUAAAAEheadlessLineTwoDoNotLeak99==",
				"-----END OPENSSH PRIVATE KEY-----",
				"2026-12-15T10:00:00Z level=INFO msg=\"daemon ready\"",
			}, "\n"),
			leaks: []string{
				"headlessTruncatedPrivateKeyLineOneDoNotLeak00000",
				"headlessLineTwoDoNotLeak99",
				"-----END OPENSSH PRIVATE KEY-----",
			},
			preserve: []string{`2026-12-15T10:00:00Z level=INFO msg="daemon ready"`},
		},
		{
			name:     "hyphenated_command_names_preserved",
			input:    "running mako-secret exec and my-token-tool run --verbose --api-key REAL_CLI_SECRET -H 'X-API-Key: CLI_HDR_SECRET'",
			leaks:    []string{"REAL_CLI_SECRET", "CLI_HDR_SECRET"},
			preserve: []string{"mako-secret exec", "my-token-tool run", "--verbose"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := r.RedactString(tc.input)
			for _, leak := range tc.leaks {
				if strings.Contains(got, leak) {
					t.Errorf("RedactString leaked %q:\n%s", leak, got)
				}
			}
			for _, want := range tc.preserve {
				if !strings.Contains(got, want) {
					t.Errorf("RedactString clobbered safe substring %q:\n%s", want, got)
				}
			}
		})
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

func TestAnonymizeModeShortHostnamesPreserveSchemaKeysAndConsistentPseudonyms(t *testing.T) {
	t.Parallel()

	// Default Salt="" must generate a non-empty cryptographic random salt automatically.
	r1 := redact.NewWithOptions(redact.Options{Anonymize: true})
	r2 := redact.NewWithOptions(redact.Options{Anonymize: true})
	if r1.Salt() == "" || r2.Salt() == "" {
		t.Fatalf("expected automatic random salt when Anonymize=true, got %q / %q", r1.Salt(), r2.Salt())
	}
	if r1.Salt() == r2.Salt() {
		t.Fatalf("expected distinct per-instance random salts, got identical %q", r1.Salt())
	}

	// Register 2-char hostnames "pi" and "id" plus a node_id and LAN IP.
	r := redact.NewWithOptions(redact.Options{Anonymize: true})
	r.RegisterNodeID("node-uuid-secret-777")
	r.RegisterHostname("pi", "id", "prod-gpu-box.tail1234.ts.net")
	r.RegisterNodeName("pi", "alices-macbook-pro")
	r.RegisterPeerID("12D3KooWPeerIdentifierAlpha999", "10.0.0.42:4243")
	r.RegisterHomeDir("/Users/alice")

	logText := `connected node=node-uuid-secret-777 host=pi second=id peer=12D3KooWPeerIdentifierAlpha999 addr=10.0.0.42:4243 (alices-macbook-pro) at abcdefghijklmnopqrstuvwxyz234567abcdefghijklmnopqrst.b32.i2p from /Users/alice/.config/mako and /home/bobwork/repo and C:\Users\charlie\AppData\Roaming\mako on prod-gpu-box.tail1234.ts.net (pid 101, api v2)`
	gotText := r.RedactString(logText)

	for _, ident := range []string{
		"node-uuid-secret-777",
		"12D3KooWPeerIdentifierAlpha999",
		"alices-macbook-pro",
		"prod-gpu-box.tail1234.ts.net",
		"abcdefghijklmnopqrstuvwxyz234567abcdefghijklmnopqrst",
		"10.0.0.42",
		"/Users/alice",
		"/home/bobwork",
		`C:\Users\charlie`,
		"host=pi ",
		"second=id ",
	} {
		if strings.Contains(gotText, ident) {
			t.Errorf("Anonymize mode leaked identifier %q:\n%s", ident, gotText)
		}
	}
	if !strings.Contains(gotText, "$HOME/.config/mako") {
		t.Errorf("expected registered home dir to rewrite to $HOME:\n%s", gotText)
	}
	// Word boundaries must protect "pid 101" and "api v2" from 2-char hostname "pi"!
	if !strings.Contains(gotText, "(pid 101, api v2)") {
		t.Errorf("short hostname 'pi' corrupted pid/api in free text:\n%s", gotText)
	}

	// Idempotency: re-running RedactString on already-pseudonymized output must not re-hash!
	if secondPass := r.RedactString(gotText); secondPass != gotText {
		t.Fatalf("Anonymize RedactString is not idempotent:\npass1=%s\npass2=%s", gotText, secondPass)
	}

	// JSON schema keys ("pid", "api", "id", "node_id") MUST survive untouched!
	doctorJSON := r.RedactJSON([]byte(`{
  "node_id": "node-uuid-secret-777",
  "node_name": "pi",
  "checks": [{"id": "ssh.host.pi", "summary": "makod is running (pid 101)"}],
  "crashes": [{"id": "c1", "pid": 101}],
  "plugins": [{"id": "p1", "api": 2}]
}`))
	topoJSON := r.RedactJSON([]byte(`{
  "nodes": [{"node_id": "node-uuid-secret-777", "name": "pi", "addr": "10.0.0.42:4243"}],
  "peers": ["10.0.0.42:4243"]
}`))

	var docMap, topoMap map[string]any
	if err := json.Unmarshal(doctorJSON, &docMap); err != nil {
		t.Fatalf("unmarshal doctorJSON: %v\n%s", err, doctorJSON)
	}
	if err := json.Unmarshal(topoJSON, &topoMap); err != nil {
		t.Fatalf("unmarshal topoJSON: %v\n%s", err, topoJSON)
	}

	// Verify schema keys were not mutated by "pi" or "id".
	if _, ok := docMap["node_id"]; !ok {
		t.Fatalf("node_id schema key missing: %v", docMap)
	}
	crashes, _ := docMap["crashes"].([]any)
	crash0, _ := crashes[0].(map[string]any)
	if _, ok := crash0["pid"]; !ok {
		t.Fatalf("pid schema key corrupted: %v", crash0)
	}
	if _, ok := crash0["id"]; !ok {
		t.Fatalf("id schema key corrupted: %v", crash0)
	}
	plugins, _ := docMap["plugins"].([]any)
	plug0, _ := plugins[0].(map[string]any)
	if _, ok := plug0["api"]; !ok {
		t.Fatalf("api schema key corrupted: %v", plug0)
	}

	// Verify single consistent pseudonym for node_id and name across doctor.json, topology.json, and makod.log!
	docNodeID, _ := docMap["node_id"].(string)
	docNodeName, _ := docMap["node_name"].(string)
	nodesArr, _ := topoMap["nodes"].([]any)
	topoNode0, _ := nodesArr[0].(map[string]any)
	topoNodeID, _ := topoNode0["node_id"].(string)
	topoNodeName, _ := topoNode0["name"].(string)

	if docNodeID == "" || docNodeID == "node-uuid-secret-777" || docNodeID != topoNodeID {
		t.Fatalf("node_id mismatch: doctor=%q topology=%q", docNodeID, topoNodeID)
	}
	if !strings.Contains(gotText, "node="+docNodeID) {
		t.Fatalf("makod.log pseudonym mismatch for node_id %q:\n%s", docNodeID, gotText)
	}
	if docNodeName == "" || docNodeName == "pi" || docNodeName != topoNodeName {
		t.Fatalf("node_name mismatch: doctor=%q topology=%q", docNodeName, topoNodeName)
	}
	if !strings.Contains(gotText, "host="+docNodeName) {
		t.Fatalf("makod.log pseudonym mismatch for hostname %q:\n%s", docNodeName, gotText)
	}

	// Re-running RedactJSON on already-redacted JSON must not double-hash node_id!
	reRedacted := r.RedactJSON(doctorJSON)
	var docMap2 map[string]any
	if err := json.Unmarshal(reRedacted, &docMap2); err != nil {
		t.Fatal(err)
	}
	if docMap2["node_id"] != docNodeID {
		t.Fatalf("RedactJSON double-hashed node_id: %q -> %q", docNodeID, docMap2["node_id"])
	}
}

func sanitizeFuzzSecretToken(raw string) (string, bool) {
	if !utf8.ValidString(raw) {
		return "", false
	}
	var b strings.Builder
	for _, r := range raw {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			b.WriteRune(r)
		}
	}
	tok := strings.Trim(b.String(), "-")
	if len(tok) < 12 {
		return "", false
	}
	if strings.Contains(redact.Placeholder, tok) || strings.Contains(redact.PrivateKeyPlaceholder, tok) || strings.Contains(tok, "REDACTED") {
		return "", false
	}
	return tok, true
}

func FuzzRedactText(f *testing.F) {
	f.Add("url=https://api.host/v1?a=1&api_key=SecTok123456789", "SecTok123456789", false)
	f.Add(`err="{\"api_key\":\"SecTok123456789\"}"`, "SecTok123456789", true)
	f.Add("map[Authorization:[Bearer SecTok123456789]]", "SecTok123456789", false)
	f.Add(`password: "it's-SecTok123456789"`, "SecTok123456789", false)
	f.Add("mako-secret exec --api-key SecTok123456789", "SecTok123456789", true)
	f.Add("Q2FrZUtleUJhZ0xldHRlcnM=\n-----END OPENSSH PRIVATE KEY-----\nok", "SecTok123456789", false)

	f.Fuzz(func(t *testing.T, freeText, rawTok string, anon bool) {
		r := redact.NewWithOptions(redact.Options{Anonymize: anon, Salt: "fuzz-salt-fixed"})
		if anon {
			r.RegisterHostname("pi", "id")
			r.RegisterNodeID("node-fuzz-1234")
		}

		// 1. Arbitrary text must never panic and must preserve valid UTF-8.
		outFree := r.RedactString(freeText)
		if utf8.ValidString(freeText) && !utf8.ValidString(outFree) {
			t.Fatalf("RedactString produced invalid UTF-8 from valid input")
		}

		// 2. Pattern-only secret scrubbing (WITHOUT RegisterSecret!).
		tok, ok := sanitizeFuzzSecretToken(rawTok)
		if !ok {
			return
		}
		corpus := strings.Join([]string{
			"url=https://user:" + tok + "@example.com/v1?x=1&api_key=" + tok,
			`err="api_key=` + tok + `"`,
			`body="{\"client_secret\":\"` + tok + `\"}"`,
			"hdr=map[Authorization:[Bearer " + tok + "]]",
			`password: "it's-` + tok + `"`,
			"password=" + tok + "#hash",
			"[token=" + tok + "]",
			`env = { CUSTOM_VAR = "` + tok + `" }`,
			"mako-secret exec --token " + tok + " -H 'X-API-Key: " + tok + "'",
			"sk-" + tok,
		}, "\n")

		got := r.RedactString(corpus)
		if strings.Contains(got, tok) {
			t.Fatalf("pattern redaction leaked %q in:\n%s", tok, got)
		}
		if !strings.Contains(got, "mako-secret exec") {
			t.Fatalf("hyphenated command name corrupted:\n%s", got)
		}
	})
}

func FuzzRedactJSON(f *testing.F) {
	f.Add([]byte(`{"args":["--api-key","SecTok123456789","-p","SecTok123456789"],"pid":42}`), "SecTok123456789", true)
	f.Add([]byte(`{"AWS_SECRET_ACCESS_KEY":"SecTok123456789","encryption_key":"SecTok123456789"}`), "SecTok123456789", false)
	f.Add([]byte(`{"api_key":"broken`), "SecTok123456789", false)

	f.Fuzz(func(t *testing.T, rawJSON []byte, rawTok string, anon bool) {
		r := redact.NewWithOptions(redact.Options{Anonymize: anon, Salt: "fuzz-json-salt"})
		if anon {
			r.RegisterHostname("pi", "id")
			r.RegisterNodeID("node-fuzz-999")
		}

		// 1. Arbitrary JSON or malformed bytes must never panic.
		_ = r.RedactJSON(rawJSON)

		// 2. Structured JSON pattern & CLI-array redaction (WITHOUT RegisterSecret!) + schema key integrity.
		tok, ok := sanitizeFuzzSecretToken(rawTok)
		if !ok {
			return
		}
		doc := map[string]any{
			"pid":                   101,
			"api":                   2,
			"id":                    "check-1",
			"node_id":               "node-fuzz-999",
			"aws_secret_access_key": tok,
			"psk":                   tok,
			"args":                  []string{"--api-key", tok, "-p", tok, "-H", "Authorization: Bearer " + tok, "--model", "gpt-5"},
			"env":                   map[string]string{"PLAIN_VAR": tok},
		}
		encoded, err := json.Marshal(doc)
		if err != nil {
			return
		}
		sanitized := r.RedactJSON(encoded)
		if strings.Contains(string(sanitized), tok) {
			t.Fatalf("RedactJSON leaked %q:\n%s", tok, sanitized)
		}
		var parsed map[string]any
		if err := json.Unmarshal(sanitized, &parsed); err != nil {
			t.Fatalf("RedactJSON output invalid JSON: %v\n%s", err, sanitized)
		}
		for _, schemaKey := range []string{"pid", "api", "id", "node_id", "args", "env"} {
			if _, exists := parsed[schemaKey]; !exists {
				t.Fatalf("schema key %q missing/corrupted in:\n%s", schemaKey, sanitized)
			}
		}
	})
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
		// Avoid fuzz secrets that are substrings of redaction placeholder tokens
		// (e.g. "REDACT" inside "[REDACTED]") or span multiple lines.
		if strings.Contains(redact.Placeholder, trimmed) ||
			strings.Contains(redact.PrivateKeyPlaceholder, trimmed) ||
			strings.Contains(secret, "REDACTED") ||
			strings.Contains(secret, "\n") ||
			strings.Contains(secret, "\r") {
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
