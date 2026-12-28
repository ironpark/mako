package forge

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// attachAPI is GitHub with one repository, me/app, and what was asked of it.
type attachAPI struct {
	repo  string
	asked []string
	blobs []string
	ref   string
	fail  string // the request that fails
}

func (f *attachAPI) RoundTrip(r *http.Request) (*http.Response, error) {
	asked := r.Method + " " + strings.TrimPrefix(r.URL.Path, "/repos/me/app")
	f.asked = append(f.asked, asked)
	code, body := http.StatusCreated, `{"sha":"abc"}`
	var in struct{ Content, Ref string }
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&in)
	}
	switch {
	case asked == f.fail:
		code, body = http.StatusUnprocessableEntity, `{"message":"no"}`
	case asked == "GET ":
		code, body = http.StatusOK, f.repo
	case asked == "POST /git/blobs":
		b, _ := base64.StdEncoding.DecodeString(in.Content)
		f.blobs = append(f.blobs, string(b))
	case asked == "POST /git/refs":
		f.ref = in.Ref
	case r.Method == http.MethodDelete && f.ref != "refs"+strings.TrimPrefix(r.URL.Path, "/repos/me/app/git/refs"):
		code, body = http.StatusUnprocessableEntity, `{"message":"Reference does not exist"}`
	case r.Method == http.MethodDelete:
		f.ref, code, body = "", http.StatusNoContent, ""
	}
	return &http.Response{StatusCode: code, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
}

func attachRepo(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	for _, args := range [][]string{{"init", "-q"},
		{"remote", "add", "origin", "git@github.com:me/app.git"},
		// Where pull requests go, and no files may.
		{"remote", "add", "upstream", "https://github.com/them/app.git"}} {
		if out, err := exec.Command("git", append([]string{"-C", root}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s", args, out)
		}
	}
	return root
}

func attachedFile(t *testing.T, name, data string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

const (
	privateRepo = `{"private":true,"visibility":"private"}`
	picture     = "\x89PNG\x00\xff"
)

func TestAttachPutsFilesOnABranch(t *testing.T) {
	api := &attachAPI{repo: privateRepo}
	useGitHub(t, api)
	var kept []Attachment
	note, err := Attach(t.Context(), attachRepo(t),
		[]string{attachedFile(t, "my $(shot).png", picture), attachedFile(t, "log.txt", "a ``` b\n")},
		func(a Attachment) error {
			if api.ref != "" {
				t.Error("the branch was made before it was kept")
			}
			kept = append(kept, a)
			return nil
		})
	if err != nil {
		t.Fatal(err)
	}
	if len(kept) != 1 || kept[0].Repo != "me/app" || api.ref != "refs/heads/"+kept[0].Branch {
		t.Fatalf("kept %v, made %q", kept, api.ref)
	}
	if len(api.blobs) != 1 || api.blobs[0] != picture {
		t.Errorf("uploaded %q, want the picture alone", api.blobs)
	}
	for _, want := range []string{"“log.txt” says:\n````\na ``` b\n````", "“1-my-shot-.png”", "git fetch origin " + kept[0].Branch + " "} {
		if !strings.Contains(note, want) {
			t.Errorf("no %q in\n%s", want, note)
		}
	}
	if strings.Contains(note, "$(") {
		t.Errorf("a name the shell would run in\n%s", note)
	}
	if err := Detach(t.Context(), kept[0]); err != nil || api.ref != "" {
		t.Errorf("not taken away: %v, %q", err, api.ref)
	}
	if err := Detach(t.Context(), kept[0]); err != nil {
		t.Errorf("gone already: %v", err)
	}
}

func TestAttachKeepsFilesFromOthers(t *testing.T) {
	for _, repo := range []string{`{"private":false,"visibility":"public"}`, `{"private":true,"visibility":"internal"}`, `{}`} {
		api := &attachAPI{repo: repo}
		useGitHub(t, api)
		root := attachRepo(t)
		none := func(Attachment) error { t.Error("a branch was kept"); return nil }
		if _, err := Attach(t.Context(), root, []string{attachedFile(t, "a.png", picture)}, none); !errors.Is(err, ErrNotPrivate) {
			t.Errorf("%s: %v", repo, err)
		}
		if len(api.asked) != 1 {
			t.Errorf("%s: asked %q, want nothing sent", repo, api.asked)
		}
		if note, err := Attach(t.Context(), root, []string{attachedFile(t, "a.txt", "hello")}, none); err != nil || !strings.Contains(note, "hello") || len(api.asked) != 1 {
			t.Errorf("%s: text %q, %v", repo, note, err)
		}
	}
}

func TestAttachRefuses(t *testing.T) {
	api := &attachAPI{repo: privateRepo}
	useGitHub(t, api)
	none := func(Attachment) error { return errors.New("disk full") }
	root := attachRepo(t)
	for name, paths := range map[string][]string{
		"nothing": nil, "a folder": {t.TempDir()}, "no such file": {"/none/a.png"}, "a relative path": {"a.png"},
		"too much": {attachedFile(t, "a.bin", strings.Repeat("\x00", maxAttachedBytes+1))},
	} {
		if _, err := Attach(t.Context(), root, paths, none); err == nil {
			t.Errorf("%s was attached", name)
		}
	}
	if len(api.asked) != 0 {
		t.Errorf("asked %q", api.asked)
	}
	if _, err := Attach(t.Context(), root, []string{attachedFile(t, "a.png", picture)}, nil); !errors.Is(err, ErrBranchOff) || len(api.asked) != 0 {
		t.Errorf("turned off: %v, asked %q", err, api.asked)
	}
	if note, err := Attach(t.Context(), root, []string{attachedFile(t, "a.txt", "hello")}, nil); err != nil || !strings.Contains(note, "hello") {
		t.Errorf("turned off, text: %q, %v", note, err)
	}
	// One that can't be remembered would stay for good.
	if _, err := Attach(t.Context(), root, []string{attachedFile(t, "a.png", picture)}, none); err == nil || api.ref != "" {
		t.Errorf("made %q, %v", api.ref, err)
	}
	if _, err := Attach(t.Context(), t.TempDir(), []string{attachedFile(t, "a.png", picture)}, none); err == nil {
		t.Error("attached with no repository")
	}
	for _, a := range []Attachment{{"me/app", "main"}, {"me/app", attachPrefix + "../../main"}, {"me", attachPrefix + "0123456789abcdef"}} {
		if Detach(t.Context(), a) == nil {
			t.Errorf("%v was taken away", a)
		}
	}
}

func FuzzPlainName(f *testing.F) {
	for _, s := range []string{"a.png", "화면.png", "-rf", "..", "a b;c.$(x)", "\x00", ""} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		if got := plainName(s); notPlain.MatchString(got) || len(got) > 100 {
			t.Errorf("%q: %q", s, got)
		}
	})
}

func TestAttachControlCodesGoOnBranchAndBackticksLinear(t *testing.T) {
	t.Parallel()
	if isText([]byte("colored \x1b[31mlog\x1b[0m")) {
		t.Fatal("ANSI escape sequence should not be treated as inlineable plain text")
	}
	if !isText([]byte("line1\r\n\tline2\n")) {
		t.Fatal("ordinary tab/CR/LF text should be inlineable")
	}
	note := inline(attached{name: "ticks.md", data: []byte(strings.Repeat("`", maxInlineFile))})
	wantFence := strings.Repeat("`", maxInlineFile+1)
	if !strings.Contains(note, wantFence) {
		t.Fatalf("inline did not fence %d backticks cleanly", maxInlineFile)
	}
}

func TestAttachBlobUploadIgnoresShortHostClientTimeout(t *testing.T) {
	root := attachRepo(t)
	api := &attachAPI{repo: privateRepo}
	useGitHub(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/git/blobs") {
			time.Sleep(60 * time.Millisecond)
		}
		return api.RoundTrip(r)
	}))
	origTimeout := hostClient.Timeout
	hostClient.Timeout = 20 * time.Millisecond
	t.Cleanup(func() { hostClient.Timeout = origTimeout })

	pic := attachedFile(t, "pic.png", picture)
	if _, err := Attach(t.Context(), root, []string{pic}, func(Attachment) error { return nil }); err != nil {
		t.Fatalf("blob upload failed under short hostClient.Timeout: %v", err)
	}
}
