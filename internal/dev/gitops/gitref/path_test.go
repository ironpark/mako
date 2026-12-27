package gitref

import (
	"testing"
	"unicode/utf8"
)

func TestWirePath(t *testing.T) {
	for path, want := range map[string]string{
		"dir/한글.txt":               "dir/한글.txt",
		`say "hi".txt`:             `say "hi".txt`,
		`"quoted"`:                 `"quoted"`,
		"dir/\xc7\xd1\xb1\xdb.txt": `dir/"\307\321\261\333.txt"`,
		"\xc7\xd1/a b.txt":         `"\307\321"/a b.txt`,
		`"\307\321"`:               `"\042\134307\134321\042"`, // a file of that very name
		"":                         "",
		"a//b":                     "a//b",
		"\"\xff\n\"":               `"\042\377\012\042"`,
		`"\1"`:                     `"\1"`,
		`"\777"`:                   `"\777"`,
		`"\141"`:                   `"\141"`, // quotes nothing that needs it
		"mixed 한 \xff":             `"mixed \355\225\234 \377"`,
	} {
		if got := WirePath(path); got != want {
			t.Errorf("WirePath(%q) = %q, want %q", path, got, want)
		}
		if got := DiskPath(want); got != path {
			t.Errorf("DiskPath(%q) = %q, want %q", want, got, path)
		}
	}
}

func FuzzWirePath(f *testing.F) {
	for _, s := range []string{"a/b", "\xc7\xd1/x", `"\307"`, `"\042\134307\042"`, `"`, `""/"\`, "\xff\"/\""} {
		f.Add(s, `"\377"`)
	}
	f.Fuzz(func(t *testing.T, a, b string) {
		wire := WirePath(a)
		if !utf8.ValidString(wire) {
			t.Fatalf("%q goes as %q, not UTF-8", a, wire)
		}
		if got := DiskPath(wire); got != a {
			t.Fatalf("%q goes as %q and comes back as %q", a, wire, got)
		}
		if a != b && wire == WirePath(b) {
			t.Fatalf("%q and %q both go as %q", a, b, wire)
		}
	})
}
