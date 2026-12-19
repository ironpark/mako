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
