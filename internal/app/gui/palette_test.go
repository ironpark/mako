package gui

import (
	"slices"
	"testing"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/i18n"
	"github.com/ironpark/mako/internal/app/gui/signal"
)

func TestPaletteOpensExtensions(t *testing.T) {
	m, p, _, _ := docApp(t, "x")
	m.openPalette()
	p.Frame()
	label := T("App") + ": " + T("Extensions…")
	if _, ok := p.Find(label); !ok {
		t.Fatal("the palette lists no Extensions")
	}
	// The unfiltered palette can list Extensions below the visible rows.
	signal.Set(m.pickers.PaletteQuery, T("Extensions…"))
	p.Frame()
	if row, ok := p.Find(label); !ok || row.Rect.Empty() {
		t.Fatal("Extensions is not visible after filtering")
	}
	p.Tap(label)
	p.Frame()
	if signal.Peek(m.pickers.PaletteOpen) || !m.settings.showingSection(addonStoresSection) {
		t.Fatalf("palette open %v, settings at %q", signal.Peek(m.pickers.PaletteOpen), signal.Peek(m.settings.Section))
	}
}

func TestPaletteListsRecentCommandsFirstAndMatchesLetters(t *testing.T) {
	m, p, _, _ := docApp(t, "x")
	m.openPalette()
	p.Frame()
	m.pickers.palette.run(slices.IndexFunc(signal.Peek(m.pickers.palette.rows), func(r pickRow) bool { return r.Label == T("View")+": "+T("Toggle sidebar") }))
	m.openPalette()
	p.Frame()
	if first := signal.Peek(m.pickers.palette.rows)[0]; first.Label != T("View")+": "+T("Toggle sidebar") || !first.Recent {
		t.Fatalf("first %+v", first)
	}
	// Letters in order find a command, by its English name too.
	signal.Set(m.pickers.PaletteQuery, "extns")
	p.Frame()
	rows := signal.Peek(m.pickers.palette.rows)
	if len(rows) == 0 || rows[0].Label != T("App")+": "+T("Extensions…") {
		t.Fatalf("rows %+v", rows)
	}
	p.Type(ggui.Mods{}, ggui.KeyEnter)
	p.Frame()
	if !m.settings.showingSection(addonStoresSection) {
		t.Fatal("Enter did not run the command")
	}
}

func TestFuzzyMatchMarksTheLettersTyped(t *testing.T) {
	score, hits, ok := fuzzyMatch("View: Toggle sidebar", "tsb")
	if !ok || !slices.Equal(hits, []int{6, 13, 17}) || score <= 0 {
		t.Fatalf("score %d hits %v ok %v", score, hits, ok)
	}
	if _, _, ok := fuzzyMatch("세션: 새 세션", "새세"); !ok {
		t.Fatal("Hangul did not match")
	}
	if _, _, ok := fuzzyMatch("Settings", "zz"); ok {
		t.Fatal("matched letters it lacks")
	}
}

// Hangul matches as it is typed: the last syllable by the start of what
// it may become, its final perhaps the next syllable's initial, and a lone
// consonant as a syllable's initial.
func TestFuzzyMatchHangulAsTyped(t *testing.T) {
	for _, tc := range []struct {
		s, q string
		ok   bool
		hits []int
	}{
		{"세션: 새 세션", "셋", true, []int{0, 1}},  // 세션, a key before the end
		{"세션: 새 세션", "세셔", true, []int{0, 1}}, // its vowel, not its final, yet
		{"세션: 새 세션", "ㅅㅅ", true, []int{0, 1}}, // initials
		{"설정 열기", "ㅅㅈ", true, []int{0, 1}},
		{"설정 열기", "설저", true, []int{0, 1}},
		{"설정 열기", "설정ㅇ", true, []int{0, 1, 3}},
		{"과제", "고", true, []int{0}},    // ㅘ typed from ㅗ
		{"닭갈비", "달", true, []int{0}},   // ㄺ typed from ㄹ
		{"달걀", "닭", true, []int{0, 1}}, // ㄹ, then ㄱ beginning 걀
		{"세션", "셋션", false, nil},       // a whole syllable before the last is itself
		{"세션", "ㅅㅂ", false, nil},
		{"Settings", "ㅅ", false, nil},
	} {
		_, hits, ok := fuzzyMatch(tc.s, tc.q)
		if ok != tc.ok || ok && !slices.Equal(hits, tc.hits) {
			t.Errorf("fuzzyMatch(%q, %q) = %v %v, want %v %v", tc.s, tc.q, hits, ok, tc.hits, tc.ok)
		}
	}
}

// In Korean, the palette finds a command by its English name, with its
// category, and as typed with the input method left on Korean.
func TestPaletteFindsEnglishInKorean(t *testing.T) {
	m, p, _, _ := docApp(t, "x")
	i18n.Set("ko")
	t.Cleanup(func() { i18n.Set("en") })
	m.openPalette()
	p.Frame()
	for _, q := range []string{"settings", "ㄴㄷㅅ샤ㅜㅎㄴ", "view sidebar", "퍋ㅈ 냥"} {
		signal.Set(m.pickers.PaletteQuery, q)
		p.Frame()
		rows := signal.Peek(m.pickers.palette.rows)
		want := map[string]string{"settings": T("App") + ": " + T("Settings"), "ㄴㄷㅅ샤ㅜㅎㄴ": T("App") + ": " + T("Settings")}[q]
		if want == "" {
			want = T("View") + ": " + T("Toggle sidebar")
		}
		i := slices.IndexFunc(rows, func(r pickRow) bool { return r.Label == want })
		if i < 0 {
			t.Errorf("%q does not find %q: %+v", q, want, rows)
			continue
		}
		// Its English name shows after it, its letters typed marked.
		if r := rows[i]; r.Detail == "" || len(r.DetailHits) == 0 {
			t.Errorf("%q: %q without its English name marked: %+v", q, want, r)
		}
	}
}
