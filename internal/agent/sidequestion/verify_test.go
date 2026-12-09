package sidequestion_test

import (
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/agent/claude"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/agent/sidequestion"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestMaskVerifiedComposerEchoLower(t *testing.T) {
	rule := strings.Repeat("─", 48)

	t.Run("masks single-line NBSP echo without touching footer", func(t *testing.T) {
		cmd := "/btw what does Ctrl+E to explain do?"
		screen := "✻ Pondering… (5s · esc to interrupt)\n" +
			rule + "\n" +
			"❯\u00a0" + cmd + "\n" +
			rule + "\n" +
			"  ? for shortcuts\n"
		masked := sidequestion.MaskVerifiedComposerEchoLower(screen, cmd)
		if strings.Contains(masked, "ctrl+e to explain") {
			t.Fatalf("failed to mask NBSP composer echo:\n%s", masked)
		}

		withFooter := screen + "  Ctrl+E to explain\n"
		maskedFooter := sidequestion.MaskVerifiedComposerEchoLower(withFooter, cmd)
		if !strings.Contains(maskedFooter, "ctrl+e to explain") {
			t.Fatalf("over-masked real footer cue:\n%s", maskedFooter)
		}
	})

	t.Run("masks wrapped NBSP echo and fails closed across border", func(t *testing.T) {
		cmd := "/btw what does Ctrl+E to explain do?"
		wrapped := "✻ Pondering…\n" + rule + "\n❯\u00a0/btw what does\n\u00a0\u00a0Ctrl+E to explain do?\n" + rule + "\n  ? for shortcuts"
		if got := sidequestion.MaskVerifiedComposerEchoLower(wrapped, cmd); strings.Contains(got, "ctrl+e to explain") {
			t.Fatalf("failed to mask wrapped NBSP echo:\n%s", got)
		}

		acrossBorder := "✻ Pondering…\n" + rule + "\n❯\u00a0/btw what does\n" + rule + "\n  Ctrl+E to explain"
		if got := sidequestion.MaskVerifiedComposerEchoLower(acrossBorder, cmd); !strings.Contains(got, "ctrl+e to explain") {
			t.Fatalf("masked partial echo across border:\n%s", got)
		}
	})
}

func TestVerifySubmitSnapshot(t *testing.T) {
	sq := claude.New()
	rule := strings.Repeat("─", 48)
	baseInfo := func() *protocol.SessionInfo {
		return &protocol.SessionInfo{
			Agent:  "claude",
			State:  protocol.StateRunning,
			Status: protocol.AgentWorking,
		}
	}

	t.Run("safe working composer with NBSP echo", func(t *testing.T) {
		cmd := "/btw what does compacting mean?"
		snap := session.ViewportSnapshot{
			Screen: "✻ Pondering… (5s · esc to interrupt)\n" + rule + "\n❯\u00a0" + cmd + "\n" + rule + "\n  ? for shortcuts\n",
			Title:  "⠂ Fix",
			Info:   baseInfo(),
		}
		if err := sidequestion.VerifySubmitSnapshot(snap, sq, cmd); err != nil {
			t.Fatalf("VerifySubmitSnapshot rejected safe snapshot: %v", err)
		}
	})

	t.Run("rejects pending approval, dialog, compacting, and footer cues", func(t *testing.T) {
		cmd := "/btw what is running?"
		okScreen := "✻ Pondering… (5s · esc to interrupt)\n" + rule + "\n❯\u00a0" + cmd + "\n" + rule + "\n  ? for shortcuts\n"

		withApproval := baseInfo()
		withApproval.Approval = &protocol.Approval{Id: "a1"}
		if err := sidequestion.VerifySubmitSnapshot(session.ViewportSnapshot{Screen: okScreen, Info: withApproval}, sq, cmd); err == nil {
			t.Error("expected approval rejection")
		}

		withDialog := baseInfo()
		withDialog.Dialog = &protocol.ScreenDialog{Id: "d1"}
		if err := sidequestion.VerifySubmitSnapshot(session.ViewportSnapshot{Screen: okScreen, Info: withDialog}, sq, cmd); err == nil {
			t.Error("expected dialog rejection")
		}

		compactingScreen := "✻ Compacting conversation…\n" + rule + "\n❯\u00a0" + cmd + "\n" + rule + "\n  ? for shortcuts\n"
		if err := sidequestion.VerifySubmitSnapshot(session.ViewportSnapshot{Screen: compactingScreen, Info: baseInfo()}, sq, cmd); err == nil {
			t.Error("expected external compacting rejection")
		}

		cueScreen := "✻ Pondering… (5s · esc to interrupt)\n" + rule + "\n❯\u00a0" + cmd + "\n" + rule + "\n  Tab to amend\n"
		if err := sidequestion.VerifySubmitSnapshot(session.ViewportSnapshot{Screen: cueScreen, Info: baseInfo()}, sq, cmd); err == nil {
			t.Error("expected dialog footer cue rejection")
		}
	})
}
