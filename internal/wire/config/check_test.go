package config_test

import (
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/wire/config"
)

func TestCheckConfigJSON(t *testing.T) {
	t.Parallel()

	good := []byte(`{
  "node_id": "node-1",
  "name": "workstation",
  "p2p": {
    "listen": "0.0.0.0:0",
    "participation": "light"
  },
  "agents": {
    "claude": {
      "command": ["claude"],
      "sandbox": "workspace"
    }
  }
}`)
	if diags := config.CheckConfigJSON(good); len(diags) != 0 {
		t.Fatalf("expected valid config.json, got %v", diags)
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
			name: "invalid agent sandbox",
			json: `{"agents": {"claude": {"command": ["claude"], "sandbox": "not-a-sandbox"}}}`,
			want: `sandbox`,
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
