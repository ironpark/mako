package metaprompt

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/ironpark/mako/internal/agent/metaprompt/spec"
)

func FuzzParseAndCompileMetaPrompt(f *testing.F) {
	seeds := []string{
		"Hello {{agent}}",
		"---\ndescription: hi\ntags: [review, go]\nmode: prompt\nargs:\n  - name: files\n    type: files\n    default: a.go,b.go\n---\nReview {{files}}\n",
		"---\nmode: workflow\nargs:\n  - name: env\n    type: select\n    options: [dev, prod]\n    default: dev\n---\n{#match env}{:dev}local{:_}remote{/match}\n",
		"```js run\nconst x = 1;\n```\n{{x + 1}}\n",
		"```js run\nreturn 1;\n```\n",
		"```ts run\nconst n: number = 2;\n```\n{{n}}\n",
		"{@use child a=1 b=\"hi\"}\n",
		"{#if true}{@const a = 1}{{a}}{/if}\n",
		"{#each [1, 2] as x, i}{{i}}:{{x}}{/each}\n",
		"{#snippet greet(who)}hi {{who}}{/snippet}{@render greet('world')}\n",
		"{#raw}{{not_a_hole}}{#if}```js\n}{/raw}\n",
		"---\nargs:\n  - name: bad\n    type: choice\n    options: [a]\n---\n{{bad}}",
		"Literal {{.NotJS}} text",
	}
	for _, s := range seeds {
		f.Add("fuzz", []byte(s))
	}

	f.Fuzz(func(t *testing.T, name string, data []byte) {
		if len(data) > 8192 {
			return
		}
		if !ValidName(name) {
			name = "fuzz"
		}

		// Must never panic on arbitrary inputs.
		_, _ = ParseMetadata(name, data)
		_ = Tags(string(data))
		_ = Placeholders(string(data))
		_ = Scripts(string(data))
		_ = Locals(string(data))

		m, err := Parse(name, data)
		if err != nil {
			return
		}

		// Whenever Parse succeeds, static parsing must also succeed unless
		// QuickJS demoted an invalid JS expression hole to literal text.
		hasExprHole := false
		for _, h := range Placeholders(m.Body) {
			if h.Expr != "" {
				hasExprHole = true
				break
			}
		}
		if !hasExprHole {
			if _, staticErr := spec.ParseStatic(name, data); staticErr != nil {
				t.Fatalf("Parse succeeded but spec.ParseStatic failed: %v\ninput:\n%s", staticErr, string(data))
			}
		}

		// Plain meta prompts must expand without panicking when all args are optional.
		if !m.HasScripts() {
			allOptional := true
			for _, a := range m.Args {
				if a.Required && a.Default == nil {
					allOptional = false
					break
				}
			}
			if allOptional {
				_, _ = m.Expand(context.Background(), "", map[string]string{"agent": "claude"})
			}
		}
	})
}

func FuzzReadSandboxedFileCut(f *testing.F) {
	for _, s := range []string{"", "plain", "가나다", "a🙂b", "\xea\xb0", "ok\xff\xfe", "é"} {
		for n := range 5 {
			f.Add([]byte(s), n+1)
		}
	}
	root := f.TempDir()
	f.Fuzz(func(t *testing.T, data []byte, maxBytes int) {
		if maxBytes <= 0 || maxBytes > MaxFSReadBytes {
			return
		}
		if err := os.WriteFile(filepath.Join(root, "f"), data, 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := ReadSandboxedFile(root, "f", maxBytes)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(string(data), got) || len(got) > maxBytes {
			t.Fatalf("read %q of %q, at most %d bytes", got, data, maxBytes)
		}
		if whole := min(len(data), maxBytes); len(got) != whole && (len(data) <= maxBytes || len(got) <= whole-utf8.UTFMax) {
			t.Fatalf("read %d bytes of %d, at most %d", len(got), len(data), maxBytes)
		}
		if utf8.Valid(data) && !utf8.ValidString(got) {
			t.Fatalf("cut %q within a character: %q", data, got)
		}
	})
}
