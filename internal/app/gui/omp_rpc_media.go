package gui

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/ompview"
	"github.com/ironpark/mako/internal/wire/protocol"
)

type ompRPCMediaState struct {
	prediction *ompComposerPrediction
	audio      *ggui.StateValue[ompview.MediaAudioStatus]
	capture    *ompComposerCapture
}

func ompMediaImagePath(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp":
		return true
	}
	return false
}

func prepareOMPMediaImages(ctx context.Context, c *client.Client, nodeID string, paths []string, local bool) ([]ompview.MediaImage, error) {
	if len(paths) > ompview.MediaImageMaxCount {
		return nil, errors.New(Tf("You can attach up to %d images.", ompview.MediaImageMaxCount))
	}
	if len(paths) == 0 {
		return nil, nil
	}
	out := make([]ompview.MediaImage, 0, len(paths))
	budget := ompview.MediaImageMaxBytes
	for _, path := range paths {
		if budget == 0 {
			return nil, errors.New(T("Image attachments must fit within 4 MiB in total."))
		}
		var data []byte
		var err error
		if local {
			data, err = readOMPLocalImage(path, budget)
		} else {
			var file *protocol.File
			file, err = c.ReadFile(ctx, &protocol.ReadFile{NodeId: nodeID, Path: path, Raw: true, Max: int64(budget)})
			if err == nil {
				if file.GetTruncated() {
					return nil, errors.New(T("Image attachments must fit within 4 MiB in total."))
				}
				data = file.GetData()
			}
		}
		if err != nil {
			return nil, err
		}
		if len(data) > budget {
			return nil, errors.New(T("Image attachments must fit within 4 MiB in total."))
		}
		budget -= len(data)
		out = append(out, ompview.MediaImage{Name: filepath.Base(path), Data: data})
	}
	return out, nil
}

func readOMPLocalImage(path string, limit int) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New(Tf("%s is not a regular file.", info.Name()))
	}
	if info.Size() > int64(limit) {
		return nil, errors.New(T("Image attachments must fit within 4 MiB in total."))
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, int64(limit)+1))
}

func (m *model) ompMediaSendImages(id string, state *chatState, draft, prompt string, taken takenFiles, out outgoing, info *protocol.SessionInfo) bool {
	if !isOMPRPCSession(info) || !slices.ContainsFunc(taken.paths, ompMediaImagePath) {
		return false
	}
	if signal.Peek(state.ompSteering) {
		state.putBack(taken)
		return true
	}
	if !m.ompRPCControls(id) {
		state.putBack(taken)
		state.host.setSendNote(T("Open a live OMP RPC session on an updated Mako daemon to attach images."))
		return true
	}
	var images, files []string
	for _, path := range out.files {
		if ompMediaImagePath(path) {
			images = append(images, path)
		} else {
			files = append(files, path)
		}
	}
	text := out.message(prompt, files, info.GetProject())
	local, node := m.onThisMachine(info.GetNodeId()), m.remoteID(info.GetNodeId())
	signal.Set(state.ompSteering, true)
	state.host.setSendNote("")
	prev, done := submitAfter(id)
	signal.Async(func() (struct{}, error) {
		defer submitDone(id, done)
		<-prev
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()
		c, err := m.link.client(ctx)
		if err != nil {
			return struct{}{}, err
		}
		data, err := prepareOMPMediaImages(ctx, c, node, images, local)
		if err != nil {
			return struct{}{}, err
		}
		return callOMPAction[struct{}](ctx, c, node, id, "media.prompt", ompview.MediaPrompt{Text: text, Images: data})
	}, func(_ struct{}, err error) {
		signal.Set(state.ompSteering, false)
		if !m.sessions.isCurrentChat(id, state) {
			return
		}
		if err != nil {
			state.putBack(taken)
			state.host.setSendNote(Tf("Could not send the images: %s", nodeErr(err)))
			return
		}
		if signal.Peek(state.draft) == draft && m.hostable(id) &&
			(state.host.host.GetClientId() == hostClient.id || state.host.host.GetText() == draft) {
			m.commitDraft(id, state, "")
		}
		m.finishComposerPrompt(id, state, draft, text)
	})
	return true
}

type ompComposerPrediction struct {
	key    ompview.MediaPredictionQuery
	at     int
	serial uint64
	timer  *time.Timer
	shown  bool
	suffix *ggui.StateValue[string]
}

func (s *ompRPCMediaState) wordPrediction() *ompComposerPrediction {
	if s.prediction == nil {
		s.prediction = &ompComposerPrediction{suffix: ggui.State("")}
	}
	return s.prediction
}

func ompPredictionCaret(input *widget.TextInputWidget) (widget.TextInputState, bool) {
	s := input.EditingState()
	return s, !s.Composing && s.Anchor == s.Caret && s.Caret > 0 &&
		(s.Caret == len(s.Text) || s.Text[s.Caret] == '\n')
}

func (m *model) ompMediaPredict(id string, state *chatState, input *widget.TextInputWidget) {
	if m.post == nil || !signal.Untrack(func() bool { return m.ompRPCControls(id) }) {
		if p := state.media.prediction; p != nil && p.key.Text != "" {
			if p.timer != nil {
				p.timer.Stop()
				p.timer = nil
			}
			p.serial++
			p.key, p.shown = ompview.MediaPredictionQuery{}, false
			signal.Set(p.suffix, "")
		}
		return
	}
	s, eligible := ompPredictionCaret(input)
	p := state.media.wordPrediction()
	var key ompview.MediaPredictionQuery
	if eligible && len(s.Text) <= ompview.MediaDraftMaxBytes && len(m.menuItems(id, state)) == 0 &&
		!strings.HasPrefix(strings.TrimSpace(s.Text), "/") {
		if p.key.Text == s.Text && p.at == s.Caret {
			return
		}
		r, _ := utf8.DecodeLastRuneInString(s.Text[:s.Caret])
		if s.Focused && (unicode.IsLetter(r) || unicode.IsMark(r)) {
			key = ompview.MediaPredictionQuery{Text: s.Text, Cursor: ompview.MediaCursor(s.Text[:s.Caret])}
		}
	}
	if p.key == key {
		return
	}
	if suffix := signal.Peek(p.suffix); p.shown && suffix != "" && s.Text != p.key.Text && s.Caret > p.at &&
		strings.HasPrefix(s.Text, p.key.Text[:p.at]) && s.Text[s.Caret:] == p.key.Text[p.at:] {
		m.ompMediaPredictionFeedback(id, p.key, suffix, false)
	}
	if p.timer != nil {
		p.timer.Stop()
		p.timer = nil
	}
	p.key, p.at, p.shown = key, s.Caret, false
	p.serial++
	signal.Set(p.suffix, "")
	if key.Text == "" {
		return
	}
	info, _ := m.session(id)
	node, serial, post := m.remoteID(info.GetNodeId()), p.serial, m.post
	p.timer = time.AfterFunc(140*time.Millisecond, func() {
		post(func() {
			if p.serial != serial || !m.sessions.isCurrentChat(id, state) {
				return
			}
			p.timer = nil
			fetch(m, 160*time.Second, func(ctx context.Context, c *client.Client) (ompview.MediaPrediction, error) {
				return callOMPAction[ompview.MediaPrediction](ctx, c, node, id, "media.predict", key)
			}, func(result ompview.MediaPrediction, err error) {
				s, ok := ompPredictionCaret(input)
				if err == nil && p.serial == serial && m.sessions.isCurrentChat(id, state) && ok &&
					s.Text == key.Text && s.Caret == p.at && signal.Peek(state.draft) == key.Text &&
					len(result.Suffix) <= 4096 && !strings.ContainsAny(result.Suffix, "\r\n") {
					signal.Set(p.suffix, result.Suffix)
				}
			})
		})
	})
}

func ompMediaPredictionSuffix(state *chatState, input *widget.TextInputWidget) string {
	p := state.media.prediction
	if p == nil || input == nil || signal.Peek(state.draft) != p.key.Text {
		return ""
	}
	s, ok := ompPredictionCaret(input)
	if !ok || s.Text != p.key.Text || s.Caret != p.at {
		return ""
	}
	return signal.Peek(p.suffix)
}

func (m *model) ompMediaPredictionFeedback(id string, key ompview.MediaPredictionQuery, suffix string, accepted bool) {
	in := ompview.MediaPredictionFeedback{MediaPredictionQuery: key, Suggestion: suffix, Accepted: accepted}
	ompAction[struct{}](m, id, "media.feedback", in, func(struct{}, error) {})
}

func (m *model) ompMediaTakePrediction(id string, state *chatState, input *widget.TextInputWidget, insert string) bool {
	suffix := ompMediaPredictionSuffix(state, input)
	if suffix == "" {
		return false
	}
	p := state.media.prediction
	signal.Set(p.suffix, "")
	m.ompMediaPredictionFeedback(id, p.key, suffix, insert != "")
	if insert != "" {
		input.Replace(insert)
	}
	return true
}

type ompComposerCapture struct {
	id, node, kind                         string
	known, startDone, stopWanted, stopping bool
	startErr                               error
}

func (s *ompRPCMediaState) audioStatus() *ggui.StateValue[ompview.MediaAudioStatus] {
	if s.audio == nil {
		s.audio = ggui.State(ompview.MediaAudioStatus{})
	}
	return s.audio
}

func (m *model) ompMediaStartAudio(id string, state *chatState, kind string) {
	info, ok := m.session(id)
	if !ok || !m.ompRPCControls(id) || !m.onThisMachine(info.GetNodeId()) || state.media.capture != nil {
		return
	}
	c := &ompComposerCapture{id: uuid.NewString(), node: m.remoteID(info.GetNodeId()), kind: kind}
	state.media.capture = c
	signal.Set(state.media.audioStatus(), ompview.MediaAudioStatus{Phase: "starting"})
	fetch(m, 55*time.Second, func(ctx context.Context, cli *client.Client) (ompview.MediaAudioStatus, error) {
		return callOMPAction[ompview.MediaAudioStatus](ctx, cli, c.node, id, "media."+kind+"_start", ompview.MediaCapture{ID: c.id})
	}, func(status ompview.MediaAudioStatus, err error) {
		c.startDone, c.startErr = true, err
		if err == nil {
			m.ompMediaApplyAudio(id, state, c, status)
		}
	})
	m.ompMediaWatchAudio(id, state, c)
}

func (m *model) ompMediaWatchAudio(id string, state *chatState, c *ompComposerCapture) {
	post := m.post
	if post == nil {
		return
	}
	time.AfterFunc(300*time.Millisecond, func() {
		post(func() {
			if state.media.capture != c {
				return
			}
			if !m.sessions.isCurrentChat(id, state) || !m.chatOn(id) {
				c.stopWanted = true
				m.ompMediaStopAudio(id, state)
			}
			fetch(m, 3*time.Second, func(ctx context.Context, cli *client.Client) (ompview.MediaAudioStatus, error) {
				return callOMPAction[ompview.MediaAudioStatus](ctx, cli, c.node, id, "media."+c.kind+"_status", ompview.MediaCapture{ID: c.id})
			}, func(status ompview.MediaAudioStatus, err error) {
				if state.media.capture != c {
					return
				}
				switch {
				case err == nil && status.Phase != "":
					m.ompMediaApplyAudio(id, state, c, status)
				case err == nil && c.startDone:
					note := T("The microphone session ended.")
					if c.startErr != nil {
						note = nodeErr(c.startErr)
					}
					m.ompMediaApplyAudio(id, state, c, ompview.MediaAudioStatus{Phase: "ended", Error: note})
				case err != nil && !m.ompRPCControls(id):
					m.ompMediaApplyAudio(id, state, c, ompview.MediaAudioStatus{Phase: "ended", Error: nodeErr(err)})
				case err != nil:
					if c.startDone && !c.known && c.startErr != nil {
						m.ompMediaApplyAudio(id, state, c, ompview.MediaAudioStatus{Phase: "ended", Error: nodeErr(c.startErr)})
					} else {
						s := signal.Peek(state.media.audioStatus())
						s.Error = Tf("Could not check the microphone: %s", nodeErr(err))
						signal.Set(state.media.audioStatus(), s)
					}
				}
				if state.media.capture == c {
					m.ompMediaWatchAudio(id, state, c)
				}
			})
		})
	})
}

func (m *model) ompMediaApplyAudio(id string, state *chatState, c *ompComposerCapture, s ompview.MediaAudioStatus) {
	if state.media.capture != c || s.Phase == "" {
		return
	}
	c.known = true
	if s.Phase == "ended" {
		state.media.capture = nil
		if c.kind == "dictation" && m.sessions.isCurrentChat(id, state) {
			if text := strings.TrimSpace(s.Text); text != "" {
				draft := signal.Peek(state.draft)
				last, _ := utf8.DecodeLastRuneInString(draft)
				if draft != "" && !unicode.IsSpace(last) {
					draft += " "
				}
				m.setComposerDraft(id, draft+text)
			}
		}
	} else if c.stopWanted {
		m.ompMediaStopAudio(id, state)
		if s.Phase != "transcribing" {
			s.Phase = "stopping"
		}
	}
	signal.Set(state.media.audioStatus(), s)
}

func (m *model) ompMediaStopAudio(id string, state *chatState) {
	c := state.media.capture
	if c == nil {
		return
	}
	c.stopWanted = true
	if !c.known || c.stopping {
		return
	}
	c.stopping = true
	fetch(m, 65*time.Second, func(ctx context.Context, cli *client.Client) (ompview.MediaAudioStatus, error) {
		return callOMPAction[ompview.MediaAudioStatus](ctx, cli, c.node, id, "media."+c.kind+"_stop", ompview.MediaCapture{ID: c.id})
	}, func(status ompview.MediaAudioStatus, err error) {
		if state.media.capture != c {
			return
		}
		c.stopping, c.stopWanted = false, false
		if err != nil {
			s := signal.Peek(state.media.audioStatus())
			s.Error = Tf("Could not stop the microphone: %s", nodeErr(err))
			signal.Set(state.media.audioStatus(), s)
			return
		}
		m.ompMediaApplyAudio(id, state, c, status)
	})
}

func ompMediaAudioLabel(phase string) string {
	switch phase {
	case "starting", "connecting":
		return T("Starting microphone…")
	case "recording":
		return T("Recording dictation")
	case "transcribing":
		return T("Transcribing dictation…")
	case "listening":
		return T("Live voice is listening")
	case "working":
		return T("Live voice is working")
	case "speaking":
		return T("Live voice is speaking")
	case "muted":
		return T("Live voice is muted")
	case "stopping":
		return T("Stopping microphone…")
	case "error":
		return T("Live voice error")
	default:
		return T("Microphone is off")
	}
}

func (m *model) ompMediaPanel(id string, open ggui.Binding[bool]) ggui.Widget {
	return ggui.If(open, func() ggui.Widget {
		state := m.chatState(id)
		body := ggui.Reactive(func() ggui.Widget {
			s, _ := sessionIn(m.sessions.list(), id)
			if !m.onThisMachine(s.GetNodeId()) {
				return muted(widget.Text(T("Voice and dictation require a session on this machine.")))
			}
			audio := signal.Get(state.media.audioStatus())
			var items []ggui.Widget
			if c := state.media.capture; c != nil {
				items = append(items, widget.Text(ompMediaAudioLabel(audio.Phase)).Weight(ggui.WeightMedium))
				buttons := []ggui.Widget{ui.Button(T("Stop"), func(ggui.UI) { m.ompMediaStopAudio(id, state) })}
				if c.kind == "live" && audio.Phase != "starting" && audio.Phase != "connecting" && audio.Phase != "stopping" {
					muted := audio.Phase == "muted"
					label := pick(muted, T("Unmute"), T("Mute"))
					buttons = append(buttons, ui.Button(label, func(ggui.UI) {
						ompAction[struct{}](m, id, "media.live_mute", ompview.MediaMute{ID: c.id, Muted: !muted}, func(_ struct{}, err error) {
							if err != nil && state.media.capture == c {
								state.host.setSendNote(nodeErr(err))
							}
						})
					}).Ghost())
				}
				items = append(items, widget.Row(buttons...).Gap(8))
			} else {
				items = append(items, muted(widget.Text(T("Dictation adds text to your draft without sending it. Live voice can talk with you and delegate work to this session."))),
					widget.Row(ui.Button(T("Start dictation"), func(ggui.UI) { m.ompMediaStartAudio(id, state, "dictation") }),
						ui.Button(T("Start live voice"), func(ggui.UI) { m.ompMediaStartAudio(id, state, "live") })).Gap(8))
			}
			if audio.Error != "" {
				items = append(items, widget.Text(audio.Error).Color(skin.DiffRemoved))
			}
			if audio.Text != "" {
				text := audio.Text
				switch audio.Role {
				case "user":
					text = Tf("You: %s", text)
				case "assistant":
					text = Tf("Assistant: %s", text)
				}
				items = append(items, widget.Box(widget.HugY(skin.Scroll(widget.Text(text)))).MaxHeight(180))
			}
			return widget.Column(items...).Gap(10).Stretch()
		})
		return surface.Present(open, ui.Dialog(T("Voice and dictation"), skin.ScrollControls(body)).Width(520))
	})
}

func (m *model) ompMediaComposerStatus(id string) ggui.Widget {
	return ggui.Reactive(func() ggui.Widget {
		state := m.chatState(id)
		if state.media.audio == nil && !m.ompRPCControls(id) {
			return widget.EmptyBox()
		}
		s := signal.Get(state.media.audioStatus())
		if state.media.capture == nil {
			return widget.EmptyBox()
		}
		label := ompMediaAudioLabel(s.Phase)
		if s.Error != "" {
			label = s.Error
		}
		return widget.Row(widget.Flexible(muted(widget.Text(label).Size(12))),
			ui.Button(T("Stop"), func(ggui.UI) { m.ompMediaStopAudio(id, state) }).Ghost()).Gap(8).Align(widget.AlignCenter)
	})
}
