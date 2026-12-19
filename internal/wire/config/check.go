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
	"reflect"
	"slices"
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

var (
	configType     = reflect.TypeFor[Config]()
	textModelType  = reflect.TypeFor[TextModel]()
	textFieldsType = reflect.TypeFor[textModelFields]()
	agentType      = reflect.TypeFor[agentspec.Agent]()
	profileType    = reflect.TypeFor[agentspec.Profile]()
	rawMsgType     = reflect.TypeFor[json.RawMessage]()
)

// CheckConfigJSON strictly validates a config.json byte payload directly against
// the live Config schema without mutating anything on disk. Unknown fields,
// malformed JSON, invalid addresses/ports, invalid AHP listen/origin patterns,
// invalid SSH modes, negative limits, and invalid restore policies are reported.
func CheckConfigJSON(data []byte) []CheckDiagnostic {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return []CheckDiagnostic{{Line: 1, Message: "empty JSON document"}}
	}
	if trimmed[0] != '{' {
		return []CheckDiagnostic{{Line: lineAtByteOffset(data, 0), Message: "config.json root must be a JSON object"}}
	}

	// 1. Validate JSON syntax, trailing tokens, and unknown keys at every
	// struct level using reflection on the live Config type hierarchy.
	var rootRaw json.RawMessage
	if err := decodeSingleJSONValue(data, &rootRaw); err != nil {
		return []CheckDiagnostic{diagnosticFromJSONError(data, "", err)}
	}
	if unknownDiags := checkUnknownFieldsAgainstType(data, rootRaw, configType, ""); len(unknownDiags) > 0 {
		return unknownDiags
	}

	// 2. Decode into the live Config struct (invoking all live UnmarshalJSON hooks).
	var cfg Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		return []CheckDiagnostic{diagnosticFromJSONError(data, "", err)}
	}

	var diags []CheckDiagnostic

	// 3. TextModel soft-decode errors captured by TextModel.UnmarshalJSON.
	if tmErr := cfg.TextModel.DecodeError(); tmErr != "" {
		diags = append(diags, CheckDiagnostic{
			Field:   "text_model",
			Line:    findJSONKeyLine(data, "text_model"),
			Message: tmErr,
		})
	} else if strings.TrimSpace(cfg.TextModel.BaseURL) != "" {
		u, err := url.Parse(strings.TrimSpace(cfg.TextModel.BaseURL))
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			diags = append(diags, CheckDiagnostic{
				Field:   "text_model.base_url",
				Line:    findJSONKeyLine(data, "base_url"),
				Message: fmt.Sprintf("invalid base_url %q (expected http:// or https:// URL)", cfg.TextModel.BaseURL),
			})
		}
	}

	// 4. PprofAddr & JSRuntime
	if _, err := ValidatePprofAddr(cfg.PprofAddr); err != nil {
		diags = append(diags, CheckDiagnostic{
			Field:   "pprof_addr",
			Line:    findJSONKeyLine(data, "pprof_addr"),
			Message: err.Error(),
		})
	}
	if err := cfg.JSRuntime.Validate(); err != nil {
		diags = append(diags, CheckDiagnostic{
			Field:   "js_runtime",
			Line:    findJSONKeyLine(data, "js_runtime"),
			Message: err.Error(),
		})
	}

	// 5. Peers
	for i, peer := range cfg.Peers {
		if err := validatePeerAddr(peer); err != nil {
			diags = append(diags, CheckDiagnostic{
				Field:   fmt.Sprintf("peers[%d]", i),
				Message: err.Error(),
			})
		}
	}

	// 6. P2P & P2P.Mesh (reusing live P2P.HostPort, NormalizeParticipation, and P2P.ValidateMesh)
	if _, _, err := cfg.P2P.HostPort(); err != nil {
		diags = append(diags, CheckDiagnostic{
			Field:   "p2p.listen",
			Line:    findJSONKeyLine(data, "listen"),
			Message: err.Error(),
		})
	}
	if _, ok := NormalizeParticipation(cfg.P2P.Participation); !ok {
		diags = append(diags, CheckDiagnostic{
			Field:   "p2p.participation",
			Line:    findJSONKeyLine(data, "participation"),
			Message: fmt.Sprintf("unknown participation mode %q (want off, light, warm, or contributor)", cfg.P2P.Participation),
		})
	}
	if merr := cfg.P2P.ValidateMesh(); merr != nil {
		diags = append(diags, CheckDiagnostic{
			Field:   "p2p.mesh",
			Line:    findJSONKeyLine(data, "mesh"),
			Message: merr.Error(),
		})
	}

	// 7. AHP (reusing shared CheckAHPListen and ParseAHPOriginPattern so wildcard
	// port patterns like http://localhost:* match ahp.Serve 100%).
	if strings.TrimSpace(cfg.AHP.Listen) != "" {
		if err := CheckAHPListen(strings.TrimSpace(cfg.AHP.Listen), cfg.AHP.AllowRemote); err != nil {
			diags = append(diags, CheckDiagnostic{
				Field:   "ahp.listen",
				Line:    findJSONKeyLine(data, "listen"),
				Message: err.Error(),
			})
		}
	}
	switch strings.ToLower(strings.TrimSpace(cfg.AHP.Scope)) {
	case "", "local", "mesh":
	default:
		diags = append(diags, CheckDiagnostic{
			Field:   "ahp.scope",
			Line:    findJSONKeyLine(data, "scope"),
			Message: fmt.Sprintf("unknown ahp.scope %q (want local or mesh)", cfg.AHP.Scope),
		})
	}
	for i, orig := range cfg.AHP.Origins {
		if _, _, err := ParseAHPOriginPattern(strings.TrimSpace(orig)); err != nil {
			diags = append(diags, CheckDiagnostic{
				Field:   fmt.Sprintf("ahp.origins[%d]", i),
				Line:    findJSONKeyLine(data, "origins"),
				Message: err.Error(),
			})
		}
	}

	// 8. Agents (sorted by name for deterministic diagnostic order)
	agentNames := make([]string, 0, len(cfg.Agents))
	for name := range cfg.Agents {
		agentNames = append(agentNames, name)
	}
	slices.Sort(agentNames)
	for _, name := range agentNames {
		ag := cfg.Agents[name]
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

	// 9. ContextServers
	srvIDs := make([]string, 0, len(cfg.ContextServers))
	for id := range cfg.ContextServers {
		srvIDs = append(srvIDs, id)
	}
	slices.Sort(srvIDs)
	for _, id := range srvIDs {
		srv := cfg.ContextServers[id]
		if srv.Command != nil && strings.TrimSpace(srv.Command.Path) == "" {
			diags = append(diags, CheckDiagnostic{
				Field:   "context_servers." + id + ".command.path",
				Message: "command.path cannot be empty",
			})
		}
	}

	// 10. Devices
	if strings.TrimSpace(cfg.Devices.ADBServer) != "" {
		if err := validateHostPort(cfg.Devices.ADBServer, false); err != nil {
			diags = append(diags, CheckDiagnostic{
				Field:   "devices.adb_server",
				Message: err.Error(),
			})
		}
	}
	for i, kind := range cfg.Devices.Share {
		if strings.TrimSpace(kind) != "adb" {
			diags = append(diags, CheckDiagnostic{
				Field:   fmt.Sprintf("devices.share[%d]", i),
				Message: fmt.Sprintf("unknown shared device kind %q (expected \"adb\")", kind),
			})
		}
	}

	// 11. Handoff & Limits
	if cfg.Handoff.BudgetTokens < 0 {
		diags = append(diags, CheckDiagnostic{
			Field:   "handoff.budget_tokens",
			Message: fmt.Sprintf("budget_tokens (%d) cannot be negative", cfg.Handoff.BudgetTokens),
		})
	}
	if err := cfg.Limits.Validate(); err != nil {
		diags = append(diags, CheckDiagnostic{
			Field:   "limits",
			Line:    findJSONKeyLine(data, "limits"),
			Message: err.Error(),
		})
	}

	// 12. SSHHosts
	for i, h := range cfg.SSHHosts {
		if err := h.Validate(); err != nil {
			diags = append(diags, CheckDiagnostic{
				Field:   fmt.Sprintf("ssh_hosts[%d]", i),
				Message: err.Error(),
			})
		}
	}

	// 13. Restore
	for i, rule := range cfg.Restore.Rules {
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
		flagNames := make([]string, 0, len(rule.Flags))
		for flagName := range rule.Flags {
			flagNames = append(flagNames, flagName)
		}
		slices.Sort(flagNames)
		for _, flagName := range flagNames {
			action := rule.Flags[flagName]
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

func decodeSingleJSONValue(data []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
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

// structJSONFields returns the map of lowercase-sensitive and folded JSON field
// types derived directly via reflection from the live Go struct type t.
func structJSONFields(t reflect.Type) map[string]reflect.Type {
	if t == textModelType {
		t = textFieldsType
	}
	fields := map[string]reflect.Type{}
	var collect func(st reflect.Type)
	collect = func(st reflect.Type) {
		for i := range st.NumField() {
			f := st.Field(i)
			if f.Anonymous {
				ft := f.Type
				if ft.Kind() == reflect.Pointer {
					ft = ft.Elem()
				}
				if ft.Kind() == reflect.Struct && f.Tag.Get("json") == "" {
					collect(ft)
					continue
				}
			}
			if !f.IsExported() {
				continue
			}
			tag := f.Tag.Get("json")
			if tag == "-" {
				continue
			}
			name, _, _ := strings.Cut(tag, ",")
			if name == "" {
				name = f.Name
			}
			fields[name] = f.Type
		}
	}
	collect(t)
	// Legacy allow_template alias absorbed by Agent.UnmarshalJSON & Profile.UnmarshalJSON.
	if t == agentType || t == profileType {
		fields["allow_template"] = reflect.TypeFor[*bool]()
	}
	return fields
}

func matchStructField(fields map[string]reflect.Type, key string) (reflect.Type, bool) {
	if ft, ok := fields[key]; ok {
		return ft, true
	}
	for k, ft := range fields {
		if strings.EqualFold(k, key) {
			return ft, true
		}
	}
	return nil, false
}

func checkUnknownFieldsAgainstType(fullDoc []byte, raw json.RawMessage, t reflect.Type, prefix string) []CheckDiagnostic {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t == rawMsgType || t.Kind() == reflect.Interface {
		return nil
	}

	switch t.Kind() {
	case reflect.Struct:
		// agentspec.Agent also accepts legacy []string command shorthand.
		if t == agentType && trimmed[0] == '[' {
			return nil
		}
		if trimmed[0] != '{' {
			return nil // type mismatch will be reported by json.Unmarshal
		}
		dec := json.NewDecoder(bytes.NewReader(trimmed))
		if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
			return nil
		}
		fields := structJSONFields(t)
		var diags []CheckDiagnostic
		for dec.More() {
			tok, err := dec.Token()
			if err != nil {
				break
			}
			key, _ := tok.(string)
			var val json.RawMessage
			if err := dec.Decode(&val); err != nil {
				break
			}
			fieldPath := key
			if prefix != "" {
				fieldPath = prefix + "." + key
			}
			ft, ok := matchStructField(fields, key)
			if !ok {
				diags = append(diags, CheckDiagnostic{
					Field:   fieldPath,
					Line:    findJSONKeyLine(fullDoc, key),
					Message: fmt.Sprintf("unknown field %q", key),
				})
				continue
			}
			diags = append(diags, checkUnknownFieldsAgainstType(fullDoc, val, ft, fieldPath)...)
		}
		return diags

	case reflect.Map:
		if t.Key().Kind() != reflect.String || trimmed[0] != '{' {
			return nil
		}
		dec := json.NewDecoder(bytes.NewReader(trimmed))
		if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
			return nil
		}
		var diags []CheckDiagnostic
		elemType := t.Elem()
		for dec.More() {
			tok, err := dec.Token()
			if err != nil {
				break
			}
			key, _ := tok.(string)
			var val json.RawMessage
			if err := dec.Decode(&val); err != nil {
				break
			}
			entryPath := key
			if prefix != "" {
				entryPath = prefix + "." + key
			}
			diags = append(diags, checkUnknownFieldsAgainstType(fullDoc, val, elemType, entryPath)...)
		}
		return diags

	case reflect.Slice, reflect.Array:
		if trimmed[0] != '[' {
			return nil
		}
		var items []json.RawMessage
		if err := json.Unmarshal(trimmed, &items); err != nil {
			return nil
		}
		var diags []CheckDiagnostic
		elemType := t.Elem()
		for i, item := range items {
			itemPath := fmt.Sprintf("%s[%d]", prefix, i)
			diags = append(diags, checkUnknownFieldsAgainstType(fullDoc, item, elemType, itemPath)...)
		}
		return diags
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
