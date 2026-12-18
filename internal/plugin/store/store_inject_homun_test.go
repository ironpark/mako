//go:build homun_inject

package store_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/sim"
	"github.com/ironpark/mako/internal/plugin"
	"github.com/ironpark/mako/internal/plugin/pack"
	"github.com/ironpark/mako/internal/plugin/registry"
	"github.com/ironpark/mako/internal/plugin/store"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func testPluginFiles(id, version string) map[string][]byte {
	return map[string][]byte{
		"plugin.toml": []byte(`id = "` + id + `"
version = "` + version + `"
publisher = "test"
api = 2
entry = "main.js"
permissions = []

[[contributes.block]]
id = "ui"
title = "Test"
`),
		"main.js": []byte(`export default { activate(m) { m.blocks.register("ui", { state: {}, render: (s, ui) => ui.text("v` + version + `") }) } }`),
	}
}

func TestStoreCrashConsistencyAndPinningHomun(t *testing.T) {
	const dataMount = "/simpluginstoredata"
	const pluginID = "alpha"

	_, keyA, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	_, keyB, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pubA := pack.PublicKey(keyA)
	pubB := pack.PublicKey(keyB)

	buildPkg := func(version string, priv ed25519.PrivateKey) []byte {
		b, _, err := pack.Build(testPluginFiles(pluginID, version), priv)
		if err != nil {
			t.Fatalf("pack.Build %s: %v", version, err)
		}
		return b
	}
	pkg10 := buildPkg("1.0.0", keyA)
	pkg11 := buildPkg("1.1.0", keyA)
	pkg20 := buildPkg("2.0.0", keyA)
	pkgHijack := buildPkg("3.0.0", keyB)

	var srvMu sync.RWMutex
	served := map[string][]byte{
		"/pkg/alpha-1.0.0.makoplugin":  pkg10,
		"/pkg/alpha-1.1.0.makoplugin":  pkg11,
		"/pkg/alpha-2.0.0.makoplugin":  pkg20,
		"/pkg/alpha-hijack.makoplugin": pkgHijack,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		srvMu.RLock()
		body, ok := served[r.URL.Path]
		srvMu.RUnlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(body)
	}))
	defer srv.Close()

	makeVer := func(version, path string, data []byte) *registry.Version {
		sum := sha256.Sum256(data)
		return &registry.Version{
			Version:     version,
			API:         plugin.APIVersion,
			URL:         srv.URL + path,
			SHA256:      hex.EncodeToString(sum[:]),
			Size:        int64(len(data)),
			Permissions: []string{},
		}
	}
	v10 := makeVer("1.0.0", "/pkg/alpha-1.0.0.makoplugin", pkg10)
	v11 := makeVer("1.1.0", "/pkg/alpha-1.1.0.makoplugin", pkg11)
	v20 := makeVer("2.0.0", "/pkg/alpha-2.0.0.makoplugin", pkg20)
	vHijack := makeVer("3.0.0", "/pkg/alpha-hijack.makoplugin", pkgHijack)

	setIndex := func(regName string, pub string, versions ...*registry.Version) {
		idx := &registry.Index{
			Format: registry.Format,
			Name:   regName,
			Plugins: []*registry.Entry{{
				ID:        pluginID,
				Publisher: "test",
				Key:       pub,
				Versions:  versions,
			}},
		}
		b, merr := idx.Marshal(true)
		if merr != nil {
			t.Fatalf("marshal index: %v", merr)
		}
		srvMu.Lock()
		served["/"+regName+"/"+registry.IndexName] = b
		srvMu.Unlock()
	}

	regURL := srv.URL + "/main/" + registry.IndexName
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))

	homun.Check(t, func(t *homun.T) {
		disk := sim.NewDisk(sim.DiskConfig{SectorSize: 64})
		defer sim.MountDisk(dataMount, disk)()
		disk.AttachTrace(t, "plugin-store")

		if err := disk.SyncAll(); err != nil {
			t.Fatalf("SyncAll: %v", err)
		}

		pluginsDir := t.TempDir()
		mgrDataDir := t.TempDir()
		newStore := func() *store.Store {
			cfg := store.Config{
				DataDir:  dataMount,
				Loopback: true,
				Log:      quiet,
				Now:      func() time.Time { return time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC) },
			}
			s := store.New(cfg)
			m := plugin.New(plugin.Config{
				Dir:      pluginsDir,
				DataDir:  mgrDataDir,
				Poll:     time.Hour,
				Log:      quiet,
				Installs: s,
			})
			s.Attach(m)
			s.Reconcile()
			return s
		}

		setIndex("main", pubA, v10)
		s := newStore()
		ctx := context.Background()
		if err := s.AddRegistry(ctx, regURL); err != nil {
			t.Fatalf("AddRegistry: %v", err)
		}

		// Track highest committed version and whether plugin is installed under pubA.
		curVer := ""
		installed := false
		sawCrash := false
		sawHijackRefused := false
		sawUpgrade := false
		sawRemove := false

		checkFolderMatchesPin := func(step int, st *store.Store) {
			in, ok := st.Installed(pluginID)
			dir := filepath.Join(pluginsDir, pluginID)
			_, statErr := os.Lstat(dir)
			folderExists := statErr == nil
			if ok != folderExists {
				t.Fatalf("step %d: pin/folder mismatch after Reconcile: installed=%v (%+v) folderExists=%v", step, ok, in, folderExists)
			}
			if ok {
				if !pack.SameKey(in.Key, pubA) {
					t.Fatalf("step %d: pinned key hijacked! got=%s want=%s", step, in.Key, pubA)
				}
				digest, sig, err := pack.ReadInstalled(dir)
				if err != nil || sig == nil || sig.Contents != digest || sig.Version != in.Version {
					t.Fatalf("step %d: installed folder disagrees with pin %+v: err=%v sig=%+v", step, in, err, sig)
				}
			}
			// No leftover staging or aside directories after Reconcile.
			entries, derr := os.ReadDir(pluginsDir)
			if derr != nil {
				t.Fatalf("step %d: ReadDir pluginsDir: %v", step, derr)
			}
			for _, e := range entries {
				if strings.HasPrefix(e.Name(), ".install-") || strings.Contains(e.Name(), ".old-") || strings.Contains(e.Name(), ".removed-") {
					t.Fatalf("step %d: leftover staging dir after Reconcile: %s", step, e.Name())
				}
			}
		}

		steps := t.Draw("steps", gen.IntRange(4, 10))
		for step := range steps {
			op := t.Draw("op", gen.IntRange(0, 5))
			switch op {
			case 0:
				// Clean install or upgrade (1.0.0 -> 1.1.0 -> 2.0.0) and verify CrashStates durability.
				if !installed {
					setIndex("main", pubA, v10)
					if _, err := s.Install(ctx, protocol.InstallOp, pluginID, ""); err != nil {
						t.Fatalf("step %d: clean Install 1.0.0: %v", step, err)
					}
					installed = true
					curVer = "1.0.0"
				} else if curVer == "1.0.0" {
					setIndex("main", pubA, v10, v11)
					if _, err := s.Install(ctx, protocol.UpdateOp, pluginID, ""); err != nil {
						t.Fatalf("step %d: clean Update 1.1.0: %v", step, err)
					}
					curVer = "1.1.0"
					sawUpgrade = true
				} else if curVer == "1.1.0" {
					setIndex("main", pubA, v10, v11, v20)
					if _, err := s.Install(ctx, protocol.UpdateOp, pluginID, ""); err != nil {
						t.Fatalf("step %d: clean Update 2.0.0: %v", step, err)
					}
					curVer = "2.0.0"
					sawUpgrade = true
				}
				checkFolderMatchesPin(step, s)

				// Every crash projection of DataDir must preserve the settled pin & registry!
				for plan, crashed := range disk.CrashStates(24) {
					const checkMount = "/simpluginstore_check"
					unmount := sim.MountDisk(checkMount, crashed)
					cs := store.New(store.Config{DataDir: checkMount, Loopback: true, Log: quiet})
					cm := plugin.New(plugin.Config{Dir: pluginsDir, DataDir: mgrDataDir, Poll: time.Hour, Log: quiet, Installs: cs})
					cs.Attach(cm)
					cs.Reconcile()
					in, ok := cs.Installed(pluginID)
					unmount()
					if !ok || in.Version != curVer || !pack.SameKey(in.Key, pubA) {
						t.Fatalf("step %d: crash %+v lost durable plugin pin: ok=%v got=%+v wantVer=%s", step, plan, ok, in, curVer)
					}
				}

			case 1, 2:
				// Armed power loss during Install or Update (interrupting DataDir writes).
				after := t.Draw("arm_after", gen.IntRange(0, 12))
				keep := t.Draw("keep", gen.IntRange(0, 6))
				skip := t.Draw("skip", gen.IntRange(0, 3))
				torn := t.Draw("torn", gen.IntRange(0, 128))
				prevVer := curVer
				wasInstalled := installed

				var targetVer, opKind string
				if !installed {
					setIndex("main", pubA, v10)
					targetVer, opKind = "1.0.0", protocol.InstallOp
				} else if curVer == "1.0.0" {
					setIndex("main", pubA, v10, v11)
					targetVer, opKind = "1.1.0", protocol.UpdateOp
				} else {
					setIndex("main", pubA, v10, v11, v20)
					targetVer, opKind = "2.0.0", protocol.UpdateOp
				}

				disk.ArmPowerLoss(after, sim.CrashPlan{Keep: keep, Skip: skip, Torn: torn})
				_, err := s.Install(ctx, opKind, pluginID, "")
				if disk.IsDead() {
					sawCrash = true
					disk.Reboot()
				} else {
					disk.ClearFaults()
				}

				// Reboot store & reconcile: must settle cleanly to either prevVer or targetVer.
				s = newStore()
				checkFolderMatchesPin(step, s)
				in, ok := s.Installed(pluginID)
				if !ok {
					if wasInstalled {
						t.Fatalf("step %d: previously installed plugin %s lost after power loss (err=%v)", step, prevVer, err)
					}
					installed = false
					curVer = ""
				} else {
					if in.Version != prevVer && in.Version != targetVer {
						t.Fatalf("step %d: unexpected version %q after power loss (prev=%q target=%q err=%v)", step, in.Version, prevVer, targetVer, err)
					}
					installed = true
					curVer = in.Version
				}

			case 3:
				// Hijack attempt with key B: MUST ALWAYS be refused when installed under key A!
				if installed {
					setIndex("main", pubB, vHijack)
					_, herr := s.Install(ctx, protocol.UpdateOp, pluginID, "")
					if herr == nil {
						t.Fatalf("step %d: key-B hijack update unexpectedly succeeded!", step)
					}
					var ce *protocol.CodedError
					if !errors.As(herr, &ce) || ce.Code != protocol.CodePinnedKey {
						t.Fatalf("step %d: hijack error = %v, want CodePinnedKey", step, herr)
					}
					sawHijackRefused = true
					checkFolderMatchesPin(step, s)
				}

			case 4:
				// Remove (optionally with armed power loss) + reboot + Reconcile.
				if installed {
					withCrash := t.Draw("remove_crash", gen.Bool())
					if withCrash {
						disk.ArmPowerLoss(t.Draw("rem_after", gen.IntRange(0, 6)), sim.CrashPlan{Keep: t.Draw("rem_keep", gen.IntRange(0, 4))})
					}
					rerr := s.Remove(pluginID)
					if disk.IsDead() {
						sawCrash = true
						disk.Reboot()
						s = newStore()
					} else {
						disk.ClearFaults()
					}
					checkFolderMatchesPin(step, s)
					in, ok := s.Installed(pluginID)
					if ok {
						installed = true
						curVer = in.Version
					} else {
						installed = false
						curVer = ""
						if rerr == nil {
							sawRemove = true
						}
					}
				}

			case 5:
				// Simulate daemon restart & Reconcile without any mutating op.
				s = newStore()
				checkFolderMatchesPin(step, s)
			}
		}

		t.Cover("pluginstore:power_loss", 25, sawCrash)
		t.Cover("pluginstore:hijack_refused", 20, sawHijackRefused)
		t.Cover("pluginstore:upgrade", 20, sawUpgrade)
		t.Cover("pluginstore:remove", 15, sawRemove)
	}, homun.WithWorkers(1), homun.WithChecks(40))
}
