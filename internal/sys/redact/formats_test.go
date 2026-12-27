package redact_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/sys/redact"
)

// secretFormats are texts that hold a secret, %s, each in a form a
// diagnostic bundle may meet. opaque ones take a secret of any printable
// characters but spaces, quotes and backslashes; the others, a token of
// letters and digits, 40 at the least.
var secretFormats = []struct {
	name, text string
	opaque     bool
}{
	{name: "url password", text: "dial postgres://app:%s@db.internal/main failed"},
	{name: "url password without a user", text: "redis://:%s@cache.internal:6379/0"},
	{name: "url token", text: "cloning https://%s@github.com/me/repo.git"},
	{name: "url token as the user", text: "cloning https://%s:x-oauth-basic@github.com/me/repo.git"},

	{name: "yaml literal block", text: "db:\n  password: |\n    %s\n  port: 5432", opaque: true},
	{name: "yaml folded block with indicators", text: "password: >2-  # rotated\n\n    %s\n\n  tail\nport: 5432", opaque: true},
	{name: "yaml block of a list item", text: "users:\n  - password: |-\n      %s\n    name: ada", opaque: true},
	{name: "yaml value under its key", text: "client_secret:\n  %s\nport: 1", opaque: true},
	{name: "yaml value folded", text: "api_key: first\n  %s\nport: 1", opaque: true},
	{name: "yaml quoted value folded", text: "api_key: \"first\n  %s\"\nport: 1", opaque: true},
	{name: "yaml list at its key's column", text: "secrets:\n- %s\nport: 1", opaque: true},
	{name: "yaml env block", text: "env:\n  CERT: |\n    %s\n  MODE: fast", opaque: true},
	{name: "yaml env list at its key's column", text: "env:\n- name: CERT\n  value: %s\nport: 1", opaque: true},
	{name: "yaml with CRLF", text: "password: |\r\n  %s\r\nport: 1\r\n", opaque: true},

	{name: "toml multi-line string", text: "password = \"\"\"\n%s\n\"\"\"\nport = 1", opaque: true},
	{name: "toml multi-line string on one line", text: "password = \"\"\"%s\"\"\"\nport = 1", opaque: true},
	{name: "toml multi-line string past an escaped quote", text: "password = \"\"\"a\\\"\"\"\n%s\n\"\"\"\nport = 1", opaque: true},
	{name: "toml multi-line literal", text: "token = '''\nfirst\n%s'''\nport = 1", opaque: true},
	{name: "toml multi-line string cut off", text: "password = \"\"\"\n%s", opaque: true},
	{name: "toml env table", text: "[agents.x.env]\nCERT = \"\"\"\n%s\n\"\"\"\nMODE = \"fast\"", opaque: true},
	{name: "string cut off", text: `"password": "two words %s`, opaque: true},

	{name: "stripe", text: "using sk_live_%s"},
	{name: "stripe restricted", text: "using rk_test_%s"},
	{name: "stripe webhook", text: "using whsec_%s"},
	{name: "npm", text: "//registry.npmjs.org/ npm_%s"},
	{name: "hugging face", text: "using hf_%s"},
	{name: "slack refresh", text: "using xoxe-1-%s"},
	{name: "slack rotated", text: "using xoxe.xoxp-1-%s"},
	{name: "gitlab runner", text: "using glrt-%s"},
	{name: "google oauth", text: "using ya29.%s"},
	{name: "google client", text: "using GOCSPX-%s"},
	{name: "pypi", text: "using pypi-%s"},
	{name: "groq", text: "using gsk_%s"},
	{name: "xai", text: "using xai-%s"},
	{name: "docker hub", text: "using dckr_pat_%s"},
	{name: "tailscale", text: "using tskey-auth-%s"},

	{name: "curl -u", text: "exec: curl -u admin:%s https://x.test", opaque: true},
	{name: "curl -u quoted", text: "exec: curl -u 'admin:pass %s' https://x.test", opaque: true},
	{name: "curl -u after quoted arguments", text: `/usr/bin/curl -X POST -d '{"a": 1}' "https://x.test?a=1&b=2" -u admin:%s`, opaque: true},
	{name: "curl -u joined", text: "curl -sSfuadmin:%s https://x.test", opaque: true},
	{name: "curl -u after other flags", text: "curl -sSfu admin:%s https://x.test", opaque: true},
	{name: "curl --proxy-user", text: "curl --proxy-user admin:%s https://x.test", opaque: true},
	{name: "curl in a shell", text: `sh -c "curl -u admin:%s https://x.test" done`, opaque: true},
	{name: "curl in prose", text: "it didn't run curl -u admin:%s and won't", opaque: true},
	{name: "curl in a log message", text: `level=ERROR msg="run curl -u \"admin:%s\" failed"`, opaque: true},
	{name: "curl in a printed list", text: `argv=["curl" "-u" "admin:%s"]`, opaque: true},
	{name: "curl after another command", text: "docker run -u 1000:1000 img && curl -u admin:%s https://x.test", opaque: true},
	{name: "mysql -p", text: "mysql -uroot -p%s app", opaque: true},
	{name: "mysqldump -p", text: "/opt/bin/mysqldump -h db -p%s app > x.sql", opaque: true},
	{name: "mysql -p quoted", text: "mariadb-admin -p'pass %s' ping", opaque: true},
	{name: "sshpass -p", text: "sshpass -p%s ssh host", opaque: true},
	{name: "redis-cli -a", text: "redis-cli -h db -a %s ping", opaque: true},

	{name: "printed pair", text: "env [API_KEY %s]"},
	{name: "printed pairs", text: "env [HOME /root DB_PASSWORD %s LANG C]"},
}

// leaked is a stretch of secret, 8 bytes or all of it, that out still has and
// text, where the secret stood, did not have of its own.
func leaked(out, text, secret string) string {
	const n = 8
	for i := 0; i+n <= len(secret); i++ {
		if part := secret[i : i+n]; strings.Contains(out, part) && !strings.Contains(text, part) {
			return part
		}
	}
	return ""
}

// checkFormats plants secret in every format, on its own, among the lines of
// a log and as a JSON document's string, and looks for it in what is left.
func checkFormats(t *testing.T, secret string, opaqueOnly bool) {
	t.Helper()
	r := redact.New()
	for _, f := range secretFormats {
		if opaqueOnly && !f.opaque {
			continue
		}
		text := strings.ReplaceAll(f.text, "%s", secret)
		doc, err := json.Marshal(map[string]any{"note": text, "lines": []string{text}})
		if err != nil {
			t.Fatal(err)
		}
		for _, in := range []struct{ how, out string }{
			{"alone", r.RedactString(text)},
			{"in a log", r.RedactString("level=INFO msg=ready\n" + text + "\nlevel=INFO msg=done")},
			{"in JSON", string(r.RedactJSON(doc))},
		} {
			if part := leaked(in.out, f.text, secret); part != "" {
				t.Errorf("%s, %s: %q of %q is left in\n%s", f.name, in.how, part, secret, in.out)
			}
			if again := r.RedactString(in.out); in.how == "alone" && again != in.out {
				t.Errorf("%s: redacted again\n%s\nbecame\n%s", f.name, in.out, again)
			}
		}
	}
}

func TestSecretFormats(t *testing.T) {
	t.Parallel()
	checkFormats(t, "Zq8vN3kLw0pXt7Rb2Yh5Zq8vN3kLw0pXt7Rb2Yh5", false)
	checkFormats(t, "p!s$w%0^rd*(x)+=~{y}[z],.?/|<k>@#:&-_", true)
}

// What stands around a secret of several lines is kept.
func TestARedactedValueEndsWhereItEnds(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"password: |\n  a\n\n  b\n\nport: 1\n":                   "password: [REDACTED]\n\nport: 1\n",
		"  - password: |\n      a\n    name: ada\n":              "  - password: [REDACTED]\n    name: ada\n",
		"token = '''\na\nb'''\nport = 1\n":                       "token = '''[REDACTED]'''\nport = 1\n",
		"secrets:\n- a\n- b\nport: 1\n":                          "secrets: [REDACTED]\nport: 1\n",
		"env:\n  A: |\n    x\n  B: y\nport: 1\n":                 "env:\n  A: \"[REDACTED]\"\n  B: \"[REDACTED]\"\nport: 1\n",
		"curl -u a:b https://x.test; docker run -u 1:1 img":      "curl -u [REDACTED] https://x.test; docker run -u 1:1 img",
		"mysql -uroot -pabc app":                                 "mysql -uroot -p[REDACTED] app",
		"redis://:abc@cache:6379/0":                              "redis://[REDACTED]@cache:6379/0",
		"env [HOME /root API_KEY abc]":                           "env [HOME /root API_KEY [REDACTED]]",
		`{"command":"mysql","args":["-pabc","-h","db"]}`:         `{"command":"mysql","args":["-p[REDACTED]","-h","db"]}`,
		`{"command":["/usr/bin/curl","-u","a:b","https://x.t"]}`: `{"command":["/usr/bin/curl","-u","[REDACTED]","https://x.t"]}`,
	} {
		var got string
		if strings.HasPrefix(in, "{") {
			var compact any
			if err := json.Unmarshal(redact.New().RedactJSON([]byte(in)), &compact); err != nil {
				t.Fatal(err)
			}
			var wanted any
			if err := json.Unmarshal([]byte(want), &wanted); err != nil {
				t.Fatal(err)
			}
			got, want = fmt.Sprint(compact), fmt.Sprint(wanted)
		} else {
			got = redact.New().RedactString(in)
		}
		if got != want {
			t.Errorf("%q became\n%q, want\n%q", in, got, want)
		}
	}
}

// Text that only looks like a secret, or like what holds one, is kept.
func TestOrdinaryTextIsKept(t *testing.T) {
	t.Parallel()
	r := redact.New()
	for _, text := range []string{
		// Hashes, IDs and names.
		"commit 59c3fd5e0f7a4b1c9d2e8f6a3b5c7d9e1f2a4b6c",
		"sha256:9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08",
		"session 0191f3a2-7c1e-7b52-9d1a-3f2b1c0d9e8f resumed",
		"go: h1:Zq8vN3kLw0pXt7Rb2Yh5Zq8vN3kLw0pXt7Rb2Yh5Zq8=",
		"npm_config_registry npm_lifecycle_event npm_package_name",
		"hf_transformers hf_hub_download gsk_test sk_live_ whsec_ glrt-1",
		"ASIAN markets, AKIA and ASIA alone, xoxo-hugs-and-kisses",
		"pypi-publish and tskey-auth ran",

		// URLs without a credential.
		"https://github.com/me/repo.git",
		"git@github.com:me/repo.git ssh://git@github.com/me/repo.git git+ssh://deploy@host/x",
		"https://esm.sh/react@18.2.0 https://x.test/@scope/pkg",
		"see https://x.test?mail=ada@x.test and ada@x.test",
		"listening on http://127.0.0.1:8080/ and tcp://[::1]:4242",

		// Commands whose -u and -p are something else.
		"docker run -u 1000:1000 -p8080:80 img",
		"python -u main.py",
		"git push -u origin main",
		"tar -pxzf a.tgz",
		"curl --user-agent mako/1.0 -sSfL -o out https://x.test",
		"curl -s https://x.test | docker run -u 1000:1000 img",
		"libcurl -u a:b is no command, nor curl.go -u a:b",
		"mysql -uroot -P 3306 -h db app",

		// Lists, blocks and code.
		"[ERROR disk] [API_KEY is missing] [token refresh] [HOME /root]",
		"description: |\n  a block\n  of text\nname: x",
		"notes = \"\"\"\nseveral\nlines\n\"\"\"",
		"steps:\n- run: make\n- run: make test",
		"api_key_env: OPENAI_API_KEY\n  indented",
		"max_tokens:\n  4096",
		"func f(tokens []string) error {\n\treturn nil\n}",
		"if password == \"\" {\n\t\treturn errNoPassword\n\t}",
		"goroutine 1 [running]:\nmain.main()\n\t/src/main.go:12 +0x1c",
	} {
		if got := r.RedactString(text); got != text {
			t.Errorf("%q became\n%q", text, got)
		}
	}
}

// A secret planted in any of the formats never survives.
func FuzzPlantedSecret(f *testing.F) {
	f.Add("Zq8vN3kLw0pXt7Rb2Yh5Zq8vN3kLw0pXt7Rb2Yh5")
	f.Add("p!s$w%0^rd*(x)+=~{y}[z],.?/|<k>@#:&-_")
	f.Add("--dashes-first|and;last--;")
	f.Add("$(cat /run/x)|&&;-u")
	f.Fuzz(func(t *testing.T, raw string) {
		var opaque, token strings.Builder
		for _, c := range []byte(raw) {
			if c > ' ' && c < 0x7f && !strings.ContainsRune("\"'`\\", rune(c)) {
				opaque.WriteByte(c)
			}
			if c >= '0' && c <= '9' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' {
				token.WriteByte(c)
			}
		}
		// What is left where a secret stood is no trace of it.
		// A # that starts a YAML value starts a comment instead.
		if s := strings.TrimLeft(opaque.String(), "#"); len(s) >= 12 && !strings.Contains(s, "REDACT") {
			checkFormats(t, s, true)
		}
		if s := token.String(); len(s) >= 40 && !strings.Contains(s, "REDACT") {
			checkFormats(t, s, false)
		}
	})
}

// BenchmarkRedactString reads logs of growing size, as lines and as one line,
// and the texts that make each rule for a secret of several words or lines
// look furthest: the time a byte takes must not grow with them.
func BenchmarkRedactString(b *testing.B) {
	log := func(i int) string {
		return fmt.Sprintf("time=2026-12-27T10:00:00Z level=INFO msg=\"session started\" id=%x path=/Users/me/src/p%d peer=10.0.0.%d:44%d", i*7919, i, i%255, i%100)
	}
	for _, text := range []struct {
		name, sep string
		line      func(int) string
	}{
		{"lines", "\n", log},
		{"oneline", " ", log},
		{"blocks", "\n", func(int) string { return "password: |\n\n\n  x\n" }},
		{"unclosed", "\n", func(int) string { return `token = "a [A b [A curl -u "x` }},
		{"commands", " ", func(int) string { return "curl -s 'x" }},
		{"userinfo", "", func(int) string { return "a://b:c" }},
	} {
		for _, size := range []int{64 << 10, 1 << 20} {
			b.Run(fmt.Sprintf("%s/%dK", text.name, size>>10), func(b *testing.B) {
				var sb strings.Builder
				for i := 0; sb.Len() < size; i++ {
					sb.WriteString(text.line(i) + text.sep)
				}
				r := redact.New()
				b.SetBytes(int64(sb.Len()))
				b.ReportAllocs()
				for b.Loop() {
					r.RedactString(sb.String())
				}
			})
		}
	}
}
