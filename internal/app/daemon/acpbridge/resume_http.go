package acpbridge

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ironpark/acp-go/acphttp"
)

const acpStreamTakeoverWait = 30 * time.Second

// acpResumeHTTP bootstraps the SDK from the retained initialize result and
// gates POST requests during HTTP reattach until the SSE streams carrying
// their replies have been taken over by the restarted daemon.
//
// Stale reader problem: the remote ACP server may still hold an old reader on
// the connection stream or session stream from before makod restarted (for
// example, behind a proxy or across a dropped connection the server did not
// observe). The server answers a stream GET with HTTP 200 only after that GET
// takes over the stream from any old reader, so each POST waits until the GET
// for its reply stream is answered with 200.
//
// Stream ordering: the SDK issues the session stream GET only as a result of
// messages read from the connection stream (such as the session/resume reply),
// so the connection stream is always taken over first. Requests like
// session/fork whose reply actually arrives on the connection stream even
// though their params carry sessionId are therefore safely covered by waiting
// for the session stream.
//
// Limitation: unsolicited agent notifications emitted between the
// session/resume response and session stream takeover can still be sent to the
// old reader and lost, because acphttp has no mechanism to pre-open the
// session stream before resume and ACP v1 has no replay.
//
// Scope: only the connection stream ("") and the single resumed session's
// stream are gated; requests for any other session fall back to the connection
// stream, and once all gated streams are taken over POSTs pass through without
// parsing their bodies.
type acpResumeHTTP struct {
	base    http.RoundTripper
	raw     json.RawMessage
	id      string
	used    atomic.Bool
	streams map[string]*acpStreamTakeover
	pending atomic.Int32
}

type acpStreamTakeover struct {
	once sync.Once
	done chan struct{}
	err  error
}

func newACPResumeHTTP(base http.RoundTripper, raw json.RawMessage, connectionID, session string) *acpResumeHTTP {
	streams := map[string]*acpStreamTakeover{
		"": {done: make(chan struct{})},
	}
	if session != "" {
		streams[session] = &acpStreamTakeover{done: make(chan struct{})}
	}
	rt := &acpResumeHTTP{
		base:    base,
		raw:     raw,
		id:      connectionID,
		streams: streams,
	}
	rt.pending.Store(int32(len(streams)))
	return rt
}

func (rt *acpResumeHTTP) RoundTrip(req *http.Request) (*http.Response, error) {
	switch {
	case req.Method == http.MethodGet:
		resp, err := rt.base.RoundTrip(req)
		if err == nil {
			rt.answered(req.Header.Get(acphttp.SessionIDHeader), resp.StatusCode)
		}
		return resp, err
	case req.Method != http.MethodPost:
		return rt.base.RoundTrip(req)
	case rt.used.CompareAndSwap(false, true):
		return rt.initialize(req)
	}
	if err := rt.awaitReplyStream(req); err != nil {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, err
	}
	return rt.base.RoundTrip(req)
}

func (rt *acpResumeHTTP) answered(stream string, status int) {
	s := rt.streams[stream]
	if s == nil {
		return
	}
	if status == http.StatusOK {
		s.once.Do(func() {
			close(s.done)
			rt.pending.Add(-1)
		})
	} else if acpStreamRefused(status) {
		s.once.Do(func() {
			s.err = fmt.Errorf("ACP stream %q refused: HTTP %d", stream, status)
			close(s.done)
		})
	}
}

func acpStreamRefused(status int) bool {
	switch status {
	case http.StatusRequestTimeout, http.StatusConflict, http.StatusTooManyRequests:
		return false
	}
	return status >= 400 && status < 500
}

func (rt *acpResumeHTTP) awaitReplyStream(req *http.Request) error {
	if rt.pending.Load() == 0 {
		return nil
	}
	if req.GetBody == nil {
		return errors.New("ACP reattach: POST body cannot be read twice")
	}
	body, err := req.GetBody()
	if err != nil {
		return err
	}
	msg, err := io.ReadAll(body)
	_ = body.Close()
	if err != nil {
		return err
	}
	stream, ok := acpReplyStream(msg)
	if !ok {
		return nil
	}
	s := rt.streams[stream]
	if s == nil {
		s = rt.streams[""]
	}
	select {
	case <-s.done:
		return s.err
	default:
	}
	timer := time.NewTimer(acpStreamTakeoverWait)
	defer timer.Stop()
	select {
	case <-s.done:
		return s.err
	case <-req.Context().Done():
		return req.Context().Err()
	case <-timer.C:
		return fmt.Errorf("ACP stream %q not reopened in %s", stream, acpStreamTakeoverWait)
	}
}

func acpReplyStream(msg []byte) (stream string, ok bool) {
	var call struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	if err := json.Unmarshal(msg, &call); err != nil || call.Method == "" || len(call.ID) == 0 {
		return "", false
	}
	if call.Method == "session/load" || call.Method == "session/resume" {
		return "", true
	}
	var params struct {
		SessionID string `json:"sessionId"`
	}
	if len(call.Params) > 0 {
		_ = json.Unmarshal(call.Params, &params)
	}
	return params.SessionID, true
}

func (rt *acpResumeHTTP) initialize(req *http.Request) (*http.Response, error) {
	if req.Body == nil {
		return nil, errors.New("missing initialize during HTTP reattach")
	}
	defer req.Body.Close()
	var call struct {
		Method string
		ID     json.RawMessage
	}
	if err := json.NewDecoder(req.Body).Decode(&call); err != nil {
		return nil, err
	}
	if call.Method != "initialize" {
		return nil, errors.New("missing initialize during HTTP reattach")
	}
	raw, err := json.Marshal(struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Result  json.RawMessage `json:"result"`
	}{"2.0", call.ID, rt.raw})
	if err != nil {
		return nil, err
	}
	header := http.Header{}
	header.Set(acphttp.ConnectionIDHeader, rt.id)
	return &http.Response{StatusCode: http.StatusOK, Header: header, Body: io.NopCloser(bytes.NewReader(raw)), Request: req}, nil
}

func (rt *acpResumeHTTP) CloseIdleConnections() {
	if pool, ok := rt.base.(interface{ CloseIdleConnections() }); ok {
		pool.CloseIdleConnections()
	}
}
