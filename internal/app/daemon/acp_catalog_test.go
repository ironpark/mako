package daemon

import (
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/acp"
	"github.com/ironpark/mako/internal/agent/agentspec"
)

func TestACPCatalogNoWriteAfterCloseAndWait(t *testing.T) {
	d, _ := newACPTestDaemon(t, nil)
	launch := agentspec.Launch{
		Launch:   agent.Launch{Command: []string{"fake-acp"}},
		Protocol: agentspec.ProtocolACP,
		ACP:      &agentspec.ACPSettings{Version: agentspec.ACPVersion2},
	}
	models := []agent.ModelInfo{{ID: "model-alpha", Name: "Model Alpha"}}
	catalogPath := acp.CatalogPath(d.dir)

	stop := make(chan struct{})
	var recorders sync.WaitGroup
	stopRecorders := sync.OnceFunc(func() {
		close(stop)
		recorders.Wait()
	})
	t.Cleanup(stopRecorders)

	for i := range 8 {
		name := fmt.Sprintf("agent-%d", i)
		recorders.Add(1)
		go func() {
			defer recorders.Done()
			ticker := time.NewTicker(time.Millisecond)
			defer ticker.Stop()
			for {
				d.recordACPModelCatalog(name, launch, models)
				select {
				case <-stop:
					return
				case <-ticker.C:
				}
			}
		}()
	}

	waitForWithin(t, 5*time.Second, "acp catalog file written before closeAndWait", func() bool {
		_, err := os.Stat(catalogPath)
		return err == nil
	})

	d.acpCatalog.closeAndWait()

	if err := os.Remove(catalogPath); err != nil {
		t.Fatalf("remove catalog after closeAndWait: %v", err)
	}
	d.recordACPModelCatalog("late", launch, models)
	stopRecorders()

	if _, err := os.Stat(catalogPath); !os.IsNotExist(err) {
		t.Fatalf("catalog path after closeAndWait: err = %v, want not exist", err)
	}
}

func TestACPCatalogRestartedDaemonClosesOnCleanup(t *testing.T) {
	d, _ := newACPTestDaemon(t, nil)
	launch := agentspec.Launch{
		Launch:   agent.Launch{Command: []string{"fake-acp"}},
		Protocol: agentspec.ProtocolACP,
		ACP:      &agentspec.ACPSettings{Version: agentspec.ACPVersion2},
	}
	models := []agent.ModelInfo{{ID: "model-alpha", Name: "Model Alpha"}}
	catalogPath := acp.CatalogPath(d.dir)

	var next *Daemon
	t.Run("restarted", func(t *testing.T) {
		next = restartACPTestDaemon(t, d)
		next.recordACPModelCatalog("agent-restarted", launch, models)
	})

	if _, err := os.Stat(catalogPath); err != nil {
		t.Fatalf("expected catalog written before restarted daemon cleanup returned: %v", err)
	}
	if err := os.Remove(catalogPath); err != nil {
		t.Fatalf("remove catalog: %v", err)
	}
	next.recordACPModelCatalog("late", launch, models)
	if _, err := os.Stat(catalogPath); !os.IsNotExist(err) {
		t.Fatalf("catalog path after restarted daemon cleanup: err = %v, want not exist", err)
	}
}
