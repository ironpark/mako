package gui

import (
	"testing"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/platform"
	"github.com/ironpark/ggui/widget"
)

// What a session's program copies goes on the clipboard from the UI thread,
// not from the goroutine that reads its output.
func TestWhatAProgramCopiesIsWrittenOnTheUIThread(t *testing.T) {
	p := ggui.NewProbe(widget.EmptyBox(), ggui.Sz(100, 100))
	defer p.Close()
	clip := &platform.MemoryClipboard{}
	p.SetClipboard(clip)
	write := clipboardWriter(p.Post)
	done := make(chan struct{})
	go func() {
		defer close(done)
		write("copied by claude")
	}()
	<-done
	if got := clip.Read(); got != "" {
		t.Fatalf("the clipboard holds %q before a frame", got)
	}
	p.Frame()
	if got := clip.Read(); got != "copied by claude" {
		t.Fatalf("the clipboard holds %q", got)
	}
}
