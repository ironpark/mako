package daemon

import (
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/wire/config"
)

func TestPprofServerLifecycleAndLoopbackGuard(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	var p pprofServer
	defer p.close()

	// Non-loopback addresses must be refused.
	p.sync("0.0.0.0:6069", log)
	if p.bound != "" {
		t.Fatalf("expected non-loopback address to be rejected, bound=%q", p.bound)
	}

	// Valid loopback address starts serving /debug/pprof/.
	p.sync("127.0.0.1:0", log)
	if p.bound == "" {
		t.Fatal("expected pprof server to bind 127.0.0.1:0")
	}
	firstAddr := p.bound
	resp, err := http.Get(fmt.Sprintf("http://%s/debug/pprof/", firstAddr))
	if err != nil {
		t.Fatalf("GET /debug/pprof/ failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "heap") {
		t.Fatalf("unexpected pprof response: status=%d len=%d", resp.StatusCode, len(body))
	}

	// Clearing the address stops the listener.
	p.sync("", log)
	if p.bound != "" {
		t.Fatalf("expected pprof to stop on empty addr, bound=%q", p.bound)
	}
	if _, err := http.Get(fmt.Sprintf("http://%s/debug/pprof/", firstAddr)); err == nil {
		t.Fatal("expected stopped pprof server to refuse connections")
	}

	// ValidatePprofAddr checks.
	if _, err := config.ValidatePprofAddr("192.168.1.10:6061"); err == nil {
		t.Fatal("expected non-loopback IP to fail validation")
	}
	if got, err := config.ValidatePprofAddr(" localhost:6061 "); err != nil || got != "localhost:6061" {
		t.Fatalf("ValidatePprofAddr(localhost:6061) = (%q, %v)", got, err)
	}
}
