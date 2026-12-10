package spec

import (
	"net"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
)

func TestLaunchable(t *testing.T) {
	for _, tc := range []struct {
		name string
		a    Agent
		want bool
	}{
		{"command", Agent{Command: []string{"claude"}}, true},
		{"stdio ACP command", Agent{Protocol: ProtocolACP, Command: []string{"acp-agent"}}, true},
		{"endpoint-only ACP", Agent{Protocol: ProtocolACP, ACP: &ACPSettings{Transport: ACPTransportUnix, Endpoint: "/run/acp.sock"}}, true},
		{"nothing to run", Agent{}, false},
		{"stdio ACP with only an endpoint", Agent{Protocol: ProtocolACP, ACP: &ACPSettings{Endpoint: "http://127.0.0.1:1/acp"}}, false},
		{"HTTP ACP with no endpoint", Agent{Protocol: ProtocolACP, ACP: &ACPSettings{Transport: ACPTransportHTTP}}, false},
		{"PTY agent with an endpoint", Agent{ACP: &ACPSettings{Transport: ACPTransportHTTP, Endpoint: "http://127.0.0.1:1/acp"}}, false},
	} {
		if got := tc.a.Launchable(); got != tc.want {
			t.Errorf("%s: Launchable() = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// A configured built-in reached at an endpoint keeps no command, while one
// that is not launchable gets the built-in's.
func TestLookupKeepsAnEndpointOnlyBuiltin(t *testing.T) {
	remote := Agent{Protocol: ProtocolACP, ACP: &ACPSettings{Transport: ACPTransportHTTP, Endpoint: "http://127.0.0.1:9/acp"}}
	got, ok := Lookup("claude", map[string]Agent{"claude": remote})
	if !ok || len(got.Command) != 0 || !got.IsRemoteACP() {
		t.Fatalf("Lookup(endpoint-only claude) = %+v", got)
	}
	got, _ = Lookup("claude", map[string]Agent{"claude": {Model: "x"}})
	if len(got.Command) == 0 {
		t.Fatal("Lookup gave a command-less built-in no command")
	}
}

func TestConfinable(t *testing.T) {
	endpoint := &ACPSettings{Transport: ACPTransportHTTP, Endpoint: "http://127.0.0.1:9/acp"}
	boxed := Agent{Protocol: ProtocolACP, ACP: endpoint, Sandbox: SandboxWorkspace,
		Profiles: []Profile{{Name: "open", Sandbox: SandboxOff}, {Name: "inherits"}}}
	plain := Agent{Protocol: ProtocolACP, ACP: endpoint, Profiles: []Profile{{Name: "boxed", Sandbox: SandboxWorkspaceSSH}}}
	stdio := Agent{Protocol: ProtocolACP, Command: []string{"acp"}, Sandbox: SandboxWorkspace}
	for _, tc := range []struct {
		name    string
		a       Agent
		profile string
		want    bool
	}{
		{"endpoint with a sandbox", boxed, "", false},
		{"its profile turning it off", boxed, "open", true},
		{"its profile inheriting it", boxed, "inherits", false},
		{"endpoint without one", plain, "", true},
		{"its profile setting one", plain, "boxed", false},
		{"stdio with a sandbox", stdio, "", true},
	} {
		if got := tc.a.Confinable(tc.profile); got != tc.want {
			t.Errorf("%s: Confinable(%q) = %v, want %v", tc.name, tc.profile, got, tc.want)
		}
	}
}

func TestValidateProtocolRejectsRelativeUnixEndpoints(t *testing.T) {
	absSock := filepath.Join(t.TempDir(), "acp.sock")
	for _, transport := range []string{ACPTransportUnix, ACPTransportUnixHTTP} {
		for _, bad := range []string{
			"",
			"   ",
			"acp.sock",
			"./acp.sock",
			"../acp.sock",
			"sub/acp.sock",
			"unix://acp.sock",
			"unix://../acp.sock",
			"unix://",
		} {
			for _, cmd := range [][]string{nil, {"my-acp"}} {
				a := Agent{Protocol: ProtocolACP, Command: cmd, ACP: &ACPSettings{Transport: transport, Endpoint: bad}}
				if err := a.ValidateProtocol(); err == nil {
					t.Errorf("ValidateProtocol(%s %q cmd=%v) = nil, want error", transport, bad, cmd)
				}
			}
			a := Agent{Protocol: ProtocolACP, ACP: &ACPSettings{Transport: transport, Endpoint: bad}}
			if a.ACP.LocalEndpoint() {
				t.Errorf("LocalEndpoint(%s %q) = true, want false", transport, bad)
			}
		}
		for _, good := range []string{absSock, "unix://" + absSock} {
			a := Agent{Protocol: ProtocolACP, ACP: &ACPSettings{Transport: transport, Endpoint: good}}
			if err := a.ValidateProtocol(); err != nil {
				t.Errorf("ValidateProtocol(%s %q) = %v, want nil", transport, good, err)
			}
			if !a.ACP.LocalEndpoint() {
				t.Errorf("LocalEndpoint(%s %q) = false, want true", transport, good)
			}
		}
	}
}

func TestValidateProtocolAllowsHTTPWSDynamicPortWithCommand(t *testing.T) {
	for _, transport := range []string{ACPTransportHTTP, ACPTransportWS} {
		withCmd := Agent{
			Protocol: ProtocolACP,
			Command:  []string{"my-acp"},
			ACP:      &ACPSettings{Transport: transport},
		}
		if err := withCmd.ValidateProtocol(); err != nil {
			t.Errorf("ValidateProtocol(%s + command, empty endpoint) = %v, want nil", transport, err)
		}
		if !withCmd.Launchable() {
			t.Errorf("Launchable(%s + command, empty endpoint) = false, want true", transport)
		}

		noCmd := Agent{
			Protocol: ProtocolACP,
			ACP:      &ACPSettings{Transport: transport},
		}
		if err := noCmd.ValidateProtocol(); err != nil {
			t.Errorf("ValidateProtocol(%s, no command, empty endpoint) = %v, want nil", transport, err)
		}
		if noCmd.Launchable() {
			t.Errorf("Launchable(%s, no command, empty endpoint) = true, want false", transport)
		}
	}
}

func TestLocalEndpoint(t *testing.T) {
	absSock := filepath.Join(t.TempDir(), "acp.sock")
	for _, tc := range []struct {
		transport, endpoint string
		want                bool
	}{
		{ACPTransportUnix, absSock, true},
		{ACPTransportUnixHTTP, "unix://" + absSock, true},
		{ACPTransportUnix, "relative/acp.sock", false},
		{ACPTransportUnixHTTP, "unix://../acp.sock", false},
		{ACPTransportHTTP, "http://127.0.0.1:8080/acp", true},
		{ACPTransportHTTP, "http://127.8.9.10/acp", true},
		{ACPTransportHTTP, "http://localhost:8080/acp", false}, // a name: may resolve, or be proxied, elsewhere
		{ACPTransportHTTP, "http://LOCALHOST./acp", false},
		{ACPTransportHTTP, "https://[::1]:8443/acp", true},
		{ACPTransportHTTP, "http://[::ffff:127.0.0.1]:1/acp", true},
		{ACPTransportWS, "ws://127.0.0.1:9000/acp", true},
		{"websocket", "ws://[::1]/acp", true},
		{ACPTransportWS, "ws://localhost/acp", false},
		{ACPTransportHTTP, "http://10.0.0.5:8080/acp", false},
		{ACPTransportHTTP, "https://agent.example.com/acp", false},
		{ACPTransportHTTP, "http://127.0.0.1@agent.example.com/acp", false},
		{ACPTransportHTTP, "http://127.0.0.1.agent.example.com/acp", false},
		{ACPTransportHTTP, "http://localhost.agent.example.com/acp", false},
		{ACPTransportHTTP, "http://0.0.0.0:8080/acp", false},
		{ACPTransportHTTP, "127.0.0.1:8080", false},
		{ACPTransportHTTP, "http://%zz/", false},
		{ACPTransportWS, "wss://agent.example.com/acp", false},
		{ACPTransportStdio, "http://127.0.0.1/acp", false},
		{"bogus", absSock, false},
	} {
		s := &ACPSettings{Transport: tc.transport, Endpoint: tc.endpoint}
		if got := s.LocalEndpoint(); got != tc.want {
			t.Errorf("LocalEndpoint(%s %q) = %v, want %v", tc.transport, tc.endpoint, got, tc.want)
		}
	}
	if (*ACPSettings)(nil).LocalEndpoint() {
		t.Error("nil settings (stdio) reported a local endpoint")
	}
}

// LocalEndpoint lets an agent work in this machine's folders, so it must
// never call an endpoint local that the HTTP or WebSocket client would dial
// on another host. Its oracle reads the host with net.ParseIP instead, and
// accepts no name, which a resolver or proxy could send elsewhere.
func FuzzLocalEndpoint(f *testing.F) {
	for _, seed := range []string{
		"http://127.0.0.1:8080/acp",
		"http://localhost/acp",
		"ws://[::1]:9/acp",
		"http://[::1%25lo0]:9/acp",
		"http://[::ffff:127.0.0.1]/",
		"http://127.0.0.1@evil.example/",
		"http://evil.example#@127.0.0.1/",
		"http://evil.example?@127.0.0.1/",
		"http://127.0.0.1.evil.example/",
		"http://localhost%2eevil.example/",
		"http://127.1/",
		"http://0x7f000001/",
		"//127.0.0.1/acp",
		"127.0.0.1:80",
		"http://[127.0.0.1]/",
		"/run/acp.sock",
		"unix:///run/acp.sock",
		"../acp.sock",
		"unix://../acp.sock",
		"",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, endpoint string) {
		for _, transport := range []string{ACPTransportHTTP, ACPTransportWS} {
			if !(&ACPSettings{Transport: transport, Endpoint: endpoint}).LocalEndpoint() {
				continue
			}
			u, err := url.Parse(endpoint)
			if err != nil {
				t.Fatalf("%s %q: local, but the client cannot parse it: %v", transport, endpoint, err)
			}
			host := u.Hostname()
			if i := strings.IndexByte(host, '%'); i >= 0 {
				host = host[:i] // an IPv6 zone
			}
			if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
				t.Fatalf("%s %q: local, but the client dials host %q", transport, endpoint, u.Hostname())
			}
		}
		for _, transport := range []string{ACPTransportUnix, ACPTransportUnixHTTP} {
			got := (&ACPSettings{Transport: transport, Endpoint: endpoint}).LocalEndpoint()
			path := strings.TrimPrefix(strings.TrimSpace(endpoint), "unix://")
			want := strings.TrimSpace(endpoint) != "" && filepath.IsAbs(path)
			if got != want {
				t.Fatalf("%s %q: LocalEndpoint() = %v, want %v", transport, endpoint, got, want)
			}
		}
		if (&ACPSettings{Endpoint: endpoint}).LocalEndpoint() {
			t.Fatalf("stdio %q has an endpoint", endpoint)
		}
	})
}
