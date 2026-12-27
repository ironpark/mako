package diag

import (
	"archive/zip"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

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
	// MaxBundleArchiveBytes is the hard ceiling on exported .zip archive size
	// (6 MiB), strictly below protocol.MaxFrameSize (8 MiB) so RPC transport
	// framing never fails on oversized logs or crash dumps.
	MaxBundleArchiveBytes = 6 << 20
	// maxBundleLogTailBytes bounds how much of makod.log and crash.log is packed.
	maxBundleLogTailBytes = 256 << 10
	// minBundleArchiveBudget is the minimum configurable test archive ceiling.
	minBundleArchiveBudget = 32 << 10
	// zipMetadataReserveBytes reserves room for metadata.json and the zip
	// central directory trailer when enforcing MaxBundleArchiveBytes.
	zipMetadataReserveBytes = 12 << 10
)

// BundleResult holds an in-memory secret-redacted .zip archive and the
// DoctorReport included inside it.
type BundleResult struct {
	Archive   []byte
	Report    *protocol.DoctorReport
	Truncated bool
	Notes     []string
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
	if red == nil {
		red = redact.New()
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
	return red.RedactJSON(raw), nil
}

func effectiveArchiveCeiling(limit int) int {
	if limit <= 0 || limit > MaxBundleArchiveBytes {
		return MaxBundleArchiveBytes
	}
	if limit < minBundleArchiveBudget {
		return minBundleArchiveBudget
	}
	return limit
}

// BuildBundle runs health checks and builds an in-memory secret-redacted .zip
// diagnostic archive strictly bounded by MaxBundleArchiveBytes (6 MiB). Every
// file under MAKO_HOME is read through os.OpenRoot (rejecting symlinks and
// non-regular files) and passed through a single shared redact.Redactor.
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
		cfg, cfgErr = LoadConfigReadOnly(makoDir)
	}
	opts.MakoDir = makoDir
	opts.Config = cfg
	opts.ConfigErr = cfgErr

	// Share a single Redactor instance across Run, doctor.json, config.json,
	// topology.json, plugins.json, crashes, and log tails so pseudonyms match.
	red := opts.Redactor
	if red == nil {
		red = NewRedactor(opts, cfg, makoDir)
		opts.Redactor = red
	}

	report, err := Run(ctx, opts)
	if err != nil {
		return nil, err
	}

	makoRoot, makoRootErr := openMakoRoot(makoDir)
	if makoRootErr == nil {
		defer makoRoot.Close()
	}

	maxArchive := effectiveArchiveCeiling(opts.MaxArchiveBytes)
	payloadCeiling := max(maxArchive-zipMetadataReserveBytes, 8<<10)

	type pendingEntry struct {
		name      string
		data      []byte
		skippable bool
		keepTail  bool
	}

	// 1. doctor.json
	doctorJSON, err := MarshalReportJSON(report, red)
	if err != nil {
		return nil, fmt.Errorf("marshal doctor.json: %w", err)
	}

	// 2. plugins.json (STRICTLY manifest metadata only — NO plugin storage, SQLite DBs, or secrets!).
	pluginsJSON, err := buildSanitizedPluginSummaries(makoRoot, opts.Live, red)
	if err != nil {
		return nil, err
	}

	// 3. topology.json (deduplicating self node).
	topoJSON, err := buildSanitizedTopology(cfg, opts.Live, red)
	if err != nil {
		return nil, err
	}

	// 4. Sanitized config.json
	configBytes, configNote := readRawOrMarshaledConfigConfined(makoRoot, cfg)
	var sanitizedConfig []byte
	if len(configBytes) > 0 {
		sanitizedConfig = red.RedactJSON(configBytes)
	}

	var notes []string
	if configNote != "" {
		notes = append(notes, configNote)
	}
	if makoRootErr != nil && !errors.Is(makoRootErr, os.ErrNotExist) {
		notes = append(notes, red.RedactString(fmt.Sprintf("omitted the logs: cannot open MAKO_HOME: %v", makoRootErr)))
	}

	var entries []pendingEntry
	entries = append(entries,
		pendingEntry{name: "doctor.json", data: doctorJSON},
		pendingEntry{name: "plugins.json", data: pluginsJSON},
		pendingEntry{name: "topology.json", data: topoJSON},
	)
	if len(sanitizedConfig) > 0 {
		entries = append(entries, pendingEntry{name: "config.json", data: sanitizedConfig, skippable: true})
	}

	// 5. Redacted tails of makod.log and crash.log (prioritize recent log tails).
	for _, logFile := range []struct {
		diskName string
		zipName  string
	}{
		{diskName: "makod.log", zipName: "logs/makod.log"},
		{diskName: "crash.log", zipName: "logs/crash.log"},
	} {
		if makoRoot == nil {
			continue
		}
		tail, wasTrunc, ok := readConfinedFileTail(makoRoot, logFile.diskName, maxBundleLogTailBytes)
		if ok {
			if wasTrunc {
				notes = append(notes, fmt.Sprintf("%s capped to newest %d bytes", logFile.zipName, maxBundleLogTailBytes))
			}
			entries = append(entries, pendingEntry{
				name:      logFile.zipName,
				data:      red.RedactBytes(tail),
				skippable: true,
				keepTail:  true,
			})
		}
	}

	// 6. Redacted $MAKO_HOME/crashes/* (already sorted newest-first by crashdump.List,
	// so if archive budget fills up, the oldest crash dumps are truncated/omitted first!).
	crashes, crashErr := crashdump.List(makoDir, red)
	if crashErr != nil {
		notes = append(notes, red.RedactString(fmt.Sprintf("omitted the crash dumps: %v", crashErr)))
	}
	for _, cs := range crashes {
		data, _, rerr := crashdump.ReadRedacted(makoDir, cs.ID, red, crashdump.DefaultReadMaxBytes)
		if rerr != nil || len(data) == 0 {
			continue
		}
		entries = append(entries, pendingEntry{
			name:      "crashes/" + cs.ID + crashdump.FileExt,
			data:      data,
			skippable: true,
			keepTail:  false,
		})
	}

	packArchive := func(curCeiling int) ([]byte, []string, error) {
		var buf bytes.Buffer
		// Use uncompressed Store or Deflate? Deflate compresses text well, and
		// flushing zw after each entry lets us measure exact compressed size
		// (even for incompressible high-entropy data!).
		zw := zip.NewWriter(&buf)
		localNotes := slices.Clone(notes)

		writeEntry := func(name string, payload []byte) error {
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
			if _, err := w.Write(payload); err != nil {
				return err
			}
			return zw.Flush()
		}

		for _, ent := range entries {
			const perEntryOverhead = 256
			remaining := curCeiling - buf.Len() - perEntryOverhead
			if ent.skippable && remaining <= 256 {
				localNotes = append(localNotes, fmt.Sprintf("omitted %s (%d bytes) to stay under %d-byte bundle limit", ent.name, len(ent.data), maxArchive))
				continue
			}
			payload := ent.data
			if ent.skippable && len(payload) > remaining && remaining > 256 {
				payload = trimBundlePayload(payload, remaining, ent.keepTail)
				localNotes = append(localNotes, fmt.Sprintf("truncated %s from %d to %d bytes to stay under %d-byte bundle limit", ent.name, len(ent.data), len(payload), maxArchive))
			}
			if err := writeEntry(ent.name, payload); err != nil {
				return nil, nil, err
			}
		}

		metaDoc := map[string]any{
			"generated_at":         now.Format(time.RFC3339),
			"os":                   runtime.GOOS,
			"arch":                 runtime.GOARCH,
			"go_version":           runtime.Version(),
			"client_version":       cmp.Or(strings.TrimSpace(opts.ClientVersion), config.Version),
			"client_revision":      cmp.Or(opts.ClientRevision, uint32(protocol.Revision)),
			"daemon_online":        report.GetDaemonOnline(),
			"daemon_version":       report.GetDaemonVersion(),
			"daemon_revision":      report.GetDaemonRevision(),
			"mako_home":            report.GetMakoHome(),
			"anonymized":           opts.Anonymize,
			"overall_status":       report.GetOverallStatus(),
			"archive_budget_bytes": maxArchive,
			"truncated":            len(localNotes) > 0,
		}
		if len(localNotes) > 0 {
			metaDoc["truncation_notes"] = localNotes
		}
		metaRaw, err := json.Marshal(metaDoc)
		if err != nil {
			return nil, nil, err
		}
		if err := writeEntry("metadata.json", red.RedactJSON(metaRaw)); err != nil {
			return nil, nil, err
		}
		if err := zw.Close(); err != nil {
			return nil, nil, err
		}
		return buf.Bytes(), localNotes, nil
	}

	archive, finalNotes, err := packArchive(payloadCeiling)
	if err != nil {
		return nil, err
	}
	// If incompressible Deflate framing pushed the archive slightly over maxArchive,
	// tighten payloadCeiling once by the exact overshoot + margin.
	if len(archive) > maxArchive {
		overshoot := len(archive) - maxArchive + (4 << 10)
		tighter := max(payloadCeiling-overshoot, 2<<10)
		archive, finalNotes, err = packArchive(tighter)
		if err != nil {
			return nil, err
		}
	}

	return &BundleResult{
		Archive:   archive,
		Report:    report,
		Truncated: len(finalNotes) > 0,
		Notes:     finalNotes,
	}, nil
}

func trimBundlePayload(payload []byte, budget int, keepTail bool) []byte {
	const marker = "\n...[truncated for diagnostic bundle size limit]...\n"
	if budget <= len(marker)+16 {
		return nil
	}
	room := budget - len(marker)
	if keepTail {
		tail := payload[max(0, len(payload)-room):]
		if nl := bytes.IndexByte(tail, '\n'); nl >= 0 && nl+1 < len(tail) {
			tail = tail[nl+1:]
		} else {
			for len(tail) > 0 && !utf8.Valid(tail) {
				tail = tail[1:]
			}
		}
		out := make([]byte, 0, len(marker)+len(tail))
		out = append(out, marker...)
		out = append(out, tail...)
		return out
	}
	head := payload[:min(len(payload), room)]
	if nl := bytes.LastIndexByte(head, '\n'); nl >= room/2 {
		head = head[:nl]
	} else {
		for len(head) > 0 && !utf8.Valid(head) {
			head = head[:len(head)-1]
		}
	}
	out := make([]byte, 0, len(head)+len(marker))
	out = append(out, head...)
	out = append(out, marker...)
	return out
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

func readRawOrMarshaledConfigConfined(makoRoot *os.Root, cfg *config.Config) ([]byte, string) {
	if makoRoot != nil {
		raw, err := readConfinedRegularFile(makoRoot, "config.json", maxConfigFileBytes)
		if err == nil && len(bytes.TrimSpace(raw)) > 0 {
			return raw, ""
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Sprintf("omitted raw config.json (%v)", err)
		}
	}
	if cfg != nil {
		if raw, err := json.Marshal(cfg); err == nil {
			return raw, ""
		}
	}
	return []byte("{}\n"), ""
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

func buildSanitizedPluginSummaries(makoRoot *os.Root, live *LiveDaemonSnapshot, red *redact.Redactor) ([]byte, error) {
	byID := map[string]pluginBundleSummary{}

	// Read strictly confined regular plugin.toml manifests (never plugin storage,
	// sqlite dbs, symlinks, or secret files).
	if makoRoot != nil {
		if pluginsRoot, perr := openConfinedSubdir(makoRoot, "plugins"); perr == nil {
			if entries, derr := readConfinedDirEntries(pluginsRoot); derr == nil {
				for _, entry := range entries {
					name := entry.Name()
					if strings.HasPrefix(name, ".") {
						continue
					}
					efi, eerr := pluginsRoot.Lstat(name)
					if eerr != nil {
						continue
					}
					if efi.Mode()&os.ModeSymlink != 0 {
						byID[name] = pluginBundleSummary{
							ID:    name,
							State: "invalid_manifest",
							Error: "plugin directory is a symbolic link",
						}
						continue
					}
					if !efi.IsDir() {
						continue
					}
					plugRoot, subErr := openConfinedSubdir(pluginsRoot, name)
					if subErr != nil {
						byID[name] = pluginBundleSummary{
							ID:    name,
							State: "invalid_manifest",
							Error: subErr.Error(),
						}
						continue
					}
					raw, rerr := readConfinedRegularFile(plugRoot, manifest.ManifestName, maxPluginManifestBytes)
					_ = plugRoot.Close()
					if rerr != nil {
						byID[name] = pluginBundleSummary{
							ID:    name,
							State: "invalid_manifest",
							Error: rerr.Error(),
						}
						continue
					}
					m, merr := manifest.ParseManifest(raw)
					if merr != nil {
						apiVer := 0
						if leg, ok := errors.AsType[*manifest.LegacyAPIError](merr); ok {
							apiVer = leg.Got
						}
						byID[name] = pluginBundleSummary{
							ID:    name,
							API:   apiVer,
							State: "invalid_manifest",
							Error: merr.Error(),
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
			_ = pluginsRoot.Close()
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
		seenSelf := false
		seenNodeIDs := map[string]bool{}
		for _, n := range live.Nodes {
			if n == nil {
				continue
			}
			if n.GetSource() == "self" {
				if seenSelf {
					continue
				}
				seenSelf = true
			}
			if id := n.GetId(); id != "" {
				key := n.GetSource() + "\x00" + id
				if seenNodeIDs[key] {
					continue
				}
				seenNodeIDs[key] = true
			}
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
