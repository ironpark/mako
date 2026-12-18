package redact_test

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/mako/internal/sys/redact"
)

func checkRedactInvariants(t *homun.T) {
	anonymize := t.Draw("anonymize", gen.Bool())
	secretCore := t.Draw("secret_core", gen.StringAlphaNum(12, 28))
	secret := "sk_live_" + secretCore
	nodeID := "node-" + strings.ToLower(t.Draw("node_id", gen.StringAlphaNum(8, 16)))
	homeDir := "/Users/" + strings.ToLower(t.Draw("user", gen.StringAlphaNum(5, 10)))

	r := redact.NewWithOptions(redact.Options{
		Anonymize: anonymize,
		Salt:      "homun-fixed-salt-0123456789abcdef",
	})
	r.RegisterSecret(secret)
	r.RegisterNodeID(nodeID)
	r.RegisterHomeDir(homeDir)

	mode := t.Draw("mode", gen.IntRange(0, 5))
	prefix := t.Draw("prefix", gen.StringAlphaNum(0, 12))
	suffix := t.Draw("suffix", gen.StringAlphaNum(0, 12))

	var sample string
	switch mode {
	case 0:
		// Raw secret embedded in text.
		sample = fmt.Sprintf("%s %s %s", prefix, secret, suffix)
	case 1:
		// URL query string + URL-encoded secret.
		sample = fmt.Sprintf("https://api.example.com/v1/run?api_key=%s&token=%s&node=%s",
			url.QueryEscape(secret), url.QueryEscape("tok_"+secretCore), nodeID)
	case 2:
		// HTTP Authorization header + CLI flags.
		sample = fmt.Sprintf("curl -H \"Authorization: Bearer %s\" --api-key=%s https://example.com", secret, "ak_"+secretCore)
	case 3:
		// Base64-encoded registered secret.
		sample = prefix + " " + base64.StdEncoding.EncodeToString([]byte(secret)) + " " + suffix
	case 4:
		// ENV assignment block + path containing homeDir.
		sample = fmt.Sprintf("OPENAI_API_KEY=%s\nHOME=%s/work/project\nNODE=%s\n", secret, homeDir, nodeID)
	case 5:
		// JSON payload with nested env, query URL, and registered secret.
		obj := map[string]any{
			"cmd": []string{"tool", "--token", secret, "--url", "https://ex.io/?secret=" + secret},
			"env": map[string]string{
				"MY_SECRET": secret,
				"PATH":      homeDir + "/bin",
			},
			"msg": fmt.Sprintf("connected to %s with %s", nodeID, secret),
		}
		raw, err := json.Marshal(obj)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		out := r.RedactJSON(raw)
		if !json.Valid(out) {
			t.Fatalf("RedactJSON produced invalid JSON: %s", out)
		}
		if strings.Contains(string(out), secret) {
			t.Fatalf("RedactJSON leaked registered secret %q in %s", secret, out)
		}
		if anonymize && strings.Contains(string(out), homeDir) {
			t.Fatalf("RedactJSON leaked homeDir %q in %s", homeDir, out)
		}
		// Idempotency on RedactJSON: second pass must also remain valid JSON and never re-introduce secret.
		out2 := r.RedactJSON(out)
		if !json.Valid(out2) {
			t.Fatalf("second RedactJSON produced invalid JSON: %s", out2)
		}
		if string(out) != string(out2) {
			t.Fatalf("RedactJSON not idempotent:\n#1: %s\n#2: %s", out, out2)
		}
		t.Cover("redact:json_mode", 10, true)
		return
	}

	out1 := r.RedactString(sample)
	if strings.Contains(out1, secret) {
		t.Fatalf("mode %d leaked registered secret %q in %q", mode, secret, out1)
	}
	if mode == 3 {
		b64 := base64.StdEncoding.EncodeToString([]byte(secret))
		if strings.Contains(out1, b64) {
			t.Fatalf("mode 3 leaked base64-encoded registered secret %q in %q", b64, out1)
		}
	}
	if anonymize && mode == 4 && strings.Contains(out1, homeDir) {
		t.Fatalf("mode 4 leaked homeDir %q in %q", homeDir, out1)
	}

	// Idempotency: redacting already-redacted output must be a fixed point.
	out2 := r.RedactString(out1)
	if out1 != out2 {
		t.Fatalf("RedactString not idempotent (mode=%d anonymize=%v):\ninput: %q\n#1:    %q\n#2:    %q",
			mode, anonymize, sample, out1, out2)
	}

	t.Cover("redact:anonymize_on", 30, anonymize)
	t.Cover("redact:anonymize_off", 30, !anonymize)
}

func TestRedactPropertiesHomun(t *testing.T) {
	homun.Check(t, checkRedactInvariants,
		homun.WithChecks(200),
		homun.WithSwarm(),
		homun.WithPropID("redact_invariants"),
	)
}

func FuzzRedactInvariants(f *testing.F) {
	homun.Fuzz(f, checkRedactInvariants, homun.WithPropID("redact_invariants"))
}
