package device

import (
	"bytes"
	"context"
	"net"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protowire"

	"github.com/ironpark/mako/internal/mesh/device/adbfake"
)

// Every request a client may make is sent for the device lent, or
// refused.
func TestARequestGoesToTheDeviceLentAlone(t *testing.T) {
	tid := func() (string, error) { return "3", nil }
	for _, c := range []struct {
		req, want string
		refused   bool
		first     bool
	}{
		{req: "host:version", want: "host:version"},
		{req: "host:kill", refused: true},
		{req: "host:killforward-all", refused: true},
		{req: "host:transport-any", want: "host:transport:S1"},
		{req: "host:transport-usb", want: "host:transport:S1"},
		{req: "host:tport:any", want: "host:tport:serial:S1"},
		{req: "host:transport:S1", want: "host:transport:S1"},
		{req: "host:transport:S2", refused: true},
		{req: "host:tport:serial:S2", refused: true},
		{req: "host:transport-id:3", want: "host:transport-id:3"},
		{req: "host:transport-id:4", refused: true},
		{req: "host-serial:S1:get-state", want: "host-serial:S1:get-state"},
		{req: "host-serial:S10:get-state", refused: true},
		{req: "host-serial:S2:forward:tcp:1;tcp:2", refused: true},
		{req: "host-usb:get-serialno", want: "host-serial:S1:get-serialno"},
		{req: "host-transport-id:3:features", want: "host-transport-id:3:features"},
		{req: "host-transport-id:9:features", refused: true},
		{req: "host:get-state", want: "host-serial:S1:get-state"},
		{req: "host:forward:tcp:8000;tcp:8000", refused: true},
		{req: "host:wait-for-any-device", want: "host-serial:S1:wait-for-any-device"},
		{req: "host:host-features", want: "host:host-features"},
		{req: "host:track-devices-proto-text", refused: true},
		{req: "host:connect:10.0.0.9:5555", refused: true},
		{req: "host:disconnect:", refused: true},
		{req: "host:pair:123456:10.0.0.9:37000", refused: true},
		{req: "host:emulator:5554", refused: true},
		{req: "host:mdns:services", refused: true},
		{req: "shell:ls", want: "shell:ls", first: true},
	} {
		p, err := plan(c.req, "S1", tid)
		if c.refused {
			if err == nil {
				t.Errorf("%s: sent as %q", c.req, p.req)
			}
			continue
		}
		if err != nil || p.req != c.want || p.selectFirst != c.first {
			t.Errorf("%s: %+v, %v; want %q", c.req, p, err, c.want)
		}
	}
}

func TestListingsKeepTheDeviceLent(t *testing.T) {
	list := "S1\tdevice\nS10\tdevice\nemulator-5554          device product:x transport_id:2\n"
	if got := keepLines("S1")(list); got != "S1\tdevice\n" {
		t.Errorf("text: %q", got)
	}
	device := func(serial string) []byte {
		var d []byte
		d = protowire.AppendTag(d, 1, protowire.BytesType)
		d = protowire.AppendString(d, serial)
		d = protowire.AppendTag(d, 2, protowire.VarintType)
		return protowire.AppendVarint(d, 2)
	}
	var msg []byte
	for _, s := range []string{"S0", "S1", "S2"} {
		msg = protowire.AppendTag(msg, 1, protowire.BytesType)
		msg = protowire.AppendBytes(msg, device(s))
	}
	got := keepProto("S1")(string(msg))
	if len(got) == 0 || protoSerial([]byte(got)[2:]) != "S1" || strings.Contains(got, "S0") || strings.Contains(got, "S2") {
		t.Errorf("binary: %q", got)
	}
	if keepProto("S1")("\xff\xff") != "" {
		t.Error("a listing that does not parse kept something")
	}
}

// A client of the proxy sees one device of the server's two, reaches it
// as any device, and does not stop the server.
func TestAClientSeesTheDeviceLentAlone(t *testing.T) {
	srv := adbfake.Start(t, "S0", "S1")
	a := &ADB{Server: srv.Addr}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	list, err := a.List(ctx)
	if err != nil || len(list) != 2 || list[1].GetSerial() != "S1" || list[1].GetName() != "Model 1" || list[1].GetAttrs()["adb_version"] != "41" {
		t.Fatalf("listed %v, %v", list, err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go a.Serve(ctx, "S1", conn)
		}
	}()
	addr := ln.Addr().String()
	for _, c := range []struct {
		reqs []string
		want string
	}{
		{[]string{"host:devices"}, "OKAY000aS1\tdevice\n"},
		{[]string{"host:transport-any", "shell:echo"}, "OKAYOKAYS1:echo"},
		{[]string{"shell:id"}, "OKAYS1:id"}, // the proxy chose the transport, and took its OKAY,
		{[]string{"host:get-state"}, "OKAY0006device"},
		{[]string{"host:transport:S0", "shell:id"}, "FAIL"},
		{[]string{"host:kill"}, "FAIL"},
	} {
		got, err := adbfake.Request(addr, c.reqs...)
		if c.want == "FAIL" {
			err = nil // refused, and closed before the rest of what was sent was read
		}
		if err != nil || !strings.HasPrefix(got, c.want) {
			t.Errorf("%v: %q, %v; want %q", c.reqs, got, err, c.want)
		}
	}
	// A listing kept up to date is filtered as it comes, until the client
	// goes.
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := writeMessage(conn, "host:track-devices"); err != nil {
		t.Fatal(err)
	}
	if err := readStatus(conn); err != nil {
		t.Fatal(err)
	}
	if msg, err := readMessage(conn); err != nil || msg != "S1\tdevice\n" {
		t.Errorf("track-devices: %q, %v", msg, err)
	}

	if srv.Killed() {
		t.Error("the server was stopped")
	}
	if slices.Contains(srv.Requests(), "host:transport:S0") {
		t.Error("a request for another device reached the server")
	}
}

func TestPlanRejectsHostCommandInjection(t *testing.T) {
	tid := func() (string, error) { return "3", nil }
	emptyTID := func() (string, error) { return "", nil }

	rejected := []string{
		// Host-global commands smuggled via host-serial:<serial>:
		"host-serial:S1:kill",
		"host-serial:S1:disconnect",
		"host-serial:S1:disconnect:",
		"host-serial:S1:disconnect:1.2.3.4:5555",
		"host-serial:S1:connect:1.2.3.4:5555",
		"host-serial:S1:devices",
		"host-serial:S1:devices-l",
		"host-serial:S1:track-devices",
		"host-serial:S1:start-server",
		"host-serial:S1:pair:123456:1.2.3.4:5555",
		"host-serial:S1:mdns:services",
		"host-serial:S1:reconnect",
		"host-serial:S1:host:kill",
		"host-serial:S1:emulator:5554",
		"host-serial:S1:unknown-cmd",
		// Forward/killforward commands are borrower-local (adbLent) and must
		// never be accepted on the lender proxy.
		"host-serial:S1:killforward-all",
		"host-serial:S1:killforward:tcp:8080",
		"host-serial:S1:forward:tcp:0;tcp:8080",
		"host-serial:S1:forward:norebind:tcp:1234;localabstract:chrome_devtools_remote",
		"host-serial:S1:forward:tcp:1234;jdwp:42",
		"host-usb:forward:tcp:1234;tcp:5678",
		"host-usb:killforward-all",
		"host-local:killforward:tcp:8080",
		"host-transport-id:3:forward:tcp:1234;tcp:5678",
		"host-transport-id:3:killforward:tcp:8080",
		"host-transport-id:3:killforward-all",
		"host:forward:tcp:1234;tcp:5678",
		"host:killforward:tcp:8080",
		// Unsafe forward/killforward specs via host-serial:<serial>:
		"host-serial:S1:forward:tcp:1234;localfilesystem:/tmp/x",
		"host-serial:S1:forward:localfilesystem:/tmp/x;tcp:1234",
		"host-serial:S1:forward:norebind:tcp:1234;localfilesystem:/tmp/x",
		"host-serial:S1:forward:norebind:localfilesystem:/tmp/x;tcp:1234",
		"host-serial:S1:forward:localabstract:foo;tcp:1234",
		"host-serial:S1:forward:dev:/dev/null;tcp:1234",
		"host-serial:S1:forward:tcp:1234;dev:/dev/null",
		"host-serial:S1:forward:tcp:1234;tcp:0",
		"host-serial:S1:forward:tcp:-1;tcp:1234",
		"host-serial:S1:forward:tcp:99999;tcp:1234",
		"host-serial:S1:forward:tcp:+1234;tcp:1234",
		"host-serial:S1:forward:tcp:01234;tcp:1234",
		"host-serial:S1:forward:tcp:1234;tcp:5678;extra",
		"host-serial:S1:killforward:localfilesystem:/tmp/x",
		"host-serial:S1:killforward:tcp:0",
		"host-serial:S1:killforward:tcp:99999",
		// Host-global commands via host-usb:, host-local:, host-transport-id:
		"host-usb:kill",
		"host-usb:disconnect",
		"host-usb:connect:1.2.3.4:5555",
		"host-usb:devices",
		"host-usb:start-server",
		"host-usb:forward:localfilesystem:/tmp/x;tcp:1234",
		"host-local:kill",
		"host-local:disconnect",
		"host-local:connect:1.2.3.4:5555",
		"host-local:devices",
		"host-local:start-server",
		"host-transport-id:1:kill",
		"host-transport-id:3:kill",
		"host-transport-id:3:disconnect",
		"host-transport-id:3:connect:1.2.3.4:5555",
		"host-transport-id:3:devices",
		"host-transport-id:3:start-server",
		"host-transport-id:3:forward:localfilesystem:/tmp/x;tcp:1234",
		"host-transport-id:3:forward:tcp:1234;localfilesystem:/tmp/x",
		// Unscoped host: edge cases & unknown host- prefixes
		"host:reconnect",
		"host:start-server",
		"host:wait-for-kill",
		"host:wait-for-device:kill",
		"host:wait-for-any-any-device",
		"host:forward:tcp:1234;localfilesystem:/tmp/x",
		"host:forward:localfilesystem:/tmp/x;tcp:1234",
		"host:killforward:localfilesystem:/tmp/x",
		"host-evil:kill",
		"host-serial:S1:get-state\x00kill",
		"",
		// Direct reverse:forward with non-TCP host target (bypasses transport prefix)
		"reverse:forward:tcp:9998;localfilesystem:/tmp/daemon.sock",
		"reverse:forward:norebind:tcp:9998;localfilesystem:/tmp/daemon.sock",
		"reverse:forward:tcp:9998;localabstract:foo",
		"reverse:forward:tcp:9998;tcp:0",
		"reverse:forward:tcp:9998;tcp:-1",
		"reverse:forward:tcp:9998;tcp:99999",
		"reverse:unknown",
	}
	for _, req := range rejected {
		p, err := plan(req, "S1", tid)
		if err == nil {
			t.Errorf("plan(%q) unexpectedly succeeded: %+v", req, p)
		}
	}

	// Empty transport ID must never match an empty server transport_id.
	for _, req := range []string{"host:transport-id:", "host-transport-id::get-state"} {
		if p, err := plan(req, "S1", emptyTID); err == nil {
			t.Errorf("plan(%q) with empty transport_id succeeded: %+v", req, p)
		}
	}

	allowed := []struct {
		req         string
		want        string
		wantFilter  bool
		wantSelect  bool
		wantTSelect bool
	}{
		{req: "host-serial:S1:get-state", want: "host-serial:S1:get-state"},
		{req: "host-serial:S1:get-serialno", want: "host-serial:S1:get-serialno"},
		{req: "host-serial:S1:get-devpath", want: "host-serial:S1:get-devpath"},
		{req: "host-serial:S1:features", want: "host-serial:S1:features"},
		{req: "host-serial:S1:get-product", want: "host-serial:S1:get-product"},
		{req: "host-serial:S1:get-model", want: "host-serial:S1:get-model"},
		{req: "host-serial:S1:get-device", want: "host-serial:S1:get-device"},
		{req: "host-serial:S1:wait-for-device", want: "host-serial:S1:wait-for-device"},
		{req: "host-serial:S1:wait-for-recovery", want: "host-serial:S1:wait-for-recovery"},
		{req: "host-serial:S1:wait-for-sideload", want: "host-serial:S1:wait-for-sideload"},
		{req: "host-serial:S1:wait-for-bootloader", want: "host-serial:S1:wait-for-bootloader"},
		{req: "host-serial:S1:wait-for-disconnect", want: "host-serial:S1:wait-for-disconnect"},
		{req: "host-serial:S1:wait-for-any-device", want: "host-serial:S1:wait-for-any-device"},
		{req: "host-serial:S1:wait-for-usb-device", want: "host-serial:S1:wait-for-usb-device"},
		{req: "host-serial:S1:wait-for-local-recovery", want: "host-serial:S1:wait-for-local-recovery"},
		{req: "host-serial:S1:list-forward", want: "host-serial:S1:list-forward", wantFilter: true},
		{req: "host-usb:get-state", want: "host-serial:S1:get-state"},
		{req: "host-usb:list-forward", want: "host-serial:S1:list-forward", wantFilter: true},
		{req: "host-local:features", want: "host-serial:S1:features"},
		{req: "host-transport-id:3:features", want: "host-transport-id:3:features"},
		{req: "host-transport-id:3:list-forward", want: "host-transport-id:3:list-forward", wantFilter: true},
		{req: "host:transport:S1", want: "host:transport:S1", wantTSelect: true},
		{req: "host:tport:serial:S1", want: "host:tport:serial:S1", wantTSelect: true},
		{req: "host:transport-id:3", want: "host:transport-id:3", wantTSelect: true},
		{req: "shell:id", want: "shell:id", wantSelect: true},
	}
	for _, tc := range allowed {
		p, err := plan(tc.req, "S1", tid)
		if err != nil {
			t.Errorf("plan(%q) unexpectedly failed: %v", tc.req, err)
			continue
		}
		if p.req != tc.want || (p.filter != nil) != tc.wantFilter || p.selectFirst != tc.wantSelect || p.transportSelect != tc.wantTSelect {
			t.Errorf("plan(%q) = %+v (filter=%v); want req=%q filter=%v selectFirst=%v transportSelect=%v",
				tc.req, p, p.filter != nil, tc.want, tc.wantFilter, tc.wantSelect, tc.wantTSelect)
		}
	}
}

func TestADBServeRejectsHostAndPostTransportInjection(t *testing.T) {
	srv := adbfake.Start(t, "S0", "S1")
	a := &ADB{Server: srv.Addr}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go a.Serve(ctx, "S1", conn)
		}
	}()
	addr := ln.Addr().String()

	for _, tc := range []struct {
		name string
		reqs []string
		want string
	}{
		{"host-serial kill", []string{"host-serial:S1:kill"}, "FAIL"},
		{"host-serial forward", []string{"host-serial:S1:forward:tcp:8080;tcp:8080"}, "FAIL"},
		{"host-serial killforward", []string{"host-serial:S1:killforward:tcp:8080"}, "FAIL"},
		{"host-serial killforward-all", []string{"host-serial:S1:killforward-all"}, "FAIL"},
		{"host-usb kill", []string{"host-usb:kill"}, "FAIL"},
		{"host-local kill", []string{"host-local:kill"}, "FAIL"},
		{"host-transport-id kill", []string{"host-transport-id:2:kill"}, "FAIL"},
		{"post-transport host:kill", []string{"host:transport:S1", "host:kill"}, "OKAYFAIL"},
		{"post-transport host:forward", []string{"host:transport:S1", "host:forward:tcp:8080;tcp:8080"}, "OKAYFAIL"},
		{"post-transport host:killforward", []string{"host:transport:S1", "host:killforward:tcp:8080"}, "OKAYFAIL"},
		{"post-transport switch serial", []string{"host:transport:S1", "host:transport:S0", "shell:id"}, "OKAYFAIL"},
		{"post-transport reverse localfilesystem", []string{"host:transport:S1", "reverse:forward:tcp:9998;localfilesystem:/tmp/daemon.sock"}, "OKAYFAIL"},
		{"direct reverse localfilesystem", []string{"reverse:forward:tcp:9998;localfilesystem:/tmp/daemon.sock"}, "FAIL"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, _ := adbfake.Request(addr, tc.reqs...)
			if !strings.HasPrefix(got, tc.want) {
				t.Errorf("%v: got %q, want prefix %q", tc.reqs, got, tc.want)
			}
		})
	}
	if srv.Killed() {
		t.Error("adb server was killed")
	}
	for _, r := range srv.Requests() {
		if strings.Contains(r, "localfilesystem:") || r == "host:transport:S0" || strings.HasSuffix(r, ":kill") ||
			strings.Contains(r, ":forward:") || strings.Contains(r, ":killforward") {
			t.Errorf("forbidden request reached adb server: %q", r)
		}
	}
}

func FuzzPlan(f *testing.F) {
	seeds := []string{
		"",
		"host:version",
		"host:kill",
		"host:disconnect:",
		"host:connect:1.2.3.4:5555",
		"host:devices",
		"host:start-server",
		"host:reconnect",
		"host:transport:S1",
		"host:transport:S2",
		"host:transport-id:3",
		"host:tport:serial:S1",
		"host-serial:S1:kill",
		"host-serial:S1:disconnect",
		"host-serial:S1:connect:1.2.3.4:5555",
		"host-serial:S1:devices",
		"host-serial:S1:start-server",
		"host-serial:S1:get-state",
		"host-serial:S1:wait-for-disconnect",
		"host-serial:S1:list-forward",
		"host-serial:S1:killforward:tcp:1234",
		"host-serial:S1:forward:tcp:1234;tcp:5678",
		"host-serial:S1:forward:tcp:1234;localfilesystem:/tmp/x",
		"host-serial:S1:forward:localfilesystem:/tmp/x;tcp:1234",
		"host-serial:S1:forward:norebind:tcp:0;localabstract:app",
		"host-usb:kill",
		"host-local:kill",
		"host-transport-id:3:kill",
		"host-transport-id:1:kill",
		"host-transport-id:3:features",
		"host-evil:kill",
		"reverse:forward:tcp:9998;localfilesystem:/tmp/daemon.sock",
		"reverse:forward:tcp:9998;tcp:8080",
		"shell:id",
	}
	for _, s := range seeds {
		f.Add(s)
	}
	tid := func() (string, error) { return "3", nil }
	allowedHostExact := map[string]bool{
		"version":                    true,
		"host-features":              true,
		"devices":                    true,
		"devices-l":                  true,
		"list-forward":               true,
		"track-devices":              true,
		"track-devices-l":            true,
		"track-devices-proto-binary": true,
		"transport:S1":               true,
		"tport:serial:S1":            true,
		"transport-id:3":             true,
	}
	f.Fuzz(func(t *testing.T, req string) {
		p, err := plan(req, "S1", tid)
		if err != nil {
			return
		}
		if strings.ContainsRune(p.req, 0) {
			t.Fatalf("plan(%q) output contains NUL byte: %q", req, p.req)
		}
		if p.selectFirst {
			if strings.HasPrefix(p.req, "host:") || strings.HasPrefix(p.req, "host-") {
				t.Fatalf("plan(%q) selectFirst output has host prefix: %q", req, p.req)
			}
			if strings.HasPrefix(p.req, "reverse:") {
				if strings.Contains(p.req, "localfilesystem:") {
					t.Fatalf("plan(%q) smuggled localfilesystem in reverse: %q", req, p.req)
				}
				if err := validateReverseRequest(p.req); err != nil {
					t.Fatalf("plan(%q) produced invalid reverse request %q: %v", req, p.req, err)
				}
			}
			return
		}
		// Host-scoped plan: must never contain localfilesystem: anywhere,
		// and must match an explicitly safe host query or device-scoped command.
		if strings.Contains(p.req, "localfilesystem:") {
			t.Fatalf("plan(%q) smuggled localfilesystem: %q", req, p.req)
		}
		switch {
		case strings.HasPrefix(p.req, "host:"):
			cmd := strings.TrimPrefix(p.req, "host:")
			if !allowedHostExact[cmd] {
				t.Fatalf("plan(%q) produced non-allowlisted host: command %q", req, p.req)
			}
		case strings.HasPrefix(p.req, "host-serial:S1:"), strings.HasPrefix(p.req, "host-transport-id:3:"):
			var cmd string
			if rest, ok := strings.CutPrefix(p.req, "host-serial:S1:"); ok {
				cmd = rest
			} else {
				cmd = strings.TrimPrefix(p.req, "host-transport-id:3:")
			}
			if cmd == "kill" || cmd == "disconnect" || cmd == "start-server" || cmd == "reconnect" ||
				cmd == "devices" || cmd == "devices-l" || cmd == "killforward-all" ||
				strings.HasPrefix(cmd, "connect:") || strings.HasPrefix(cmd, "disconnect:") ||
				strings.HasPrefix(cmd, "pair:") || strings.HasPrefix(cmd, "mdns:") ||
				strings.HasPrefix(cmd, "forward:") || strings.HasPrefix(cmd, "killforward:") ||
				strings.HasPrefix(cmd, "host:") {
				t.Fatalf("plan(%q) smuggled forbidden host command %q in %q", req, cmd, p.req)
			}
			filterLines, err := validateDeviceHostCmd(cmd)
			if err != nil {
				t.Fatalf("plan(%q) produced invalid device host cmd %q: %v", req, p.req, err)
			}
			if filterLines && p.filter == nil {
				t.Fatalf("plan(%q) missed response filter for %q", req, p.req)
			}
		default:
			t.Fatalf("plan(%q) non-selectFirst output has unexpected prefix: %q", req, p.req)
		}
	})
}

func TestADBServeEnforcesDenyLoopbackPortOnReverseForward(t *testing.T) {
	srv := adbfake.Start(t, "S1")
	a := &ADB{
		Server: srv.Addr,
		DenyLoopbackPort: func(p int) bool {
			return p == 5037 || p == 18788
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go a.Serve(ctx, "S1", c)
		}
	}()
	addr := ln.Addr().String()

	for _, tc := range []struct {
		name string
		reqs []string
		want string
	}{
		{"direct reverse denied 5037", []string{"reverse:forward:tcp:9998;tcp:5037"}, "FAIL"},
		{"post-transport reverse denied 18788", []string{"host:transport:S1", "reverse:forward:tcp:9998;tcp:18788"}, "OKAYFAIL"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, _ := adbfake.Request(addr, tc.reqs...)
			if !strings.HasPrefix(got, tc.want) {
				t.Errorf("%v: got %q, want prefix %q", tc.reqs, got, tc.want)
			}
		})
	}
	for _, r := range srv.Requests() {
		if strings.HasPrefix(r, "reverse:") {
			t.Errorf("denied reverse request reached adb server: %q", r)
		}
	}
}

func isASCIIHex(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
}

func FuzzReadMessage(f *testing.F) {
	for _, seed := range [][]byte{
		{},
		[]byte("000"),
		[]byte("0000"),
		[]byte("0004OKAY"),
		[]byte("000chost:version"),
		[]byte("000aS1\tdevice\n"),
		[]byte("0010short"),
		[]byte("ffff"),
		[]byte("zzzzhello"),
		[]byte("+001a"),
		[]byte("-001a"),
		[]byte("0x01a"),
		[]byte("00_1a"),
		[]byte(" 001a"),
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		msg, err := readMessage(bytes.NewReader(data))
		if err != nil {
			return
		}
		if len(data) < 4 {
			t.Fatalf("readMessage succeeded on short frame %q", data)
		}
		for i := range 4 {
			if !isASCIIHex(data[i]) {
				t.Fatalf("readMessage accepted non-hex length byte %q in %q", data[i], data[:4])
			}
		}
		wantLen, parseErr := strconv.ParseUint(string(data[:4]), 16, 16)
		if parseErr != nil {
			t.Fatalf("unexpected parse error on validated hex header %q: %v", data[:4], parseErr)
		}
		if len(msg) > maxMessage || uint64(len(msg)) != wantLen {
			t.Fatalf("readMessage len = %d, want %d (max %d)", len(msg), wantLen, maxMessage)
		}
		if len(data) < 4+len(msg) || msg != string(data[4:4+len(msg)]) {
			t.Fatalf("readMessage payload mismatch for header %q", data[:4])
		}
		var buf bytes.Buffer
		if err := writeMessage(&buf, msg); err != nil {
			t.Fatalf("writeMessage failed on readMessage output (len=%d): %v", len(msg), err)
		}
		roundTrip, err := readMessage(&buf)
		if err != nil || roundTrip != msg {
			t.Fatalf("round-trip mismatch: got (%q, %v), want (%q, nil)", roundTrip, err, msg)
		}
	})
}

func FuzzValidatePostTransport(f *testing.F) {
	for _, seed := range []string{
		"",
		"shell:id",
		"sync:",
		"tcp:8080",
		"shell:id\x00extra",
		"host:kill",
		"host:version",
		"host:transport:S0",
		"host:forward:tcp:8080;tcp:8080",
		"host:killforward:tcp:8080",
		"host:killforward-all",
		"host-serial:S1:get-state",
		"host-usb:kill",
		"host-local:forward:tcp:1;tcp:2",
		"host-transport-id:3:features",
		"reverse:list-forward",
		"reverse:killforward-all",
		"reverse:killforward:tcp:8080",
		"reverse:killforward:localfilesystem:/tmp/x",
		"reverse:forward:tcp:9998;tcp:8080",
		"reverse:forward:norebind:tcp:0;tcp:5037",
		"reverse:forward:tcp:9998;tcp:18788",
		"reverse:forward:tcp:9998;localfilesystem:/tmp/daemon.sock",
		"reverse:forward:tcp:9998;localabstract:foo",
		"reverse:forward:tcp:9998;dev:/dev/null",
		"reverse:forward:tcp:9998;tcp:0",
		"reverse:forward:tcp:9998;tcp:08080",
		"reverse:forward:tcp:9998;tcp:70000",
		"reverse:unknown",
	} {
		f.Add(seed)
	}
	denyPort := func(p int) bool { return p == 5037 || p == 18788 }
	f.Fuzz(func(t *testing.T, req string) {
		err := validatePostTransport(req, denyPort)
		if err != nil {
			return
		}
		if req == "" || strings.ContainsRune(req, 0) {
			t.Fatalf("validatePostTransport accepted empty/NUL request %q", req)
		}
		if strings.HasPrefix(req, "host:") || strings.HasPrefix(req, "host-") {
			t.Fatalf("validatePostTransport accepted post-transport host request %q", req)
		}
		if svc, ok := strings.CutPrefix(req, "reverse:"); ok {
			if strings.Contains(svc, "localfilesystem:") || strings.Contains(svc, "dev:") {
				t.Fatalf("validatePostTransport accepted unsafe reverse endpoint in %q", req)
			}
			switch {
			case svc == "list-forward", svc == "killforward-all":
			case strings.HasPrefix(svc, "killforward:"):
				dev := strings.TrimPrefix(svc, "killforward:")
				if !validDeviceEndpoint(dev, false) {
					t.Fatalf("validatePostTransport accepted invalid reverse killforward %q", req)
				}
			case strings.HasPrefix(svc, "forward:"):
				spec := strings.TrimPrefix(svc, "forward:")
				rest, _ := strings.CutPrefix(spec, "norebind:")
				dev, host, cutOK := strings.Cut(rest, ";")
				if !cutOK || !validDeviceEndpoint(dev, true) {
					t.Fatalf("validatePostTransport accepted malformed reverse forward %q", req)
				}
				port, portOK := parseTCPPort(host, false)
				if !portOK || port < 1 || port > 65535 || denyPort(port) {
					t.Fatalf("validatePostTransport accepted forbidden reverse host target %q in %q", host, req)
				}
			default:
				t.Fatalf("validatePostTransport accepted unknown reverse command %q", req)
			}
		}
	})
}
