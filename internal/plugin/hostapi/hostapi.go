// Package hostapi implements the plugin host contract.
package hostapi

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"unicode"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

//go:embed mako.js
var JS string

//go:embed mako.d.ts
var DTS string

// TopicMeta describes a payload arm and its delivery contract.
type TopicMeta struct {
	Permission             string
	DeliveryClass          DeliveryClass
	WakeAllowed            bool
	EntityKey, CoalesceKey string
	Field, Payload         string
}

type Method struct {
	Name, Permission string
	Gesture          GesturePolicy
}

func LookupMethod(name string) (Method, bool) {
	b, ok := bindings[name]
	return b.Method, ok
}

// Authority resolves grants and the live gesture for this particular invocation.
// Gesture must validate the guest-carried token against its live invocation.
// Missing, expired, or mismatched tokens confer no gesture, even when ctx
// belongs to a later invocation which does have a gesture.
type Authority interface {
	Has(string) bool
	Gesture(ctx context.Context, token string) GesturePolicy
}

// DecodeRequest reads a request into the generated concrete message after admission.
type DecodeRequest func(proto.Message) error

type invokeMethod func(context.Context, Handler, DecodeRequest) (proto.Message, error)

type binding struct {
	Method
	invoke invokeMethod
}

func bind[Q any, Req interface {
	*Q
	proto.Message
}, Resp proto.Message](fn func(Handler, context.Context, Req) (Resp, error)) invokeMethod {
	return func(ctx context.Context, h Handler, decode DecodeRequest) (proto.Message, error) {
		req := Req(new(Q))
		err := decode(req)
		if err == nil {
			err = validate(req.ProtoReflect())
		}
		if err != nil {
			return nil, &HostError{Code: ErrorCode_ERROR_CODE_INVALID_ARGUMENT, Reason: "request", Message: err.Error()}
		}
		out, err := fn(h, ctx, req)
		if err != nil {
			return nil, err
		}
		if err := validate(out.ProtoReflect()); err != nil {
			return nil, err
		}
		return out, nil
	}
}

func (e *HostError) Error() string { return e.GetMessage() }

// structuredHostError carries a runtime error across the package boundary.
// Codes use the runtime's lower_snake_case spelling (e.g. "rate_limited").
type structuredHostError interface {
	HostErrorCode() string
	HostErrorReason() string
	HostErrorMessage() string
	HostErrorRetryAfterMs() uint32
}

// Classify preserves handler-provided host errors, including their retry delay.
func Classify(err error) *HostError {
	if err == nil {
		return nil
	}
	var host *HostError
	if errors.As(err, &host) && host.GetCode() != ErrorCode_ERROR_CODE_UNSPECIFIED {
		if _, ok := ErrorCode_name[int32(host.Code)]; ok {
			return host
		}
	}
	var structured structuredHostError
	if errors.As(err, &structured) {
		code := ErrorCode(ErrorCode_value["ERROR_CODE_"+strings.ToUpper(structured.HostErrorCode())])
		if code != ErrorCode_ERROR_CODE_UNSPECIFIED {
			host := &HostError{Code: code, Reason: structured.HostErrorReason(), Message: structured.HostErrorMessage()}
			if ms := structured.HostErrorRetryAfterMs(); ms != 0 {
				host.RetryAfterMs = &ms
			}
			return host
		}
	}
	code := ErrorCode_ERROR_CODE_INTERNAL
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		code = ErrorCode_ERROR_CODE_TIMEOUT
	case errors.Is(err, context.Canceled):
		code = ErrorCode_ERROR_CODE_CANCELED
	}
	return &HostError{Code: code, Message: err.Error()}
}

// Dispatch checks the method's permission and invocation gesture before
// decoding its request. The same admission path serves JSON and components.
func Dispatch(ctx context.Context, auth Authority, h Handler, name, token string, decode DecodeRequest) (proto.Message, *HostError) {
	b, ok := bindings[name]
	if !ok {
		return nil, &HostError{Code: ErrorCode_ERROR_CODE_NOT_FOUND, Reason: "method", Message: "unknown method " + name}
	}
	if b.Permission != PermNone && !auth.Has(b.Permission) {
		return nil, &HostError{Code: ErrorCode_ERROR_CODE_PERMISSION_DENIED, Reason: b.Permission, Message: fmt.Sprintf("%s requires %s", name, b.Permission)}
	}
	if b.Gesture != GesturePolicy_GESTURE_NONE {
		gesture := auth.Gesture(ctx, token)
		allowed := gesture == GesturePolicy_GESTURE_LOCAL || gesture == GesturePolicy_GESTURE_ANY && b.Gesture == GesturePolicy_GESTURE_ANY
		if token == "" || !allowed {
			reason := "gesture_required"
			if b.Gesture == GesturePolicy_GESTURE_LOCAL {
				reason = "local_gesture_required"
			}
			return nil, &HostError{Code: ErrorCode_ERROR_CODE_GESTURE_REQUIRED, Reason: reason, Message: "gesture required for " + name}
		}
	}
	out, err := b.invoke(ctx, h, decode)
	if err != nil {
		return nil, Classify(err)
	}
	return out, nil
}

// DispatchJSON is the QuickJS transport. Errors admitted by Dispatch travel in
// band so that the generated JS can construct a MakoError, including its code.
func DispatchJSON(ctx context.Context, auth Authority, h Handler, name string, data []byte, token string) ([]byte, error) {
	out, hostErr := Dispatch(ctx, auth, h, name, token, func(req proto.Message) error {
		if len(data) > 1<<20 {
			return fmt.Errorf("request exceeds 1 MiB")
		}
		if len(data) == 0 {
			return nil
		}
		return protojson.Unmarshal(data, req)
	})
	result := struct {
		OK    bool            `json:"ok"`
		Value json.RawMessage `json:"value,omitempty"`
		Error json.RawMessage `json:"error,omitempty"`
	}{OK: hostErr == nil}
	marshal := protojson.MarshalOptions{EmitDefaultValues: true}
	var err error
	if hostErr != nil {
		result.Error, err = marshal.Marshal(hostErr)
	} else {
		result.Value, err = marshal.Marshal(out)
	}
	if err != nil {
		return nil, err
	}
	return json.Marshal(result)
}

// Protobuf permits unset oneofs and arbitrary enum numbers. Admit only values
// representable in the public WIT and JS types, on both request and response.
func validate(m protoreflect.Message) error {
	if !m.IsValid() {
		return fmt.Errorf("missing %s", m.Descriptor().Name())
	}
	groups := m.Descriptor().Oneofs()
	for i := range groups.Len() {
		group := groups.Get(i)
		if !group.IsSynthetic() && m.WhichOneof(group) == nil && !proto.GetExtension(group.Options(), E_AllowAbsent).(bool) {
			return fmt.Errorf("missing %s", group.FullName())
		}
	}
	fields := m.Descriptor().Fields()
	for i := range fields.Len() {
		fd := fields.Get(i)
		if fd.HasPresence() && !m.Has(fd) {
			continue
		}
		if fd.Kind() != protoreflect.EnumKind && fd.Kind() != protoreflect.MessageKind {
			continue
		}
		v := m.Get(fd)
		switch {
		case fd.IsMap():
			var err error
			v.Map().Range(func(_ protoreflect.MapKey, item protoreflect.Value) bool {
				err = validateValue(fd.MapValue(), item)
				return err == nil
			})
			if err != nil {
				return err
			}
		case fd.IsList():
			for j := range v.List().Len() {
				if err := validateValue(fd, v.List().Get(j)); err != nil {
					return err
				}
			}
		default:
			if err := validateValue(fd, v); err != nil {
				return err
			}
		}
	}
	if job, ok := m.Interface().(*Job); ok {
		return job.validateResult()
	}
	return nil
}

func validateValue(f protoreflect.FieldDescriptor, v protoreflect.Value) error {
	switch f.Kind() {
	case protoreflect.EnumKind:
		item := f.Enum().Values().ByNumber(v.Enum())
		if item == nil || strings.HasSuffix(string(item.Name()), "_UNSPECIFIED") {
			return fmt.Errorf("%s: invalid enum number %d", f.FullName(), v.Enum())
		}
	case protoreflect.MessageKind:
		return validate(v.Message())
	}
	return nil
}

func (j *Job) validateResult() error {
	switch j.Status {
	case JobStatus_JOB_STATUS_FAILED:
		if j.Error != nil && j.Result == nil {
			return nil
		}
	case JobStatus_JOB_STATUS_COMPLETED:
		m := j.ProtoReflect()
		selected := m.WhichOneof(m.Descriptor().Oneofs().ByName("result"))
		if j.Error == nil && selected != nil && j.Kind.String() == "JOB_KIND_"+strings.ToUpper(string(selected.Name())) {
			return nil
		}
	case JobStatus_JOB_STATUS_RUNNING, JobStatus_JOB_STATUS_PENDING_APPROVAL:
		if j.Result == nil && j.Error == nil {
			return nil
		}
	}
	return fmt.Errorf("job %q has an invalid result for %s/%s", j.JobId, j.Kind, j.Status)
}

// Topic returns the public topic of the selected payload arm.
func (e *PluginEvent) Topic() string {
	if e == nil {
		return ""
	}
	m := e.ProtoReflect()
	selected := m.WhichOneof(m.Descriptor().Oneofs().ByName("payload"))
	if selected == nil {
		return ""
	}
	return proto.GetExtension(selected.Options(), E_TopicName).(string)
}

// Methods lists the public RPCs in name order.
func Methods() []Method {
	out := make([]Method, 0, len(bindings))
	for _, b := range bindings {
		out = append(out, b.Method)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// EnumCase spells a proto enum value in canonical WIT kebab-case:
// LEVEL_INFO of Level becomes "info", JOB_KIND_GIT_WRITE of JobKind becomes "git-write".
func EnumCase(enumName, value string) string {
	prefix := strings.ToUpper(strings.ReplaceAll(kebab(enumName), "-", "_")) + "_"
	return strings.ToLower(strings.ReplaceAll(strings.TrimPrefix(value, prefix), "_", "-"))
}

func kebab(name string) string {
	var b strings.Builder
	rs := []rune(name)
	for i, r := range rs {
		if unicode.IsUpper(r) {
			prevLower := i > 0 && (unicode.IsLower(rs[i-1]) || unicode.IsDigit(rs[i-1]))
			nextLower := i > 0 && i+1 < len(rs) && unicode.IsUpper(rs[i-1]) && unicode.IsLower(rs[i+1])
			if prevLower || nextLower {
				b.WriteByte('-')
			}
			b.WriteRune(unicode.ToLower(r))
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}
