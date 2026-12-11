package gui

import (
	"testing"

	"github.com/ironpark/ggui"
)

func TestFontLoaderRetainDropsUnusedFamilies(t *testing.T) {
	l := newFontLoader()
	a := &ggui.Font{}
	b := &ggui.Font{}
	c := &ggui.Font{}
	l.loaded["alpha"] = a
	l.loaded["beta"] = b
	l.loaded["gamma"] = c

	l.retain(" Alpha ", "", "GAMMA")
	if len(l.loaded) != 2 || l.loaded["alpha"] != a || l.loaded["gamma"] != c {
		t.Fatalf("retain kept unexpected entries: %v", l.loaded)
	}
	if _, ok := l.loaded["beta"]; ok {
		t.Fatal("retain did not evict unused family beta")
	}

	l.retain()
	if len(l.loaded) != 0 {
		t.Fatalf("retain() should clear all cached families, left %d", len(l.loaded))
	}
}
