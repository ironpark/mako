package daemon

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"strings"
	"sync"
	"time"

	omprpc "github.com/can1357/oh-my-pi/sdk/go/omp-rpc"
	_ "github.com/kolesa-team/go-webp/v2/webp"

	"github.com/ironpark/mako/internal/wire/ompview"
)

func (b *ompRPCBridge) ompMediaAction(ctx context.Context, op string, input json.RawMessage) (any, error) {
	switch op {
	case "prompt":
		var in ompview.MediaPrompt
		if err := json.Unmarshal(input, &in); err != nil {
			return nil, err
		}
		if len(in.Text) > ompview.MediaDraftMaxBytes || len(in.Images) == 0 {
			return nil, errors.New("an image prompt needs attachments and at most 64 KiB of text")
		}
		images, err := b.ompMediaImages(in.Images)
		if err != nil {
			return nil, err
		}
		if err := b.ompMediaPrompt(ctx, in.Text, images); err != nil {
			return nil, err
		}
		b.session.ClearAuthErrorNow()
		return struct{}{}, nil
	case "predict":
		var in ompview.MediaPredictionQuery
		if err := json.Unmarshal(input, &in); err != nil {
			return nil, err
		}
		if err := validateOMPPrediction(in); err != nil {
			return nil, err
		}
		suffix, err := b.commands.PredictWord(ctx, omprpc.PredictWordCommand{Text: in.Text, Cursor: in.Cursor})
		return ompview.MediaPrediction{Suffix: ompRPCValue(suffix)}, err
	case "feedback":
		var in ompview.MediaPredictionFeedback
		if err := json.Unmarshal(input, &in); err != nil {
			return nil, err
		}
		if err := validateOMPPrediction(in.MediaPredictionQuery); err != nil {
			return nil, err
		}
		if len(in.Suggestion) == 0 || len(in.Suggestion) > 4096 {
			return nil, errors.New("invalid prediction suggestion")
		}
		return struct{}{}, b.commands.PredictWordFeedback(ctx, omprpc.PredictWordFeedbackCommand{
			Text: in.Text, Cursor: in.Cursor, Suggestion: in.Suggestion, Accepted: in.Accepted,
		})
	case "live_start", "live_status", "live_stop", "live_mute", "dictation_start", "dictation_status", "dictation_stop":
		if !ompDesktopLocal(ctx) || !b.d.local(b.session.Info().GetNodeId()) {
			return nil, errors.New("microphone controls require the local Mako desktop and a local session")
		}
		var in ompview.MediaMute
		if err := json.Unmarshal(input, &in); err != nil {
			return nil, err
		}
		if strings.TrimSpace(in.ID) == "" || ompview.MediaCursor(in.ID) > 128 {
			return nil, errors.New("invalid microphone capture ID")
		}
		kind, action, _ := strings.Cut(op, "_")
		switch action {
		case "start":
			return b.ompMediaStart(ctx, in.ID, kind)
		case "stop":
			return b.ompMediaStop(ctx, in.ID, kind)
		case "mute":
			if !b.media.running(in.ID, kind) {
				return nil, errors.New("live voice is no longer active")
			}
			_, err := b.commands.LiveMute(ctx, omprpc.LiveMuteCommand{Muted: &in.Muted})
			return struct{}{}, err
		case "status":
			return b.media.status(in.ID, kind, true), nil
		}
	}
	return nil, fmt.Errorf("unknown OMP media operation %q", op)
}

func validateOMPPrediction(in ompview.MediaPredictionQuery) error {
	if len(in.Text) > ompview.MediaDraftMaxBytes || !ompview.ValidMediaCursor(in.Text, in.Cursor) {
		return errors.New("invalid draft or UTF-16 cursor for word prediction")
	}
	return nil
}

func (b *ompRPCBridge) ompMediaPrompt(ctx context.Context, text string, images []omprpc.ImageContent) error {
	if err := ompRPCPromptAllowed(text); err != nil {
		return err
	}
	if err := b.d.admitOMPRPCPrompt(b); err != nil {
		return err
	}
	_, err := b.commands.Prompt(ctx, omprpc.PromptCommand{
		Message:           text,
		Images:            images,
		StreamingBehavior: omprpc.Ptr(omprpc.StreamingBehaviorFollowUp),
	})
	return err
}

func (b *ompRPCBridge) ompMediaImages(in []ompview.MediaImage) ([]omprpc.ImageContent, error) {
	if len(in) > ompview.MediaImageMaxCount {
		return nil, fmt.Errorf("at most %d images can be attached", ompview.MediaImageMaxCount)
	}
	var out []omprpc.ImageContent
	if len(in) > 0 {
		out = make([]omprpc.ImageContent, 0, len(in))
	}
	budget := ompview.MediaImageMaxBytes
	for _, attachment := range in {
		if len(attachment.Name) > 1024 {
			return nil, errors.New("image attachment name is too long")
		}
		if len(attachment.Data) > budget {
			return nil, errors.New("image attachments must fit within 4 MiB in total")
		}
		budget -= len(attachment.Data)
		cfg, format, err := image.DecodeConfig(bytes.NewReader(attachment.Data))
		var mime string
		switch format {
		case "png", "jpeg", "gif", "webp":
			mime = "image/" + format
		}
		if err != nil || mime == "" || cfg.Width < 1 || cfg.Height < 1 {
			return nil, fmt.Errorf("%q is not a supported PNG, JPEG, GIF or WebP image", attachment.Name)
		}
		if cfg.Width > (32<<20)/cfg.Height {
			return nil, fmt.Errorf("%q exceeds the image pixel limit", attachment.Name)
		}
		out = append(out, omprpc.ImageContent{
			MimeType: mime,
			Data:     base64.StdEncoding.EncodeToString(attachment.Data),
		})
	}
	return out, nil
}

const (
	ompMediaStartTimeout = 45 * time.Second
	ompMediaStopTimeout  = 60 * time.Second
	ompMediaLeaseTime    = 15 * time.Second
	ompMediaReapAttempts = 3
	ompMediaReapBackoff  = 500 * time.Millisecond
)

type ompRPCMediaState struct {
	mu          sync.Mutex
	active      *ompRPCAudioCapture
	recent      []*ompRPCAudioCapture
	leaseTime   time.Duration
	reapBackoff time.Duration
}

func (s *ompRPCMediaState) leaseDurationLocked() time.Duration {
	if s.leaseTime > 0 {
		return s.leaseTime
	}
	return ompMediaLeaseTime
}

func (s *ompRPCMediaState) reapDelay(attempt int) time.Duration {
	s.mu.Lock()
	base := s.reapBackoff
	s.mu.Unlock()
	if base <= 0 {
		base = ompMediaReapBackoff
	}
	return base << attempt
}

type ompRPCAudioCapture struct {
	id, kind   string
	issued     chan struct{}
	ended      chan struct{}
	issuedOnce sync.Once
	stopping   bool
	leaseUntil time.Time
	status     ompview.MediaAudioStatus
}

func (c *ompRPCAudioCapture) signalIssued() {
	c.issuedOnce.Do(func() { close(c.issued) })
}

func (c *ompRPCAudioCapture) finish(text, err string) {
	c.status.Phase, c.status.Text = "ended", text
	if err != "" {
		c.status.Error = err
	}
	close(c.ended)
}

func (s *ompRPCMediaState) status(id, kind string, renewLease bool) ompview.MediaAudioStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.recent {
		if c.id == id && c.kind == kind {
			if renewLease && c.status.Phase != "ended" {
				c.leaseUntil = time.Now().Add(s.leaseDurationLocked())
			}
			return c.status
		}
	}
	return ompview.MediaAudioStatus{}
}

func (s *ompRPCMediaState) running(id, kind string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.active
	return c != nil && c.id == id && c.kind == kind && c.status.Phase != "ended" && !c.stopping
}

func (s *ompRPCMediaState) begin(id, kind string) (*ompRPCAudioCapture, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active != nil && (s.active.status.Phase != "ended" || s.active.stopping) {
		return nil, errors.New("another microphone capture is still active in this session")
	}
	for _, c := range s.recent {
		if c.id == id {
			return nil, errors.New("this microphone capture ID has already been used")
		}
	}
	c := &ompRPCAudioCapture{
		id: id, kind: kind, issued: make(chan struct{}), ended: make(chan struct{}),
		leaseUntil: time.Now().Add(s.leaseDurationLocked()), status: ompview.MediaAudioStatus{Phase: "starting"},
	}
	s.active = c
	const retained = 4
	if len(s.recent) == retained {
		copy(s.recent, s.recent[1:])
		s.recent[retained-1] = c
	} else {
		s.recent = append(s.recent, c)
	}
	return c, nil
}

// The initiating desktop renews this lease as it reads capture status. If it
// disappears, close the microphone instead of leaving it on in the daemon.
func (b *ompRPCBridge) ompMediaWatchLease(c *ompRPCAudioCapture) {
	b.media.mu.Lock()
	ended, wait := c.status.Phase == "ended", max(time.Until(c.leaseUntil), 0)
	b.media.mu.Unlock()
	if ended {
		return
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	for {
		select {
		case <-b.ctx.Done():
			return
		case <-c.ended:
			return
		case <-timer.C:
		}
		b.media.mu.Lock()
		ended, remaining := c.status.Phase == "ended", time.Until(c.leaseUntil)
		b.media.mu.Unlock()
		if ended {
			return
		}
		if remaining <= 0 {
			b.ompMediaReap(c)
			return
		}
		timer.Reset(remaining)
	}
}

func ompMediaEnded(c *ompRPCAudioCapture) bool {
	select {
	case <-c.ended:
		return true
	default:
		return false
	}
}

func ompMediaReapError(kind string, err error) string {
	if err != nil {
		return fmt.Sprintf("microphone %s capture did not stop after lease expiry (%v); closed OMP RPC process", kind, err)
	}
	return fmt.Sprintf("microphone %s capture did not stop after lease expiry; closed OMP RPC process", kind)
}

func (b *ompRPCBridge) ompMediaReap(c *ompRPCAudioCapture) {
	var lastErr error
	for attempt := range ompMediaReapAttempts {
		if ompMediaEnded(c) || b.ctx.Err() != nil {
			return
		}
		_, err := b.ompMediaStop(b.ctx, c.id, c.kind)
		if err != nil {
			lastErr = err
			if b.ctx.Err() != nil {
				return
			}
			b.d.log.Warn("could not stop expired OMP microphone capture",
				"session", b.session.ID(), "kind", c.kind, "attempt", attempt+1, "err", err)
		}
		if ompMediaEnded(c) {
			return
		}
		if attempt+1 < ompMediaReapAttempts {
			timer := time.NewTimer(b.media.reapDelay(attempt))
			select {
			case <-b.ctx.Done():
				timer.Stop()
				return
			case <-c.ended:
				timer.Stop()
				return
			case <-timer.C:
			}
		}
	}
	if b.ctx.Err() != nil {
		return
	}

	b.media.mu.Lock()
	alreadyEnded := c.status.Phase == "ended"
	if !alreadyEnded {
		c.stopping = false
		c.signalIssued()
		c.finish(c.status.Text, ompMediaReapError(c.kind, lastErr))
	}
	b.media.mu.Unlock()
	if alreadyEnded {
		return
	}

	b.d.log.Warn("forcing OMP RPC shutdown to release expired microphone capture",
		"session", b.session.ID(), "kind", c.kind, "attempts", ompMediaReapAttempts, "err", lastErr)
	b.session.PostNotice(
		"Microphone capture force-stopped",
		fmt.Sprintf("OMP %s capture did not stop after %d attempts when its lease expired. Closed the OMP process to release the microphone.", c.kind, ompMediaReapAttempts),
	)
	if err := b.client.Close(); err != nil && !errors.Is(err, omprpc.ErrClosed) {
		b.d.log.Warn("closing OMP RPC client after failed microphone reap", "session", b.session.ID(), "kind", c.kind, "err", err)
	}
}

func (b *ompRPCBridge) ompMediaStart(ctx context.Context, id, kind string) (ompview.MediaAudioStatus, error) {
	s := &b.media
	c, err := s.begin(id, kind)
	if err != nil {
		return ompview.MediaAudioStatus{}, err
	}
	go b.ompMediaWatchLease(c)
	start, cancel := context.WithTimeout(ctx, ompMediaStartTimeout)
	defer cancel()
	method, ready := "dictation_start", "recording"
	var params any = omprpc.DictationStartCommand{CaptureID: id}
	if kind == "live" {
		method, ready, params = "live_start", "listening", omprpc.LiveStartCommand{}
	}
	_, err = b.Call(start, method, params, ompMediaStartTimeout)
	c.signalIssued()
	s.mu.Lock()
	if err == nil {
		if c.status.Phase == "starting" {
			c.status.Phase = ready
		}
		out := c.status
		s.mu.Unlock()
		return out, nil
	}
	if start.Err() == nil {
		if c.status.Phase != "ended" && !c.stopping {
			c.finish("", err.Error())
		}
		s.mu.Unlock()
		return ompview.MediaAudioStatus{}, err
	}
	// Timing out on the host does not cancel the SDK's native microphone request.
	// Keep this capture reserved until a stop or terminal event actually ends it.
	if c.status.Phase != "ended" {
		c.status.Error = "The microphone did not start in time."
	}
	s.mu.Unlock()
	go func() { _, _ = b.ompMediaStop(b.ctx, id, kind) }()
	return ompview.MediaAudioStatus{}, err
}

func (b *ompRPCBridge) ompMediaStop(ctx context.Context, id, kind string) (ompview.MediaAudioStatus, error) {
	s := &b.media
	s.mu.Lock()
	c := s.active
	if c == nil || c.id != id || c.kind != kind || c.status.Phase == "ended" || c.stopping {
		s.mu.Unlock()
		return s.status(id, kind, false), nil
	}
	c.stopping = true
	c.status.Phase = "stopping"
	s.mu.Unlock()

	// A click can race the start goroutine before the SDK has written its frame.
	// Once a native frame arrives (or the start returns), stop follows the start.
	select {
	case <-c.issued:
	case <-c.ended:
		s.mu.Lock()
		c.stopping = false
		status := c.status
		s.mu.Unlock()
		return status, nil
	case <-ctx.Done():
		s.mu.Lock()
		c.stopping = false
		if c.status.Phase != "ended" {
			c.status.Error = ctx.Err().Error()
		}
		status := c.status
		s.mu.Unlock()
		return status, ctx.Err()
	}
	var text string
	var err error
	if kind == "dictation" {
		var data json.RawMessage
		data, err = b.Call(ctx, "dictation_stop", nil, ompMediaStopTimeout)
		if err == nil {
			var result omprpc.DictationStopResult
			err = json.Unmarshal(data, &result)
			text = result.Text
		}
	} else {
		err = b.commands.LiveStop(ctx)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c.stopping = false
	if c.status.Phase != "ended" {
		if err != nil {
			c.status.Error = err.Error()
		} else {
			if kind == "live" {
				text = c.status.Text
			}
			c.finish(text, "")
		}
	}
	return c.status, err
}

func (b *ompRPCBridge) ompMediaEvent(frame omprpc.RpcServerFrame) {
	s := &b.media
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.active
	if c == nil || c.status.Phase == "ended" {
		return
	}
	switch f := frame.Value.(type) {
	case omprpc.LivePhaseEvent:
		if c.kind == "live" {
			c.signalIssued()
			if !c.stopping {
				c.status.Phase = string(f.Phase)
			}
		}
	case omprpc.LiveTranscriptEvent:
		if c.kind == "live" {
			c.status.Role, c.status.Text = string(f.Role), f.Text
		}
	case omprpc.LiveEndEvent:
		if c.kind == "live" {
			c.signalIssued()
			c.finish(c.status.Text, ompRPCValue(f.Error))
		}
	case omprpc.DictationStateEvent:
		if c.kind == "dictation" && c.id == f.CaptureID {
			c.signalIssued()
			if !c.stopping || string(f.State) == "transcribing" {
				c.status.Phase = string(f.State)
			}
		}
	case omprpc.DictationTranscriptEvent:
		if c.kind == "dictation" && c.id == f.CaptureID {
			c.status.Text = f.Text
		}
	case omprpc.DictationEndEvent:
		if c.kind == "dictation" && c.id == f.CaptureID {
			c.signalIssued()
			c.finish(f.Text, ompRPCValue(f.Error))
		}
	}
}
