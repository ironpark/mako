package metaprompt

import (
	"context"
	"errors"
	"strings"
	"testing"
)

type fsOnlyHost struct {
	files map[string]string
}

func (h fsOnlyHost) FSRead(_ context.Context, path string, _ int) (string, error) {
	return h.files[path], nil
}

func (fsOnlyHost) FSGlob(_ context.Context, _ string) ([]string, error) {
	return []string{"README.md"}, nil
}

func (fsOnlyHost) FSGrep(_ context.Context, req FSGrepRequest) (FSGrepResult, error) {
	return FSGrepResult{Count: 1, Matches: []FSGrepMatch{{Path: "README.md", Line: 1, Text: req.Pattern}}}, nil
}

type useAwareRuntime struct {
	UnimplementedHost
	fn func(ctx context.Context, name string, args map[string]any, active Host) (string, error)
}

func (r useAwareRuntime) UseWithHost(ctx context.Context, name string, args map[string]any, active Host) (string, error) {
	return r.fn(ctx, name, args, active)
}

func TestServicesDelegatesConfiguredDomainsAndRejectsMissing(t *testing.T) {
	t.Parallel()
	src := "```js run\n" +
		"const text = await mako.fs.read(\"README.md\");\n" +
		"const hits = await mako.fs.grep(\"hello\");\n" +
		"```\n" +
		"{{text}}:{{hits.count}}"
	mp, err := Parse("test.md", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	host := Services{FS: fsOnlyHost{files: map[string]string{"README.md": "hello"}}}
	got, err := mp.ExpandWith(t.Context(), "", nil, host)
	if err != nil {
		t.Fatalf("ExpandWith: %v", err)
	}
	if got != "hello:1" {
		t.Fatalf("got %q, want %q", got, "hello:1")
	}

	if _, err := host.GitStatus(t.Context()); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("missing git domain err = %v, want ErrUnsupported", err)
	}
	if _, err := host.Agents(t.Context(), "", false); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("missing agent domain err = %v, want ErrUnsupported", err)
	}
	if _, err := host.SessionInfo(t.Context()); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("missing session domain err = %v, want ErrUnsupported", err)
	}
	if _, err := host.Use(t.Context(), "other", nil); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("missing runtime domain err = %v, want ErrUnsupported", err)
	}
	// Status is a safe no-op when Runtime is nil.
	host.Status(t.Context(), "ignored")
}

func TestDryRunHostWithServicesDelegatesUseHostAwareRuntime(t *testing.T) {
	t.Parallel()
	rt := useAwareRuntime{
		fn: func(ctx context.Context, name string, _ map[string]any, active Host) (string, error) {
			res, err := active.Spawn(ctx, SpawnRequest{Target: "codex"})
			if err != nil {
				return "", err
			}
			return name + ":" + res.SessionID, nil
		},
	}
	dry := NewDryRunHost(Services{Runtime: rt})
	got, err := dry.Use(t.Context(), "child", nil)
	if err != nil {
		t.Fatalf("Use: %v", err)
	}
	if got != "child:dry-run-session" {
		t.Fatalf("got %q, want child:dry-run-session", got)
	}
}

func TestDryRunHostWithServicesNilRuntimeStubsUse(t *testing.T) {
	t.Parallel()
	// DryRunHost should stub mako.use when Services.Runtime is nil instead of
	// delegating and returning ErrUnsupported.
	dry := NewDryRunHost(Services{FS: fsOnlyHost{}})
	got, err := dry.Use(t.Context(), "child", nil)
	if err != nil {
		t.Fatalf("Use: %v", err)
	}
	if !strings.Contains(got, "dry-run use: child") {
		t.Fatalf("got %q, want dry-run stub", got)
	}
}
