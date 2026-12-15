package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/sys/keychain"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// Standardized CLI exit codes for reliable shell scripting:
//
//	0   - success
//	1   - general operational error
//	2   - usage / invalid CLI flags or arguments
//	3   - target resource not found (session, node, pane, space, project, routine)
//	4   - daemon unreachable
//	124 - wait timeout (`mako wait`, `mako run --wait`)
//
// Child session exit codes (1..255) from `mako wait` and `mako run --wait` are
// propagated verbatim via quiet exitCodeError.
const (
	exitOK          = 0
	exitOperational = 1
	exitUsage       = 2
	exitNotFound    = 3
	exitUnreachable = 4
	exitWaitTimeout = 124
)

const (
	errCodeOperational = "operational_error"
	errCodeUsage       = "usage_error"
	errCodeNotFound    = "not_found"
	errCodeUnreachable = "daemon_unreachable"
	errCodeTimeout     = "timeout"
)

type cliTypedError struct {
	exitCode int
	errCode  string
	err      error
}

func (e *cliTypedError) Error() string {
	if e == nil || e.err == nil {
		return ""
	}
	return e.err.Error()
}

func (e *cliTypedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.err
}

func usageError(err error) error {
	if err == nil || errors.Is(err, flag.ErrHelp) {
		return err
	}
	return &cliTypedError{exitCode: exitUsage, errCode: errCodeUsage, err: err}
}

func usageErrorf(format string, args ...any) error {
	return usageError(fmt.Errorf(format, args...))
}

// notFoundError marks local CLI resource-lookup misses (unknown session, node,
// pane, split, space, project dir, meta prompt, plugin, SSH host, or secret)
// so exit-code classification uses typed error wrapping rather than unanchored
// substring matching on arbitrary operational error messages.
type notFoundError struct {
	err error
}

func (e *notFoundError) Error() string {
	if e == nil || e.err == nil {
		return ""
	}
	return e.err.Error()
}

func (e *notFoundError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.err
}

func wrapNotFoundError(err error) error {
	if err == nil {
		return nil
	}
	return &notFoundError{err: err}
}

func notFoundErrorf(format string, args ...any) error {
	return wrapNotFoundError(fmt.Errorf(format, args...))
}

func unreachableError(err error) error {
	if err == nil {
		return nil
	}
	return &cliTypedError{exitCode: exitUnreachable, errCode: errCodeUnreachable, err: err}
}

func unreachableErrorf(format string, args ...any) error {
	return unreachableError(fmt.Errorf(format, args...))
}

type cliJSONError struct {
	Error    string `json:"error"`
	Code     string `json:"code"`
	ExitCode int    `json:"exit_code"`
}

func newSilentFlagSet(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	return fs
}

func newCatalogSilentFlagSet(name string, cmdPath ...string) *flag.FlagSet {
	fs := newSilentFlagSet(name)
	cmds := cliCommandCatalog
	var spec *cliCommandSpec
	for _, seg := range cmdPath {
		spec = findCommand(cmds, seg)
		if spec == nil {
			return fs
		}
		cmds = spec.Subcommands
	}
	if spec == nil {
		return fs
	}
	for _, f := range spec.Flags {
		if f.ValueName == "" {
			_ = fs.Bool(f.Name, false, f.Summary)
		} else {
			_ = fs.String(f.Name, "", f.Summary)
		}
	}
	return fs
}

func configureSubcommandFlagSet(fs *flag.FlagSet, args []string, stderr io.Writer) {
	if stderr == nil || argsWantJSON(args) || argsWantJSON(os.Args[1:]) {
		fs.SetOutput(io.Discard)
		return
	}
	fs.SetOutput(stderr)
}

func parseCLIFlags(fs *flag.FlagSet, args []string) ([]string, error) {
	fs.SetOutput(io.Discard)
	pos, err := parseFlagsBeforeDashDash(fs, args)
	if err != nil {
		return nil, usageError(err)
	}
	return pos, nil
}

// argsWantJSON inspects raw CLI arguments (before "--") to detect whether the
// caller passed --json / -json so error reporting emits structured JSON even
// when command dispatch or daemon connection fails early.
func argsWantJSON(args []string) bool {
	want := false
	for _, a := range args {
		if a == "--" {
			break
		}
		switch a {
		case "--json", "-json", "--json=true", "-json=true", "--json=1", "-json=1":
			want = true
		case "--json=false", "-json=false", "--json=0", "-json=0":
			want = false
		}
	}
	return want
}

func classifyCLIError(err error) (exitCode int, errCode string, msg string, quiet bool) {
	if err == nil || errors.Is(err, flag.ErrHelp) {
		return exitOK, "", "", true
	}
	if exitErr, ok := errors.AsType[*exitCodeError](err); ok {
		if exitErr.msg == "" {
			return exitErr.code, "", "", true
		}
		if exitErr.code == exitWaitTimeout {
			return exitWaitTimeout, errCodeTimeout, exitErr.msg, false
		}
		return exitErr.code, errCodeOperational, exitErr.msg, false
	}
	if nf, ok := errors.AsType[*notFoundError](err); ok {
		return exitNotFound, errCodeNotFound, nf.Error(), false
	}
	if errors.Is(err, keychain.ErrNotFound) {
		return exitNotFound, errCodeNotFound, err.Error(), false
	}
	if typed, ok := errors.AsType[*cliTypedError](err); ok {
		return typed.exitCode, typed.errCode, typed.Error(), false
	}
	if client.Unreachable(err) {
		return exitUnreachable, errCodeUnreachable, err.Error(), false
	}
	if coded, ok := errors.AsType[*protocol.CodedError](err); ok {
		switch coded.Code {
		case errCodeNotFound, protocol.CodeNotListed, protocol.CodeNotInstalled, protocol.CodeNoPlugin:
			return exitNotFound, errCodeNotFound, err.Error(), false
		default:
			if coded.Code != "" {
				return exitOperational, coded.Code, err.Error(), false
			}
		}
	}

	raw := err.Error()
	lower := strings.ToLower(raw)
	switch {
	case isUsageErrorMessage(lower):
		return exitUsage, errCodeUsage, raw, false
	case isNotFoundErrorMessage(lower):
		return exitNotFound, errCodeNotFound, raw, false
	default:
		return exitOperational, errCodeOperational, raw, false
	}
}

func isUsageErrorMessage(lower string) bool {
	for _, prefix := range []string{
		"flag provided but not defined:",
		"flag needs an argument:",
		"invalid value ",
		"invalid boolean value ",
		"invalid -",
		"unknown command ",
		"unknown flag ",
		"unexpected argument",
		"unexpected positional argument",
		"unsupported capture format ",
		"usage:",
	} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	if strings.HasPrefix(lower, "unknown ") && (strings.Contains(lower, " subcommand ") ||
		strings.Contains(lower, " command ") ||
		strings.Contains(lower, " action ") ||
		strings.Contains(lower, " shell ")) {
		return true
	}
	if hasCLICommandPrefix(lower) {
		for _, sub := range []string{
			" takes no arguments",
			" takes no positional arguments",
			" takes no text arguments",
			" needs a ",
			" needs an ",
			" needs text",
			" takes a ",
			" takes one ",
			"must be non-negative",
			"must be >= 0",
		} {
			if strings.Contains(lower, sub) {
				return true
			}
		}
	}
	return false
}

func hasCLICommandPrefix(lower string) bool {
	first, _, ok := strings.Cut(strings.TrimSpace(lower), " ")
	if !ok || first == "" {
		return false
	}
	first = strings.TrimSuffix(first, ":")
	return first == "mako" || findCommand(cliCommandCatalog, first) != nil
}

func stripRemoteRPCWrapper(lower string) string {
	s := strings.TrimSpace(lower)
	// Strip at most two leading "remote: " transport wrappers (local daemon + one forwarded peer hop).
	for range 2 {
		next, ok := strings.CutPrefix(s, "remote: ")
		if !ok {
			break
		}
		s = strings.TrimSpace(next)
	}
	return s
}

func isNotFoundErrorMessage(lower string) bool {
	s := stripRemoteRPCWrapper(lower)
	for _, prefix := range []string{
		"unknown session ",
		"resume move: unknown session ",
		"unknown node ",
		"unknown ssh host ",
		"unknown agent ",
		"unknown meta prompt",
		"unknown plugin ",
		"resolve worktree leftover: unknown token ",
		"no routine has the id ",
	} {
		if strings.HasPrefix(s, prefix) {
			return true
		}
	}
	if strings.HasPrefix(s, `no session "`) && strings.HasSuffix(s, " runs on this node") {
		return true
	}
	if strings.HasPrefix(s, `no agent "`) && strings.HasSuffix(s, " on this node") {
		return true
	}
	if strings.HasPrefix(s, `agent "`) && strings.Contains(s, `" has no profile "`) && strings.HasSuffix(s, `"`) {
		return true
	}
	for _, prefix := range []string{
		"meta prompt ",
		"promotion token ",
	} {
		if strings.HasPrefix(s, prefix) && strings.HasSuffix(s, " not found") {
			return true
		}
	}
	return false
}

// renderCLIError formats err onto stderr (either structured single-line JSON
// when asJSON is true, or "mako: <msg>" human output) and returns the exit code.
func renderCLIError(stderr io.Writer, err error, asJSON bool) int {
	code, errCode, msg, quiet := classifyCLIError(err)
	if quiet || code == exitOK {
		return code
	}
	cleanMsg := protocol.Printable(msg)
	if asJSON {
		line, jerr := json.Marshal(cliJSONError{
			Error:    cleanMsg,
			Code:     errCode,
			ExitCode: code,
		})
		if jerr == nil && stderr != nil {
			_, _ = fmt.Fprintln(stderr, string(line))
			return code
		}
	}
	if stderr != nil && cleanMsg != "" {
		_, _ = fmt.Fprintln(stderr, "mako:", cleanMsg)
	}
	return code
}
