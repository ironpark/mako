package codemode

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"
)

// SearchOptions controls which namespaces, methods, and detail level RenderAPI emits.
type SearchOptions struct {
	Namespace string
	Query     string
	Detail    string // "overview" (default) or "full"
}

// SearchResult is the structured output of RenderAPI / search_mako_api.
type SearchResult struct {
	Detail       string   `json:"detail"`
	Namespaces   []string `json:"namespaces"`
	MethodCount  int      `json:"method_count"`
	TotalMethods int      `json:"total_methods"`
	Declarations string   `json:"declarations"`
}

// RenderAPI filters specs according to opts and generates valid TypeScript
// declarations describing the session's permitted mako.* API.
func RenderAPI(specs []MethodSpec, self SelfInfo, opts SearchOptions) SearchResult {
	detail := strings.ToLower(strings.TrimSpace(opts.Detail))
	if detail != "full" && detail != "overview" {
		detail = "overview"
	}
	nsFilters := parseNamespaceFilters(opts.Namespace)
	query := strings.ToLower(strings.TrimSpace(opts.Query))

	sorted := slices.Clone(specs)
	slices.SortFunc(sorted, func(a, b MethodSpec) int {
		if c := strings.Compare(a.Namespace, b.Namespace); c != 0 {
			return c
		}
		return strings.Compare(a.Method, b.Method)
	})

	allNSMap := make(map[string]struct{})
	var matched []MethodSpec
	for _, s := range sorted {
		if s.Namespace == "" || s.Method == "" {
			continue
		}
		allNSMap[s.Namespace] = struct{}{}
		if len(nsFilters) > 0 {
			if _, ok := nsFilters[strings.ToLower(s.Namespace)]; !ok {
				continue
			}
		}
		if query != "" && !matchesQuery(s, query) {
			continue
		}
		matched = append(matched, s)
	}

	allNamespaces := make([]string, 0, len(allNSMap))
	for ns := range allNSMap {
		allNamespaces = append(allNamespaces, ns)
	}
	slices.Sort(allNamespaces)

	var dts string
	if detail == "full" {
		dts = renderFullDTS(matched, self)
	} else {
		dts = renderOverviewDTS(matched, self)
	}
	return SearchResult{
		Detail:       detail,
		Namespaces:   allNamespaces,
		MethodCount:  len(matched),
		TotalMethods: len(sorted),
		Declarations: dts,
	}
}

func parseNamespaceFilters(raw string) map[string]struct{} {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var out map[string]struct{}
	for _, part := range strings.Split(raw, ",") {
		p := strings.ToLower(strings.TrimSpace(part))
		if p == "" {
			continue
		}
		if out == nil {
			out = make(map[string]struct{})
		}
		out[p] = struct{}{}
	}
	return out
}

func matchesQuery(s MethodSpec, query string) bool {
	if strings.Contains(strings.ToLower(s.Op()), query) ||
		strings.Contains(strings.ToLower(s.ToolName), query) ||
		strings.Contains(strings.ToLower(s.Summary), query) ||
		strings.Contains(strings.ToLower(s.Notes), query) {
		return true
	}
	if s.ArgsType != nil && structMatchesQuery(s.ArgsType, query, make(map[reflect.Type]bool)) {
		return true
	}
	if s.ResultType != nil && structMatchesQuery(s.ResultType, query, make(map[reflect.Type]bool)) {
		return true
	}
	return false
}

func structMatchesQuery(t reflect.Type, query string, seen map[reflect.Type]bool) bool {
	t = derefType(t)
	if t == nil || seen[t] {
		return false
	}
	if t.Kind() != reflect.Struct {
		return false
	}
	seen[t] = true
	if strings.Contains(strings.ToLower(t.Name()), query) {
		return true
	}
	for i := range t.NumField() {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		if f.Anonymous {
			if structMatchesQuery(f.Type, query, seen) {
				return true
			}
			continue
		}
		name, skip := jsonFieldName(f)
		if skip {
			continue
		}
		if strings.Contains(strings.ToLower(name), query) ||
			strings.Contains(strings.ToLower(f.Tag.Get("jsonschema")), query) {
			return true
		}
	}
	return false
}

func renderOverviewDTS(specs []MethodSpec, self SelfInfo) string {
	var b strings.Builder
	b.WriteString("// Mako Code Mode API overview (pass detail: \"full\" for full argument/result interfaces).\n")
	fmt.Fprintf(&b, "// Session: id=%s project=%s sandboxed=%t\n\n", self.SessionID, self.ProjectID, self.Sandboxed)
	b.WriteString("declare namespace mako {\n")
	b.WriteString("  const self: Readonly<MakoSelf>;\n")
	b.WriteString("  /** Arguments passed via run_mako_script({ args }) (defaults to {}). */\n")
	b.WriteString("  const args: Readonly<Record<string, unknown>>;\n")
	b.WriteString("  function log(...args: unknown[]): void;\n")
	b.WriteString("  /** Pause for ms (0..30000) between pipeline steps without consuming JS CPU time. */\n")
	b.WriteString("  function sleep(ms: number): Promise<void>;\n")
	b.WriteString("  /** Poll fn() until it returns a truthy value (for browser/UI readiness; never use to poll messages.read). */\n")
	b.WriteString("  function waitFor<T>(fn: () => Promise<T | null | undefined | false> | T | null | undefined | false, opts?: { timeoutMs?: number; intervalMs?: number }): Promise<T>;\n")
	b.WriteString("  /** Retry fn(attempt) on transient errors with exponential backoff (attempts 1..10, default 3). */\n")
	b.WriteString("  function retry<T>(fn: (attempt: number) => Promise<T> | T, opts?: { attempts?: number; delayMs?: number; backoff?: number }): Promise<T>;\n")
	b.WriteString("  /** Run fn(item, index) across items with bounded concurrency (1..16, default 4), preserving order. */\n")
	b.WriteString("  function map<T, R>(items: readonly T[], fn: (item: T, index: number) => Promise<R> | R, opts?: { concurrency?: number }): Promise<R[]>;\n")
	b.WriteString("  function attachImage(handle: MakoImageHandle): void;\n")

	byNS := groupByNamespace(specs)
	for _, g := range byNS {
		b.WriteString("\n  namespace " + g.namespace + " {\n")
		for _, m := range g.methods {
			if m.Summary != "" {
				b.WriteString("    /** " + sanitizeDoc(m.Summary) + methodBadges(m) + " */\n")
			}
			b.WriteString("    function " + m.Method + "(")
			if m.ArgsType != nil {
				argsTypeName := typeDisplayName(m.ArgsType, m, "Args")
				opt := ""
				if allFieldsOptional(m.ArgsType) {
					opt = "?"
				}
				b.WriteString("args" + opt + ": " + argsTypeName)
			}
			resTypeName := "unknown"
			if m.ResultType != nil {
				resTypeName = typeDisplayName(m.ResultType, m, "Result")
			}
			b.WriteString("): Promise<" + resTypeName + ">;\n")
		}
		b.WriteString("  }\n")
	}
	b.WriteString("}\n")
	return b.String()
}

func renderFullDTS(specs []MethodSpec, self SelfInfo) string {
	gen := newDTSGenerator()
	gen.registerNamedStruct(reflect.TypeOf(SelfInfo{}), "MakoSelf")
	gen.registerNamedStruct(reflect.TypeOf(ImageHandle{}), "MakoImageHandle")

	type renderedMethod struct {
		spec       MethodSpec
		argsParam  string
		resultType string
	}
	type renderedNS struct {
		namespace string
		methods   []renderedMethod
	}

	byNS := groupByNamespace(specs)
	groups := make([]renderedNS, 0, len(byNS))
	for _, g := range byNS {
		rg := renderedNS{namespace: g.namespace}
		for _, m := range g.methods {
			rm := renderedMethod{spec: m}
			if m.ArgsType != nil {
				opt := ""
				if allFieldsOptional(m.ArgsType) {
					opt = "?"
				}
				tsType := gen.tsTypeForRoot(m.ArgsType, typeDisplayName(m.ArgsType, m, "Args"))
				rm.argsParam = "args" + opt + ": " + tsType
			}
			if m.ResultType != nil {
				rm.resultType = gen.tsTypeForRoot(m.ResultType, typeDisplayName(m.ResultType, m, "Result"))
			} else {
				rm.resultType = "unknown"
			}
			rg.methods = append(rg.methods, rm)
		}
		groups = append(groups, rg)
	}

	var b strings.Builder
	b.WriteString("// Mako Code Mode API TypeScript declarations.\n")
	fmt.Fprintf(&b, "// Session: id=%s project=%s sandboxed=%t\n\n", self.SessionID, self.ProjectID, self.Sandboxed)

	for _, decl := range gen.decls {
		b.WriteString(decl)
		b.WriteString("\n")
	}

	b.WriteString("declare namespace mako {\n")
	b.WriteString("  const self: Readonly<MakoSelf>;\n")
	b.WriteString("  /** Arguments passed via run_mako_script({ args }) (defaults to {}). */\n")
	b.WriteString("  const args: Readonly<Record<string, unknown>>;\n")
	b.WriteString("  function log(...args: unknown[]): void;\n")
	b.WriteString("  /** Pause for ms (0..30000) between pipeline steps without consuming JS CPU time. */\n")
	b.WriteString("  function sleep(ms: number): Promise<void>;\n")
	b.WriteString("  /** Poll fn() until it returns a truthy value (for browser/UI readiness; never use to poll messages.read). */\n")
	b.WriteString("  function waitFor<T>(fn: () => Promise<T | null | undefined | false> | T | null | undefined | false, opts?: { timeoutMs?: number; intervalMs?: number }): Promise<T>;\n")
	b.WriteString("  /** Retry fn(attempt) on transient errors with exponential backoff (attempts 1..10, default 3). */\n")
	b.WriteString("  function retry<T>(fn: (attempt: number) => Promise<T> | T, opts?: { attempts?: number; delayMs?: number; backoff?: number }): Promise<T>;\n")
	b.WriteString("  /** Run fn(item, index) across items with bounded concurrency (1..16, default 4), preserving order. */\n")
	b.WriteString("  function map<T, R>(items: readonly T[], fn: (item: T, index: number) => Promise<R> | R, opts?: { concurrency?: number }): Promise<R[]>;\n")
	b.WriteString("  function attachImage(handle: MakoImageHandle): void;\n")
	for _, g := range groups {
		b.WriteString("\n  namespace " + g.namespace + " {\n")
		for _, rm := range g.methods {
			m := rm.spec
			if m.Summary != "" || m.Notes != "" {
				b.WriteString("    /**\n")
				if m.Summary != "" {
					b.WriteString("     * " + sanitizeDoc(m.Summary) + methodBadges(m) + "\n")
				}
				if m.Notes != "" {
					b.WriteString("     * " + sanitizeDoc(m.Notes) + "\n")
				}
				b.WriteString("     */\n")
			}
			fmt.Fprintf(&b, "    function %s(%s): Promise<%s>;\n", m.Method, rm.argsParam, rm.resultType)
		}
		b.WriteString("  }\n")
	}
	b.WriteString("}\n")
	return b.String()
}

type nsGroup struct {
	namespace string
	methods   []MethodSpec
}

func groupByNamespace(specs []MethodSpec) []nsGroup {
	var out []nsGroup
	for _, s := range specs {
		if len(out) == 0 || out[len(out)-1].namespace != s.Namespace {
			out = append(out, nsGroup{namespace: s.Namespace})
		}
		out[len(out)-1].methods = append(out[len(out)-1].methods, s)
	}
	return out
}

func methodBadges(m MethodSpec) string {
	var badges []string
	if m.ReadOnly {
		badges = append(badges, "read-only")
	}
	if m.Approval != "" {
		badges = append(badges, "approval: "+m.Approval)
	}
	if len(badges) == 0 {
		return ""
	}
	return " [" + strings.Join(badges, ", ") + "]"
}

func sanitizeDoc(s string) string {
	s = strings.ReplaceAll(s, "*/", "* /")
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	return strings.TrimSpace(s)
}

func typeDisplayName(t reflect.Type, m MethodSpec, suffix string) string {
	t = derefType(t)
	if t == nil {
		return "unknown"
	}
	if t == reflect.TypeOf(ImageHandle{}) {
		return "MakoImageHandle"
	}
	if t == reflect.TypeOf(SelfInfo{}) {
		return "MakoSelf"
	}
	if t.Kind() == reflect.Struct && t.Name() != "" {
		return sanitizeTypeIdent(t.Name())
	}
	if t.Kind() == reflect.Struct {
		return pascalCase(m.Namespace) + pascalCase(m.Method) + suffix
	}
	return inlineSimpleType(t)
}

func inlineSimpleType(t reflect.Type) string {
	t = derefType(t)
	if t == nil {
		return "unknown"
	}
	if t == rawMessageType {
		return "unknown"
	}
	if t == timeType {
		return "string"
	}
	switch t.Kind() {
	case reflect.String:
		return "string"
	case reflect.Bool:
		return "boolean"
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
		reflect.Float32, reflect.Float64:
		return "number"
	case reflect.Slice, reflect.Array:
		if t.Elem().Kind() == reflect.Uint8 {
			return "string" // encoding/json base64-encodes []byte
		}
		return inlineSimpleType(t.Elem()) + "[]"
	case reflect.Map:
		return "Record<string, " + inlineSimpleType(t.Elem()) + ">"
	default:
		return "unknown"
	}
}

func pascalCase(s string) string {
	parts := strings.FieldsFunc(s, func(r rune) bool {
		return r == '_' || r == '-' || r == '.' || r == ' '
	})
	var b strings.Builder
	for _, p := range parts {
		if p == "" {
			continue
		}
		b.WriteString(strings.ToUpper(p[:1]) + p[1:])
	}
	if b.Len() == 0 {
		return "Type"
	}
	return b.String()
}

func sanitizeTypeIdent(name string) string {
	if idx := strings.IndexByte(name, '['); idx >= 0 {
		name = name[:idx]
	}
	var b strings.Builder
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' {
			b.WriteRune(r)
		}
	}
	out := b.String()
	if out == "" {
		return "MakoType"
	}
	if out[0] >= 'a' && out[0] <= 'z' {
		out = strings.ToUpper(out[:1]) + out[1:]
	}
	return out
}

var (
	rawMessageType = reflect.TypeOf(json.RawMessage{})
	timeType       = reflect.TypeOf(time.Time{})
)

type dtsGenerator struct {
	byType    map[reflect.Type]string
	usedNames map[string]reflect.Type
	emitted   map[string]bool
	decls     []string
}

func newDTSGenerator() *dtsGenerator {
	return &dtsGenerator{
		byType:    make(map[reflect.Type]string),
		usedNames: make(map[string]reflect.Type),
		emitted:   make(map[string]bool),
	}
}

func (g *dtsGenerator) registerNamedStruct(t reflect.Type, preferred string) string {
	t = derefType(t)
	if t == nil || t.Kind() != reflect.Struct {
		return "unknown"
	}
	if name, ok := g.byType[t]; ok {
		return name
	}
	name := g.claimName(preferred, t)
	g.byType[t] = name
	g.emitStruct(t, name)
	return name
}

func (g *dtsGenerator) claimName(preferred string, t reflect.Type) string {
	base := sanitizeTypeIdent(preferred)
	if existing, ok := g.usedNames[base]; !ok || existing == t {
		g.usedNames[base] = t
		return base
	}
	for i := 2; ; i++ {
		cand := fmt.Sprintf("%s%d", base, i)
		if existing, ok := g.usedNames[cand]; !ok || existing == t {
			g.usedNames[cand] = t
			return cand
		}
	}
}

func (g *dtsGenerator) tsTypeForRoot(t reflect.Type, preferredName string) string {
	t = derefType(t)
	if t == nil {
		return "unknown"
	}
	if t.Kind() == reflect.Struct && t != timeType {
		return g.registerNamedStruct(t, preferredName)
	}
	return g.tsType(t)
}

func (g *dtsGenerator) tsType(t reflect.Type) string {
	if t == nil {
		return "unknown"
	}
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t == rawMessageType {
		return "unknown"
	}
	if t == timeType {
		return "string"
	}
	if t == reflect.TypeOf(ImageHandle{}) {
		return g.registerNamedStruct(t, "MakoImageHandle")
	}
	if t == reflect.TypeOf(SelfInfo{}) {
		return g.registerNamedStruct(t, "MakoSelf")
	}
	switch t.Kind() {
	case reflect.String:
		return "string"
	case reflect.Bool:
		return "boolean"
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
		reflect.Float32, reflect.Float64:
		return "number"
	case reflect.Slice, reflect.Array:
		if t.Elem().Kind() == reflect.Uint8 {
			return "string"
		}
		elem := g.tsType(t.Elem())
		if strings.ContainsAny(elem, " |&") {
			return "(" + elem + ")[]"
		}
		return elem + "[]"
	case reflect.Map:
		return "Record<string, " + g.tsType(t.Elem()) + ">"
	case reflect.Struct:
		if t.Name() != "" {
			return g.registerNamedStruct(t, t.Name())
		}
		return g.inlineStruct(t)
	case reflect.Interface:
		return "unknown"
	default:
		return "unknown"
	}
}

func (g *dtsGenerator) emitStruct(t reflect.Type, name string) {
	if g.emitted[name] {
		return
	}
	g.emitted[name] = true

	var b strings.Builder
	fmt.Fprintf(&b, "interface %s {\n", name)
	g.writeStructFields(&b, t, "  ")
	b.WriteString("}\n")
	g.decls = append(g.decls, b.String())
}

func (g *dtsGenerator) inlineStruct(t reflect.Type) string {
	var b strings.Builder
	b.WriteString("{ ")
	fields := collectStructFields(t)
	for i, f := range fields {
		if i > 0 {
			b.WriteString("; ")
		}
		opt := ""
		if f.optional {
			opt = "?"
		}
		fmt.Fprintf(&b, "%s%s: %s", formatPropName(f.name), opt, g.tsType(f.typ))
	}
	b.WriteString(" }")
	return b.String()
}

func (g *dtsGenerator) writeStructFields(b *strings.Builder, t reflect.Type, indent string) {
	fields := collectStructFields(t)
	for _, f := range fields {
		if f.doc != "" {
			fmt.Fprintf(b, "%s/** %s */\n", indent, sanitizeDoc(f.doc))
		}
		opt := ""
		if f.optional {
			opt = "?"
		}
		fmt.Fprintf(b, "%s%s%s: %s;\n", indent, formatPropName(f.name), opt, g.tsType(f.typ))
	}
}

type structFieldInfo struct {
	name     string
	typ      reflect.Type
	optional bool
	doc      string
}

func collectStructFields(t reflect.Type) []structFieldInfo {
	t = derefType(t)
	if t == nil || t.Kind() != reflect.Struct {
		return nil
	}
	var out []structFieldInfo
	for i := range t.NumField() {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		if f.Anonymous {
			if f.Tag.Get("json") == "" && derefType(f.Type).Kind() == reflect.Struct {
				out = append(out, collectStructFields(f.Type)...)
				continue
			}
		}
		name, skip := jsonFieldName(f)
		if skip {
			continue
		}
		opt := isFieldOptional(f)
		doc := extractFieldDoc(f)
		out = append(out, structFieldInfo{
			name:     name,
			typ:      f.Type,
			optional: opt,
			doc:      doc,
		})
	}
	return out
}

func allFieldsOptional(t reflect.Type) bool {
	t = derefType(t)
	if t == nil {
		return true
	}
	if t.Kind() != reflect.Struct {
		return false
	}
	fields := collectStructFields(t)
	for _, f := range fields {
		if !f.optional {
			return false
		}
	}
	return true
}

func derefType(t reflect.Type) reflect.Type {
	for t != nil && t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	return t
}

func jsonFieldName(f reflect.StructField) (string, bool) {
	tag := f.Tag.Get("json")
	if tag == "-" {
		return "", true
	}
	if tag == "" {
		return f.Name, false
	}
	name, _, _ := strings.Cut(tag, ",")
	if name == "" {
		return f.Name, false
	}
	return name, false
}

func isFieldOptional(f reflect.StructField) bool {
	if f.Type.Kind() == reflect.Pointer {
		return true
	}
	tag := f.Tag.Get("json")
	if tag == "" {
		return false
	}
	parts := strings.Split(tag, ",")
	for _, p := range parts[1:] {
		if p == "omitempty" || p == "omitzero" {
			return true
		}
	}
	return false
}

func extractFieldDoc(f reflect.StructField) string {
	// MCP SDK struct tags place descriptions directly in `jsonschema:"..."`.
	// Some older tags use `jsonschema:"description=..."` or `jsonschema:"...,description=..."`.
	raw := strings.TrimSpace(f.Tag.Get("jsonschema"))
	if raw == "" {
		return ""
	}
	if strings.HasPrefix(raw, "description=") {
		return strings.TrimSpace(strings.TrimPrefix(raw, "description="))
	}
	return raw
}

func formatPropName(name string) string {
	if isValidJSIdent(name) {
		return name
	}
	b, _ := json.Marshal(name)
	return string(b)
}

func isValidJSIdent(s string) bool {
	if s == "" {
		return false
	}
	for i, r := range s {
		if i == 0 {
			if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || r == '_' || r == '$') {
				return false
			}
		} else {
			if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '$') {
				return false
			}
		}
	}
	return true
}
