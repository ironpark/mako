package diag

import (
	"archive/zip"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/ironpark/mako/internal/plugin/manifest"
	"github.com/ironpark/mako/internal/sys/crashdump"
	"github.com/ironpark/mako/internal/sys/makoenv"
	"github.com/ironpark/mako/internal/sys/redact"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

const (
	// DiagnosticsDirName is the folder under MAKO_HOME where GUI 1-click
	// diagnostic bundles are saved by default.
	DiagnosticsDirName = "diagnostics"
	// maxBundleLogTailBytes bounds how much of makod.log and crash.log is packed.
	maxBundleLogTailBytes = 256 << 10
)

// BundleResult holds an in-memory secret-redacted .zip archive and the
// DoctorReport included inside it.
type BundleResult struct {
	Archive []byte
	Report  *protocol.DoctorReport
}

// DoctorReportJSON is the deterministic JSON serialization shape of
// protocol.DoctorReport written by `mako doctor --json` and `doctor.json`.
type DoctorReportJSON struct {
	GeneratedAt    string             `json:"generated_at"`
	GeneratedUnix  int64              `json:"generated_at_unix_ms"`
	DaemonOnline   bool               `json:"daemon_online"`
	NodeID         string             `json:"node_id,omitempty"`
	NodeName       string             `json:"node_name,omitempty"`
	DaemonVersion  string             `json:"daemon_version,omitempty"`
	DaemonRevision uint32             `json:"daemon_revision,omitempty"`
	OS             string             `json:"os"`
	Arch           string             `json:"arch"`
	MakoHome       string             `json:"mako_home"`
	OverallStatus  string             `json:"overall_status"`
	OKCount        uint32             `json:"ok_count"`
	WarnCount      uint32             `json:"warn_count"`
	FailCount      uint32             `json:"fail_count"`
	Checks         []DoctorCheckJSON  `json:"checks"`
	Crashes        []CrashSummaryJSON `json:"crashes"`
}

// DoctorCheckJSON is one health check item in DoctorReportJSON.
type DoctorCheckJSON struct {
	ID      string `json:"id"`
	Group   string `json:"group"`
	Title   string `json:"title"`
	Status  string `json:"status"`
	Summary string `json:"summary"`
	Detail  string `json:"detail,omitempty"`
	Fix     string `json:"fix,omitempty"`
}

// CrashSummaryJSON is one crash entry in DoctorReportJSON.
type CrashSummaryJSON struct {
	ID              string `json:"id"`
	Component       string `json:"component"`
	Version         string `json:"version"`
	PID             int32  `json:"pid"`
	Timestamp       string `json:"timestamp"`
	TimestampUnixMs int64  `json:"timestamp_unix_ms"`
	Summary         string `json:"summary"`
	Preview         string `json:"preview,omitempty"`
}

// MarshalReportJSON serializes rep into formatted, redacted JSON.
func MarshalReportJSON(rep *protocol.DoctorReport, red *redact.Redactor) ([]byte, error) {
	if rep == nil {
		return []byte("{}\n"), nil
	}
	checks := make([]DoctorCheckJSON, 0, len(rep.GetChecks()))
	for _, c := range rep.GetChecks() {
		checks = append(checks, DoctorCheckJSON{
			ID:      c.GetId(),
			Group:   c.GetGroup(),
			Title:   c.GetTitle(),
			Status:  c.GetStatus(),
			Summary: c.GetSummary(),
			Detail:  c.GetDetail(),
			Fix:     c.GetFix(),
		})
	}
	crashes := make([]CrashSummaryJSON, 0, len(rep.GetCrashes()))
	for _, cs := range rep.GetCrashes() {
		ts := ""
		if cs.GetTimestampUnixMs() > 0 {
			ts = time.UnixMilli(cs.GetTimestampUnixMs()).UTC().Format(time.RFC3339)
		}
		crashes = append(crashes, CrashSummaryJSON{
			ID:              cs.GetId(),
			Component:       cs.GetComponent(),
			Version:         cs.GetVersion(),
			PID:             cs.GetPid(),
			Timestamp:       ts,
			TimestampUnixMs: cs.GetTimestampUnixMs(),
			Summary:         cs.GetSummary(),
			Preview:         cs.GetPreview(),
		})
	}
	genAt := ""
	if rep.GetGeneratedAtUnixMs() > 0 {
		genAt = time.UnixMilli(rep.GetGeneratedAtUnixMs()).UTC().Format(time.RFC3339)
	}
	doc := DoctorReportJSON{
		GeneratedAt:    genAt,
		GeneratedUnix:  rep.GetGeneratedAtUnixMs(),
		DaemonOnline:   rep.GetDaemonOnline(),
		NodeID:         rep.GetNodeId(),
		NodeName:       rep.GetNodeName(),
		DaemonVersion:  rep.GetDaemonVersion(),
		DaemonRevision: rep.GetDaemonRevision(),
		OS:             rep.GetOs(),
		Arch:           rep.GetArch(),
		MakoHome:       rep.GetMakoHome(),
		OverallStatus:  rep.GetOverallStatus(),
		OKCount:        rep.GetOkCount(),
		WarnCount:      rep.GetWarnCount(),
		FailCount:      rep.GetFailCount(),
		Checks:         checks,
		Crashes:        crashes,
	}
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, err
	}
	if red == nil {
		red = redact.New()
	}
	return red.RedactJSON(raw), nil
}

// BuildBundle runs health checks and builds an in-memory secret-redacted .zip
// diagnostic archive. Every entry added to the zip passes strictly through
// internal/sys/redact.
func BuildBundle(ctx context.Context, opts Options) (*BundleResult, error) {
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn().UTC()

	makoDir := opts.MakoDir
	if makoDir == "" {
		var err error
		makoDir, err = makoenv.Dir()
		if err != nil {
			return nil, fmt.Errorf("resolve MAKO_HOME: %w", err)
		}
	}
	makoDir = filepath.Clean(makoDir)

	cfg := opts.Config
	cfgErr := opts.ConfigErr
	if cfg == nil && cfgErr == nil {
		cfg, cfgErr = loadConfigFromDir(makoDir)
	}
	opts.MakoDir = makoDir
	opts.Config = cfg
	opts.ConfigErr = cfgErr

	red := opts.Redactor
	if red == nil {
		red = NewRedactor(opts, cfg, makoDir)
		opts.Redactor = red
	}

	report, err := Run(ctx, opts)
	if err != nil {
		return nil, err
	}

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)

	writeZipEntry := func(name string, payload []byte) error {
		hdr := &zip.FileHeader{
			Name:     name,
			Method:   zip.Deflate,
			Modified: now,
		}
		hdr.SetMode(0o600)
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			return err
		}
		_, err = w.Write(payload)
		return err
	}

	// 1. doctor.json
	doctorJSON, err := MarshalReportJSON(report, red)
	if err != nil {
		return nil, fmt.Errorf("marshal doctor.json: %w", err)
	}
	if err := writeZipEntry("doctor.json", doctorJSON); err != nil {
		return nil, err
	}

	// 2. metadata.json
	metaDoc := map[string]any{
		"generated_at":    now.Format(time.RFC3339),
		"os":              runtime.GOOS,
		"arch":            runtime.GOARCH,
		"go_version":      runtime.Version(),
		"client_version":  cmp.Or(strings.TrimSpace(opts.ClientVersion), config.Version),
		"client_revision": cmp.Or(opts.ClientRevision, uint32(protocol.Revision)),
		"daemon_online":   report.GetDaemonOnline(),
		"daemon_version":  report.GetDaemonVersion(),
		"daemon_revision": report.GetDaemonRevision(),
		"mako_home":       report.GetMakoHome(),
		"anonymized":      opts.Anonymize,
		"overall_status":  report.GetOverallStatus(),
	}
	metaRaw, err := json.Marshal(metaDoc)
	if err != nil {
		return nil, err
	}
	if err := writeZipEntry("metadata.json", red.RedactJSON(metaRaw)); err != nil {
		return nil, err
	}

	// 3. Sanitized config.json
	configBytes := readRawOrMarshaledConfig(makoDir, cfg)
	if len(configBytes) > 0 {
		if err := writeZipEntry("config.json", red.RedactJSON(configBytes)); err != nil {
			return nil, err
		}
	}

	// 4. Redacted tails of makod.log and crash.log
	for _, logFile := range []struct {
		diskName string
		zipName  string
	}{
		{diskName: "makod.log", zipName: "logs/makod.log"},
		{diskName: "crash.log", zipName: "logs/crash.log"},
	} {
		tail, ok := readFileTail(filepath.Join(makoDir, logFile.diskName), maxBundleLogTailBytes)
		if ok {
			if err := writeZipEntry(logFile.zipName, red.RedactBytes(tail)); err != nil {
				return nil, err
			}
		}
	}

	// 5. Redacted $MAKO_HOME/crashes/*
	crashes, _ := crashdump.List(makoDir, red)
	for _, cs := range crashes {
		data, _, rerr := crashdump.ReadRedacted(makoDir, cs.ID, red, crashdump.DefaultReadMaxBytes)
		if rerr != nil || len(data) == 0 {
			continue
		}
		if err := writeZipEntry("crashes/"+cs.ID+crashdump.FileExt, data); err != nil {
			return nil, err
		}
	}

	// 6. Active plugin manifest summaries (STRICTLY manifest metadata only — NO
	// plugin storage, SQLite databases, settings values, or secrets!).
	pluginsJSON, err := buildSanitizedPluginSummaries(makoDir, opts.Live, red)
	if err != nil {
		return nil, err
	}
	if err := writeZipEntry("plugins.json", pluginsJSON); err != nil {
		return nil, err
	}

	// 7. Sanitized mesh node topology.
	topoJSON, err := buildSanitizedTopology(cfg, opts.Live, red)
	if err != nil {
		return nil, err
	}
	if err := writeZipEntry("topology.json", topoJSON); err != nil {
		return nil, err
	}

	if err := zw.Close(); err != nil {
		return nil, err
	}
	return &BundleResult{
		Archive: buf.Bytes(),
		Report:  report,
	}, nil
}

// WriteBundleFile writes archive bytes to outPath with mode 0600, creating any
// missing parent directories with mode 0700.
func WriteBundleFile(outPath string, archive []byte) (string, error) {
	if strings.TrimSpace(outPath) == "" {
		return "", errors.New("empty bundle output path")
	}
	absPath, err := filepath.Abs(outPath)
	if err != nil {
		absPath = filepath.Clean(outPath)
	}
	parent := filepath.Dir(absPath)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(parent, ".mako-diag-*.zip.tmp")
	if err != nil {
		return "", err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(archive); err != nil {
		return "", err
	}
	if err := tmp.Chmod(0o600); err != nil && runtime.GOOS != "windows" {
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	if err := os.Rename(tmpName, absPath); err != nil {
		return "", err
	}
	_ = os.Chmod(absPath, 0o600)
	cleanup = false
	return absPath, nil
}

// DefaultBundlePath returns a timestamped .zip path under $MAKO_HOME/diagnostics/.
func DefaultBundlePath(makoDir string, now time.Time) (string, error) {
	if makoDir == "" {
		var err error
		makoDir, err = makoenv.Dir()
		if err != nil {
			return "", err
		}
	}
	if now.IsZero() {
		now = time.Now()
	}
	dir := filepath.Join(filepath.Clean(makoDir), DiagnosticsDirName)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	_ = os.Chmod(dir, 0o700)
	name := fmt.Sprintf("mako-diagnostics-%s.zip", now.UTC().Format("20060102-150405"))
	return filepath.Join(dir, name), nil
}

// ExportToDefaultDir builds a redacted bundle and saves it in $MAKO_HOME/diagnostics/.
func ExportToDefaultDir(ctx context.Context, opts Options) (path string, res *BundleResult, err error) {
	now := time.Now()
	if opts.Now != nil {
		now = opts.Now()
	}
	res, err = BuildBundle(ctx, opts)
	if err != nil {
		return "", nil, err
	}
	outPath, err := DefaultBundlePath(opts.MakoDir, now)
	if err != nil {
		return "", nil, err
	}
	savedPath, err := WriteBundleFile(outPath, res.Archive)
	if err != nil {
		return "", nil, err
	}
	return savedPath, res, nil
}

func readRawOrMarshaledConfig(makoDir string, cfg *config.Config) []byte {
	if makoDir != "" {
		if raw, err := os.ReadFile(filepath.Join(makoDir, "config.json")); err == nil && len(bytes.TrimSpace(raw)) > 0 {
			return raw
		}
	}
	if cfg != nil {
		if raw, err := json.Marshal(cfg); err == nil {
			return raw
		}
	}
	return []byte("{}\n")
}

func readFileTail(path string, maxBytes int64) ([]byte, bool) {
	f, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, false
	}
	size := info.Size()
	if size == 0 {
		return []byte{}, true
	}
	offset := int64(0)
	truncated := false
	if size > maxBytes {
		offset = size - maxBytes
		truncated = true
	}
	if offset > 0 {
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			return nil, false
		}
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes))
	if err != nil {
		return nil, false
	}
	if truncated {
		if nl := bytes.IndexByte(data, '\n'); nl >= 0 && nl+1 < len(data) {
			data = data[nl+1:]
		}
	}
	return data, true
}

type pluginBundleSummary struct {
	ID          string   `json:"id"`
	Version     string   `json:"version,omitempty"`
	Publisher   string   `json:"publisher,omitempty"`
	API         int      `json:"api,omitempty"`
	Entry       string   `json:"entry,omitempty"`
	Permissions []string `json:"permissions,omitempty"`
	State       string   `json:"state,omitempty"`
	Error       string   `json:"error,omitempty"`
}

func buildSanitizedPluginSummaries(makoDir string, live *LiveDaemonSnapshot, red *redact.Redactor) ([]byte, error) {
	byID := map[string]pluginBundleSummary{}

	// Read strictly plugin.toml manifests (never plugin storage, sqlite dbs, or secret files).
	pluginsDir := filepath.Join(makoDir, "plugins")
	if entries, err := os.ReadDir(pluginsDir); err == nil {
		for _, entry := range entries {
			if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
				continue
			}
			raw, rerr := os.ReadFile(filepath.Join(pluginsDir, entry.Name(), manifest.ManifestName))
			if rerr != nil {
				byID[entry.Name()] = pluginBundleSummary{
					ID:    entry.Name(),
					State: "invalid_manifest",
					Error: rerr.Error(),
				}
				continue
			}
			m, perr := manifest.ParseManifest(raw)
			if perr != nil {
				apiVer := 0
				if leg, ok := errors.AsType[*manifest.LegacyAPIError](perr); ok {
					apiVer = leg.Got
				}
				byID[entry.Name()] = pluginBundleSummary{
					ID:    entry.Name(),
					API:   apiVer,
					State: "invalid_manifest",
					Error: perr.Error(),
				}
				continue
			}
			byID[m.ID] = pluginBundleSummary{
				ID:          m.ID,
				Version:     m.Version,
				Publisher:   m.Publisher,
				API:         m.API,
				Entry:       m.Entry,
				Permissions: slices.Clone(m.Permissions),
				State:       "installed",
			}
		}
	}

	if live != nil {
		for _, lp := range live.Plugins {
			cur := byID[lp.ID]
			cur.ID = lp.ID
			if lp.Version != "" {
				cur.Version = lp.Version
			}
			if lp.Publisher != "" {
				cur.Publisher = lp.Publisher
			}
			if len(lp.Permissions) > 0 {
				cur.Permissions = slices.Clone(lp.Permissions)
			}
			if lp.State != "" {
				cur.State = lp.State
			}
			if lp.Error != "" {
				cur.Error = lp.Error
			}
			byID[lp.ID] = cur
		}
	}

	list := make([]pluginBundleSummary, 0, len(byID))
	for _, item := range byID {
		list = append(list, item)
	}
	slices.SortFunc(list, func(a, b pluginBundleSummary) int {
		return strings.Compare(a.ID, b.ID)
	})
	raw, err := json.Marshal(map[string]any{"plugins": list})
	if err != nil {
		return nil, err
	}
	return red.RedactJSON(raw), nil
}

type topologyNodeSummary struct {
	NodeID     string   `json:"node_id"`
	PeerID     string   `json:"peer_id,omitempty"`
	Name       string   `json:"name,omitempty"`
	Addr       string   `json:"addr,omitempty"`
	OS         string   `json:"os,omitempty"`
	Arch       string   `json:"arch,omitempty"`
	Version    string   `json:"version,omitempty"`
	Revision   int64    `json:"revision,omitempty"`
	Source     string   `json:"source,omitempty"`
	Link       string   `json:"link,omitempty"`
	P2PError   string   `json:"p2p_error,omitempty"`
	Multiaddrs []string `json:"multiaddrs,omitempty"`
	Features   []string `json:"features,omitempty"`
}

func buildSanitizedTopology(cfg *config.Config, live *LiveDaemonSnapshot, red *redact.Redactor) ([]byte, error) {
	var nodes []topologyNodeSummary
	if live != nil && len(live.Nodes) > 0 {
		for _, n := range live.Nodes {
			nodes = append(nodes, topologyNodeSummary{
				NodeID:     n.GetId(),
				PeerID:     n.GetPeerId(),
				Name:       n.GetName(),
				Addr:       n.GetAddr(),
				OS:         n.GetOs(),
				Arch:       n.GetArch(),
				Version:    n.GetVersion(),
				Revision:   n.GetRevision(),
				Source:     n.GetSource(),
				Link:       n.GetLink(),
				P2PError:   n.GetP2PError(),
				Multiaddrs: slices.Clone(n.GetMultiaddrs()),
				Features:   slices.Clone(n.GetFeatures()),
			})
		}
	} else if cfg != nil {
		nodes = append(nodes, topologyNodeSummary{
			NodeID:  cfg.NodeID,
			Name:    cfg.Name,
			OS:      runtime.GOOS,
			Arch:    runtime.GOARCH,
			Version: config.Version,
			Source:  "self-offline",
		})
	}
	doc := map[string]any{
		"daemon_online": live != nil,
		"nodes":         nodes,
	}
	if cfg != nil {
		doc["discovery"] = map[string]any{
			"mdns":          cfg.Discovery.MDNS,
			"tailscale":     cfg.Discovery.Tailscale,
			"tailnet_hosts": slices.Clone(cfg.Discovery.TailnetHosts),
		}
		doc["peers"] = slices.Clone(cfg.Peers)
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		return nil, err
	}
	return red.RedactJSON(raw), nil
}
