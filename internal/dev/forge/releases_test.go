package forge

import (
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/dev/gitops"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func swapHostClient(t *testing.T, rt http.RoundTripper) {
	t.Helper()
	prevClient := hostClient
	hostClient = &http.Client{Transport: rt}
	t.Cleanup(func() { hostClient = prevClient })
}

func TestGitHubReleasesListViewCreateDelete(t *testing.T) {
	if err := gitops.SetHTTPSCredential("https://"+githubHost, gitops.HTTPSCredential{Username: "x-access-token", Password: "test-token"}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { gitops.ClearHTTPSCredential("https://" + githubHost) })

	var createdBody map[string]any
	deletedID := ""
	swapHostClient(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/repos/o/r/releases") && r.URL.Path == "/repos/o/r/releases":
			return jsonResponse(r, []map[string]any{
				{
					"id":               int64(300),
					"tag_name":         "v0.13.0-draft",
					"target_commitish": "main",
					"name":             "",
					"draft":            true,
					"prerelease":       false,
					"created_at":       "2026-12-05T10:00:00Z",
					"html_url":         "https://github.com/o/r/releases/tag/v0.13.0-draft",
					"author":           map[string]any{"login": "alice"},
				},
				{
					"id":               int64(299),
					"tag_name":         "v0.13.0-rc.1",
					"target_commitish": "main",
					"name":             "v0.13.0 RC1",
					"draft":            false,
					"prerelease":       true,
					"published_at":     "2026-12-04T10:00:00Z",
					"html_url":         "https://github.com/o/r/releases/tag/v0.13.0-rc.1",
					"author":           map[string]any{"login": "alice"},
					"assets":           []map[string]any{{"name": "mako.tar.gz", "size": 1024, "download_count": 3, "browser_download_url": "https://github.com/o/r/releases/download/v0.13.0-rc.1/mako.tar.gz"}},
				},
				{
					"id":               int64(298),
					"tag_name":         "v0.12.0",
					"target_commitish": "main",
					"name":             "Mako v0.12.0",
					"draft":            false,
					"prerelease":       false,
					"published_at":     "2026-12-03T10:00:00Z",
					"html_url":         "https://github.com/o/r/releases/tag/v0.12.0",
					"author":           map[string]any{"login": "ironpark"},
					"assets": []map[string]any{
						{"name": "mako-darwin.zip", "size": 20480, "download_count": 42, "browser_download_url": "https://github.com/o/r/releases/download/v0.12.0/mako-darwin.zip", "content_type": "application/zip"},
						{"name": "checksums.txt", "size": 512, "download_count": 7, "browser_download_url": "https://github.com/o/r/releases/download/v0.12.0/checksums.txt", "content_type": "text/plain"},
					},
				},
				{
					"id":               int64(297),
					"tag_name":         "v0.11.0",
					"target_commitish": "main",
					"name":             "Mako v0.11.0",
					"draft":            false,
					"prerelease":       false,
					"published_at":     "2026-11-20T10:00:00Z",
					"html_url":         "https://github.com/o/r/releases/tag/v0.11.0",
					"author":           map[string]any{"login": "ironpark"},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/releases/298":
			return jsonResponse(r, map[string]any{
				"id":               int64(298),
				"tag_name":         "v0.12.0",
				"target_commitish": "main",
				"name":             "Mako v0.12.0",
				"body":             "## Highlights\n- Faster daemon reconnect",
				"draft":            false,
				"prerelease":       false,
				"published_at":     "2026-12-03T10:00:00Z",
				"html_url":         "https://github.com/o/r/releases/tag/v0.12.0",
				"author":           map[string]any{"login": "ironpark"},
				"assets": []map[string]any{
					{"name": "mako-darwin.zip", "size": 20480, "download_count": 42, "browser_download_url": "https://github.com/o/r/releases/download/v0.12.0/mako-darwin.zip", "content_type": "application/zip"},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/releases/latest":
			return jsonResponse(r, map[string]any{"id": int64(298), "tag_name": "v0.12.0"})
		case r.Method == http.MethodPost && r.URL.Path == "/repos/o/r/releases":
			b, err := io.ReadAll(r.Body)
			if err != nil {
				return nil, err
			}
			_ = json.Unmarshal(b, &createdBody)
			return jsonResponse(r, map[string]any{
				"id":       int64(301),
				"tag_name": "v0.13.0",
				"html_url": "https://github.com/o/r/releases/tag/v0.13.0",
			})
		case r.Method == http.MethodDelete && r.URL.Path == "/repos/o/r/releases/301":
			deletedID = "301"
			return &http.Response{
				StatusCode: http.StatusNoContent,
				Status:     "204 No Content",
				Header:     http.Header{},
				Body:       io.NopCloser(strings.NewReader("")),
				Request:    r,
			}, nil
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.String())
			return nil, nil
		}
	}))

	g := &github{owner: "o", repo: "r"}
	if !slices.Contains(g.ops(), protocol.ForgeOpCreateRelease) || !slices.Contains(g.ops(), protocol.ForgeOpDeleteRelease) {
		t.Fatalf("github ops missing release operations: %v", g.ops())
	}

	// List releases.
	items, err := g.list(t.Context(), &protocol.ForgeList{Kind: protocol.ForgeRelease, Max: 50})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(items.GetItems()) != 4 {
		t.Fatalf("got %d releases, want 4", len(items.GetItems()))
	}
	// Draft title falls back to tag name; only first published non-prerelease is Latest.
	if it := items.GetItems()[0]; it.GetTitle() != "v0.13.0-draft" || !it.GetDraft() || it.GetLatest() || it.GetState() != "draft" {
		t.Fatalf("draft item = %+v", it)
	}
	if it := items.GetItems()[1]; it.GetTag() != "v0.13.0-rc.1" || !it.GetPrerelease() || it.GetLatest() || it.GetAssets() != 1 || it.GetState() != "prerelease" {
		t.Fatalf("prerelease item = %+v", it)
	}
	if it := items.GetItems()[2]; it.GetTag() != "v0.12.0" || !it.GetLatest() || it.GetAssets() != 2 || it.GetState() != "published" {
		t.Fatalf("latest item = %+v", it)
	}
	if it := items.GetItems()[3]; it.GetTag() != "v0.11.0" || it.GetLatest() {
		t.Fatalf("older item = %+v", it)
	}

	// View release in full.
	det, err := g.view(t.Context(), &protocol.ForgeView{Kind: protocol.ForgeRelease, Number: 298})
	if err != nil {
		t.Fatalf("view: %v", err)
	}
	if !det.GetItem().GetLatest() || det.GetItem().GetTag() != "v0.12.0" || !strings.Contains(det.GetBody(), "Faster daemon reconnect") {
		t.Fatalf("detail = %+v", det)
	}
	if len(det.GetAssets()) != 1 || det.GetAssets()[0].GetName() != "mako-darwin.zip" || det.GetAssets()[0].GetSize() != 20480 || det.GetAssets()[0].GetDownloads() != 42 {
		t.Fatalf("assets = %+v", det.GetAssets())
	}

	// Create release.
	out, err := g.run(t.Context(), &protocol.ForgeRun{
		Op:            protocol.ForgeOpCreateRelease,
		Tag:           "v0.13.0",
		Base:          "main",
		Title:         "Mako v0.13.0",
		Body:          "Release notes",
		Draft:         true,
		Prerelease:    false,
		GenerateNotes: true,
	})
	if err != nil {
		t.Fatalf("create release: %v", err)
	}
	if out != "https://github.com/o/r/releases/tag/v0.13.0" {
		t.Fatalf("create output = %q", out)
	}
	if createdBody["tag_name"] != "v0.13.0" || createdBody["target_commitish"] != "main" || createdBody["generate_release_notes"] != true || createdBody["draft"] != true {
		t.Fatalf("created payload = %#v", createdBody)
	}

	// Delete release.
	if _, err := g.run(t.Context(), &protocol.ForgeRun{Op: protocol.ForgeOpDeleteRelease, Number: 301}); err != nil {
		t.Fatalf("delete release: %v", err)
	}
	if deletedID != "301" {
		t.Fatalf("deletedID = %q, want 301", deletedID)
	}
}

func TestGiteaReleasesListViewCreateDelete(t *testing.T) {
	var createdBody map[string]any
	deleted := false
	swapHostClient(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/o/r/releases":
			return jsonResponse(r, []map[string]any{
				{
					"id":               int64(77),
					"tag_name":         "v1.0.0",
					"target_commitish": "main",
					"name":             "First Release",
					"draft":            false,
					"prerelease":       false,
					"published_at":     "2026-12-01T12:00:00Z",
					"html_url":         "https://git.example.com/o/r/releases/tag/v1.0.0",
					"author":           map[string]any{"username": "bob"},
					"assets":           []map[string]any{{"name": "app.bin", "size": 4096, "download_count": 9, "browser_download_url": "https://git.example.com/o/r/releases/download/v1.0.0/app.bin"}},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/o/r/releases/77":
			return jsonResponse(r, map[string]any{
				"id":               int64(77),
				"tag_name":         "v1.0.0",
				"target_commitish": "main",
				"name":             "First Release",
				"body":             "Initial Forgejo release",
				"draft":            false,
				"prerelease":       false,
				"published_at":     "2026-12-01T12:00:00Z",
				"html_url":         "https://git.example.com/o/r/releases/tag/v1.0.0",
				"author":           map[string]any{"username": "bob"},
				"assets":           []map[string]any{{"name": "app.bin", "size": 4096, "download_count": 9, "browser_download_url": "https://git.example.com/o/r/releases/download/v1.0.0/app.bin"}},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/o/r/releases/latest":
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Status:     "404 Not Found",
				Header:     http.Header{},
				Body:       io.NopCloser(strings.NewReader(`{"message":"not found"}`)),
				Request:    r,
			}, nil
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/repos/o/r/releases":
			b, err := io.ReadAll(r.Body)
			if err != nil {
				return nil, err
			}
			_ = json.Unmarshal(b, &createdBody)
			return jsonResponse(r, map[string]any{
				"id":       int64(78),
				"tag_name": "v1.1.0",
				"html_url": "https://git.example.com/o/r/releases/tag/v1.1.0",
			})
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/repos/o/r/releases/78":
			deleted = true
			return &http.Response{
				StatusCode: http.StatusNoContent,
				Status:     "204 No Content",
				Header:     http.Header{},
				Body:       io.NopCloser(strings.NewReader("")),
				Request:    r,
			}, nil
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.String())
			return nil, nil
		}
	}))

	g := &gitea{flavor: "forgejo", host: "git.example.com", owner: "o", repo: "r"}
	if !slices.Contains(g.ops(), protocol.ForgeOpCreateRelease) || !slices.Contains(g.ops(), protocol.ForgeOpDeleteRelease) {
		t.Fatalf("gitea ops missing release operations: %v", g.ops())
	}

	items, err := g.list(t.Context(), &protocol.ForgeList{Kind: protocol.ForgeRelease})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(items.GetItems()) != 1 || items.GetItems()[0].GetAuthor() != "bob" || !items.GetItems()[0].GetLatest() || items.GetItems()[0].GetAssets() != 1 {
		t.Fatalf("items = %+v", items.GetItems())
	}

	// View succeeds even if /releases/latest returns 404.
	det, err := g.view(t.Context(), &protocol.ForgeView{Kind: protocol.ForgeRelease, Number: 77})
	if err != nil {
		t.Fatalf("view: %v", err)
	}
	if det.GetBody() != "Initial Forgejo release" || len(det.GetAssets()) != 1 || det.GetAssets()[0].GetName() != "app.bin" {
		t.Fatalf("detail = %+v", det)
	}

	out, err := g.run(t.Context(), &protocol.ForgeRun{
		Op:         protocol.ForgeOpCreateRelease,
		Tag:        "v1.1.0",
		Title:      "v1.1.0",
		Body:       "Notes",
		Prerelease: true,
	})
	if err != nil || out != "https://git.example.com/o/r/releases/tag/v1.1.0" {
		t.Fatalf("create = (%q, %v)", out, err)
	}
	if createdBody["tag_name"] != "v1.1.0" || createdBody["prerelease"] != true {
		t.Fatalf("createdBody = %#v", createdBody)
	}

	if _, err := g.run(t.Context(), &protocol.ForgeRun{Op: protocol.ForgeOpDeleteRelease, Number: 78}); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if !deleted {
		t.Fatal("expected DELETE request")
	}
}

func TestCheckTag(t *testing.T) {
	t.Parallel()
	for _, valid := range []string{"v1.0.0", "release/2026.12", "0.1.0-rc.1+build"} {
		if err := checkTag(valid); err != nil {
			t.Errorf("checkTag(%q) = %v, want nil", valid, err)
		}
	}
	for _, invalid := range []string{"", "-v1", "v1 0", "v1\n0", "v1\x00"} {
		if err := checkTag(invalid); err == nil {
			t.Errorf("checkTag(%q) = nil, want error", invalid)
		}
	}
}
