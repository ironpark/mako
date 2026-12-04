package plugin

import (
	"context"
	"fmt"
	"strings"

	wt "github.com/ironpark/wasmtime-pure-go"
	"google.golang.org/protobuf/proto"
	pr "google.golang.org/protobuf/reflect/protoreflect"

	"github.com/ironpark/mako/internal/plugin/apigen"
	v2 "github.com/ironpark/mako/internal/plugin/hostapi"
)

// dispatchComponentV2 serves a typed WIT import using the invocation that
// entered the component. Admission precedes lifting the guest arguments.
func dispatchComponentV2(ctx context.Context, auth v2.Authority, h v2.Handler, method, token string, args []wt.ComponentVal) ([]wt.ComponentVal, error) {
	out, hostErr := v2.Dispatch(ctx, auth, h, method, token, func(req proto.Message) error {
		if req.ProtoReflect().Descriptor().Fields().Len() == 0 {
			if len(args) != 0 {
				return fmt.Errorf("expected no request")
			}
			return nil
		}
		if len(args) != 1 {
			return fmt.Errorf("expected one request")
		}
		return liftRecord(args[0], req.ProtoReflect())
	})
	if hostErr != nil {
		return componentResult(hostErr, false)
	}
	return componentResult(out, true)
}

func componentResult(out proto.Message, ok bool) ([]wt.ComponentVal, error) {
	r := wt.ComponentVal{Kind: wt.ComponentValKindResult, Ok: ok}
	if out.ProtoReflect().Descriptor().Fields().Len() > 0 {
		payload, err := lowerRecord(out.ProtoReflect())
		if err != nil {
			return nil, err
		}
		r.Payload = &payload
	}
	return []wt.ComponentVal{r}, nil
}

// The v2 bridge walks descriptor fields in generated record order. Each real
// oneof occupies a single slot, and its selected arm carries a non-null value.
// Synthetic oneofs are ordinary optional fields.
type recordSlot struct {
	name     string
	field    pr.FieldDescriptor
	group    pr.OneofDescriptor
	optional bool
}

func recordSlots(d pr.MessageDescriptor) []recordSlot {
	var slots []recordSlot
	for i := range d.Fields().Len() {
		f := d.Fields().Get(i)
		name := f.Name()
		slot := recordSlot{field: f, optional: f.HasPresence()}
		if group := f.ContainingOneof(); group != nil && !group.IsSynthetic() {
			if f != group.Fields().Get(0) {
				continue
			}
			slot.group = group
			slot.optional = proto.GetExtension(group.Options(), v2.E_AllowAbsent).(bool)
			name = group.Name()
		}
		slot.name = strings.ReplaceAll(string(name), "_", "-")
		slots = append(slots, slot)
	}
	return slots
}

func lowerRecord(m pr.Message) (wt.ComponentVal, error) {
	if !m.IsValid() {
		return wt.ComponentVal{}, fmt.Errorf("missing %s payload", m.Descriptor().Name())
	}
	rec := wt.ComponentVal{Kind: wt.ComponentValKindRecord}
	for _, slot := range recordSlots(m.Descriptor()) {
		f := slot.field
		if slot.group != nil {
			f = m.WhichOneof(slot.group)
		}
		var val wt.ComponentVal
		if f == nil || (slot.optional && !m.Has(f)) {
			if !slot.optional {
				return val, fmt.Errorf("missing %s.%s", m.Descriptor().Name(), slot.name)
			}
			val.Kind = wt.ComponentValKindOption
		} else {
			var err error
			val, err = lowerField(f, m.Get(f))
			if err != nil {
				return val, fmt.Errorf("%s: %w", f.FullName(), err)
			}
			if slot.group != nil {
				payload := val
				val = wt.ComponentVal{Kind: wt.ComponentValKindVariant, Str: strings.ReplaceAll(string(f.Name()), "_", "-"), Payload: &payload}
			}
			if slot.optional {
				payload := val
				val = wt.ComponentVal{Kind: wt.ComponentValKindOption, Payload: &payload}
			}
		}
		rec.Names = append(rec.Names, slot.name)
		rec.Elems = append(rec.Elems, val)
	}
	return rec, nil
}

func lowerField(f pr.FieldDescriptor, value pr.Value) (wt.ComponentVal, error) {
	list := wt.ComponentVal{Kind: wt.ComponentValKindList}
	switch {
	case f.IsMap():
		var err error
		value.Map().Range(func(k pr.MapKey, v pr.Value) bool {
			var val wt.ComponentVal
			val, err = lowerValue(f.MapValue(), v)
			if err != nil {
				return false
			}
			list.Elems = append(list.Elems, wt.ComponentVal{Kind: wt.ComponentValKindTuple, Elems: []wt.ComponentVal{compStr(k.String()), val}})
			return true
		})
		return list, err
	case f.IsList():
		for i := range value.List().Len() {
			v, err := lowerValue(f, value.List().Get(i))
			if err != nil {
				return v, err
			}
			list.Elems = append(list.Elems, v)
		}
		return list, nil
	default:
		return lowerValue(f, value)
	}
}

func lowerValue(f pr.FieldDescriptor, v pr.Value) (wt.ComponentVal, error) {
	switch f.Kind() {
	case pr.EnumKind:
		item := f.Enum().Values().ByNumber(v.Enum())
		if item == nil || strings.HasSuffix(string(item.Name()), "_UNSPECIFIED") {
			return wt.ComponentVal{}, fmt.Errorf("invalid %s number %d", f.Enum().Name(), v.Enum())
		}
		return wt.ComponentVal{Kind: wt.ComponentValKindEnum, Str: apigen.EnumCase(string(f.Enum().Name()), string(item.Name()))}, nil
	case pr.MessageKind:
		return lowerRecord(v.Message())
	case pr.StringKind:
		return compStr(v.String()), nil
	case pr.BoolKind:
		return wt.ComponentVal{Kind: wt.ComponentValKindBool, Bool: v.Bool()}, nil
	case pr.Int32Kind, pr.Sint32Kind, pr.Sfixed32Kind:
		return wt.ComponentVal{Kind: wt.ComponentValKindS32, Int: v.Int()}, nil
	case pr.Uint32Kind, pr.Fixed32Kind:
		return wt.ComponentVal{Kind: wt.ComponentValKindU32, Int: int64(v.Uint())}, nil
	case pr.FloatKind:
		return wt.ComponentVal{Kind: wt.ComponentValKindF32, Float: v.Float()}, nil
	case pr.DoubleKind:
		return wt.ComponentVal{Kind: wt.ComponentValKindF64, Float: v.Float()}, nil
	case pr.BytesKind:
		bs := v.Bytes()
		elems := make([]wt.ComponentVal, len(bs))
		for i, b := range bs {
			elems[i] = wt.ComponentVal{Kind: wt.ComponentValKindU8, Int: int64(b)}
		}
		return wt.ComponentVal{Kind: wt.ComponentValKindList, Elems: elems}, nil
	default:
		return wt.ComponentVal{}, fmt.Errorf("unsupported field %s", f.Kind())
	}
}

func liftRecord(rec wt.ComponentVal, m pr.Message) error {
	slots := recordSlots(m.Descriptor())
	if rec.Kind != wt.ComponentValKindRecord || len(rec.Names) != len(slots) || len(rec.Elems) != len(slots) {
		return fmt.Errorf("invalid %s record", m.Descriptor().Name())
	}
	for i, slot := range slots {
		if rec.Names[i] != slot.name {
			return fmt.Errorf("expected %s field, got %s", slot.name, rec.Names[i])
		}
		val := rec.Elems[i]
		if slot.optional {
			if val.Kind != wt.ComponentValKindOption {
				return fmt.Errorf("expected optional %s", slot.name)
			}
			if val.Payload == nil {
				continue
			}
			val = *val.Payload
		}
		f := slot.field
		if slot.group != nil {
			if val.Kind != wt.ComponentValKindVariant || val.Payload == nil {
				return fmt.Errorf("expected selected %s variant", slot.name)
			}
			f = slot.group.Fields().ByName(pr.Name(strings.ReplaceAll(val.Str, "-", "_")))
			if f == nil || val.Str != strings.ReplaceAll(string(f.Name()), "_", "-") {
				return fmt.Errorf("unknown %s tag %q", slot.name, val.Str)
			}
			val = *val.Payload
		}
		if err := liftField(m, f, val); err != nil {
			return fmt.Errorf("%s: %w", f.FullName(), err)
		}
	}
	return nil
}

func liftField(m pr.Message, f pr.FieldDescriptor, val wt.ComponentVal) error {
	if f.IsMap() || f.IsList() {
		if val.Kind != wt.ComponentValKindList {
			return fmt.Errorf("expected list")
		}
		container := m.NewField(f)
		for _, elem := range val.Elems {
			if f.IsMap() {
				if elem.Kind != wt.ComponentValKindTuple || len(elem.Elems) != 2 || elem.Elems[0].Kind != wt.ComponentValKindString {
					return fmt.Errorf("expected key/value pair")
				}
				mp := container.Map()
				k := pr.ValueOfString(elem.Elems[0].Str).MapKey()
				if mp.Has(k) {
					return fmt.Errorf("duplicate key %q", k.String())
				}
				v, err := liftValue(f.MapValue(), elem.Elems[1], mp.NewValue)
				if err != nil {
					return err
				}
				mp.Set(k, v)
			} else {
				l := container.List()
				v, err := liftValue(f, elem, l.NewElement)
				if err != nil {
					return err
				}
				l.Append(v)
			}
		}
		m.Set(f, container)
		return nil
	}
	v, err := liftValue(f, val, func() pr.Value { return m.NewField(f) })
	if err == nil {
		m.Set(f, v)
	}
	return err
}

var scalarKinds = map[pr.Kind]wt.ComponentValKind{
	pr.BoolKind: wt.ComponentValKindBool, pr.StringKind: wt.ComponentValKindString,
	pr.Int32Kind: wt.ComponentValKindS32, pr.Sint32Kind: wt.ComponentValKindS32, pr.Sfixed32Kind: wt.ComponentValKindS32,
	pr.Uint32Kind: wt.ComponentValKindU32, pr.Fixed32Kind: wt.ComponentValKindU32,
	pr.FloatKind: wt.ComponentValKindF32, pr.DoubleKind: wt.ComponentValKindF64, pr.BytesKind: wt.ComponentValKindList,
}

func liftValue(f pr.FieldDescriptor, v wt.ComponentVal, newValue func() pr.Value) (pr.Value, error) {
	switch f.Kind() {
	case pr.EnumKind:
		if v.Kind == wt.ComponentValKindEnum {
			for i := range f.Enum().Values().Len() {
				ev := f.Enum().Values().Get(i)
				if !strings.HasSuffix(string(ev.Name()), "_UNSPECIFIED") && apigen.EnumCase(string(f.Enum().Name()), string(ev.Name())) == v.Str {
					return pr.ValueOfEnum(ev.Number()), nil
				}
			}
		}
		return pr.Value{}, fmt.Errorf("unknown %s tag %q", f.Enum().Name(), v.Str)
	case pr.MessageKind:
		dest := newValue()
		return dest, liftRecord(v, dest.Message())
	default:
		if k, ok := scalarKinds[f.Kind()]; !ok || k != v.Kind {
			return pr.Value{}, fmt.Errorf("expected %s, got component kind %d", f.Kind(), v.Kind)
		}
		if f.Kind() == pr.BytesKind {
			for _, item := range v.Elems {
				if item.Kind != wt.ComponentValKindU8 {
					return pr.Value{}, fmt.Errorf("expected byte")
				}
			}
		}
		switch f.Kind() {
		case pr.StringKind:
			return pr.ValueOfString(v.Str), nil
		case pr.BoolKind:
			return pr.ValueOfBool(v.Bool), nil
		case pr.Int32Kind, pr.Sint32Kind, pr.Sfixed32Kind:
			return pr.ValueOfInt32(int32(v.Int)), nil
		case pr.Uint32Kind, pr.Fixed32Kind:
			return pr.ValueOfUint32(uint32(v.Int)), nil
		case pr.FloatKind:
			return pr.ValueOfFloat32(float32(v.Float)), nil
		case pr.DoubleKind:
			return pr.ValueOfFloat64(v.Float), nil
		case pr.BytesKind:
			b := make([]byte, len(v.Elems))
			for i, e := range v.Elems {
				b[i] = byte(e.Int)
			}
			return pr.ValueOfBytes(b), nil
		}
		return pr.Value{}, fmt.Errorf("unsupported field %s", f.Kind())
	}
}
