package device

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ironpark/mako/internal/sys/safeexec"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

// ADB lends the Android devices and emulators of the node's adb server. A
// borrower's adb client talks to the server through mako, which answers
// it as a server with that one device: it lists that device alone, sends
// to it what the client meant for any device, refuses another, and keeps
// the client from stopping the server, which other programs use. See
// docs/devices.md.
type ADB struct {
	// Server is the adb server's address, host:port; empty is 127.0.0.1
	// at ANDROID_ADB_SERVER_PORT, or 5037.
	Server string

	// DenyLoopbackPort, when non-nil, reports whether a borrower-side
	// loopback TCP port is forbidden as a reverse-forward destination.
	DenyLoopbackPort func(port int) bool

	mu      sync.Mutex
	started time.Time // when this last tried to start the server; guarded by mu
	gate    safeexec.StartGate
}

// adbDial is how long reaching the adb server takes at most, and
// adbStartEvery how often List tries to start one that is not running.
const (
	adbDial       = 5 * time.Second
	adbStartEvery = 30 * time.Second
)

func (a *ADB) Exclusive() bool { return false }

func (a *ADB) addr() string {
	if a.Server != "" {
		return a.Server
	}
	return net.JoinHostPort("127.0.0.1", cmp.Or(os.Getenv("ANDROID_ADB_SERVER_PORT"), "5037"))
}

// errNoServer is no adb server answering.
var errNoServer = errors.New("no adb server is running")

func (a *ADB) dial(ctx context.Context) (net.Conn, error) {
	d := net.Dialer{Timeout: adbDial}
	conn, err := d.DialContext(ctx, "tcp", a.addr())
	if err != nil {
		return nil, fmt.Errorf("%w at %s: %v", errNoServer, a.addr(), err)
	}
	return conn, nil
}

// query asks the server a host request that answers with one message.
func (a *ADB) query(ctx context.Context, req string) (string, error) {
	conn, err := a.dial(ctx)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	if err := writeMessage(conn, req); err != nil {
		return "", err
	}
	if err := readStatus(conn); err != nil {
		return "", err
	}
	return readMessage(conn)
}

// List asks the server for its devices, and starts it first if it is not
// running and this node's adb is the default one.
func (a *ADB) List(ctx context.Context) ([]*protocol.Device, error) {
	version, err := a.query(ctx, "host:version")
	if errors.Is(err, errNoServer) && a.start(ctx) {
		version, err = a.query(ctx, "host:version")
	}
	if errors.Is(err, errNoServer) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	list, err := a.query(ctx, "host:devices-l")
	if err != nil {
		return nil, err
	}
	devices := parseDevices(list)
	if v, err := strconv.ParseUint(version, 16, 32); err == nil {
		for _, d := range devices {
			d.Attrs["adb_version"] = strconv.FormatUint(v, 10)
		}
	}
	return devices, nil
}

// start runs `adb start-server`, at most every adbStartEvery, when the
// server is the default one; it reports whether it ran.
func (a *ADB) start(ctx context.Context) bool {
	if a.Server != "" {
		return false
	}
	a.mu.Lock()
	due := time.Since(a.started) >= adbStartEvery
	if due {
		a.started = time.Now()
	}
	a.mu.Unlock()
	if !due {
		return false
	}
	adb, err := findADB()
	if err != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, adb, "start-server")
	if cmd.Err != nil || !a.gate.Allow(cmd.Path) {
		return false
	}
	err = safeexec.Run(cmd)
	a.gate.Record(cmd.Path, err)
	return err == nil
}

// findADB is where this node's adb is: in the SDK ANDROID_HOME or
// ANDROID_SDK_ROOT names, else on the PATH, else where Android Studio puts
// the SDK.
func findADB() (string, error) {
	for _, env := range []string{"ANDROID_HOME", "ANDROID_SDK_ROOT"} {
		if v := os.Getenv(env); v != "" {
			if p, err := exec.LookPath(filepath.Join(v, "platform-tools", "adb")); err == nil {
				return p, nil
			}
		}
	}
	return safeexec.FindBinary("adb",
		"Library/Android/sdk/platform-tools",       // macOS
		"Android/Sdk/platform-tools",               // Linux
		"AppData/Local/Android/Sdk/platform-tools") // Windows
}

// parseDevices reads `host:devices-l`: a line a device, its serial and
// state, then key:value pairs.
func parseDevices(list string) []*protocol.Device {
	var out []*protocol.Device
	for line := range strings.Lines(list) {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		d := &protocol.Device{Kind: protocol.DeviceADB, Serial: f[0], State: f[1]}
		props := map[string]string{}
		for _, kv := range f[2:] {
			if k, v, ok := strings.Cut(kv, ":"); ok {
				props[k] = v
			}
		}
		d.Name = strings.ReplaceAll(cmp.Or(props["model"], props["product"], d.Serial), "_", " ")
		d.Attrs = map[string]string{}
		if id := props["transport_id"]; id != "" {
			d.Attrs["transport_id"] = id
		}
		out = append(out, d)
	}
	return out
}

// transportID is the transport ID the server gives serial now.
func (a *ADB) transportID(ctx context.Context, serial string) (string, error) {
	list, err := a.query(ctx, "host:devices-l")
	if err != nil {
		return "", err
	}
	for _, d := range parseDevices(list) {
		if d.GetSerial() == serial {
			return d.GetAttrs()["transport_id"], nil
		}
	}
	return "", fmt.Errorf("%s is not attached", serial)
}

func (a *ADB) Env(addr string, dev *protocol.Device) map[string]string {
	env := map[string]string{
		"ADB_SERVER_SOCKET": "tcp:" + addr,
		"ANDROID_SERIAL":    dev.GetSerial(),
	}
	// Tools that find the server by its port alone, as Android Studio's
	// manually managed server does, look on localhost.
	if _, port, err := net.SplitHostPort(addr); err == nil {
		env["ANDROID_ADB_SERVER_PORT"] = port
	}
	return env
}

// adbVersion reads the protocol version from `adb version`: the last
// number of "Android Debug Bridge version 1.0.41".
var adbVersion = regexp.MustCompile(`Android Debug Bridge version \d+\.\d+\.(\d+)`)

// Check compares this node's adb with the device's server: an adb client
// that finds a server of another version stops it to start its own, which
// mako refuses, so the client fails.
func (a *ADB) Check(ctx context.Context, dev *protocol.Device) []string {
	theirs := dev.GetAttrs()["adb_version"]
	if theirs == "" {
		return nil
	}
	adb, err := findADB()
	if err != nil {
		return []string{"adb is not installed on this node; only tools that bring their own will reach the device"}
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, adb, "version")
	if cmd.Err != nil || !a.gate.Allow(cmd.Path) {
		return nil
	}
	out, err := safeexec.Output(cmd)
	a.gate.Record(cmd.Path, err)
	m := adbVersion.FindSubmatch(out)
	if err != nil || m == nil {
		return nil
	}
	if ours := string(m[1]); ours != theirs {
		return []string{fmt.Sprintf("this node's adb speaks version %s and the device's adb server %s: adb here will fail to use it, as it would stop that server to start its own, which mako refuses; use platform-tools of the same version on both nodes", ours, theirs)}
	}
	return nil
}

// Serve answers one connection of a borrower's adb client: it reads the
// client's request, changes it to be for serial, or refuses it, and from
// there carries the connection to the server, filtering the device lists
// the server sends back.
func (a *ADB) Serve(ctx context.Context, serial string, conn io.ReadWriteCloser) error {
	defer conn.Close()
	req, err := readMessage(conn)
	if err != nil {
		return err
	}
	p, err := planWithDeny(req, serial, func() (string, error) { return a.transportID(ctx, serial) }, a.DenyLoopbackPort)
	if err != nil {
		return writeFail(conn, "mako: "+err.Error())
	}
	server, err := a.dial(ctx)
	if err != nil {
		return writeFail(conn, "mako: "+err.Error())
	}
	defer server.Close()
	if p.selectFirst {
		// A device service asked of no transport goes to any device; it
		// is sent to serial's.
		if err := writeMessage(server, "host:transport:"+serial); err != nil {
			return err
		}
		if err := readStatus(server); err != nil {
			return writeFail(conn, err.Error())
		}
	}
	if err := writeMessage(server, p.req); err != nil {
		return err
	}
	if p.transportSelect {
		stop := context.AfterFunc(ctx, func() { conn.Close(); server.Close() })
		defer stop()
		if err := relayStatus(conn, server); err != nil {
			return err
		}
		if p.tport {
			if _, err := io.CopyN(conn, server, 8); err != nil {
				return err
			}
		}
		next, err := readMessage(conn)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		if err := validatePostTransport(next, a.DenyLoopbackPort); err != nil {
			return writeFail(conn, "mako: "+err.Error())
		}
		if err := writeMessage(server, next); err != nil {
			return err
		}
		return transport.Splice(ctx, conn, server)
	}
	if p.filter == nil {
		return transport.Splice(ctx, conn, server)
	}
	stop := context.AfterFunc(ctx, func() { conn.Close(); server.Close() })
	defer stop()
	if p.track {
		// A listing kept up to date ends when the client goes.
		go func() { _, _ = io.Copy(io.Discard, conn); server.Close() }()
	}
	if err := relayStatus(conn, server); err != nil {
		return err
	}
	for {
		msg, err := readMessage(server)
		if err != nil {
			if p.track {
				return nil
			}
			return err
		}
		if err := writeMessage(conn, p.filter(msg)); err != nil || !p.track {
			return err
		}
	}
}

// relayStatus passes the server's OKAY on to the client, or its FAIL as
// an error.
func relayStatus(client io.Writer, server io.Reader) error {
	if err := readStatus(server); err != nil {
		if f, ok := errors.AsType[failure](err); ok {
			_ = writeFail(client, string(f))
		}
		return err
	}
	_, err := io.WriteString(client, "OKAY")
	return err
}

// adbPlan is what to send the server for a client's request, and what to
// do with what comes back.
type adbPlan struct {
	req             string
	selectFirst     bool // select serial's transport first
	transportSelect bool // request selects a transport; validate the next message
	tport           bool // host:tport:* returns an 8-byte transport ID after OKAY
	// filter, when not nil, is applied to the message the server answers
	// with, or with track to each message it sends until it closes.
	filter func(string) string
	track  bool
}

// serverQueries are the host requests of no device that a client may send
// as they are, which ask the server of itself and change nothing. Any
// other, as connect, disconnect, pair or emulator, would act on the
// device's node beyond the device lent, and is refused.
var serverQueries = []string{"version", "host-features"}

// parseTCPPort parses a canonical "tcp:<port>" socket spec.
// When allowZero is false, port 0 is rejected.
func parseTCPPort(spec string, allowZero bool) (int, bool) {
	p, ok := strings.CutPrefix(spec, "tcp:")
	if !ok || len(p) == 0 || len(p) > 5 {
		return 0, false
	}
	if len(p) > 1 && p[0] == '0' {
		return 0, false
	}
	for i := range len(p) {
		if p[i] < '0' || p[i] > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(p)
	if err != nil || n > 65535 {
		return 0, false
	}
	if !allowZero && n == 0 {
		return 0, false
	}
	return n, true
}

func validPositiveInt(s string) bool {
	if len(s) == 0 || len(s) > 10 || s[0] == '0' {
		return false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	n, err := strconv.Atoi(s)
	return err == nil && n > 0
}

func validUnixSocketName(name string) bool {
	if len(name) == 0 || len(name) > 108 {
		return false
	}
	for i := range len(name) {
		c := name[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
			continue
		}
		switch c {
		case '.', '_', '-', '/', '@', '+':
			continue
		default:
			return false
		}
	}
	return true
}

// validDeviceEndpoint reports whether spec is a safe device-side ADB socket
// endpoint (never localfilesystem:, dev:, or host-scoped specs).
func validDeviceEndpoint(spec string, allowZeroTCP bool) bool {
	if _, ok := parseTCPPort(spec, allowZeroTCP); ok {
		return true
	}
	if name, ok := strings.CutPrefix(spec, "localabstract:"); ok {
		return validUnixSocketName(name)
	}
	if name, ok := strings.CutPrefix(spec, "localreserved:"); ok {
		return validUnixSocketName(name)
	}
	if pid, ok := strings.CutPrefix(spec, "jdwp:"); ok {
		return validPositiveInt(pid)
	}
	return false
}

// validWaitFor reports whether cmd is a standard ADB wait-for-* device state
// query (wait-for-[any-|usb-|local-]<state>).
func validWaitFor(cmd string) bool {
	rest, ok := strings.CutPrefix(cmd, "wait-for-")
	if !ok {
		return false
	}
	for _, prefix := range []string{"any-", "usb-", "local-"} {
		if trimmed, ok := strings.CutPrefix(rest, prefix); ok {
			rest = trimmed
			break
		}
	}
	switch rest {
	case "device", "recovery", "rescue", "sideload", "sideload-autoreboot", "bootloader", "disconnect":
		return true
	}
	return false
}

// validateForwardSpec validates "[norebind:]<local>;<remote>". The host-side
// local endpoint must be a TCP port (0..65535) and the device-side remote
// endpoint must be a safe device endpoint (never localfilesystem: or dev:).
func validateForwardSpec(spec string) error {
	rest, _ := strings.CutPrefix(spec, "norebind:")
	local, remote, ok := strings.Cut(rest, ";")
	if !ok {
		return fmt.Errorf("malformed forward spec %q", spec)
	}
	if _, ok := parseTCPPort(local, true); !ok {
		return fmt.Errorf("forward local endpoint must be a TCP port, not %q", local)
	}
	if !validDeviceEndpoint(remote, false) {
		return fmt.Errorf("forward remote endpoint %q is not allowed", remote)
	}
	return nil
}

// validateReverseRequest validates a reverse:* request. Any reverse:forward:
// must target a valid host TCP port (1..65535) and a safe device endpoint,
// never localfilesystem:, localabstract:, or dev: on the host.
func validateReverseRequest(req string) error {
	return validateReverseRequestWithDeny(req, nil)
}

func validateReverseRequestWithDeny(req string, denyLoopbackPort func(int) bool) error {
	svc, ok := strings.CutPrefix(req, "reverse:")
	if !ok {
		return fmt.Errorf("invalid reverse request %q", req)
	}
	switch {
	case svc == "list-forward", svc == "killforward-all":
		return nil
	case strings.HasPrefix(svc, "killforward:"):
		dev := strings.TrimPrefix(svc, "killforward:")
		if !validDeviceEndpoint(dev, false) {
			return fmt.Errorf("reverse killforward endpoint %q is not allowed", dev)
		}
		return nil
	case strings.HasPrefix(svc, "forward:"):
		spec := strings.TrimPrefix(svc, "forward:")
		rest, _ := strings.CutPrefix(spec, "norebind:")
		dev, host, ok := strings.Cut(rest, ";")
		if !ok {
			return fmt.Errorf("malformed reverse forward spec %q", spec)
		}
		if !validDeviceEndpoint(dev, true) {
			return fmt.Errorf("reverse forward device endpoint %q is not allowed", dev)
		}
		hostPort, ok := parseTCPPort(host, false)
		if !ok {
			return fmt.Errorf("reverse forward requires a TCP port, not %q", host)
		}
		if denyLoopbackPort != nil && denyLoopbackPort(hostPort) {
			return fmt.Errorf("reverse forward to loopback port %d is not allowed", hostPort)
		}
		return nil
	default:
		return fmt.Errorf("unsupported reverse request %q", req)
	}
}

// validateDeviceHostCmd checks that cmd is an explicitly safe per-device host
// command (the suffix after host-serial:<serial>:, host-usb:, host-local:,
// host-transport-id:<id>:, or a device-scoped host: request). It reports
// whether the response listing must be filtered to serial.
func validateDeviceHostCmd(cmd string) (filterLines bool, err error) {
	switch cmd {
	case "get-state", "get-serialno", "get-devpath", "features",
		"get-product", "get-model", "get-device":
		return false, nil
	case "list-forward":
		return true, nil
	case "killforward-all":
		return false, nil
	}
	if validWaitFor(cmd) {
		return false, nil
	}
	if local, ok := strings.CutPrefix(cmd, "killforward:"); ok {
		if _, ok := parseTCPPort(local, false); !ok {
			return false, fmt.Errorf("killforward requires a TCP port, not %q", local)
		}
		return false, nil
	}
	if spec, ok := strings.CutPrefix(cmd, "forward:"); ok {
		if err := validateForwardSpec(spec); err != nil {
			return false, err
		}
		return false, nil
	}
	return false, fmt.Errorf("host command %q is not allowed on a lent device", cmd)
}

// validatePostTransport validates the service request sent after selecting a
// transport on an ADB smart socket. AOSP adb still dispatches host:* and
// reverse:* commands after transport selection, so host-global commands,
// transport re-selection, and non-TCP reverse targets must be blocked.
func validatePostTransport(req string, denyLoopbackPort func(int) bool) error {
	if req == "" || strings.ContainsRune(req, 0) {
		return errors.New("empty or invalid adb request")
	}
	if strings.HasPrefix(req, "host-") {
		return fmt.Errorf("host request %q is not allowed after transport selection", req)
	}
	if cmd, ok := strings.CutPrefix(req, "host:"); ok {
		if spec, ok := strings.CutPrefix(cmd, "forward:"); ok {
			return validateForwardSpec(spec)
		}
		if local, ok := strings.CutPrefix(cmd, "killforward:"); ok {
			if _, ok := parseTCPPort(local, false); !ok {
				return fmt.Errorf("killforward requires a TCP port, not %q", local)
			}
			return nil
		}
		return fmt.Errorf("host request %q is not allowed after transport selection", req)
	}
	if strings.HasPrefix(req, "reverse:") {
		return validateReverseRequestWithDeny(req, denyLoopbackPort)
	}
	return nil
}

// plan is how a client's request goes to the server, as one for serial
// alone, or why it does not.
func plan(req, serial string, transportID func() (string, error)) (adbPlan, error) {
	return planWithDeny(req, serial, transportID, nil)
}

func planWithDeny(req, serial string, transportID func() (string, error), denyLoopbackPort func(int) bool) (adbPlan, error) {
	if req == "" || strings.ContainsRune(req, 0) {
		return adbPlan{}, errors.New("empty or invalid adb request")
	}
	if serial == "" {
		return adbPlan{}, errors.New("no device serial")
	}
	const hostSerial = "host-serial:"
	onSerial := func(rest string, filterLines bool) adbPlan {
		p := adbPlan{req: hostSerial + serial + ":" + rest}
		if filterLines {
			p.filter = keepLines(serial)
		}
		return p
	}
	sameID := func(id string, p adbPlan) (adbPlan, error) {
		if id == "" {
			return adbPlan{}, fmt.Errorf("transport %q is not the device lent, %s", id, serial)
		}
		ours, err := transportID()
		if err != nil {
			return adbPlan{}, err
		}
		if ours == "" || id != ours {
			return adbPlan{}, fmt.Errorf("transport %s is not the device lent, %s", id, serial)
		}
		return p, nil
	}
	notLent := fmt.Errorf("only %s is lent to this node", serial)

	switch req {
	case "host:kill":
		return adbPlan{}, errors.New("the adb server belongs to the device's node, and is not stopped from here")
	case "host:killforward-all":
		return adbPlan{}, errors.New("that would remove every device's forwards on the device's node; remove them one at a time")
	case "host:devices", "host:devices-l", "host:list-forward":
		return adbPlan{req: req, filter: keepLines(serial)}, nil
	case "host:track-devices", "host:track-devices-l":
		return adbPlan{req: req, filter: keepLines(serial), track: true}, nil
	case "host:track-devices-proto-binary":
		return adbPlan{req: req, filter: keepProto(serial), track: true}, nil
	case "host:transport:" + serial:
		return adbPlan{req: req, transportSelect: true}, nil
	case "host:tport:serial:" + serial:
		return adbPlan{req: req, transportSelect: true, tport: true}, nil
	case "host:transport-any", "host:transport-usb", "host:transport-local":
		return adbPlan{req: "host:transport:" + serial, transportSelect: true}, nil
	case "host:tport:any", "host:tport:usb", "host:tport:local":
		return adbPlan{req: "host:tport:serial:" + serial, transportSelect: true, tport: true}, nil
	}
	switch {
	case strings.HasPrefix(req, "host:track-devices"):
		return adbPlan{}, errors.New("this listing of devices is not filtered; use track-devices or its binary form")
	case strings.HasPrefix(req, "host:transport-id:"):
		id := strings.TrimPrefix(req, "host:transport-id:")
		return sameID(id, adbPlan{req: req, transportSelect: true})
	case strings.HasPrefix(req, "host:transport:"), strings.HasPrefix(req, "host:tport:"):
		return adbPlan{}, notLent
	case strings.HasPrefix(req, hostSerial+serial+":"):
		rest := strings.TrimPrefix(req, hostSerial+serial+":")
		filterLines, err := validateDeviceHostCmd(rest)
		if err != nil {
			return adbPlan{}, err
		}
		return onSerial(rest, filterLines), nil
	case strings.HasPrefix(req, hostSerial):
		return adbPlan{}, notLent
	case strings.HasPrefix(req, "host-usb:"), strings.HasPrefix(req, "host-local:"):
		_, rest, _ := strings.Cut(req, ":")
		filterLines, err := validateDeviceHostCmd(rest)
		if err != nil {
			return adbPlan{}, err
		}
		return onSerial(rest, filterLines), nil
	case strings.HasPrefix(req, "host-transport-id:"):
		id, rest, ok := strings.Cut(strings.TrimPrefix(req, "host-transport-id:"), ":")
		if !ok {
			return adbPlan{}, fmt.Errorf("%q names no request", req)
		}
		filterLines, err := validateDeviceHostCmd(rest)
		if err != nil {
			return adbPlan{}, err
		}
		p := adbPlan{req: req}
		if filterLines {
			p.filter = keepLines(serial)
		}
		return sameID(id, p)
	case strings.HasPrefix(req, "host-"):
		return adbPlan{}, fmt.Errorf("%s acts on the adb server of the device's node, which lends %s alone", req, serial)
	case strings.HasPrefix(req, "host:"):
		cmd := strings.TrimPrefix(req, "host:")
		if slices.Contains(serverQueries, cmd) {
			return adbPlan{req: req}, nil
		}
		filterLines, err := validateDeviceHostCmd(cmd)
		if err != nil {
			return adbPlan{}, fmt.Errorf("%s acts on the adb server of the device's node, which lends %s alone: %w", req, serial, err)
		}
		return onSerial(cmd, filterLines), nil
	case strings.HasPrefix(req, "reverse:"):
		if err := validateReverseRequestWithDeny(req, denyLoopbackPort); err != nil {
			return adbPlan{}, err
		}
		return adbPlan{req: req, selectFirst: true}, nil
	}
	return adbPlan{req: req, selectFirst: true}, nil
}

// keepLines keeps the lines of a listing that are serial's: those whose
// first field it is.
func keepLines(serial string) func(string) string {
	return func(list string) string {
		var b strings.Builder
		for line := range strings.Lines(list) {
			if f := strings.Fields(line); len(f) > 0 && f[0] == serial {
				b.WriteString(line)
			}
		}
		return b.String()
	}
}
