package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"

	"github.com/ironpark/mako/internal/diag"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

const doctorCmdUsage = `Usage:
  mako doctor [--json] [--ssh] [--bundle <out.zip>] [--anonymize]

Run deterministic health diagnostics across the local daemon, networking/IVNP,
coding agent binaries, keychain/sandbox security, plugins, meta prompts,
optional SSH hosts, and recent crash dumps without starting a stopped daemon.

Flags:
  --json               output structured JSON report
  --ssh                probe configured SSH hosts for reachability and makod parity
  --bundle <out.zip>   export a secret-redacted diagnostic .zip archive (mode 0600)
  --anonymize          hash peer IDs, node names, hostnames, IPs, and $HOME paths
`

type doctorOptions struct {
	daemonAddr    string
	makoDir       string
	sshProber     diag.SSHProbeFunc
	keychainProbe diag.KeychainProbeFunc
}

func isDefaultDoctorSocket(explicitAddr, makoDir string) bool {
	if explicitAddr == "" {
		return true
	}
	defSock, err := config.SocketPathFor(makoDir)
	if err != nil || defSock == "" {
		return false
	}
	return filepath.Clean(explicitAddr) == filepath.Clean(defSock)
}

func canDoctorFallbackOffline(err error, defaultSocket bool) bool {
	if !defaultSocket {
		return false
	}
	return client.Unreachable(err) || protocol.HasCode(err, protocol.CodeUnsupported)
}

func doctorCmd(ctx context.Context, opts doctorOptions, args []string, stdout, stderr io.Writer) error {
	for _, a := range args {
		if a == "-h" || a == "--help" || a == "help" {
			_, err := io.WriteString(stdout, doctorCmdUsage)
			return err
		}
	}
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(stderr)
	asJSON := fs.Bool("json", false, "output structured JSON report")
	includeSSH := fs.Bool("ssh", false, "probe configured SSH hosts for reachability and remote makod parity")
	bundlePath := fs.String("bundle", "", "write secret-redacted diagnostic bundle .zip to this path")
	anonymize := fs.Bool("anonymize", false, "hash peer IDs, node names, hostnames, IPs, and $HOME paths")

	pos, err := parseInterleaved(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("doctor takes no positional arguments (got %q)", pos[0])
	}

	makoDir := opts.makoDir
	if makoDir == "" {
		makoDir, _ = config.Dir()
	}
	defaultSocket := isDefaultDoctorSocket(opts.daemonAddr, makoDir)
	sockAddr := opts.daemonAddr
	if sockAddr == "" && makoDir != "" {
		sockAddr, _ = config.SocketPathFor(makoDir)
	}

	timeout := 15 * time.Second
	if *includeSSH {
		timeout = 30 * time.Second
	}

	var (
		report      *protocol.DoctorReport
		savedBundle string
		bundleBytes int
		red         = diag.NewRedactor(diag.Options{MakoDir: makoDir, Anonymize: *anonymize}, nil, makoDir)
	)
	wantBundle := strings.TrimSpace(*bundlePath)

	// Try dialing makod without autostart. Only fall back to offline local
	// diagnostics when targeting the default local socket AND the daemon is
	// unreachable or older than RevisionDoctor (CodeUnsupported).
	if sockAddr != "" {
		rpcCtx, rpcCancel := context.WithTimeout(ctx, timeout)
		dialCtx, dialCancel := context.WithTimeout(rpcCtx, 1500*time.Millisecond)
		cli, derr := client.Dial(dialCtx, sockAddr)
		dialCancel()
		if derr != nil {
			rpcCancel()
			if !canDoctorFallbackOffline(derr, defaultSocket) {
				return fmt.Errorf("connect daemon %s: %w", sockAddr, derr)
			}
		} else {
			if wantBundle != "" {
				res, rerr := cli.ExportDiagnosticBundle(rpcCtx, &protocol.ExportDiagnosticBundle{
					Anonymize:      *anonymize,
					IncludeSsh:     *includeSSH,
					ReturnBytes:    true,
					ClientVersion:  config.Version,
					ClientRevision: uint32(protocol.Revision),
				})
				_ = cli.Close()
				rpcCancel()
				if rerr != nil {
					if !canDoctorFallbackOffline(rerr, defaultSocket) {
						return rerr
					}
				} else if len(res.GetArchive()) > 0 {
					savedBundle, err = diag.WriteBundleFile(wantBundle, res.GetArchive())
					if err != nil {
						return fmt.Errorf("write diagnostic bundle: %w", err)
					}
					bundleBytes = len(res.GetArchive())
					report = diag.MergeClientChecks(res.GetReport(), config.Version, uint32(protocol.Revision), red)
				}
			} else {
				rep, rerr := cli.RunDoctor(rpcCtx, &protocol.RunDoctor{
					IncludeSsh:     *includeSSH,
					ClientVersion:  config.Version,
					ClientRevision: uint32(protocol.Revision),
					Anonymize:      *anonymize,
				})
				_ = cli.Close()
				rpcCancel()
				if rerr != nil {
					if !canDoctorFallbackOffline(rerr, defaultSocket) {
						return rerr
					}
				} else if rep != nil {
					report = diag.MergeClientChecks(rep, config.Version, uint32(protocol.Revision), red)
				}
			}
		}
	} else if !defaultSocket {
		return fmt.Errorf("invalid daemon socket address %q", opts.daemonAddr)
	}

	// Offline fallback on a fresh bounded context derived from parent ctx.
	if report == nil {
		cfg, cfgErr := loadDoctorLocalConfig(makoDir)
		diagOpts := diag.Options{
			MakoDir:        makoDir,
			SocketAddr:     sockAddr,
			Config:         cfg,
			ConfigErr:      cfgErr,
			ClientVersion:  config.Version,
			ClientRevision: uint32(protocol.Revision),
			IncludeSSH:     *includeSSH,
			Anonymize:      *anonymize,
			SSHProber:      opts.sshProber,
			KeychainProbe:  opts.keychainProbe,
		}
		red = diag.NewRedactor(diagOpts, cfg, makoDir)
		diagOpts.Redactor = red

		offlineCtx, offlineCancel := context.WithTimeout(ctx, timeout)
		defer offlineCancel()

		if wantBundle != "" {
			res, berr := diag.BuildBundle(offlineCtx, diagOpts)
			if berr != nil {
				return berr
			}
			savedBundle, err = diag.WriteBundleFile(wantBundle, res.Archive)
			if err != nil {
				return fmt.Errorf("write diagnostic bundle: %w", err)
			}
			bundleBytes = len(res.Archive)
			report = res.Report
		} else {
			report, err = diag.Run(offlineCtx, diagOpts)
			if err != nil {
				return err
			}
		}
	}

	if *asJSON {
		rawJSON, jerr := diag.MarshalReportJSON(report, red)
		if jerr != nil {
			return jerr
		}
		if _, werr := stdout.Write(rawJSON); werr != nil {
			return werr
		}
		if savedBundle != "" {
			fmt.Fprintf(stderr, "diagnostic bundle written to %s (%d bytes)\n", protocol.PrintableLine(savedBundle), bundleBytes)
		}
	} else {
		if err := renderDoctorText(stdout, report, savedBundle, bundleBytes); err != nil {
			return err
		}
	}

	if report.GetOverallStatus() == protocol.DoctorStatusFail {
		return &exitCodeError{code: 1}
	}
	return nil
}

func loadDoctorLocalConfig(makoDir string) (*config.Config, error) {
	return diag.LoadConfigReadOnly(makoDir)
}

func renderDoctorText(w io.Writer, rep *protocol.DoctorReport, bundlePath string, bundleBytes int) error {
	mode := "offline (makod stopped)"
	if rep.GetDaemonOnline() {
		mode = fmt.Sprintf("online (makod %s, rev %d)", rep.GetDaemonVersion(), rep.GetDaemonRevision())
	} else {
		for _, chk := range rep.GetChecks() {
			if chk.GetId() == "daemon.reachability" && chk.GetStatus() == protocol.DoctorStatusOK {
				mode = "local fallback (makod running older protocol)"
				break
			}
		}
	}
	if _, err := fmt.Fprintf(w, "Mako Doctor — %s/%s — %s\n", rep.GetOs(), rep.GetArch(), mode); err != nil {
		return err
	}
	if rep.GetMakoHome() != "" {
		if _, err := fmt.Fprintf(w, "MAKO_HOME: %s\n", protocol.PrintableLine(rep.GetMakoHome())); err != nil {
			return err
		}
	}

	var currentGroup string
	for _, chk := range rep.GetChecks() {
		if chk.GetGroup() != currentGroup {
			currentGroup = chk.GetGroup()
			if _, err := fmt.Fprintf(w, "\n%s\n", protocol.PrintableLine(currentGroup)); err != nil {
				return err
			}
		}
		tag := fmt.Sprintf("[%s]", chk.GetStatus())
		if _, err := fmt.Fprintf(w, "  %-6s %s: %s\n", tag, protocol.PrintableLine(chk.GetTitle()), protocol.PrintableLine(chk.GetSummary())); err != nil {
			return err
		}
		if detail := strings.TrimSpace(chk.GetDetail()); detail != "" {
			if _, err := fmt.Fprintf(w, "         %s\n", protocol.PrintableLine(detail)); err != nil {
				return err
			}
		}
		if fix := strings.TrimSpace(chk.GetFix()); fix != "" {
			if _, err := fmt.Fprintf(w, "         fix: %s\n", protocol.PrintableLine(fix)); err != nil {
				return err
			}
		}
	}

	if crashes := rep.GetCrashes(); len(crashes) > 0 {
		if _, err := fmt.Fprintf(w, "\nRecent Crashes (%d)\n", len(crashes)); err != nil {
			return err
		}
		for _, cs := range crashes {
			ts := ""
			if cs.GetTimestampUnixMs() > 0 {
				ts = time.UnixMilli(cs.GetTimestampUnixMs()).UTC().Format(time.RFC3339)
			}
			if _, err := fmt.Fprintf(w, "  - %s (%s %s, pid %d, %s): %s\n",
				protocol.PrintableLine(cs.GetId()),
				protocol.PrintableLine(cs.GetComponent()),
				protocol.PrintableLine(cs.GetVersion()),
				cs.GetPid(),
				ts,
				protocol.PrintableLine(cs.GetSummary()),
			); err != nil {
				return err
			}
		}
	}

	if _, err := fmt.Fprintf(w, "\nSummary: %d OK, %d WARN, %d FAIL (overall: %s)\n",
		rep.GetOkCount(), rep.GetWarnCount(), rep.GetFailCount(), rep.GetOverallStatus()); err != nil {
		return err
	}
	if bundlePath != "" {
		if _, err := fmt.Fprintf(w, "Bundle:  %s (%d bytes, mode 0600)\n", protocol.PrintableLine(bundlePath), bundleBytes); err != nil {
			return err
		}
	}
	return nil
}
