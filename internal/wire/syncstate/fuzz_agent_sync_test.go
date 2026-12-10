package syncstate

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	agentspec "github.com/ironpark/mako/internal/agent/agentspec/spec"
)

func pickProtocol(b byte) string {
	switch b % 7 {
	case 0:
		return ""
	case 1:
		return "pty"
	case 2:
		return "acp"
	case 3:
		return " ACP "
	case 4:
		return "omp-rpc"
	case 5:
		return "OMP-RPC"
	default:
		return "future-proto"
	}
}

func pickTransport(b byte) string {
	switch b % 8 {
	case 0:
		return ""
	case 1:
		return "stdio"
	case 2:
		return "http"
	case 3:
		return "ws"
	case 4:
		return "websocket"
	case 5:
		return "unix"
	case 6:
		return "unix-http"
	default:
		return "grpc"
	}
}

func pickVersion(b byte) string {
	switch b % 7 {
	case 0:
		return ""
	case 1:
		return "auto"
	case 2:
		return "1"
	case 3:
		return "v1"
	case 4:
		return "2"
	case 5:
		return "v2"
	default:
		return "v99"
	}
}

func pickEndpoint(b byte, transport string) string {
	switch b % 6 {
	case 0:
		return ""
	case 1:
		return "http://127.0.0.1:41234/acp?tok=EP_SECRET_LOCAL"
	case 2:
		return "https://user:pass@remote.example.test/acp?tok=EP_SECRET_REMOTE"
	case 3:
		return "ws://[::1]:9001/acp?tok=EP_SECRET_WS"
	case 4:
		return "/var/run/mako/EP_SECRET_SOCK.sock"
	default:
		if transport == "unix" || transport == "unix-http" {
			return "/tmp/EP_SECRET_UNIX.sock"
		}
		return "http://192.0.2.10:8080/acp?tok=EP_SECRET_NONLOCAL"
	}
}

func pickAgentName(b byte) string {
	switch b % 4 {
	case 0:
		return "claude"
	case 1:
		return "omp"
	case 2:
		return "custom-agent"
	default:
		return "remote-acp"
	}
}

func buildFuzzAgent(protoB, transB, verB, epB, flags byte, model string) agentspec.Agent {
	proto := pickProtocol(protoB)
	trans := pickTransport(transB)
	ver := pickVersion(verB)
	ep := pickEndpoint(epB, trans)

	var cmd []string
	if flags&1 != 0 {
		cmd = []string{"agent-bin"}
	}
	allowFS := flags&2 != 0
	allowTerm := flags&4 != 0
	hasACP := flags&8 != 0 || strings.EqualFold(strings.TrimSpace(proto), agentspec.ProtocolACP)

	var acp *agentspec.ACPSettings
	if hasACP {
		acp = &agentspec.ACPSettings{
			Version:       ver,
			Transport:     trans,
			Endpoint:      ep,
			AllowFS:       allowFS,
			AllowTerminal: allowTerm,
			AuthMethod:    " method-id ",
		}
	}
	return agentspec.Agent{
		Command:  cmd,
		Model:    model,
		Protocol: proto,
		ACP:      acp,
		Env:      map[string]string{"API_KEY": "ENV_SECRET_MARKER_991"},
		Profiles: []agentspec.Profile{{
			Name:  "prof",
			Model: model,
			Env:   map[string]string{"PROF_KEY": "PROF_SECRET_MARKER_992"},
		}},
	}
}

func FuzzSyncStateAgentRoundTrip(f *testing.F) {
	f.Add(byte(2), byte(2), byte(4), byte(2), byte(0), byte(2), byte(2), byte(5), byte(1), byte(6), byte(2), true, "model-a", "model-b")
	f.Add(byte(2), byte(1), byte(2), byte(0), byte(1), byte(2), byte(2), byte(4), byte(0), byte(0), byte(0), true, "m1", "m2")
	f.Add(byte(0), byte(0), byte(0), byte(0), byte(1), byte(2), byte(3), byte(4), byte(0), byte(0), byte(0), false, "", "m2")
	f.Add(byte(2), byte(5), byte(4), byte(4), byte(0), byte(2), byte(5), byte(5), byte(0), byte(2), byte(3), true, "u1", "u2")
	f.Add(byte(6), byte(7), byte(6), byte(2), byte(7), byte(6), byte(7), byte(6), byte(2), byte(7), byte(1), true, "x", "y")

	f.Fuzz(func(t *testing.T,
		localProto, localTrans, localVer, localEp, localFlags,
		syncedProto, syncedTrans, syncedVer, syncedEp, syncedFlags,
		nameSel byte, hadLocal bool, localModel, syncedModel string,
	) {
		name := pickAgentName(nameSel)
		local := buildFuzzAgent(localProto, localTrans, localVer, localEp, localFlags, localModel)
		synced := buildFuzzAgent(syncedProto, syncedTrans, syncedVer, syncedEp, syncedFlags, syncedModel)

		// Oracle 1: MarshalAgent must NEVER leak Env, Profiles[*].Env, or ACP.Endpoint.
		for _, ag := range []agentspec.Agent{local, synced} {
			raw, err := MarshalAgent(ag)
			if err != nil {
				t.Fatalf("MarshalAgent failed: %v", err)
			}
			for _, secret := range []string{"ENV_SECRET_MARKER_991", "PROF_SECRET_MARKER_992", "EP_SECRET_"} {
				if bytes.Contains(raw, []byte(secret)) {
					t.Fatalf("MarshalAgent leaked %q: %s", secret, string(raw))
				}
			}
			if ag.ACP != nil && strings.TrimSpace(ag.ACP.Endpoint) != "" {
				if bytes.Contains(raw, []byte(strings.TrimSpace(ag.ACP.Endpoint))) {
					t.Fatalf("MarshalAgent leaked endpoint %q: %s", ag.ACP.Endpoint, string(raw))
				}
			}

			// Oracle 2: SanitizeAgent idempotency & JSON round-trip stability.
			san1 := SanitizeAgent(ag)
			san2 := SanitizeAgent(san1)
			if !SameAgent(san1, san2) {
				t.Fatalf("SanitizeAgent not idempotent:\n1=%+v\n2=%+v", san1, san2)
			}
			var decoded agentspec.Agent
			if err := json.Unmarshal(raw, &decoded); err != nil {
				t.Fatalf("json.Unmarshal(MarshalAgent) failed: %v", err)
			}
			raw2, err := MarshalAgent(decoded)
			if err != nil {
				t.Fatalf("MarshalAgent(decoded) failed: %v", err)
			}
			if !bytes.Equal(raw, raw2) {
				t.Fatalf("MarshalAgent round-trip not canonical:\n1=%s\n2=%s", raw, raw2)
			}
		}

		// ReconcileSyncedAgent invariants.
		var localInput agentspec.Agent
		if hadLocal {
			localInput = local
		}
		next, conflict := ReconcileSyncedAgent(name, synced, localInput, hadLocal)

		// Oracle 3: Conflict summaries must NEVER leak raw endpoints or env secrets.
		if conflict != nil {
			for _, secret := range []string{"ENV_SECRET_MARKER_991", "PROF_SECRET_MARKER_992", "EP_SECRET_"} {
				if strings.Contains(conflict.Summary, secret) {
					t.Fatalf("conflict summary leaked %q: %q", secret, conflict.Summary)
				}
			}
		}

		if hadLocal {
			// Oracle 4: Local ACP agent is NEVER downgraded to non-ACP.
			if local.IsACP() && !next.IsACP() {
				t.Fatalf("local ACP downgraded to non-ACP: local=%+v synced=%+v next=%+v conflict=%+v", local, synced, next, conflict)
			}

			// Oracle 5: Local non-stdio ACP endpoint is NEVER lost or altered.
			if local.IsACP() && local.ACP != nil {
				localEpTrim := strings.TrimSpace(local.ACP.Endpoint)
				localT, tErr := local.ACP.EffectiveTransport()
				if tErr == nil && localT != agentspec.ACPTransportStdio && localEpTrim != "" {
					if next.ACP == nil || strings.TrimSpace(next.ACP.Endpoint) != localEpTrim {
						t.Fatalf("local ACP endpoint lost: want %q, got next=%+v conflict=%+v", localEpTrim, next, conflict)
					}
				}
			}

			// Oracle 6 (P0-3 killer): A command-less non-stdio synced register must NEVER
			// destroy a launchable local agent into Launchable() == false.
			sanSynced := SanitizeAgent(synced)
			if validateSyncedProtocol(synced) == nil &&
				sanSynced.IsACP() && len(sanSynced.Command) == 0 && transportLabel(sanSynced) != agentspec.ACPTransportStdio &&
				local.Launchable() && !next.Launchable() {
				t.Fatalf("P0-3 violation: launchable local destroyed by command-less non-stdio sync: local=%+v synced=%+v next=%+v conflict=%+v", local, synced, next, conflict)
			}

			// Oracle 7 (P0-1 killer): Non-local remote ACP agent must NEVER have
			// AllowFS or AllowTerminal silently elevated from false to true by peer sync.
			if local.IsRemoteACP() && local.ACP != nil && !local.ACP.LocalEndpoint() && next.ACP != nil {
				if !local.ACP.AllowFS && next.ACP.AllowFS {
					t.Fatalf("P0-1 violation: peer raised AllowFS on non-local remote ACP: local=%+v synced=%+v next=%+v", local, synced, next)
				}
				if !local.ACP.AllowTerminal && next.ACP.AllowTerminal {
					t.Fatalf("P0-1 violation: peer raised AllowTerminal on non-local remote ACP: local=%+v synced=%+v next=%+v", local, synced, next)
				}
			}
		}
	})
}
