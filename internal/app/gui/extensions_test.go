package gui

import (
	"fmt"
	"slices"
	"testing"

	"github.com/ironpark/mako/internal/dev/zed"
)

func TestExtensionCardsByWhereAndKind(t *testing.T) {
	r := extSearch{Listings: []zed.Listing{
		{ID: "html", Name: "HTML", Version: "0.3.2", Provides: []string{"languages", "grammars"}, DownloadCount: 7_580_403},
		{ID: "ctx", Name: "Context7", Version: "1.0.0", Provides: []string{"context-servers"}},
	}}
	installed := []zed.Extension{
		{ID: "html", Name: "HTML", Version: "0.3.1"},
		{ID: "toml", Name: "TOML", Version: "1.1.0", Languages: []string{"languages/toml"}},
	}
	ids := func(cards []extCard) []string {
		var out []string
		for _, c := range cards {
			out = append(out, c.ID)
		}
		return out
	}
	have := installedCards(r, installed)
	if got := ids(have); !slices.Equal(got, []string{"html", "toml"}) {
		t.Fatalf("installed %v", got)
	}
	// One the store lists shows the version there is and the one installed.
	if have[0].Installed != "0.3.1" || have[0].Version != "0.3.2" || have[0].Downloads != 7_580_403 {
		t.Fatalf("html %+v", have[0])
	}
	for kind, want := range map[string][]string{"": {"html", "ctx"}, "context-servers": {"ctx"}, "languages": {"html"}} {
		if got := ids(storeCards(r, installed, kind)); !slices.Equal(got, want) {
			t.Fatalf("%q in the store: %v, want %v", kind, got, want)
		}
	}
	if c := storeCards(r, installed, "")[0]; c.Installed != "0.3.1" {
		t.Fatalf("the store's html %+v", c)
	}
	if thousands(7580403) != "7,580,403" || thousands(999) != "999" {
		t.Fatal("thousands")
	}
}

// The filters pick from all the store listed before the list is cut to
// its length: MCP servers, downloaded less than the languages, still
// show under their filter, and an installed extension listed past the
// cut still shows.
func TestExtensionFiltersComeBeforeTheCut(t *testing.T) {
	var r extSearch
	for i := range maxListings + 5 {
		r.Listings = append(r.Listings, zed.Listing{ID: fmt.Sprintf("lang%d", i), Provides: []string{"languages"}, DownloadCount: 1_000_000 - i})
	}
	for i := range 3 {
		r.Listings = append(r.Listings, zed.Listing{ID: fmt.Sprintf("mcp%d", i), Provides: []string{"context-servers"}, DownloadCount: 100 - i})
	}
	if got := len(storeCards(r, nil, "context-servers")); got != 3 {
		t.Fatalf("%d MCP servers listed, want 3", got)
	}
	if got := len(storeCards(r, nil, "")); got != maxListings {
		t.Fatalf("%d listed, want %d", got, maxListings)
	}
	installed := []zed.Extension{{ID: "lang44", Name: "Lang 44", Version: "1.0.0", Languages: []string{"languages/x"}}}
	cards := installedCards(r, installed)
	if len(cards) != 1 || cards[0].ID != "lang44" {
		t.Fatalf("installed past the cut: %+v", cards)
	}
}
