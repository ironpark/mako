package config_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/wire/config"
)

func TestCheckConfigJSON(t *testing.T) {
	t.Parallel()

	// Default() marshaled as JSON must always pass CheckConfigJSON cleanly.
	defBytes, err := json.MarshalIndent(config.Default(), "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if diags := config.CheckConfigJSON(defBytes); len(diags) != 0 {
		t.Fatalf("Default() failed CheckConfigJSON: %v", diags)
	}

	good := []byte(`{
  "node_id": "node-1",
  "name": "workstation",
  "p2p": {
    "listen": "0.0.0.0:0",
    "participation": "light"
  },
  "ahp": {
    "listen": "127.0.0.1:8787",
    "scope": "local",
    "origins": [
      "http://localhost:*",
      "http://127.0.0.1:*",
      "https://[::1]:*"
    ]
  },
  "agents": {
    "claude": {
      "command": ["claude"],
      "sandbox": "workspace",
      "allow_template": true
    },
    "legacy": ["codex", "--full-auto"]
  }
}`)
	if diags := config.CheckConfigJSON(good); len(diags) != 0 {
		t.Fatalf("expected valid config.json (including wildcard ahp.origins), got %v", diags)
	}

	cases := []struct {
		name string
		json string
		want string
	}{
		{
			name: "unknown top-level field",
			json: `{"typo_field": 123}`,
			want: `unknown field "typo_field"`,
		},
		{
			name: "unknown nested p2p field",
			json: `{"p2p": {"bad_p2p_key": true}}`,
			want: `unknown field "bad_p2p_key"`,
		},
		{
			name: "unknown nested p2p.mesh field",
			json: `{"p2p": {"mesh": {"netid_typo": 42}}}`,
			want: `unknown field "netid_typo"`,
		},
		{
			name: "invalid ahp.listen non-loopback without allow_remote",
			json: `{"ahp": {"listen": "192.168.1.5:8787"}}`,
			want: `not a loopback address`,
		},
		{
			name: "invalid ahp.origins scheme",
			json: `{"ahp": {"origins": ["ftp://localhost:*"]}}`,
			want: `unsupported scheme`,
		},
		{
			name: "invalid agent sandbox",
			json: `{"agents": {"claude": {"command": ["claude"], "sandbox": "not-a-sandbox"}}}`,
			want: `sandbox`,
		},
		{
			name: "invalid text_model type",
			json: `{"text_model": {"provider": 123}}`,
			want: `text_model`,
		},
		{
			name: "malformed json",
			json: `{"name": "broken",}`,
			want: `invalid character`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			diags := config.CheckConfigJSON([]byte(tc.json))
			if len(diags) == 0 {
				t.Fatalf("expected diagnostic containing %q, got none", tc.want)
			}
			if !strings.Contains(diags[0].Error(), tc.want) {
				t.Fatalf("diagnostic = %q, want substring %q", diags[0].Error(), tc.want)
			}
		})
	}
}

func FuzzCheckConfigJSON(f *testing.F) {
	seeds := [][]byte{
		[]byte(`{}`),
		[]byte(`{"node_id":"n1","ahp":{"listen":"127.0.0.1:8787","origins":["http://localhost:*","https://[::1]:*"]}}`),
		[]byte(`{"p2p":{"listen":"127.0.0.1:4243","mesh":{"net_id":105,"exclusive":true}}}`),
		[]byte(`{"agents":{"claude":["claude"],"codex":{"command":["codex"],"profiles":[{"name":"safe","sandbox":"workspace"}]}}}`),
		[]byte(`{"text_model":{"provider":"openai","base_url":"http://127.0.0.1:11434"}}`),
		[]byte(`{"restore":{"rules":[{"program":"vim","default_flag_policy":"keep"}]}}`),
		[]byte(`{"unknown":1}`),
		[]byte(`[]`),
	}
	for _, s := range seeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		_ = config.CheckConfigJSON(data)
	})
}
