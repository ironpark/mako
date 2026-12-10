package acp

import (
	"strings"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/agentspec/spec"
)

func FuzzACPCatalogKey(f *testing.F) {
	f.Add("http", "http://user:tok_secret_1@127.0.0.1:8080/acp?k=v", "ws", "ws://127.0.0.1:9090/acp", "ENV_SECRET_VAL_42", "v2", "oauth", "workspace")
	f.Add("unix", "/tmp/a.sock", "unix-http", "/tmp/a.sock", "my-api-key-999", "auto", "", "")
	f.Add("stdio", "http://ignored.example/acp", "http", "http://127.0.0.1:8080/acp", "secret-val", "1", "bearer", "")

	f.Fuzz(func(t *testing.T, t1, ep1, t2, ep2, envSecret, ver, auth, sb string) {
		token := "FUZZ_SECRET_TOKEN_98765"
		epWithToken := ep1
		if strings.TrimSpace(ep1) != "" {
			epWithToken = ep1 + "?" + token
		} else {
			epWithToken = "http://127.0.0.1:8080/" + token
		}
		envVal := "ENV_SECRET_" + envSecret

		in1 := CatalogKeyInput{
			Command: []string{"/nonexistent/acp-fuzz-bin"},
			ACP: &spec.ACPSettings{
				Version:    ver,
				Transport:  t1,
				Endpoint:   epWithToken,
				AuthMethod: auth,
			},
			Sandbox:     sb,
			Env:         map[string]string{"MY_API_KEY": envVal},
			IsolateHome: false,
		}
		kFalse := CatalogCacheKey(in1)
		in1Iso := in1
		in1Iso.IsolateHome = true
		kTrue := CatalogCacheKey(in1Iso)

		// 1) IsolateHome toggle must ALWAYS change the key.
		if kFalse == kTrue {
			t.Fatalf("IsolateHome toggle did not change key: %q", kFalse)
		}

		// 2) Raw endpoint token and env value must NEVER appear in the key.
		if strings.Contains(kFalse, token) {
			t.Fatalf("key leaked endpoint token %q: %q", token, kFalse)
		}
		if len(envVal) > 12 && strings.Contains(kFalse, envVal) {
			t.Fatalf("key leaked env value %q: %q", envVal, kFalse)
		}

		// 3) Stdio transport must NEVER contain "\x00transport=".
		eff1, err1 := in1.ACP.EffectiveTransport()
		if err1 == nil && eff1 == spec.ACPTransportStdio {
			if strings.Contains(kFalse, "\x00transport=") {
				t.Fatalf("stdio key contained transport suffix: %q", kFalse)
			}
		}

		// 4) Distinct non-stdio (Transport, Endpoint) pairs must not collide.
		in2 := in1
		acp2 := *in1.ACP
		acp2.Transport = t2
		acp2.Endpoint = ep2
		in2.ACP = &acp2
		eff2, err2 := in2.ACP.EffectiveTransport()
		if err1 == nil && err2 == nil && eff1 != spec.ACPTransportStdio && eff2 != spec.ACPTransportStdio {
			if eff1 != eff2 || strings.TrimSpace(epWithToken) != strings.TrimSpace(ep2) {
				if k2 := CatalogCacheKey(in2); k2 == kFalse {
					t.Fatalf("distinct non-stdio (%s, %q) vs (%s, %q) collided on %q", eff1, epWithToken, eff2, ep2, kFalse)
				}
			}
		}

		// 5) Symmetric fail-closed LoadCatalog / SaveCatalog with empty key.
		dir := t.TempDir()
		if _, ok := LoadCatalog(dir, "fuzz-agent", "", time.Hour); ok {
			t.Fatal("LoadCatalog with empty expectedKey returned ok=true")
		}
		if err := SaveCatalog(dir, "fuzz-agent", "", nil); err == nil {
			t.Fatal("SaveCatalog with empty key succeeded")
		}
	})
}
