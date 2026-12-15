package apicatalog

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// FieldDoc describes one field of a protobuf message for human and JSON inspection.
type FieldDoc struct {
	Name        string `json:"name"`
	JSONName    string `json:"json_name"`
	Number      int    `json:"number"`
	Type        string `json:"type"`
	Repeated    bool   `json:"repeated,omitempty"`
	Map         bool   `json:"map,omitempty"`
	Optional    bool   `json:"optional,omitempty"`
	Oneof       string `json:"oneof,omitempty"`
	MessageType string `json:"message_type,omitempty"`
	EnumType    string `json:"enum_type,omitempty"`
}

// EnumValueDoc describes one value in a protobuf enum.
type EnumValueDoc struct {
	Name   string `json:"name"`
	Number int    `json:"number"`
}

// EnumDoc describes a protobuf enum referenced by a request or response schema.
type EnumDoc struct {
	Name     string         `json:"name"`
	FullName string         `json:"full_name"`
	Values   []EnumValueDoc `json:"values"`
}

// MessageDoc describes a protobuf message and its fields.
type MessageDoc struct {
	Name     string     `json:"name"`
	FullName string     `json:"full_name"`
	Fields   []FieldDoc `json:"fields"`
}

// DaemonCompatibility reports live daemon version and protocol compatibility.
type DaemonCompatibility struct {
	Connected      bool   `json:"connected"`
	Offline        bool   `json:"offline,omitempty"`
	NodeID         string `json:"node_id,omitempty"`
	NodeName       string `json:"node_name,omitempty"`
	Version        string `json:"version,omitempty"`
	DaemonRevision int64  `json:"daemon_revision,omitempty"`
	ClientRevision int64  `json:"client_revision"`
	Supported      *bool  `json:"supported,omitempty"`
}

// MethodDescription is the full self-documenting description of an RPC method.
type MethodDescription struct {
	Name              string              `json:"name"`
	MessageName       string              `json:"message_name"`
	RequestFullName   string              `json:"request_full_name"`
	RequestTag        int                 `json:"request_tag"`
	ResponseMessage   string              `json:"response_message,omitempty"`
	Responses         []ResponseSpec      `json:"responses,omitempty"`
	Mode              Mode                `json:"mode"`
	MinRevision       int64               `json:"min_revision"`
	RoutedMinRevision int64               `json:"routed_min_revision,omitempty"`
	Category          string              `json:"category"`
	Summary           string              `json:"summary"`
	Routed            bool                `json:"routed"`
	LocalOnly         bool                `json:"local_only,omitempty"`
	RawStream         bool                `json:"raw_stream,omitempty"`
	NoReply           bool                `json:"no_reply,omitempty"`
	Daemon            DaemonCompatibility `json:"daemon"`
	Request           MessageDoc          `json:"request"`
	ResponseSchemas   []MessageDoc        `json:"response_schemas,omitempty"`
	NestedMessages    []MessageDoc        `json:"nested_messages,omitempty"`
	Enums             []EnumDoc           `json:"enums,omitempty"`
	RequestSchema     map[string]any      `json:"request_json_schema"`
	ResponseSchema    map[string]any      `json:"response_json_schema,omitempty"`
	ExamplePayload    json.RawMessage     `json:"example_payload"`
	ExampleCommand    string              `json:"example_command"`
}

// DescribeMethod builds the complete recursive schema, enum catalog, JSON
// Schema, and valid example payload for m.
func DescribeMethod(m *Method, compat DaemonCompatibility) MethodDescription {
	c := newSchemaCollector()
	reqDoc := c.collectMessage(m.RequestDescriptor(), true)

	var respDocs []MessageDoc
	for _, md := range m.ResponseDescriptors() {
		respDocs = append(respDocs, c.collectMessage(md, true))
	}

	reqJSONSchema := BuildJSONSchema(m.RequestDescriptor())
	var respJSONSchema map[string]any
	if resps := m.ResponseDescriptors(); len(resps) > 0 {
		respJSONSchema = BuildJSONSchema(resps[0])
	}

	exampleCompact, examplePretty := ExampleJSON(m)
	cmd := buildExampleCommand(m, exampleCompact)

	return MethodDescription{
		Name:              m.Name,
		MessageName:       m.MessageName,
		RequestFullName:   m.RequestFullName,
		RequestTag:        m.RequestTag,
		ResponseMessage:   m.ResponseMessage,
		Responses:         m.Responses,
		Mode:              m.Mode,
		MinRevision:       m.MinRevision,
		RoutedMinRevision: m.RoutedMinRevision,
		Category:          m.Category,
		Summary:           m.Summary,
		Routed:            m.Routed,
		LocalOnly:         m.LocalOnly,
		RawStream:         m.RawStream,
		NoReply:           m.NoReply,
		Daemon:            compat,
		Request:           reqDoc,
		ResponseSchemas:   respDocs,
		NestedMessages:    c.nested,
		Enums:             c.enums,
		RequestSchema:     reqJSONSchema,
		ResponseSchema:    respJSONSchema,
		ExamplePayload:    json.RawMessage(examplePretty),
		ExampleCommand:    cmd,
	}
}

func buildExampleCommand(m *Method, compactJSON string) string {
	var parts []string
	parts = append(parts, "mako", "api", "call")
	if m.Mode == ModeStream {
		parts = append(parts, "--stream")
	}
	parts = append(parts, m.Name)
	if compactJSON != "" && compactJSON != "{}" {
		parts = append(parts, "'"+compactJSON+"'")
	} else {
		parts = append(parts, "'{}'")
	}
	return strings.Join(parts, " ")
}

type schemaCollector struct {
	seenMsgs  map[protoreflect.FullName]bool
	rootMsgs  map[protoreflect.FullName]bool
	seenEnums map[protoreflect.FullName]bool
	nested    []MessageDoc
	enums     []EnumDoc
}

func newSchemaCollector() *schemaCollector {
	return &schemaCollector{
		seenMsgs:  map[protoreflect.FullName]bool{},
		rootMsgs:  map[protoreflect.FullName]bool{},
		seenEnums: map[protoreflect.FullName]bool{},
	}
}

func isWellKnownScalarMessage(fn protoreflect.FullName) (string, bool) {
	switch fn {
	case "google.protobuf.Timestamp":
		return "timestamp (RFC 3339 string)", true
	case "google.protobuf.Duration":
		return "duration (string)", true
	default:
		return "", false
	}
}

func (c *schemaCollector) collectMessage(md protoreflect.MessageDescriptor, isRoot bool) MessageDoc {
	fn := md.FullName()
	if isRoot {
		c.rootMsgs[fn] = true
	}
	c.seenMsgs[fn] = true

	fields := md.Fields()
	doc := MessageDoc{
		Name:     string(md.Name()),
		FullName: string(fn),
		Fields:   make([]FieldDoc, 0, fields.Len()),
	}

	var childMsgs []protoreflect.MessageDescriptor
	for i := range fields.Len() {
		fd := fields.Get(i)
		fdoc := FieldDoc{
			Name:     string(fd.Name()),
			JSONName: fd.JSONName(),
			Number:   int(fd.Number()),
			Optional: fd.HasOptionalKeyword(),
		}
		if oo := fd.ContainingOneof(); oo != nil && !oo.IsSynthetic() {
			fdoc.Oneof = string(oo.Name())
		}
		switch {
		case fd.IsMap():
			fdoc.Map = true
			kType := scalarTypeString(fd.MapKey())
			valFD := fd.MapValue()
			vType := fieldElementTypeString(valFD)
			fdoc.Type = fmt.Sprintf("map<%s, %s>", kType, vType)
			if valFD.Kind() == protoreflect.MessageKind {
				if _, wkt := isWellKnownScalarMessage(valFD.Message().FullName()); !wkt {
					fdoc.MessageType = string(valFD.Message().FullName())
					childMsgs = append(childMsgs, valFD.Message())
				}
			} else if valFD.Kind() == protoreflect.EnumKind {
				fdoc.EnumType = string(valFD.Enum().FullName())
				c.collectEnum(valFD.Enum())
			}
		case fd.IsList():
			fdoc.Repeated = true
			elem := fieldElementTypeString(fd)
			fdoc.Type = "repeated " + elem
			if fd.Kind() == protoreflect.MessageKind {
				if _, wkt := isWellKnownScalarMessage(fd.Message().FullName()); !wkt {
					fdoc.MessageType = string(fd.Message().FullName())
					childMsgs = append(childMsgs, fd.Message())
				}
			} else if fd.Kind() == protoreflect.EnumKind {
				fdoc.EnumType = string(fd.Enum().FullName())
				c.collectEnum(fd.Enum())
			}
		default:
			fdoc.Type = fieldElementTypeString(fd)
			if fd.Kind() == protoreflect.MessageKind {
				if _, wkt := isWellKnownScalarMessage(fd.Message().FullName()); !wkt {
					fdoc.MessageType = string(fd.Message().FullName())
					childMsgs = append(childMsgs, fd.Message())
				}
			} else if fd.Kind() == protoreflect.EnumKind {
				fdoc.EnumType = string(fd.Enum().FullName())
				c.collectEnum(fd.Enum())
			}
		}
		doc.Fields = append(doc.Fields, fdoc)
	}

	for _, child := range childMsgs {
		cfn := child.FullName()
		if c.seenMsgs[cfn] {
			continue
		}
		nestedDoc := c.collectMessage(child, false)
		if !c.rootMsgs[cfn] {
			c.nested = append(c.nested, nestedDoc)
		}
	}
	return doc
}

func (c *schemaCollector) collectEnum(ed protoreflect.EnumDescriptor) {
	fn := ed.FullName()
	if c.seenEnums[fn] {
		return
	}
	c.seenEnums[fn] = true
	vals := ed.Values()
	edoc := EnumDoc{
		Name:     string(ed.Name()),
		FullName: string(fn),
		Values:   make([]EnumValueDoc, 0, vals.Len()),
	}
	for i := range vals.Len() {
		v := vals.Get(i)
		edoc.Values = append(edoc.Values, EnumValueDoc{
			Name:   string(v.Name()),
			Number: int(v.Number()),
		})
	}
	c.enums = append(c.enums, edoc)
}

func fieldElementTypeString(fd protoreflect.FieldDescriptor) string {
	switch fd.Kind() {
	case protoreflect.MessageKind:
		if wkt, ok := isWellKnownScalarMessage(fd.Message().FullName()); ok {
			return wkt
		}
		return string(fd.Message().Name())
	case protoreflect.EnumKind:
		return "enum " + string(fd.Enum().Name())
	default:
		return scalarTypeString(fd)
	}
}

func scalarTypeString(fd protoreflect.FieldDescriptor) string {
	switch fd.Kind() {
	case protoreflect.BoolKind:
		return "bool"
	case protoreflect.Int32Kind, protoreflect.Sint32Kind, protoreflect.Sfixed32Kind:
		return "int32"
	case protoreflect.Uint32Kind, protoreflect.Fixed32Kind:
		return "uint32"
	case protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind:
		return "int64"
	case protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
		return "uint64"
	case protoreflect.FloatKind:
		return "float"
	case protoreflect.DoubleKind:
		return "double"
	case protoreflect.StringKind:
		return "string"
	case protoreflect.BytesKind:
		return "bytes (base64)"
	default:
		return fd.Kind().String()
	}
}

// BuildJSONSchema generates a recursive JSON Schema (Draft 2020-12 compatible)
// directly from md, using $defs/$ref to represent nested and self-referential
// protobuf messages without cycle overflow.
func BuildJSONSchema(md protoreflect.MessageDescriptor) map[string]any {
	defs := map[string]any{}
	building := map[protoreflect.FullName]bool{}

	var buildMsg func(protoreflect.MessageDescriptor, bool) map[string]any
	buildFieldElem := func(fd protoreflect.FieldDescriptor) map[string]any {
		switch fd.Kind() {
		case protoreflect.BoolKind:
			return map[string]any{"type": "boolean"}
		case protoreflect.Int32Kind, protoreflect.Sint32Kind, protoreflect.Sfixed32Kind,
			protoreflect.Uint32Kind, protoreflect.Fixed32Kind:
			return map[string]any{"type": "integer"}
		case protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind,
			protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
			// protojson accepts both numbers and quoted 64-bit integers.
			return map[string]any{"type": []string{"integer", "string"}}
		case protoreflect.FloatKind, protoreflect.DoubleKind:
			return map[string]any{"type": "number"}
		case protoreflect.StringKind:
			return map[string]any{"type": "string"}
		case protoreflect.BytesKind:
			return map[string]any{"type": "string", "contentEncoding": "base64"}
		case protoreflect.EnumKind:
			ed := fd.Enum()
			names := make([]string, 0, ed.Values().Len())
			for i := range ed.Values().Len() {
				names = append(names, string(ed.Values().Get(i).Name()))
			}
			return map[string]any{
				"type": "string",
				"enum": names,
			}
		case protoreflect.MessageKind:
			switch fd.Message().FullName() {
			case "google.protobuf.Timestamp":
				return map[string]any{"type": "string", "format": "date-time"}
			case "google.protobuf.Duration":
				return map[string]any{"type": "string"}
			}
			fn := string(fd.Message().FullName())
			if _, ok := defs[fn]; !ok && !building[fd.Message().FullName()] {
				defs[fn] = buildMsg(fd.Message(), false)
			}
			return map[string]any{"$ref": "#/$defs/" + fn}
		default:
			return map[string]any{"type": "string"}
		}
	}

	buildMsg = func(cur protoreflect.MessageDescriptor, root bool) map[string]any {
		building[cur.FullName()] = true
		defer delete(building, cur.FullName())

		props := map[string]any{}
		fields := cur.Fields()
		for i := range fields.Len() {
			fd := fields.Get(i)
			var fschema map[string]any
			switch {
			case fd.IsMap():
				fschema = map[string]any{
					"type":                 "object",
					"additionalProperties": buildFieldElem(fd.MapValue()),
				}
			case fd.IsList():
				fschema = map[string]any{
					"type":  "array",
					"items": buildFieldElem(fd),
				}
			default:
				fschema = buildFieldElem(fd)
			}
			if fd.JSONName() != string(fd.Name()) {
				fschema["x-json-name"] = fd.JSONName()
			}
			if oo := fd.ContainingOneof(); oo != nil && !oo.IsSynthetic() {
				fschema["x-oneof"] = string(oo.Name())
			}
			props[string(fd.Name())] = fschema
		}

		schema := map[string]any{
			"type":                 "object",
			"title":                string(cur.Name()),
			"x-protobuf-full-name": string(cur.FullName()),
			"properties":           props,
		}
		if root && len(defs) > 0 {
			schema["$defs"] = defs
		}
		return schema
	}

	root := buildMsg(md, true)
	if len(defs) > 0 {
		root["$defs"] = defs
	}
	return root
}

// ExampleJSON generates a valid protojson request payload (both compact single-line
// and 2-space indented forms) for invoking m via `mako api call`.
func ExampleJSON(m *Method) (compact string, pretty string) {
	msg := NewRequest(m)
	populateExampleMessage(msg.ProtoReflect(), 0, map[protoreflect.FullName]bool{})

	compactBytes, err := protojson.MarshalOptions{UseProtoNames: true}.Marshal(msg)
	if err != nil {
		return "{}", "{}"
	}
	var compactBuf bytes.Buffer
	if json.Compact(&compactBuf, compactBytes) != nil {
		compact = string(compactBytes)
	} else {
		compact = compactBuf.String()
	}

	var prettyBuf bytes.Buffer
	if json.Indent(&prettyBuf, compactBuf.Bytes(), "", "  ") != nil {
		pretty = compact
	} else {
		pretty = prettyBuf.String()
	}
	return compact, pretty
}

func populateExampleMessage(m protoreflect.Message, depth int, active map[protoreflect.FullName]bool) {
	md := m.Descriptor()
	fn := md.FullName()
	if active[fn] || depth > 1 {
		return
	}
	active[fn] = true
	defer delete(active, fn)

	fields := md.Fields()
	if fields.Len() == 0 {
		return
	}

	seenOneofs := map[protoreflect.Name]bool{}
	populated := 0
	for i := range fields.Len() {
		fd := fields.Get(i)
		name := string(fd.Name())
		// Leave optional routing node_id unset by default when other meaningful
		// fields exist so the example runs against the connected daemon out of the box.
		if depth == 0 && (name == "node_id" || name == "to_node") && fields.Len() > 1 {
			continue
		}
		if oo := fd.ContainingOneof(); oo != nil && !oo.IsSynthetic() {
			if seenOneofs[oo.Name()] {
				continue
			}
			seenOneofs[oo.Name()] = true
		}
		// Keep examples concise: populate up to 4 representative fields at root,
		// and 2 fields in nested messages.
		maxFields := 4
		if depth > 0 {
			maxFields = 2
		}
		if populated >= maxFields {
			break
		}
		if setExampleField(m, fd, depth, active) {
			populated++
		}
	}
}

func setExampleField(m protoreflect.Message, fd protoreflect.FieldDescriptor, depth int, active map[protoreflect.FullName]bool) bool {
	if fd.IsMap() {
		if fd.MapKey().Kind() != protoreflect.StringKind {
			return false
		}
		mp := m.Mutable(fd).Map()
		if fd.MapValue().Kind() == protoreflect.MessageKind {
			elem := mp.NewValue()
			if !fillSampleMessage(elem.Message(), depth+1, active) {
				return false
			}
			mp.Set(protoreflect.ValueOfString("key").MapKey(), elem)
			return true
		}
		val, ok := sampleScalarValue(fd.MapValue())
		if !ok {
			return false
		}
		mp.Set(protoreflect.ValueOfString("key").MapKey(), val)
		return true
	}
	if fd.IsList() {
		list := m.Mutable(fd).List()
		if fd.Kind() == protoreflect.MessageKind {
			elem := list.NewElement()
			if !fillSampleMessage(elem.Message(), depth+1, active) {
				return false
			}
			list.Append(elem)
			return true
		}
		val, ok := sampleScalarValue(fd)
		if !ok {
			return false
		}
		list.Append(val)
		return true
	}
	if fd.Kind() == protoreflect.MessageKind {
		sub := m.NewField(fd).Message()
		if !fillSampleMessage(sub, depth+1, active) {
			return false
		}
		m.Set(fd, protoreflect.ValueOfMessage(sub))
		return true
	}
	val, ok := sampleScalarValue(fd)
	if !ok {
		return false
	}
	m.Set(fd, val)
	return true
}

func fillSampleMessage(sub protoreflect.Message, depth int, active map[protoreflect.FullName]bool) bool {
	switch sub.Descriptor().FullName() {
	case "google.protobuf.Timestamp":
		ts := timestamppb.New(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
		proto.Merge(sub.Interface(), ts)
		return true
	case "google.protobuf.Duration":
		return false
	}
	if depth > 1 || active[sub.Descriptor().FullName()] {
		return false
	}
	populateExampleMessage(sub, depth, active)
	return true
}

func sampleScalarValue(fd protoreflect.FieldDescriptor) (protoreflect.Value, bool) {
	name := string(fd.Name())
	switch fd.Kind() {
	case protoreflect.StringKind:
		return protoreflect.ValueOfString(sampleStringForField(name)), true
	case protoreflect.BoolKind:
		return protoreflect.ValueOfBool(sampleBoolForField(name)), true
	case protoreflect.Int32Kind, protoreflect.Sint32Kind, protoreflect.Sfixed32Kind:
		return protoreflect.ValueOfInt32(sampleInt32ForField(name)), true
	case protoreflect.Uint32Kind, protoreflect.Fixed32Kind:
		return protoreflect.ValueOfUint32(sampleUint32ForField(name)), true
	case protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind:
		return protoreflect.ValueOfInt64(int64(sampleInt32ForField(name))), true
	case protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
		return protoreflect.ValueOfUint64(uint64(sampleUint32ForField(name))), true
	case protoreflect.FloatKind:
		return protoreflect.ValueOfFloat32(1.0), true
	case protoreflect.DoubleKind:
		return protoreflect.ValueOfFloat64(1.0), true
	case protoreflect.BytesKind:
		return protoreflect.ValueOfBytes([]byte("hello")), true
	case protoreflect.EnumKind:
		vals := fd.Enum().Values()
		if vals.Len() == 0 {
			return protoreflect.Value{}, false
		}
		// Prefer first non-zero enum value when available so protojson emits it.
		pick := vals.Get(0)
		if vals.Len() > 1 && pick.Number() == 0 {
			pick = vals.Get(1)
		}
		return protoreflect.ValueOfEnum(pick.Number()), true
	default:
		return protoreflect.Value{}, false
	}
}

func sampleStringForField(name string) string {
	switch name {
	case "path", "root", "dir", "project", "project_dir", "folder":
		return "."
	case "session_id", "source_session_id", "parent_session_id":
		return "sess-example"
	case "agent":
		return "claude"
	case "action":
		return protocol.ClientActionFocusWindow
	case "client", "client_id":
		return "desktop-1"
	case "client_name":
		return "mako-gui"
	case "kind":
		return "desktop"
	case "format":
		return protocol.CaptureFormatText
	case "scope", "diff_scope":
		return protocol.DiffScopeUncommitted
	case "op":
		return "list"
	case "query":
		return "TODO"
	case "branch", "base":
		return "main"
	case "name":
		return "example"
	case "text", "prompt", "message":
		return "hello"
	case "node_id", "to_node":
		return ""
	default:
		return "example"
	}
}

func sampleBoolForField(name string) bool {
	switch name {
	case "dry_run", "kill_sessions", "force", "raw":
		return false
	default:
		return true
	}
}

func sampleInt32ForField(name string) int32 {
	switch name {
	case "limit", "max_results":
		return 20
	case "pid":
		return 1234
	default:
		return 1
	}
}

func sampleUint32ForField(name string) uint32 {
	switch name {
	case "cols":
		return 120
	case "rows":
		return 40
	case "port":
		return 8080
	default:
		return 1
	}
}
