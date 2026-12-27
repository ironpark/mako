package forge

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// roundTrip answers the requests of hostClient in a test.
type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func serveHosts(t *testing.T, f roundTrip) {
	t.Helper()
	saved := hostClient
	hostClient = &http.Client{Transport: f}
	t.Cleanup(func() { hostClient = saved })
}

func answer(status int, body string) (*http.Response, error) {
	return &http.Response{StatusCode: status, Status: http.StatusText(status), Header: http.Header{},
		Body: io.NopCloser(strings.NewReader(body)), ContentLength: int64(len(body))}, nil
}

// One who leaves a lookup does not end it for the others who wait for it, nor
// leaves them its own end as the answer.
func TestALookupOutlivesTheOneWhoBeganIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		km := newKeptMap(4)
		gate := make(chan struct{})
		lookups := 0
		look := func(ctx context.Context) (string, time.Duration, error) {
			lookups++
			select {
			case <-gate:
				return "sekret", time.Minute, nil
			case <-ctx.Done():
				return "", 0, ctx.Err()
			}
		}
		first, leave := context.WithCancel(t.Context())
		left := make(chan error)
		go func() {
			_, err := km.get(first, "k", time.Hour, look)
			left <- err
		}()
		synctest.Wait()
		second := make(chan string)
		go func() {
			v, _ := km.get(t.Context(), "k", time.Hour, look)
			second <- v
		}()
		synctest.Wait()

		leave()
		if err := <-left; !errors.Is(err, context.Canceled) {
			t.Fatalf("the one who left got %v", err)
		}
		close(gate)
		if v := <-second; v != "sekret" {
			t.Fatalf("the one who stayed got %q", v)
		}
		if v, err := km.get(t.Context(), "k", time.Hour, look); v != "sekret" || err != nil || lookups != 1 {
			t.Fatalf("then %q, %v after %d lookups", v, err, lookups)
		}
	})
}

// A lookup that takes longer than it may ends with an error, which is not
// kept unless it is asked to be.
func TestAFailedLookupIsNoValue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		km := newKeptMap(4)
		var keep time.Duration
		hang := func(ctx context.Context) (string, time.Duration, error) {
			<-ctx.Done()
			return "", keep, ctx.Err()
		}
		found := func(context.Context) (string, time.Duration, error) { return "v", time.Minute, nil }
		if _, err := km.get(t.Context(), "k", time.Second, hang); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("a lookup out of time: %v", err)
		}
		if v, err := km.get(t.Context(), "k", time.Second, found); v != "v" || err != nil {
			t.Fatalf("asked again: %q, %v", v, err)
		}

		keep = 30 * time.Second
		km.get(t.Context(), "slow", time.Second, hang)
		if v, err := km.get(t.Context(), "slow", time.Second, found); err == nil {
			t.Fatalf("a failure kept was given as %q", v)
		}
		time.Sleep(keep)
		if v, err := km.get(t.Context(), "slow", time.Second, found); v != "v" || err != nil {
			t.Fatalf("once it was kept long enough: %q, %v", v, err)
		}
	})
}

// A host that could not be asked what it is is asked again; one that answered
// that it is no forge is not.
func TestOnlyAHostsAnswerSaysItIsNoForge(t *testing.T) {
	var reply func() (*http.Response, error)
	asked := 0
	serveHosts(t, func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/api/v1/version" {
			return answer(http.StatusNotFound, "")
		}
		asked++
		return reply()
	})
	const host = "code.kept.example"
	t.Cleanup(func() { delete(flavors.m, host) })

	for what, unanswered := range map[string]func() (*http.Response, error){
		"unreachable": func() (*http.Response, error) { return nil, errors.New("network is unreachable") },
		"starting":    func() (*http.Response, error) { return answer(http.StatusBadGateway, "<html>") },
		"busy":        func() (*http.Response, error) { return answer(http.StatusTooManyRequests, "") },
	} {
		reply = unanswered
		if f, err := giteaAt(t.Context(), host); f != "" || err == nil {
			t.Fatalf("%s: %q, %v", what, f, err)
		}
	}
	reply = func() (*http.Response, error) { return answer(http.StatusOK, `{"version":"1.22"}`) }
	if f, err := giteaAt(t.Context(), host); f != "gitea" || err != nil {
		t.Fatalf("back: %q, %v", f, err)
	}

	for what, none := range map[string]func() (*http.Response, error){
		"no such page": func() (*http.Response, error) { return answer(http.StatusNotFound, "") },
		"a web page":   func() (*http.Response, error) { return answer(http.StatusOK, "<html>") },
	} {
		delete(flavors.m, host)
		reply, asked = none, 0
		for range 2 {
			if f, err := giteaAt(t.Context(), host); f != "" || err != nil {
				t.Fatalf("%s: %q, %v", what, f, err)
			}
		}
		if asked != 1 {
			t.Fatalf("%s: asked %d times", what, asked)
		}
	}
}

// gitHelper makes script git's credential helper, and its only configuration.
func gitHelper(t *testing.T, script string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the credential helper is a shell script")
	}
	dir := t.TempDir()
	helper, config := filepath.Join(dir, "helper.sh"), filepath.Join(dir, "gitconfig")
	if err := os.WriteFile(helper, []byte("#!/bin/sh\ncd '"+dir+"'\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config, []byte("[credential]\n\thelper = "+helper+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", dir)
	t.Setenv("GIT_CONFIG_GLOBAL", config)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
}

// A request given up while git looks for the host's token leaves the next one
// the token, not none.
func TestARequestGivenUpLeavesTheToken(t *testing.T) {
	const host = "token.kept.example"
	gitHelper(t, "[ \"$1\" = get ] || exit 0\nread -r line < gate\necho username=u\necho password=sekret\n")
	gate := fifo(t, filepath.Join(os.Getenv("HOME"), "gate"))
	t.Cleanup(func() { delete(tokens.m, host) })

	gone, cancel := context.WithCancel(t.Context())
	cancel()
	if tok, err := token(gone, host); tok != "" || !errors.Is(err, context.Canceled) {
		t.Fatalf("the one given up: %q, %v", tok, err)
	}
	if _, err := gate.WriteString("go\n"); err != nil { // the helper goes on
		t.Fatal(err)
	}
	if tok, err := token(t.Context(), host); tok != "sekret" || err != nil {
		t.Fatalf("the next one: %q, %v", tok, err)
	}
}

// A host git has no credential for has none, which is an answer.
func TestNoCredentialIsNoToken(t *testing.T) {
	const host = "none.kept.example"
	gitHelper(t, "exit 0\n")
	t.Cleanup(func() { delete(tokens.m, host) })
	if tok, err := token(t.Context(), host); tok != "" || err != nil {
		t.Fatalf("%q, %v", tok, err)
	}
	if _, ok := tokens.m[host]; !ok {
		t.Fatal("that there is none was not kept")
	}
}
