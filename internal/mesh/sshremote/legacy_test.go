package sshremote

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/ironpark/mako/internal/wire/protocol"
	"google.golang.org/protobuf/proto"
)

var parseEnsureOutputCases = []struct {
	name, out, sock, legacy string
}{
	{"socket alone", "SOCK=/h/run/daemon.sock\n", "/h/run/daemon.sock", ""},
	{"legacy then socket", "LEGACY=/h/.mako-ssh\r\nSOCK=/h/run/daemon.sock\r\n", "/h/run/daemon.sock", "/h/.mako-ssh"},
	{"login noise around both", "Last login\n LEGACY=/h/.mako-ssh \nmotd\nSOCK=/s\n", "/s", "/h/.mako-ssh"},
	{"the last legacy home before the socket wins", "LEGACY=/a\nLEGACY=/b\nSOCK=/s\n", "/s", "/b"},
	{"invalid last legacy home resets earlier one", "LEGACY=/a\nLEGACY=rel\nSOCK=/s\n", "/s", ""},
	{"legacy after the socket is not read", "SOCK=/s\nLEGACY=/h/.mako-ssh\n", "/s", ""},
	{"relative legacy home", "LEGACY=.mako-ssh\nSOCK=/s\n", "/s", ""},
	{"control characters in the legacy home", "LEGACY=/h/\x1b[31m.mako-ssh\nSOCK=/s\n", "/s", ""},
	{"invalid UTF-8 in the legacy home", "LEGACY=/h/\xff\nSOCK=/s\n", "/s", ""},
	{"bidi override in the legacy home", "LEGACY=/h/\u202e\nSOCK=/s\n", "/s", ""},
	{"zero-width character in the legacy home", "LEGACY=/h/\u200b\nSOCK=/s\n", "/s", ""},
	{"overlong legacy home", "LEGACY=/" + strings.Repeat("a", 1024) + "\nSOCK=/s\n", "/s", ""},
	{"no socket", "LEGACY=/h/.mako-ssh\n", "", "/h/.mako-ssh"},
}

// The legacy home goes to the user as the host printed it, so only a plain
// absolute graphic UTF-8 path printed before the socket is taken, and the last
// LEGACY= line wins.
func TestParseEnsureOutput(t *testing.T) {
	t.Parallel()
	for _, tt := range parseEnsureOutputCases {
		t.Run(tt.name, func(t *testing.T) {
			if sock, legacy := parseEnsureOutput(tt.out); sock != tt.sock || legacy != tt.legacy {
				t.Fatalf("parseEnsureOutput(%q) = %q, %q; want %q, %q", tt.out, sock, legacy, tt.sock, tt.legacy)
			}
		})
	}
}

func TestIsSSHFeature(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		in   string
		want bool
	}{
		{FeatureSSH, true},
		{FeatureSSHDaemon, true},
		{FeatureSSHDirect, true},
		{FeatureSSHLegacyDaemon + "=/Users/lee/.mako-ssh", true},
		{"ssh:", true},
		{"ssh-other", false},
		{"mesh", false},
		{"", false},
	} {
		if got := IsSSHFeature(tc.in); got != tc.want {
			t.Errorf("IsSSHFeature(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

func TestLegacyDaemonHomeOfANode(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		node *protocol.Node
		want string
	}{
		{
			name: "ssh host with valid legacy home",
			node: &protocol.Node{
				Source:   "ssh",
				Features: []string{FeatureSSH, FeatureSSHDaemon, FeatureSSHLegacyDaemon + "=/Users/lee/.mako-ssh"},
			},
			want: "/Users/lee/.mako-ssh",
		},
		{
			name: "ssh host without legacy feature",
			node: &protocol.Node{
				Source:   "ssh",
				Features: []string{FeatureSSH, FeatureSSHDaemon},
			},
			want: "",
		},
		{
			name: "mesh peer cannot assert legacy home",
			node: &protocol.Node{
				Source:   "mesh",
				Features: []string{FeatureSSH, FeatureSSHLegacyDaemon + "=/Users/lee/.mako-ssh"},
			},
			want: "",
		},
		{
			name: "control char in feature value rejected",
			node: &protocol.Node{
				Source:   "ssh",
				Features: []string{FeatureSSHLegacyDaemon + "=/Users/lee/\x1b[31m.mako-ssh"},
			},
			want: "",
		},
		{
			name: "relative path rejected",
			node: &protocol.Node{
				Source:   "ssh",
				Features: []string{FeatureSSHLegacyDaemon + "=.mako-ssh"},
			},
			want: "",
		},
		{
			name: "bidi override rejected",
			node: &protocol.Node{
				Source:   "ssh",
				Features: []string{FeatureSSHLegacyDaemon + "=/Users/lee/\u202e.mako-ssh"},
			},
			want: "",
		},
		{
			name: "nil node",
			node: nil,
			want: "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := LegacyDaemonHome(tc.node); got != tc.want {
				t.Fatalf("LegacyDaemonHome = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestLegacyDaemonStopCommand(t *testing.T) {
	t.Parallel()
	if got, want := LegacyDaemonStopCommand("/Users/lee/.mako-ssh"), `kill "$(cat '/Users/lee/.mako-ssh/makod.lock')"`; got != want {
		t.Fatalf("LegacyDaemonStopCommand = %q, want %q", got, want)
	}
	if got, want := LegacyDaemonStopCommand("/Users/o'neil/.mako-ssh"), `kill "$(cat '/Users/o'\''neil/.mako-ssh/makod.lock')"`; got != want {
		t.Fatalf("LegacyDaemonStopCommand with single quote = %q, want %q", got, want)
	}
}

func TestLegacyDaemonRunsScriptMarkers(t *testing.T) {
	t.Parallel()
	script := legacyDaemonRunsScript("/home/lee/.mako-ssh")
	for _, forbidden := range []string{"SOCK=", "MAKOD=", " -version"} {
		if strings.Contains(script, forbidden) {
			t.Fatalf("legacyDaemonRunsScript must not contain %q:\n%s", forbidden, script)
		}
	}
}

func FuzzParseEnsureOutput(f *testing.F) {
	for _, tt := range parseEnsureOutputCases {
		f.Add(tt.out)
	}
	f.Add("")
	f.Add("LEGACY=/\nSOCK=/s\n")

	f.Fuzz(func(t *testing.T, out string) {
		sock, legacy := parseEnsureOutput(out)
		if strings.Contains(sock, "\n") {
			t.Fatalf("sock contains newline: %q", sock)
		}
		if legacy != "" {
			if !strings.HasPrefix(legacy, "/") {
				t.Fatalf("legacy does not start with '/': %q", legacy)
			}
			if len(legacy) > 1024 {
				t.Fatalf("legacy length %d > 1024", len(legacy))
			}
			if !utf8.ValidString(legacy) {
				t.Fatalf("legacy is not valid UTF-8: %q", legacy)
			}
			if got := protocol.PrintableLine(legacy); got != legacy {
				t.Fatalf("PrintableLine(%q) = %q, want unchanged", legacy, got)
			}
			if !strings.Contains(out, legacy) {
				t.Fatalf("out %q does not contain returned legacy %q", out, legacy)
			}
			if _, err := proto.Marshal(&protocol.Node{
				Features: []string{FeatureSSHLegacyDaemon + "=" + legacy},
			}); err != nil {
				t.Fatalf("proto.Marshal failed for legacy %q: %v", legacy, err)
			}
			if rs, rl := parseEnsureOutput("LEGACY=" + legacy + "\nSOCK=/s\n"); rs != "/s" || rl != legacy {
				t.Fatalf("round-trip parseEnsureOutput = (%q, %q), want (%q, %q)", rs, rl, "/s", legacy)
			}
		}
		if sock != "" {
			if s2, l2 := parseEnsureOutput(out + "\nLEGACY=/late\n"); s2 != sock || l2 != legacy {
				t.Fatalf("trailing LEGACY changed result: (%q, %q) vs (%q, %q)", s2, l2, sock, legacy)
			}
		}
	})
}
