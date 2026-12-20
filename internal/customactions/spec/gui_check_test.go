package spec

import (
	"fmt"
	"testing"
)

func TestGUISettingsBounds(t *testing.T) {
	for _, tc := range []struct {
		key       string
		low, high float64
	}{
		{"ui_scale", 50, 200}, {"chat_font_size", 9, 24}, {"font_size", 9, 24},
		{"chat_max_width", 480, 3840}, {"scrollback", 0, 100000}, {"line_height", 1, 2}, {"sleep_after", 1, 240},
	} {
		for _, value := range []float64{-1, 0, tc.low - 1, tc.low, tc.high, tc.high + 1} {
			input := fmt.Sprintf("{\n%q: %v}", tc.key, value)
			got := CheckGUIJSON([]byte(input))
			if value != 0 && (value < tc.low || value > tc.high) {
				if len(got) != 1 || got[0].Field != tc.key || got[0].Line != 2 {
					t.Errorf("%s: want diagnostic on line 2, got %v", input, got)
				}
			} else if len(got) > 0 {
				t.Errorf("%s: unexpected %v", input, got)
			}
		}
	}
}

func TestGUISettingsBrowserProfile(t *testing.T) {
	valid := `{
		"browser_profile": {
			"browser": "zen",
			"profile": "Profiles/default",
			"domains": ["github.com", "localhost"],
			"sync_on_open": true,
			"share_with_agent": false
		}
	}`
	if diags := CheckGUIJSON([]byte(valid)); len(diags) > 0 {
		t.Fatalf("valid browser_profile produced diagnostics: %+v", diags)
	}

	badBrowser := `{"browser_profile": {"browser": "netscape"}}`
	if diags := CheckGUIJSON([]byte(badBrowser)); len(diags) != 1 || diags[0].Field != "browser_profile.browser" {
		t.Fatalf("bad browser diagnostics = %+v, want browser_profile.browser", diags)
	}

	badDomain := `{"browser_profile": {"browser": "chrome", "domains": ["   "]}}`
	if diags := CheckGUIJSON([]byte(badDomain)); len(diags) != 1 || diags[0].Field != "browser_profile.domains[0]" {
		t.Fatalf("bad domain diagnostics = %+v, want browser_profile.domains[0]", diags)
	}
}
