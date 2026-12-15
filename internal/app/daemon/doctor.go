package daemon

import (
	"cmp"
	"context"
	"errors"
	"os"

	"github.com/ironpark/mako/internal/diag"
	"github.com/ironpark/mako/internal/sys/providervault"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

var errDoctorLocalOnly = errors.New("doctor diagnostics are only allowed on the local daemon socket")

func (d *Daemon) collectDoctorOptions(reqClientVer string, reqClientRev uint32, includeSSH, anonymize bool) diag.Options {
	cfg := d.config()
	dir := d.dir
	if dir == "" {
		dir, _ = config.Dir()
	}

	var p2pAddrs []string
	p2pActive := d.p2pPtr.Load() != nil
	if p2pActive {
		p2pAddrs = d.multiaddrs()
		if pid := d.peerID(); pid != "" {
			p2pAddrs = append([]string{pid}, p2pAddrs...)
		}
	}

	// d.nodes() already includes d.selfForCaller(false) as its leading entry.
	nodes := d.nodes()
	connectedPeers := 0
	for _, n := range nodes {
		if n.GetSource() == "self" {
			continue
		}
		if n.GetLink() == protocol.LinkUp {
			connectedPeers++
		}
	}

	secretStore := ""
	secretNote := ""
	var livePlugins []diag.LivePluginSnapshot
	if d.plugins != nil {
		secretStore, secretNote = d.plugins.SecretStore()
		for _, p := range d.plugins.List() {
			livePlugins = append(livePlugins, diag.LivePluginSnapshot{
				ID:          p.GetId(),
				Version:     p.GetVersion(),
				Publisher:   p.GetPublisher(),
				State:       p.GetState(),
				Error:       p.GetError(),
				Permissions: p.GetPermissions(),
			})
		}
	}

	d.decisionsMu.Lock()
	existingVault := d.vault
	d.decisionsMu.Unlock()
	if secretStore == "" && existingVault != nil {
		secretStore, secretNote = existingVault.SecretStore()
	}

	sockAddr := d.Socket()
	live := &diag.LiveDaemonSnapshot{
		PID:            os.Getpid(),
		SocketPath:     sockAddr,
		NodeID:         cfg.NodeID,
		NodeName:       cfg.Name,
		DaemonVersion:  config.Version,
		DaemonRevision: uint32(protocol.Revision),
		P2PActive:      p2pActive,
		P2PListenAddrs: p2pAddrs,
		P2PError:       d.p2pError(),
		ConnectedPeers: connectedPeers,
		Nodes:          nodes,
		CoreBinary:     d.coreBinary,
		CoreBuildHash:  d.coreBuildHash,
		SecretStore:    secretStore,
		SecretNote:     secretNote,
		Plugins:        livePlugins,
	}

	return diag.Options{
		MakoDir:        dir,
		SocketAddr:     sockAddr,
		Config:         cfg.Clone(),
		ClientVersion:  cmp.Or(reqClientVer, config.Version),
		ClientRevision: cmp.Or(reqClientRev, uint32(protocol.Revision)),
		IncludeSSH:     includeSSH,
		Anonymize:      anonymize,
		Live:           live,
		ExtraSecrets:   d.collectKnownSecrets(existingVault),
	}
}

// collectKnownSecrets gathers in-memory session secrets, cached secretref
// values, and already-unlocked in-memory vault values without ever touching a
// cold OS keychain or triggering macOS Keychain unlock prompts.
func (d *Daemon) collectKnownSecrets(vault *providervault.Vault) []string {
	var out []string

	// 1. Active out-of-band session secrets in memory.
	d.secrets.mu.Lock()
	for _, held := range d.secrets.byID {
		if len(held.value) > 0 {
			out = append(out, string(held.value))
		}
	}
	d.secrets.mu.Unlock()

	// 2. Cached resolved secretref values in memory.
	out = append(out, d.secretRefs.CachedValues()...)

	// 3. In-memory cached provider vault keys (zero OS keychain reads).
	if vault != nil {
		out = append(out, vault.CachedValues()...)
	}
	return out
}

func (d *Daemon) handleRunDoctor(ctx context.Context, stream *transport.Stream, env *protocol.Envelope, fromPeer bool) error {
	if fromPeer || isExternalFrontEnd(ctx) {
		return errDoctorLocalOnly
	}
	req, err := protocol.Body[*protocol.RunDoctor](env)
	if err != nil {
		req = &protocol.RunDoctor{}
	}
	opts := d.collectDoctorOptions(req.GetClientVersion(), req.GetClientRevision(), req.GetIncludeSsh(), req.GetAnonymize())
	rep, err := diag.Run(ctx, opts)
	if err != nil {
		return err
	}
	return stream.Send(protocol.TypeDoctorReport, env.GetId(), rep)
}

func (d *Daemon) handleExportDiagnosticBundle(ctx context.Context, stream *transport.Stream, env *protocol.Envelope, fromPeer bool) error {
	if fromPeer || isExternalFrontEnd(ctx) {
		return errDoctorLocalOnly
	}
	req, err := protocol.Body[*protocol.ExportDiagnosticBundle](env)
	if err != nil {
		req = &protocol.ExportDiagnosticBundle{}
	}
	opts := d.collectDoctorOptions(req.GetClientVersion(), req.GetClientRevision(), req.GetIncludeSsh(), req.GetAnonymize())
	if req.GetReturnBytes() {
		res, err := diag.BuildBundle(ctx, opts)
		if err != nil {
			return err
		}
		return stream.Send(protocol.TypeDiagnosticBundleResult, env.GetId(), &protocol.DiagnosticBundleResult{
			SizeBytes: int64(len(res.Archive)),
			Archive:   res.Archive,
			Report:    res.Report,
		})
	}
	savedPath, res, err := diag.ExportToDefaultDir(ctx, opts)
	if err != nil {
		return err
	}
	return stream.Send(protocol.TypeDiagnosticBundleResult, env.GetId(), &protocol.DiagnosticBundleResult{
		Path:      savedPath,
		SizeBytes: int64(len(res.Archive)),
		Report:    res.Report,
	})
}
