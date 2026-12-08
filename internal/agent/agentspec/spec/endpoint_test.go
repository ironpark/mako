package spec

import (
	"net"
	"net/url"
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

func TestLocalEndpoint(t *testing.T) {
	for _, tc := range []struct {
		transport, endpoint string
		want                bool
	}{
		{ACPTransportUnix, "/tmp/acp.sock", true},
		{ACPTransportUnixHTTP, "unix:///tmp/acp.sock", true},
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
		{"bogus", "/tmp/acp.sock", false},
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
			if !(&ACPSettings{Transport: transport, Endpoint: endpoint}).LocalEndpoint() {
				t.Fatalf("%s %q: a Unix socket is always on this machine", transport, endpoint)
			}
		}
		if (&ACPSettings{Endpoint: endpoint}).LocalEndpoint() {
			t.Fatalf("stdio %q has an endpoint", endpoint)
		}
	})
}
