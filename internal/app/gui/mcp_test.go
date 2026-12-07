package gui

import (
	"encoding/json"
	"testing"

	"github.com/ironpark/mako/internal/dev/mcp"
	"github.com/ironpark/mako/internal/wire/config"
)

func TestMCPServerPreservesAllowExtensionExec(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("MAKO_HOME", t.TempDir())

	initCfg := config.Default()
	initCfg.ContextServers = map[string]mcp.Server{
		"exec-only": {AllowExtensionExec: true},
	}
	m := newModel(onDisk(t, initCfg), "")

	// 1. Disabling and re-enabling an exec-only server must NOT delete the entry or drop allow_extension_exec.
	m.setMCPServerEnabled("exec-only", false)
	loaded, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	srv, ok := loaded.ContextServers["exec-only"]
	if !ok || srv.On() || !srv.AllowExtensionExec {
		t.Fatalf("after disable: ok=%v srv=%+v, want disabled with AllowExtensionExec=true", ok, srv)
	}

	m.setMCPServerEnabled("exec-only", true)
	loaded, err = config.Load()
	if err != nil {
		t.Fatal(err)
	}
	srv, ok = loaded.ContextServers["exec-only"]
	if !ok || !srv.On() || !srv.AllowExtensionExec {
		t.Fatalf("after re-enable: ok=%v srv=%+v, want enabled with AllowExtensionExec=true", ok, srv)
	}

	// 2. Saving empty settings on an exec-only server must NOT delete the entry or drop allow_extension_exec.
	_ = m.mcpText("exec-only")
	m.saveMCPServerSettings("exec-only", json.RawMessage(`{"k":"v"}`))
	m.saveMCPServerSettings("exec-only", nil)
	loaded, err = config.Load()
	if err != nil {
		t.Fatal(err)
	}
	srv, ok = loaded.ContextServers["exec-only"]
	if !ok || !srv.AllowExtensionExec {
		t.Fatalf("after clearing settings: ok=%v srv=%+v, want entry preserved with AllowExtensionExec=true", ok, srv)
	}

	// 3. saveMCPServer with only AllowExtensionExec=true must also keep the entry.
	m.saveMCPServer("exec-only", mcp.Server{AllowExtensionExec: true})
	loaded, err = config.Load()
	if err != nil {
		t.Fatal(err)
	}
	srv, ok = loaded.ContextServers["exec-only"]
	if !ok || !srv.AllowExtensionExec {
		t.Fatalf("after saveMCPServer: ok=%v srv=%+v, want entry preserved with AllowExtensionExec=true", ok, srv)
	}

	// 4. Plain server without AllowExtensionExec is still cleaned up when reset to defaults.
	m.setMCPServerEnabled("plain", false)
	m.setMCPServerEnabled("plain", true)
	loaded, err = config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if _, exists := loaded.ContextServers["plain"]; exists {
		t.Fatalf("default plain server was not cleaned up: %+v", loaded.ContextServers["plain"])
	}
}
