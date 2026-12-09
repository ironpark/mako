package acpbridge

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	acpgo "github.com/ironpark/acp-go"
	"github.com/ironpark/acp-go/acphttp"
)

type spyRoundTripper struct {
	fn         func(*http.Request) (*http.Response, error)
	posts      atomic.Int32
	closedIdle atomic.Int32
}

func (s *spyRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodPost {
		s.posts.Add(1)
	}
	if s.fn != nil {
		return s.fn(req)
	}
	return &http.Response{
		StatusCode: http.StatusAccepted,
		Header:     http.Header{},
		Body:       http.NoBody,
		Request:    req,
	}, nil
}

func (s *spyRoundTripper) CloseIdleConnections() {
	s.closedIdle.Add(1)
}

type trackBody struct {
	*bytes.Reader
	closed atomic.Bool
}

func (b *trackBody) Close() error {
	b.closed.Store(true)
	return nil
}

func newTrackedPOST(t *testing.T, ctx context.Context, body string) (*http.Request, *trackBody) {
	t.Helper()
	tb := &trackBody{Reader: bytes.NewReader([]byte(body))}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://agent.test/acp", tb)
	if err != nil {
		t.Fatal(err)
	}
	req.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader(body)), nil
	}
	return req, tb
}

func newStreamGET(t *testing.T, ctx context.Context, session string) *http.Request {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://agent.test/acp", nil)
	if err != nil {
		t.Fatal(err)
	}
	if session != "" {
		req.Header.Set(acphttp.SessionIDHeader, session)
	}
	return req
}

type roundTripResult struct {
	resp *http.Response
	err  error
}

func startRoundTrip(rt http.RoundTripper, req *http.Request) <-chan roundTripResult {
	ch := make(chan roundTripResult, 1)
	go func() {
		resp, err := rt.RoundTrip(req)
		ch <- roundTripResult{resp: resp, err: err}
	}()
	return ch
}

func sendInitPOST(t *testing.T, rt *acpResumeHTTP) {
	t.Helper()
	req, tb := newTrackedPOST(t, t.Context(), `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`)
	resp, err := rt.RoundTrip(req)
	if err != nil {
		t.Fatalf("initialize: %v", err)
	}
	_ = resp.Body.Close()
	if !tb.closed.Load() {
		t.Fatal("initialize did not close request body")
	}
}

func assertPending(t *testing.T, ch <-chan roundTripResult, label string) {
	t.Helper()
	select {
	case r := <-ch:
		t.Fatalf("%s completed early: resp=%v err=%v", label, r.resp, r.err)
	default:
	}
}

func takeResult(t *testing.T, ch <-chan roundTripResult, label string) roundTripResult {
	t.Helper()
	select {
	case r := <-ch:
		return r
	default:
		t.Fatalf("%s did not complete", label)
		return roundTripResult{}
	}
}

func TestACPResumeHTTP(t *testing.T) {
	rawInit := json.RawMessage(`{"protocolVersion":2}`)

	t.Run("initialize is answered locally", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var called atomic.Int32
			base := &spyRoundTripper{fn: func(req *http.Request) (*http.Response, error) {
				called.Add(1)
				return nil, errors.New("unexpected base call")
			}}
			rt := newACPResumeHTTP(base, rawInit, "conn-1", "s1")

			req, tb := newTrackedPOST(t, t.Context(), `{"jsonrpc":"2.0","id":42,"method":"initialize","params":{}}`)
			resp, err := rt.RoundTrip(req)
			if err != nil {
				t.Fatalf("initialize failed: %v", err)
			}
			defer resp.Body.Close()
			if called.Load() != 0 {
				t.Fatalf("base called %d times, want 0", called.Load())
			}
			if !tb.closed.Load() {
				t.Fatal("initialize request body not closed")
			}
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status = %d, want 200", resp.StatusCode)
			}
			if got := resp.Header.Get(acphttp.ConnectionIDHeader); got != "conn-1" {
				t.Fatalf("connection id header = %q, want %q", got, "conn-1")
			}
			var decoded struct {
				JSONRPC string          `json:"jsonrpc"`
				ID      json.RawMessage `json:"id"`
				Result  json.RawMessage `json:"result"`
			}
			if err := json.NewDecoder(resp.Body).Decode(&decoded); err != nil {
				t.Fatalf("decode body: %v", err)
			}
			if decoded.JSONRPC != "2.0" || string(decoded.ID) != "42" || string(decoded.Result) != string(rawInit) {
				t.Fatalf("unexpected initialize body: %+v", decoded)
			}

			// First POST with a non-initialize method must fail without calling base.
			rt2 := newACPResumeHTTP(base, rawInit, "conn-1", "s1")
			badReq, badBody := newTrackedPOST(t, t.Context(), `{"jsonrpc":"2.0","id":1,"method":"session/resume","params":{"sessionId":"s1"}}`)
			if _, err := rt2.RoundTrip(badReq); err == nil {
				t.Fatal("non-initialize first POST succeeded, want error")
			}
			if !badBody.closed.Load() {
				t.Fatal("non-initialize first POST body not closed")
			}
			if called.Load() != 0 {
				t.Fatalf("base called %d times after bad init, want 0", called.Load())
			}
		})
	})

	t.Run("resume waits for the connection stream", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			base := &spyRoundTripper{fn: func(req *http.Request) (*http.Response, error) {
				status := http.StatusAccepted
				if req.Method == http.MethodGet {
					status = http.StatusOK
				}
				return &http.Response{StatusCode: status, Header: http.Header{}, Body: http.NoBody, Request: req}, nil
			}}
			rt := newACPResumeHTTP(base, rawInit, "conn-1", "s1")
			sendInitPOST(t, rt)

			req, _ := newTrackedPOST(t, t.Context(), `{"jsonrpc":"2.0","id":2,"method":"session/resume","params":{"sessionId":"s1"}}`)
			resCh := startRoundTrip(rt, req)
			synctest.Wait()
			assertPending(t, resCh, "session/resume before connection GET")
			if base.posts.Load() != 0 {
				t.Fatalf("base received %d POSTs before connection GET", base.posts.Load())
			}

			resp, err := rt.RoundTrip(newStreamGET(t, t.Context(), ""))
			if err != nil {
				t.Fatalf("connection GET: %v", err)
			}
			_ = resp.Body.Close()

			synctest.Wait()
			r := takeResult(t, resCh, "session/resume after connection GET")
			if r.err != nil || r.resp.StatusCode != http.StatusAccepted {
				t.Fatalf("session/resume result = (%v, %v), want 202", r.resp, r.err)
			}
			if base.posts.Load() != 1 {
				t.Fatalf("base POST count = %d, want 1", base.posts.Load())
			}
		})
	})

	t.Run("a retryable answer keeps the wait", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var getStatus atomic.Int32
			var getErr atomic.Pointer[error]
			base := &spyRoundTripper{fn: func(req *http.Request) (*http.Response, error) {
				if req.Method == http.MethodGet {
					if ep := getErr.Load(); ep != nil {
						return nil, *ep
					}
					return &http.Response{StatusCode: int(getStatus.Load()), Header: http.Header{}, Body: http.NoBody, Request: req}, nil
				}
				return &http.Response{StatusCode: http.StatusAccepted, Header: http.Header{}, Body: http.NoBody, Request: req}, nil
			}}
			rt := newACPResumeHTTP(base, rawInit, "conn-1", "s1")
			sendInitPOST(t, rt)

			req, _ := newTrackedPOST(t, t.Context(), `{"jsonrpc":"2.0","id":2,"method":"session/resume","params":{"sessionId":"s1"}}`)
			resCh := startRoundTrip(rt, req)
			synctest.Wait()
			assertPending(t, resCh, "resume before GETs")

			for _, code := range []int{
				http.StatusServiceUnavailable,
				http.StatusRequestTimeout,
				http.StatusConflict,
				http.StatusTooManyRequests,
			} {
				getStatus.Store(int32(code))
				resp, err := rt.RoundTrip(newStreamGET(t, t.Context(), ""))
				if err != nil {
					t.Fatalf("GET %d: %v", code, err)
				}
				_ = resp.Body.Close()
				synctest.Wait()
				assertPending(t, resCh, fmt.Sprintf("resume after retryable HTTP %d", code))
			}

			netErr := errors.New("connection reset")
			getErr.Store(&netErr)
			if _, err := rt.RoundTrip(newStreamGET(t, t.Context(), "")); !errors.Is(err, netErr) {
				t.Fatalf("GET transport err = %v, want %v", err, netErr)
			}
			synctest.Wait()
			assertPending(t, resCh, "resume after transport error")

			getErr.Store(nil)
			getStatus.Store(http.StatusOK)
			resp, err := rt.RoundTrip(newStreamGET(t, t.Context(), ""))
			if err != nil {
				t.Fatalf("GET 200: %v", err)
			}
			_ = resp.Body.Close()
			synctest.Wait()

			r := takeResult(t, resCh, "resume after 200")
			if r.err != nil || r.resp.StatusCode != http.StatusAccepted {
				t.Fatalf("resume result = (%v, %v), want 202", r.resp, r.err)
			}
		})
	})

	t.Run("a refused stream fails the request", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var sessionStatus atomic.Int32
			base := &spyRoundTripper{fn: func(req *http.Request) (*http.Response, error) {
				if req.Method == http.MethodGet {
					status := http.StatusOK
					if req.Header.Get(acphttp.SessionIDHeader) != "" {
						status = int(sessionStatus.Load())
					}
					return &http.Response{StatusCode: status, Header: http.Header{}, Body: http.NoBody, Request: req}, nil
				}
				return &http.Response{StatusCode: http.StatusAccepted, Header: http.Header{}, Body: http.NoBody, Request: req}, nil
			}}
			rt := newACPResumeHTTP(base, rawInit, "conn-1", "s1")
			sendInitPOST(t, rt)

			resp, err := rt.RoundTrip(newStreamGET(t, t.Context(), ""))
			if err != nil {
				t.Fatalf("conn GET: %v", err)
			}
			_ = resp.Body.Close()

			req1, tb1 := newTrackedPOST(t, t.Context(), `{"jsonrpc":"2.0","id":3,"method":"session/set_config_option","params":{"sessionId":"s1"}}`)
			resCh := startRoundTrip(rt, req1)
			synctest.Wait()
			assertPending(t, resCh, "session POST before session GET")

			sessionStatus.Store(http.StatusNotFound)
			resp, err = rt.RoundTrip(newStreamGET(t, t.Context(), "s1"))
			if err != nil {
				t.Fatalf("session GET 404: %v", err)
			}
			_ = resp.Body.Close()
			synctest.Wait()

			r := takeResult(t, resCh, "session POST after 404")
			if r.err == nil {
				t.Fatal("session POST succeeded after 404, want error")
			}
			if !tb1.closed.Load() {
				t.Fatal("failed session POST body was not closed")
			}
			if base.posts.Load() != 0 {
				t.Fatalf("base POST count = %d, want 0", base.posts.Load())
			}

			// A subsequent POST for the same refused session fails immediately.
			req2, tb2 := newTrackedPOST(t, t.Context(), `{"jsonrpc":"2.0","id":4,"method":"session/set_config_option","params":{"sessionId":"s1"}}`)
			if _, err := rt.RoundTrip(req2); err == nil {
				t.Fatal("subsequent session POST succeeded after 404, want error")
			}
			if !tb2.closed.Load() {
				t.Fatal("subsequent failed session POST body was not closed")
			}
			if base.posts.Load() != 0 {
				t.Fatalf("base POST count = %d, want 0", base.posts.Load())
			}

			// Also verify 401 on the connection stream fails waiting and subsequent POSTs.
			base401 := &spyRoundTripper{fn: func(req *http.Request) (*http.Response, error) {
				if req.Method == http.MethodGet {
					return &http.Response{StatusCode: http.StatusUnauthorized, Header: http.Header{}, Body: http.NoBody, Request: req}, nil
				}
				return &http.Response{StatusCode: http.StatusAccepted, Header: http.Header{}, Body: http.NoBody, Request: req}, nil
			}}
			rt401 := newACPResumeHTTP(base401, rawInit, "conn-1", "s1")
			sendInitPOST(t, rt401)

			req3, tb3 := newTrackedPOST(t, t.Context(), `{"jsonrpc":"2.0","id":5,"method":"session/resume","params":{"sessionId":"s1"}}`)
			resCh3 := startRoundTrip(rt401, req3)
			synctest.Wait()
			assertPending(t, resCh3, "resume POST before 401")

			resp, err = rt401.RoundTrip(newStreamGET(t, t.Context(), ""))
			if err != nil {
				t.Fatalf("conn GET 401: %v", err)
			}
			_ = resp.Body.Close()
			synctest.Wait()

			r3 := takeResult(t, resCh3, "resume POST after 401")
			if r3.err == nil {
				t.Fatal("resume POST succeeded after 401, want error")
			}
			if !tb3.closed.Load() {
				t.Fatal("resume POST body not closed after 401")
			}
			if base401.posts.Load() != 0 {
				t.Fatalf("base401 POST count = %d, want 0", base401.posts.Load())
			}
		})
	})

	t.Run("the wait is bounded", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			base := &spyRoundTripper{}
			rt := newACPResumeHTTP(base, rawInit, "conn-1", "s1")
			sendInitPOST(t, rt)

			req, tb := newTrackedPOST(t, t.Context(), `{"jsonrpc":"2.0","id":2,"method":"session/resume","params":{"sessionId":"s1"}}`)
			resCh := startRoundTrip(rt, req)
			synctest.Wait()
			assertPending(t, resCh, "resume before timeout")

			time.Sleep(acpStreamTakeoverWait - time.Nanosecond)
			synctest.Wait()
			assertPending(t, resCh, "resume just before timeout")

			time.Sleep(time.Nanosecond)
			synctest.Wait()
			r := takeResult(t, resCh, "resume at timeout")
			if r.err == nil {
				t.Fatal("timed-out POST succeeded, want error")
			}
			if !tb.closed.Load() {
				t.Fatal("timed-out POST body was not closed")
			}
			if base.posts.Load() != 0 {
				t.Fatalf("base POST count = %d, want 0", base.posts.Load())
			}
		})
	})

	t.Run("a cancelled request leaves", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			base := &spyRoundTripper{}
			rt := newACPResumeHTTP(base, rawInit, "conn-1", "s1")
			sendInitPOST(t, rt)

			ctx, cancel := context.WithCancel(t.Context())
			req, tb := newTrackedPOST(t, ctx, `{"jsonrpc":"2.0","id":2,"method":"session/resume","params":{"sessionId":"s1"}}`)
			resCh := startRoundTrip(rt, req)
			synctest.Wait()
			assertPending(t, resCh, "resume before cancel")

			cancel()
			synctest.Wait()
			r := takeResult(t, resCh, "resume after cancel")
			if !errors.Is(r.err, context.Canceled) {
				t.Fatalf("err = %v, want context.Canceled", r.err)
			}
			if !tb.closed.Load() {
				t.Fatal("cancelled POST body was not closed")
			}
			if base.posts.Load() != 0 {
				t.Fatalf("base POST count = %d, want 0", base.posts.Load())
			}
		})
	})

	t.Run("only requests wait, each for its stream", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			base := &spyRoundTripper{fn: func(req *http.Request) (*http.Response, error) {
				status := http.StatusAccepted
				if req.Method == http.MethodGet {
					status = http.StatusOK
				}
				return &http.Response{StatusCode: status, Header: http.Header{}, Body: http.NoBody, Request: req}, nil
			}}
			rt := newACPResumeHTTP(base, rawInit, "conn-1", "s1")
			sendInitPOST(t, rt)

			// Notification (no id) and response (no method) pass even before any stream opens.
			notif, _ := newTrackedPOST(t, t.Context(), `{"jsonrpc":"2.0","method":"session/cancel","params":{"sessionId":"s1"}}`)
			if resp, err := rt.RoundTrip(notif); err != nil || resp.StatusCode != http.StatusAccepted {
				t.Fatalf("notification = (%v, %v), want 202", resp, err)
			}
			reply, _ := newTrackedPOST(t, t.Context(), `{"jsonrpc":"2.0","id":7,"result":{}}`)
			if resp, err := rt.RoundTrip(reply); err != nil || resp.StatusCode != http.StatusAccepted {
				t.Fatalf("response = (%v, %v), want 202", resp, err)
			}

			// Start requests targeting session s1 vs connection stream.
			reqCfg, _ := newTrackedPOST(t, t.Context(), `{"jsonrpc":"2.0","id":10,"method":"session/set_config_option","params":{"sessionId":"s1"}}`)
			reqDelS1, _ := newTrackedPOST(t, t.Context(), `{"jsonrpc":"2.0","id":11,"method":"session/delete","params":{"sessionId":"s1"}}`)
			reqFork, _ := newTrackedPOST(t, t.Context(), `{"jsonrpc":"2.0","id":12,"method":"session/fork","params":{"sessionId":"s1"}}`)
			reqResume, _ := newTrackedPOST(t, t.Context(), `{"jsonrpc":"2.0","id":13,"method":"session/resume","params":{"sessionId":"s1"}}`)
			reqDelOther, _ := newTrackedPOST(t, t.Context(), `{"jsonrpc":"2.0","id":14,"method":"session/delete","params":{"sessionId":"other"}}`)

			chCfg := startRoundTrip(rt, reqCfg)
			chDelS1 := startRoundTrip(rt, reqDelS1)
			chFork := startRoundTrip(rt, reqFork)
			chResume := startRoundTrip(rt, reqResume)
			chDelOther := startRoundTrip(rt, reqDelOther)
			synctest.Wait()

			assertPending(t, chCfg, "set_config_option before any GET")
			assertPending(t, chDelS1, "delete(s1) before any GET")
			assertPending(t, chFork, "fork(s1) before any GET")
			assertPending(t, chResume, "resume(s1) before any GET")
			assertPending(t, chDelOther, "delete(other) before any GET")

			// Connection stream takeover releases resume and delete("other"), but not s1 requests.
			resp, err := rt.RoundTrip(newStreamGET(t, t.Context(), ""))
			if err != nil {
				t.Fatalf("conn GET: %v", err)
			}
			_ = resp.Body.Close()
			synctest.Wait()

			if r := takeResult(t, chResume, "resume after conn GET"); r.err != nil {
				t.Fatalf("resume failed: %v", r.err)
			}
			if r := takeResult(t, chDelOther, "delete(other) after conn GET"); r.err != nil {
				t.Fatalf("delete(other) failed: %v", r.err)
			}
			assertPending(t, chCfg, "set_config_option before s1 GET")
			assertPending(t, chDelS1, "delete(s1) before s1 GET")
			assertPending(t, chFork, "fork(s1) before s1 GET")

			// Session stream takeover releases set_config_option, headerless delete(s1), and fork(s1).
			resp, err = rt.RoundTrip(newStreamGET(t, t.Context(), "s1"))
			if err != nil {
				t.Fatalf("s1 GET: %v", err)
			}
			_ = resp.Body.Close()
			synctest.Wait()

			if r := takeResult(t, chCfg, "set_config_option after s1 GET"); r.err != nil {
				t.Fatalf("set_config_option failed: %v", r.err)
			}
			if r := takeResult(t, chDelS1, "delete(s1) after s1 GET"); r.err != nil {
				t.Fatalf("delete(s1) failed: %v", r.err)
			}
			if r := takeResult(t, chFork, "fork(s1) after s1 GET"); r.err != nil {
				t.Fatalf("fork(s1) failed: %v", r.err)
			}
		})
	})

	t.Run("settled streams pass unparsed", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			base := &spyRoundTripper{fn: func(req *http.Request) (*http.Response, error) {
				status := http.StatusAccepted
				if req.Method == http.MethodGet {
					status = http.StatusOK
				}
				return &http.Response{StatusCode: status, Header: http.Header{}, Body: http.NoBody, Request: req}, nil
			}}
			rt := newACPResumeHTTP(base, rawInit, "conn-1", "s1")
			sendInitPOST(t, rt)

			// While unsettled, a POST with GetBody == nil fails and closes its body.
			req1, tb1 := newTrackedPOST(t, t.Context(), `{"jsonrpc":"2.0","id":2,"method":"session/resume","params":{"sessionId":"s1"}}`)
			req1.GetBody = nil
			if _, err := rt.RoundTrip(req1); err == nil {
				t.Fatal("unsettled POST with nil GetBody succeeded, want error")
			}
			if !tb1.closed.Load() {
				t.Fatal("unsettled POST with nil GetBody did not close body")
			}
			if base.posts.Load() != 0 {
				t.Fatalf("base POST count = %d, want 0", base.posts.Load())
			}

			// Open both streams so pending drops to 0.
			for _, stream := range []string{"", "s1"} {
				resp, err := rt.RoundTrip(newStreamGET(t, t.Context(), stream))
				if err != nil {
					t.Fatalf("GET %q: %v", stream, err)
				}
				_ = resp.Body.Close()
			}

			// Now settled: GetBody == nil passes directly to base without parsing.
			req2, _ := newTrackedPOST(t, t.Context(), `not-even-json`)
			req2.GetBody = nil
			resp, err := rt.RoundTrip(req2)
			if err != nil || resp.StatusCode != http.StatusAccepted {
				t.Fatalf("settled POST with nil GetBody = (%v, %v), want 202", resp, err)
			}
			if base.posts.Load() != 1 {
				t.Fatalf("base POST count = %d, want 1", base.posts.Load())
			}
		})
	})

	t.Run("idle connections close through it", func(t *testing.T) {
		base := &spyRoundTripper{}
		rt := newACPResumeHTTP(base, rawInit, "conn-1", "s1")
		rt.CloseIdleConnections()
		if base.closedIdle.Load() != 1 {
			t.Fatalf("CloseIdleConnections count = %d, want 1", base.closedIdle.Load())
		}
	})
}

// TestACPReplyStreamMatchesServer verifies acpReplyStream against the real
// acphttp.Server routing implementation.
func TestACPReplyStreamMatchesServer(t *testing.T) {
	srv := acphttp.NewServer(func(ctx context.Context, tr acpgo.Transport) error {
		for {
			msg, err := tr.ReadMessage(ctx)
			if err != nil {
				return err
			}
			var req struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
			}
			if err := json.Unmarshal(msg, &req); err != nil || len(req.ID) == 0 {
				continue
			}
			result := json.RawMessage(`{}`)
			switch req.Method {
			case "initialize":
				result = json.RawMessage(`{"protocolVersion":2}`)
			case "session/new":
				result = json.RawMessage(`{"sessionId":"s1"}`)
			case "session/fork":
				result = json.RawMessage(`{"sessionId":"s2"}`)
			}
			reply, err := json.Marshal(struct {
				JSONRPC string          `json:"jsonrpc"`
				ID      json.RawMessage `json:"id"`
				Result  json.RawMessage `json:"result"`
			}{"2.0", req.ID, result})
			if err != nil {
				return err
			}
			if err := tr.WriteMessage(ctx, jsontext.Value(reply)); err != nil {
				return err
			}
		}
	})
	h := httptest.NewServer(srv)
	defer h.Close()
	defer srv.Close()

	client := h.Client()

	post := func(connID, sessionHeader, body string, wantStatus int) *http.Response {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, h.URL, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		if connID != "" {
			req.Header.Set(acphttp.ConnectionIDHeader, connID)
		}
		if sessionHeader != "" {
			req.Header.Set(acphttp.SessionIDHeader, sessionHeader)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("POST %s: %v", body, err)
		}
		if resp.StatusCode != wantStatus {
			raw, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			t.Fatalf("POST %s: status %d, want %d: %s", body, resp.StatusCode, wantStatus, raw)
		}
		return resp
	}

	initResp := post("", "", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`, http.StatusOK)
	connID := initResp.Header.Get(acphttp.ConnectionIDHeader)
	_ = initResp.Body.Close()
	if connID == "" {
		t.Fatal("missing connection id header from initialize")
	}

	type sseReply struct {
		stream string
		id     string
	}
	replies := make(chan sseReply, 16)
	streamCtx, cancelStreams := context.WithCancel(t.Context())
	t.Cleanup(cancelStreams)

	openSSE := func(stream string) {
		t.Helper()
		req, err := http.NewRequestWithContext(streamCtx, http.MethodGet, h.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Accept", "text/event-stream")
		req.Header.Set(acphttp.ConnectionIDHeader, connID)
		if stream != "" {
			req.Header.Set(acphttp.SessionIDHeader, stream)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("GET stream %q: %v", stream, err)
		}
		if resp.StatusCode != http.StatusOK {
			raw, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			t.Fatalf("GET stream %q: status %d: %s", stream, resp.StatusCode, raw)
		}
		done := make(chan struct{})
		t.Cleanup(func() {
			cancelStreams()
			_ = resp.Body.Close()
			<-done
		})
		go func() {
			defer close(done)
			sc := bufio.NewScanner(resp.Body)
			for sc.Scan() {
				line := sc.Text()
				if !strings.HasPrefix(line, "data:") {
					continue
				}
				payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
				var env struct {
					ID json.RawMessage `json:"id"`
				}
				if json.Unmarshal([]byte(payload), &env) == nil && len(env.ID) > 0 {
					replies <- sseReply{stream: stream, id: string(env.ID)}
				}
			}
		}()
	}

	waitReply := func(wantID string) sseReply {
		t.Helper()
		select {
		case r := <-replies:
			if r.id != wantID {
				t.Fatalf("reply id = %s, want %s", r.id, wantID)
			}
			return r
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for reply id %s", wantID)
			return sseReply{}
		}
	}

	openSSE("")
	resp := post(connID, "", `{"jsonrpc":"2.0","id":2,"method":"session/new","params":{}}`, http.StatusAccepted)
	_ = resp.Body.Close()
	if r := waitReply("2"); r.stream != "" {
		t.Fatalf("session/new reply arrived on %q, want connection stream", r.stream)
	}
	openSSE("s1")

	gate := newACPResumeHTTP(&spyRoundTripper{}, json.RawMessage(`{}`), connID, "s1")

	cases := []struct {
		name       string
		id         string
		header     string
		body       string
		wantPred   string
		wantActual string
	}{
		{
			name:       "session/set_config_option",
			id:         "10",
			header:     "s1",
			body:       `{"jsonrpc":"2.0","id":10,"method":"session/set_config_option","params":{"sessionId":"s1"}}`,
			wantPred:   "s1",
			wantActual: "s1",
		},
		{
			name:       "session/delete without header",
			id:         "11",
			body:       `{"jsonrpc":"2.0","id":11,"method":"session/delete","params":{"sessionId":"s1"}}`,
			wantPred:   "s1",
			wantActual: "s1",
		},
		{
			name:       "session/resume",
			id:         "12",
			body:       `{"jsonrpc":"2.0","id":12,"method":"session/resume","params":{"sessionId":"s1"}}`,
			wantPred:   "",
			wantActual: "",
		},
		{
			name:       "session/list",
			id:         "13",
			body:       `{"jsonrpc":"2.0","id":13,"method":"session/list","params":{}}`,
			wantPred:   "",
			wantActual: "",
		},
		{
			// Unknown session is not in gate.streams, so awaitReplyStream falls
			// back to gate.streams[""], matching acphttp.Server's fallback to
			// the connection stream.
			name:       "session/delete unknown",
			id:         "14",
			body:       `{"jsonrpc":"2.0","id":14,"method":"session/delete","params":{"sessionId":"unknown"}}`,
			wantPred:   "unknown",
			wantActual: "",
		},
		{
			// session/fork carries sessionId:"s1" in params, so acpReplyStream
			// predicts "s1", while acphttp.Server routes the reply to "" because
			// the response carries the newly created result.sessionId. Waiting
			// on "s1" is a safe conservative superset because the SDK only opens
			// the session stream after reading from the connection stream "", so
			// "" is guaranteed to be taken over before "s1" is.
			name:       "session/fork",
			id:         "15",
			body:       `{"jsonrpc":"2.0","id":15,"method":"session/fork","params":{"sessionId":"s1"}}`,
			wantPred:   "s1",
			wantActual: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pred, ok := acpReplyStream([]byte(tc.body))
			if !ok {
				t.Fatalf("acpReplyStream(%s) returned ok=false", tc.body)
			}
			if pred != tc.wantPred {
				t.Fatalf("acpReplyStream = %q, want %q", pred, tc.wantPred)
			}
			if tc.wantPred == "unknown" && gate.streams[pred] != nil {
				t.Fatalf("expected unknown session %q to fall back to connection stream", pred)
			}
			postResp := post(connID, tc.header, tc.body, http.StatusAccepted)
			_ = postResp.Body.Close()
			got := waitReply(tc.id)
			if got.stream != tc.wantActual {
				t.Fatalf("server delivered reply on stream %q, want %q", got.stream, tc.wantActual)
			}
		})
	}
}
