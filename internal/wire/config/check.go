package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"

	agentspec "github.com/ironpark/mako/internal/agent/agentspec/spec"
)

// CheckDiagnostic describes one validation error in a JSON configuration file.
type CheckDiagnostic struct {
	Field   string `json:"field,omitempty"`
	Line    int    `json:"line,omitempty"`
	Message string `json:"message"`
}

func (d CheckDiagnostic) Error() string {
	switch {
	case d.Field != "" && d.Line > 0:
		return fmt.Sprintf("line %d (%s): %s", d.Line, d.Field, d.Message)
	case d.Line > 0:
		return fmt.Sprintf("line %d: %s", d.Line, d.Message)
	case d.Field != "":
		return fmt.Sprintf("%s: %s", d.Field, d.Message)
	default:
		return d.Message
	}
}

type strictMesh struct {
	NetID        int      `json:"net_id,omitempty"`
	ReseedURLs   []string `json:"reseed_urls,omitempty"`
	ReseedCerts  []string `json:"reseed_certs,omitempty"`
	Floodfills   []string `json:"floodfills,omitempty"`
	Admission    string   `json:"admission,omitempty"`
	AllowRouters []string `json:"allow_routers,omitempty"`
	Advertise    string   `json:"advertise,omitempty"`
	Exclusive    bool     `json:"exclusive,omitempty"`
}

type strictP2P struct {
	Disabled      bool            `json:"disabled,omitempty"`
	Listen        string          `json:"listen,omitempty"`
	LAN           *bool           `json:"lan,omitempty"`
	I2PFallback   *bool           `json:"i2p_fallback,omitempty"`
	RelayedOnly   bool            `json:"relayed_only,omitempty"`
	Participation string          `json:"participation,omitempty"`
	Relay         bool            `json:"relay,omitempty"`
	Relays        []string        `json:"relays,omitempty"`
	Mesh          json.RawMessage `json:"mesh,omitempty"`
}

type strictProfile struct {
	Name                string                   `json:"name"`
	Description         string                   `json:"description,omitempty"`
	Args                []string                 `json:"args,omitempty"`
	ReplaceArgs         bool                     `json:"replace_args,omitempty"`
	Env                 map[string]string        `json:"env,omitempty"`
	Model               string                   `json:"model,omitempty"`
	Effort              string                   `json:"effort,omitempty"`
	Fast                *bool                    `json:"fast,omitempty"`
	Permission          string                   `json:"permission,omitempty"`
	Yolo                *bool                    `json:"yolo,omitempty"`
	Sandbox             string                   `json:"sandbox,omitempty"`
	ContextServers      *[]string                `json:"context_servers,omitempty"`
	AllowAgent          *bool                    `json:"allow_agent,omitempty"`
	AllowMetaPrompt     *bool                    `json:"allow_meta_prompt,omitempty"`
	LegacyAllowTemplate *bool                    `json:"allow_template,omitempty"`
	Claude              agentspec.ClaudeSettings `json:"claude,omitzero"`
}

type strictAgent struct {
	Command             []string                 `json:"command"`
	Args                []string                 `json:"args,omitempty"`
	Env                 map[string]string        `json:"env,omitempty"`
	Profiles            []strictProfile          `json:"profiles,omitempty"`
	Model               string                   `json:"model,omitempty"`
	Effort              string                   `json:"effort,omitempty"`
	Fast                *bool                    `json:"fast,omitempty"`
	Permission          string                   `json:"permission,omitempty"`
	Yolo                bool                     `json:"yolo,omitempty"`
	Sandbox             string                   `json:"sandbox,omitempty"`
	Enabled             *bool                    `json:"enabled,omitempty"`
	AllowAgent          *bool                    `json:"allow_agent,omitempty"`
	AllowMetaPrompt     *bool                    `json:"allow_meta_prompt,omitempty"`
	LegacyAllowTemplate *bool                    `json:"allow_template,omitempty"`
	Claude              agentspec.ClaudeSettings `json:"claude,omitzero"`
	Protocol            string                   `json:"protocol,omitempty"`
	ACP                 *agentspec.ACPSettings   `json:"acp,omitempty"`
}

type strictMCPCommand struct {
	Path string            `json:"path"`
	Args []string          `json:"args,omitempty"`
	Env  map[string]string `json:"env,omitempty"`
}

type strictMCPServer struct {
	Enabled            *bool             `json:"enabled,omitempty"`
	Settings           json.RawMessage   `json:"settings,omitempty"`
	Command            *strictMCPCommand `json:"command,omitempty"`
	AllowExtensionExec bool              `json:"allow_extension_exec,omitempty"`
}

type strictConfig struct {
	NodeID         string                     `json:"node_id"`
	Name           string                     `json:"name"`
	Domain         string                     `json:"domain"`
	Peers          []string                   `json:"peers"`
	Discovery      Discovery                  `json:"discovery"`
	SSHKey         string                     `json:"ssh_key"`
	P2P            json.RawMessage            `json:"p2p"`
	AHP            AHP                        `json:"ahp"`
	Agents         map[string]json.RawMessage `json:"agents"`
	IsolateHome    bool                       `json:"isolate_home"`
	Shell          agentspec.Shell            `json:"shell"`
	ContextServers map[string]strictMCPServer `json:"context_servers"`
	Devices        Devices                    `json:"devices"`
	Workspace      Workspace                  `json:"workspace"`
	Decision       Decision                   `json:"decision"`
	TextModel      textModelFields            `json:"text_model"`
	Handoff        Handoff                    `json:"handoff"`
	ProjectDirs    []string                   `json:"project_dirs"`
	SSHHosts       []SSHHost                  `json:"ssh_hosts"`
	Restore        Restore                    `json:"restore"`
	PprofAddr      string                     `json:"pprof_addr"`
}

// CheckConfigJSON strictly validates a config.json byte payload without mutating
// anything on disk. Unknown fields, malformed JSON, invalid addresses/ports,
// invalid SSH modes, negative limits, and invalid restore policies are reported.
func CheckConfigJSON(data []byte) []CheckDiagnostic {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return []CheckDiagnostic{{Line: 1, Message: "empty JSON document"}}
	}
	if trimmed[0] != '{' {
		return []CheckDiagnostic{{Line: lineAtByteOffset(data, 0), Message: "config.json root must be a JSON object"}}
	}

	var sc strictConfig
	if err := decodeStrictJSON(data, &sc); err != nil {
		return []CheckDiagnostic{diagnosticFromJSONError(data, "", err)}
	}

	var diags []CheckDiagnostic

	// 1. PprofAddr
	if _, err := ValidatePprofAddr(sc.PprofAddr); err != nil {
		diags = append(diags, CheckDiagnostic{Field: "pprof_addr", Message: err.Error()})
	}

	// 2. Peers
	for i, peer := range sc.Peers {
		if err := validatePeerAddr(peer); err != nil {
			diags = append(diags, CheckDiagnostic{
				Field:   fmt.Sprintf("peers[%d]", i),
				Message: err.Error(),
			})
		}
	}

	// 3. P2P & P2P.Mesh (bypassing custom UnmarshalJSON to catch unknown fields strictly)
	if len(sc.P2P) > 0 && !isJSONNull(sc.P2P) {
		var sp strictP2P
		if err := decodeStrictJSON(sc.P2P, &sp); err != nil {
			diags = append(diags, CheckDiagnostic{Field: "p2p", Message: cleanJSONErr(err)})
		} else {
			p2pVal := P2P{
				Disabled:      sp.Disabled,
				Listen:        sp.Listen,
				LAN:           sp.LAN,
				I2PFallback:   sp.I2PFallback,
				RelayedOnly:   sp.RelayedOnly,
				Participation: sp.Participation,
				Relay:         sp.Relay,
				Relays:        sp.Relays,
			}
			if _, _, err := p2pVal.HostPort(); err != nil {
				diags = append(diags, CheckDiagnostic{Field: "p2p.listen", Message: err.Error()})
			}
			if _, ok := NormalizeParticipation(sp.Participation); !ok {
				diags = append(diags, CheckDiagnostic{
					Field:   "p2p.participation",
					Message: fmt.Sprintf("unknown participation mode %q (want off, light, warm, or contributor)", sp.Participation),
				})
			}
			if len(sp.Mesh) > 0 && !isJSONNull(sp.Mesh) {
				var sm strictMesh
				if err := decodeStrictJSON(sp.Mesh, &sm); err != nil {
					diags = append(diags, CheckDiagnostic{Field: "p2p.mesh", Message: cleanJSONErr(err)})
				} else {
					var fullP2P P2P
					if uerr := json.Unmarshal(sc.P2P, &fullP2P); uerr != nil {
						diags = append(diags, CheckDiagnostic{Field: "p2p.mesh", Message: cleanJSONErr(uerr)})
					} else if merr := fullP2P.ValidateMesh(); merr != nil {
						diags = append(diags, CheckDiagnostic{Field: "p2p.mesh", Message: merr.Error()})
					}
				}
			}
		}
	}

	// 4. AHP
	if strings.TrimSpace(sc.AHP.Listen) != "" {
		if err := validateAHPListen(sc.AHP.Listen, sc.AHP.AllowRemote); err != nil {
			diags = append(diags, CheckDiagnostic{Field: "ahp.listen", Message: err.Error()})
		}
	}
	switch strings.ToLower(strings.TrimSpace(sc.AHP.Scope)) {
	case "", "local", "mesh":
	default:
		diags = append(diags, CheckDiagnostic{
			Field:   "ahp.scope",
			Message: fmt.Sprintf("unknown ahp.scope %q (want local or mesh)", sc.AHP.Scope),
		})
	}
	for i, orig := range sc.AHP.Origins {
		u, err := url.Parse(strings.TrimSpace(orig))
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			diags = append(diags, CheckDiagnostic{
				Field:   fmt.Sprintf("ahp.origins[%d]", i),
				Message: fmt.Sprintf("invalid origin %q (expected http:// or https:// origin)", orig),
			})
		}
	}

	// 5. Agents (strictly checking both legacy []string shorthand and object form)
	for name, rawAgent := range sc.Agents {
		if isJSONNull(rawAgent) {
			continue
		}
		trimmedAgent := bytes.TrimSpace(rawAgent)
		if len(trimmedAgent) > 0 && trimmedAgent[0] == '[' {
			var cmd []string
			if err := decodeStrictJSON(rawAgent, &cmd); err != nil {
				diags = append(diags, CheckDiagnostic{
					Field:   "agents." + name,
					Message: cleanJSONErr(err),
				})
			}
			continue
		}
		var sa strictAgent
		if err := decodeStrictJSON(rawAgent, &sa); err != nil {
			diags = append(diags, CheckDiagnostic{
				Field:   "agents." + name,
				Message: cleanJSONErr(err),
			})
			continue
		}
		var ag agentspec.Agent
		if err := json.Unmarshal(rawAgent, &ag); err != nil {
			diags = append(diags, CheckDiagnostic{
				Field:   "agents." + name,
				Message: cleanJSONErr(err),
			})
			continue
		}
		if _, err := ag.EffectiveSandbox(); err != nil {
			diags = append(diags, CheckDiagnostic{
				Field:   "agents." + name + ".sandbox",
				Message: err.Error(),
			})
		}
		if err := ag.ValidateProtocol(); err != nil {
			diags = append(diags, CheckDiagnostic{
				Field:   "agents." + name + ".protocol",
				Message: err.Error(),
			})
		}
		seenProfiles := map[string]bool{}
		for i, prof := range ag.Profiles {
			pField := fmt.Sprintf("agents.%s.profiles[%d]", name, i)
			if !agentspec.ValidName(prof.Name) {
				diags = append(diags, CheckDiagnostic{
					Field:   pField + ".name",
					Message: fmt.Sprintf("invalid profile name %q", prof.Name),
				})
			} else if seenProfiles[prof.Name] {
				diags = append(diags, CheckDiagnostic{
					Field:   pField + ".name",
					Message: fmt.Sprintf("duplicate profile name %q", prof.Name),
				})
			} else {
				seenProfiles[prof.Name] = true
			}
			if _, err := prof.EffectiveSandbox(ag); err != nil {
				diags = append(diags, CheckDiagnostic{
					Field:   pField + ".sandbox",
					Message: err.Error(),
				})
			}
		}
	}

	// 6. ContextServers
	for id, srv := range sc.ContextServers {
		if srv.Command != nil && strings.TrimSpace(srv.Command.Path) == "" {
			diags = append(diags, CheckDiagnostic{
				Field:   "context_servers." + id + ".command.path",
				Message: "command.path cannot be empty",
			})
		}
	}

	// 7. Devices
	if strings.TrimSpace(sc.Devices.ADBServer) != "" {
		if err := validateHostPort(sc.Devices.ADBServer, false); err != nil {
			diags = append(diags, CheckDiagnostic{
				Field:   "devices.adb_server",
				Message: err.Error(),
			})
		}
	}
	for i, kind := range sc.Devices.Share {
		if strings.TrimSpace(kind) != "adb" {
			diags = append(diags, CheckDiagnostic{
				Field:   fmt.Sprintf("devices.share[%d]", i),
				Message: fmt.Sprintf("unknown shared device kind %q (expected \"adb\")", kind),
			})
		}
	}

	// 8. TextModel
	if strings.TrimSpace(sc.TextModel.BaseURL) != "" {
		u, err := url.Parse(strings.TrimSpace(sc.TextModel.BaseURL))
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			diags = append(diags, CheckDiagnostic{
				Field:   "text_model.base_url",
				Message: fmt.Sprintf("invalid base_url %q (expected http:// or https:// URL)", sc.TextModel.BaseURL),
			})
		}
	}

	// 9. Handoff & Limits
	if sc.Handoff.BudgetTokens < 0 {
		diags = append(diags, CheckDiagnostic{
			Field:   "handoff.budget_tokens",
			Message: fmt.Sprintf("budget_tokens (%d) cannot be negative", sc.Handoff.BudgetTokens),
		})
	}

	// 10. SSHHosts
	for i, h := range sc.SSHHosts {
		if err := h.Validate(); err != nil {
			diags = append(diags, CheckDiagnostic{
				Field:   fmt.Sprintf("ssh_hosts[%d]", i),
				Message: err.Error(),
			})
		}
	}

	// 11. Restore
	for i, rule := range sc.Restore.Rules {
		rField := fmt.Sprintf("restore.rules[%d]", i)
		if strings.TrimSpace(rule.Program) == "" {
			diags = append(diags, CheckDiagnostic{
				Field:   rField + ".program",
				Message: "restore rule program is required",
			})
		}
		if _, ok := NormalizeFlagAction(rule.DefaultFlagPolicy); !ok {
			diags = append(diags, CheckDiagnostic{
				Field:   rField + ".default_flag_policy",
				Message: fmt.Sprintf("invalid restore flag policy %q (want keep, drop, or refuse)", rule.DefaultFlagPolicy),
			})
		}
		for flagName, action := range rule.Flags {
			if _, ok := NormalizeFlagAction(action); !ok {
				diags = append(diags, CheckDiagnostic{
					Field:   fmt.Sprintf("%s.flags[%q]", rField, flagName),
					Message: fmt.Sprintf("invalid restore flag action %q (want keep, drop, or refuse)", action),
				})
			}
		}
		if rule.MaxPositionals != nil && *rule.MaxPositionals < 0 {
			diags = append(diags, CheckDiagnostic{
				Field:   rField + ".max_positionals",
				Message: fmt.Sprintf("max_positionals (%d) cannot be negative", *rule.MaxPositionals),
			})
		}
	}

	return diags
}

func decodeStrictJSON(data []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		if err == nil {
			return errors.New("unexpected trailing JSON data")
		}
		return err
	}
	return nil
}

func diagnosticFromJSONError(data []byte, prefix string, err error) CheckDiagnostic {
	var synErr *json.SyntaxError
	if errors.As(err, &synErr) {
		return CheckDiagnostic{
			Field:   prefix,
			Line:    lineAtByteOffset(data, synErr.Offset),
			Message: synErr.Error(),
		}
	}
	var typeErr *json.UnmarshalTypeError
	if errors.As(err, &typeErr) {
		field := typeErr.Field
		if prefix != "" && field != "" {
			field = prefix + "." + field
		} else if field == "" {
			field = prefix
		}
		return CheckDiagnostic{
			Field:   field,
			Line:    lineAtByteOffset(data, typeErr.Offset),
			Message: fmt.Sprintf("expected %s, got %s", typeErr.Type.String(), typeErr.Value),
		}
	}
	msg := cleanJSONErr(err)
	field := prefix
	if unknown, ok := extractUnknownFieldName(msg); ok {
		if field != "" {
			field = field + "." + unknown
		} else {
			field = unknown
		}
		line := findJSONKeyLine(data, unknown)
		return CheckDiagnostic{
			Field:   field,
			Line:    line,
			Message: fmt.Sprintf("unknown field %q", unknown),
		}
	}
	return CheckDiagnostic{
		Field:   field,
		Message: msg,
	}
}

func cleanJSONErr(err error) string {
	msg := strings.TrimPrefix(err.Error(), "json: ")
	if unknown, ok := extractUnknownFieldName(msg); ok {
		return fmt.Sprintf("unknown field %q", unknown)
	}
	return msg
}

func extractUnknownFieldName(msg string) (string, bool) {
	const prefix = `unknown field "`
	_, after, ok := strings.Cut(msg, prefix)
	if !ok {
		return "", false
	}
	name, _, ok := strings.Cut(after, `"`)
	return name, ok
}

func findJSONKeyLine(data []byte, key string) int {
	needle := []byte(`"` + key + `"`)
	if idx := bytes.Index(data, needle); idx >= 0 {
		return lineAtByteOffset(data, int64(idx))
	}
	return 0
}

func lineAtByteOffset(data []byte, offset int64) int {
	if offset <= 0 {
		return 1
	}
	if int(offset) > len(data) {
		offset = int64(len(data))
	}
	return 1 + bytes.Count(data[:offset], []byte{'\n'})
}

func validateAHPListen(addr string, allowRemote bool) error {
	host, port, err := net.SplitHostPort(strings.TrimSpace(addr))
	if err != nil {
		return fmt.Errorf("ahp.listen %q: %w", addr, err)
	}
	n, perr := strconv.Atoi(port)
	if perr != nil || n < 0 || n > 65535 || (allowRemote && n == 0) {
		if allowRemote {
			return fmt.Errorf("ahp.listen %q needs a fixed port from 1 to 65535 when allow_remote is true", addr)
		}
		return fmt.Errorf("ahp.listen %q has invalid port %q", addr, port)
	}
	if strings.EqualFold(host, "localhost") {
		return nil
	}
	ip, ierr := netip.ParseAddr(host)
	if ierr == nil && ip.IsLoopback() {
		return nil
	}
	if !allowRemote {
		return fmt.Errorf("ahp.listen %q must bind a loopback address unless ahp.allow_remote is true", addr)
	}
	if ierr != nil || !ip.IsGlobalUnicast() {
		return fmt.Errorf("ahp.listen %q must be a single unicast IP address of this machine", addr)
	}
	return nil
}

func validatePeerAddr(raw string) error {
	s := strings.TrimSpace(raw)
	if s == "" {
		return errors.New("peer address cannot be empty")
	}
	if strings.HasPrefix(s, "/") || strings.Contains(s, "/p2p/") {
		return fmt.Errorf("legacy multiaddr %q is not supported; use <id>.b32.i2p[@host:port] or host:port", raw)
	}
	if strings.Contains(s, "://") {
		return fmt.Errorf("peer address %q must be <id>.b32.i2p[@host:port] or host[:port], not a URL", raw)
	}
	if hasControlOrSpace(s) {
		return fmt.Errorf("peer address %q must not contain spaces or control characters", raw)
	}
	if idPart, hint, hasAt := strings.Cut(s, "@"); hasAt {
		if !isValidB32PeerID(idPart) {
			return fmt.Errorf("peer address %q has invalid .b32.i2p peer ID %q", raw, idPart)
		}
		if strings.TrimSpace(hint) == "" {
			return fmt.Errorf("peer address %q has empty host:port after '@'", raw)
		}
		return validateHostPort(hint, false)
	}
	if strings.HasSuffix(strings.ToLower(s), ".b32.i2p") {
		if !isValidB32PeerID(s) {
			return fmt.Errorf("invalid .b32.i2p peer ID %q", raw)
		}
		return nil
	}
	if strings.Contains(s, ":") {
		// Might be IPv6 without brackets or host:port.
		if ip, err := netip.ParseAddr(s); err == nil && ip.Is6() {
			return nil
		}
		return validateHostPort(s, false)
	}
	if !isValidPeerHost(s) {
		return fmt.Errorf("invalid peer host %q", raw)
	}
	return nil
}

func isValidB32PeerID(s string) bool {
	s = strings.ToLower(strings.TrimSpace(s))
	base, ok := strings.CutSuffix(s, ".b32.i2p")
	if !ok || len(base) != 52 {
		return false
	}
	for i := 0; i < len(base); i++ {
		c := base[i]
		if !((c >= 'a' && c <= 'z') || (c >= '2' && c <= '7')) {
			return false
		}
	}
	return true
}

func validateHostPort(raw string, allowZeroPort bool) error {
	host, port, err := net.SplitHostPort(strings.TrimSpace(raw))
	if err != nil {
		return fmt.Errorf("invalid host:port %q: %w", raw, err)
	}
	if !isValidPeerHost(host) {
		return fmt.Errorf("invalid host %q in %q", host, raw)
	}
	n, err := strconv.Atoi(port)
	minPort := 1
	if allowZeroPort {
		minPort = 0
	}
	if err != nil || n < minPort || n > 65535 {
		return fmt.Errorf("invalid port %q in %q (expected %d..65535)", port, raw, minPort)
	}
	return nil
}

func isValidPeerHost(host string) bool {
	if host == "" || hasControlOrSpace(host) || strings.HasPrefix(host, "-") {
		return false
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return true
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	return isHostName(host)
}
