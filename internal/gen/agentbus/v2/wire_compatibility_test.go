package agentbusv2

import (
	"testing"

	"google.golang.org/protobuf/encoding/prototext"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
)

type fastWireMessage interface {
	proto.Message
	String() string
	Reset()
	MarshalVT() ([]byte, error)
	MarshalToVT([]byte) (int, error)
	UnmarshalVT([]byte) error
	SizeVT() int
	CloneMessageVT() proto.Message
}

func fastMessage(t *testing.T, descriptor protoreflect.MessageDescriptor) fastWireMessage {
	t.Helper()
	constructor, err := protoregistry.GlobalTypes.FindMessageByName(descriptor.FullName())
	if err != nil {
		t.Fatal(err)
	}
	message, ok := constructor.New().Interface().(fastWireMessage)
	if !ok {
		t.Fatalf("%s does not implement the fast wire codec", descriptor.FullName())
	}
	return message
}

func wireScalar(t *testing.T, field protoreflect.FieldDescriptor) protoreflect.Value {
	t.Helper()
	switch field.Kind() {
	case protoreflect.BoolKind:
		return protoreflect.ValueOfBool(true)
	case protoreflect.EnumKind:
		values := field.Enum().Values()
		return protoreflect.ValueOfEnum(values.Get(values.Len() - 1).Number())
	case protoreflect.Int32Kind, protoreflect.Sint32Kind, protoreflect.Sfixed32Kind:
		return protoreflect.ValueOfInt32(-135)
	case protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind:
		return protoreflect.ValueOfInt64(-2147483649)
	case protoreflect.Uint32Kind, protoreflect.Fixed32Kind:
		return protoreflect.ValueOfUint32(4294967295)
	case protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
		return protoreflect.ValueOfUint64(18446744073709551615)
	case protoreflect.FloatKind:
		return protoreflect.ValueOfFloat32(3.25)
	case protoreflect.DoubleKind:
		return protoreflect.ValueOfFloat64(-27.125)
	case protoreflect.StringKind:
		return protoreflect.ValueOfString("Review α")
	case protoreflect.BytesKind:
		return protoreflect.ValueOfBytes([]byte{0, 0x80, 0xff, 0x01})
	default:
		t.Fatalf("unhandled scalar kind %s for %s", field.Kind(), field.FullName())
		return protoreflect.Value{}
	}
}

func wireFieldValue(t *testing.T, field protoreflect.FieldDescriptor) protoreflect.Value {
	t.Helper()
	if field.Kind() != protoreflect.MessageKind {
		return wireScalar(t, field)
	}
	child := fastMessage(t, field.Message()).ProtoReflect()
	populateWireMessage(t, child, nil)
	return protoreflect.ValueOfMessage(child)
}

func populateWireMessage(t *testing.T, message protoreflect.Message, selected protoreflect.FieldDescriptor) {
	t.Helper()
	fields := message.Descriptor().Fields()
	for i := 0; i < fields.Len(); i++ {
		field := fields.Get(i)
		if group := field.ContainingOneof(); group != nil && !group.IsSynthetic() {
			choice := group.Fields().Get(0)
			if selected != nil && group == selected.ContainingOneof() {
				choice = selected
			}
			if field != choice {
				continue
			}
		}
		switch {
		case field.IsList():
			message.Mutable(field).List().Append(wireFieldValue(t, field))
		case field.IsMap():
			message.Mutable(field).Map().Set(wireScalar(t, field.MapKey()).MapKey(), wireFieldValue(t, field.MapValue()))
		default:
			message.Set(field, wireFieldValue(t, field))
		}
	}
}

func assertFastCodecInterchange(t *testing.T, source fastWireMessage) {
	t.Helper()
	descriptor := source.ProtoReflect().Descriptor()
	compiled, err := proto.Marshal(source)
	if err != nil {
		t.Fatal(err)
	}
	fast, err := source.MarshalVT()
	if err != nil {
		t.Fatal(err)
	}
	if len(fast) != source.SizeVT() {
		t.Fatalf("SizeVT = %d, written size = %d", source.SizeVT(), len(fast))
	}
	buffer := make([]byte, len(fast))
	if size, err := source.MarshalToVT(buffer); err != nil || size != len(fast) {
		t.Fatalf("MarshalToVT size = %d, error = %v", size, err)
	}
	for _, data := range [][]byte{compiled, fast, buffer} {
		fromStandard, fromFast := fastMessage(t, descriptor), fastMessage(t, descriptor)
		if err := proto.Unmarshal(data, fromStandard); err != nil {
			t.Fatal(err)
		}
		if err := fromFast.UnmarshalVT(data); err != nil {
			t.Fatal(err)
		}
		if !proto.Equal(source, fromStandard) || !proto.Equal(source, fromFast) {
			t.Fatalf("%s did not survive codec interchange", descriptor.FullName())
		}
	}
	// Diagnostic consumers use the generated String method after either decoder.
	if got, want := source.String(), (prototext.MarshalOptions{EmitUnknown: true}).Format(source); got != want {
		t.Fatalf("generated diagnostic text does not match the standard formatter: %q", got)
	}
	reused := fastMessage(t, descriptor)
	if err := reused.UnmarshalVT(fast); err != nil {
		t.Fatal(err)
	}
	reused.Reset()
	if !proto.Equal(reused, fastMessage(t, descriptor)) || reused.SizeVT() != 0 {
		t.Fatal("reset left data in a reusable message")
	}

	clone := source.CloneMessageVT()
	if !proto.Equal(source, clone) {
		t.Fatal("fast clone changed the wire message")
	}
	clone.ProtoReflect().SetUnknown(nil)
	if len(source.ProtoReflect().GetUnknown()) > 0 && proto.Equal(source, clone) {
		t.Fatal("changing the clone's unknown fields changed the source")
	}

	for end := range fast {
		partial := fast[:end]
		standardTarget := fastMessage(t, descriptor)
		fastTarget := fastMessage(t, descriptor)
		standardError := proto.Unmarshal(partial, standardTarget)
		fastError := fastTarget.UnmarshalVT(partial)
		if (standardError == nil) != (fastError == nil) {
			t.Fatalf("decoder disagrees about a message ending at byte %d: standard=%v fast=%v", end, standardError, fastError)
		}
		if standardError == nil && !proto.Equal(standardTarget, fastTarget) {
			t.Fatalf("decoded prefix ending at byte %d differs", end)
		}
	}
	target := fastMessage(t, descriptor)
	for _, malformed := range [][]byte{{0}, {7}, {0x80}, {0x0a, 0x07, 0x01}} {
		if err := target.UnmarshalVT(malformed); err == nil {
			t.Fatalf("accepted malformed protobuf %x", malformed)
		}
	}
}

// Exercise encodings a newer peer can send before an older relay knows their field descriptors.
func unknownCompatibilityFields() []byte {
	const first = 50000
	raw := protowire.AppendTag(nil, first, protowire.VarintType)
	raw = protowire.AppendVarint(raw, 301)
	raw = protowire.AppendTag(raw, first+1, protowire.Fixed32Type)
	raw = protowire.AppendFixed32(raw, 0x80abcdef)
	raw = protowire.AppendTag(raw, first+2, protowire.Fixed64Type)
	raw = protowire.AppendFixed64(raw, 0xff0123456789abcd)
	raw = protowire.AppendTag(raw, first+3, protowire.BytesType)
	raw = protowire.AppendBytes(raw, []byte{0x00, 0xff, 0x80})
	raw = protowire.AppendTag(raw, first+4, protowire.StartGroupType)
	raw = protowire.AppendTag(raw, 1, protowire.BytesType)
	raw = protowire.AppendString(raw, "legacy nested field")
	return protowire.AppendTag(raw, first+4, protowire.EndGroupType)
}

func TestGeneratedFastCodecInterchange(t *testing.T) {
	for _, file := range []protoreflect.FileDescriptor{
		File_agentbus_v2_backbone_proto,
		File_agentbus_v2_envelope_proto,
		File_agentbus_v2_protocol_proto,
		File_agentbus_v2_rpc_proto,
	} {
		messages := file.Messages()
		for i := 0; i < messages.Len(); i++ {
			descriptor := messages.Get(i)
			t.Run(string(descriptor.Name()), func(t *testing.T) {
				t.Run("absent_optional_message", func(t *testing.T) {
					constructor, err := protoregistry.GlobalTypes.FindMessageByName(descriptor.FullName())
					if err != nil {
						t.Fatal(err)
					}
					absent, ok := constructor.Zero().Interface().(fastWireMessage)
					if !ok || absent.ProtoReflect().IsValid() {
						t.Fatal("expected an absent message implementing the generated codec")
					}
					if absent.SizeVT() != 0 {
						t.Fatal("an absent optional message occupies wire space")
					}
					if encoded, err := absent.MarshalVT(); err != nil || encoded != nil {
						t.Fatalf("marshal absent message = %x, %v", encoded, err)
					}
					buffer := []byte{0x7e}
					if count, err := absent.MarshalToVT(buffer); err != nil || count != 0 || buffer[0] != 0x7e {
						t.Fatalf("marshal absent message into buffer = %d, %v, %x", count, err, buffer)
					}
					if clone := absent.CloneMessageVT(); clone.ProtoReflect().IsValid() {
						t.Fatal("cloning an absent optional message instantiated it")
					}
				})
				t.Run("empty", func(t *testing.T) {
					assertFastCodecInterchange(t, fastMessage(t, descriptor))
				})
				t.Run("all_fields_and_unknown", func(t *testing.T) {
					message := fastMessage(t, descriptor)
					populateWireMessage(t, message.ProtoReflect(), nil)
					message.ProtoReflect().SetUnknown(unknownCompatibilityFields())
					assertFastCodecInterchange(t, message)
				})
				groups := descriptor.Oneofs()
				for index := 0; index < groups.Len(); index++ {
					group := groups.Get(index)
					if group.IsSynthetic() {
						continue
					}
					for fieldIndex := 0; fieldIndex < group.Fields().Len(); fieldIndex++ {
						field := group.Fields().Get(fieldIndex)
						t.Run(string(field.Name()), func(t *testing.T) {
							message := fastMessage(t, descriptor)
							populateWireMessage(t, message.ProtoReflect(), field)
							if got := message.ProtoReflect().WhichOneof(group); got != field {
								t.Fatalf("selected %v, want %s", got, field.Name())
							}
							assertFastCodecInterchange(t, message)
						})
					}
				}
			})
		}
	}
}

type invalidWireField struct {
	name string
	data []byte
}

func malformedFieldPackets(field protoreflect.FieldDescriptor) []invalidWireField {
	number := protowire.Number(field.Number())
	wrong := protowire.VarintType
	switch field.Kind() {
	case protoreflect.BoolKind, protoreflect.EnumKind, protoreflect.Int32Kind, protoreflect.Sint32Kind,
		protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Uint32Kind, protoreflect.Uint64Kind:
		wrong = protowire.BytesType
	}
	malformed := []invalidWireField{{
		name: "wire-type",
		data: append(protowire.AppendTag(nil, number, wrong), 0),
	}}

	switch field.Kind() {
	case protoreflect.StringKind, protoreflect.BytesKind, protoreflect.MessageKind:
		oversized := protowire.AppendTag(nil, number, protowire.BytesType)
		oversized = protowire.AppendVarint(oversized, 1<<63)
		overflow := protowire.AppendTag(nil, number, protowire.BytesType)
		overflow = append(overflow, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x40)
		malformed = append(malformed,
			invalidWireField{name: "oversized-length", data: oversized},
			invalidWireField{name: "overflow-length", data: overflow},
		)
		if field.Kind() == protoreflect.MessageKind {
			malformed = append(malformed, invalidWireField{
				name: "nested-message",
				data: protowire.AppendBytes(protowire.AppendTag(nil, number, protowire.BytesType), []byte{0x80}),
			})
		}
	case protoreflect.FloatKind, protoreflect.Fixed32Kind, protoreflect.Sfixed32Kind:
		malformed = append(malformed, invalidWireField{
			name: "truncated-fixed32", data: append(protowire.AppendTag(nil, number, protowire.Fixed32Type), 1, 2, 3),
		})
	case protoreflect.DoubleKind, protoreflect.Fixed64Kind, protoreflect.Sfixed64Kind:
		malformed = append(malformed, invalidWireField{
			name: "truncated-fixed64", data: append(protowire.AppendTag(nil, number, protowire.Fixed64Type), 1, 2, 3),
		})
	default:
		overflow := protowire.AppendTag(nil, number, protowire.VarintType)
		overflow = append(overflow, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x40)
		malformed = append(malformed, invalidWireField{name: "overflow-value", data: overflow})
	}
	return malformed
}

func TestGeneratedFastCodecRejectsMalformedFields(t *testing.T) {
	for _, file := range []protoreflect.FileDescriptor{
		File_agentbus_v2_backbone_proto,
		File_agentbus_v2_envelope_proto,
		File_agentbus_v2_protocol_proto,
		File_agentbus_v2_rpc_proto,
	} {
		messages := file.Messages()
		for i := 0; i < messages.Len(); i++ {
			descriptor := messages.Get(i)
			fields := descriptor.Fields()
			for j := 0; j < fields.Len(); j++ {
				field := fields.Get(j)
				for _, packet := range malformedFieldPackets(field) {
					name := string(field.FullName()) + "/" + packet.name
					t.Run(name, func(t *testing.T) {
						if err := fastMessage(t, descriptor).UnmarshalVT(packet.data); err == nil {
							t.Fatalf("accepted invalid %s packet %x", field.FullName(), packet.data)
						}
					})
				}
			}
		}
	}
}

func TestGeneratedFastCodecMergesRepeatedOneofMessages(t *testing.T) {
	for _, file := range []protoreflect.FileDescriptor{
		File_agentbus_v2_backbone_proto, File_agentbus_v2_envelope_proto,
		File_agentbus_v2_protocol_proto, File_agentbus_v2_rpc_proto,
	} {
		messages := file.Messages()
		for i := 0; i < messages.Len(); i++ {
			descriptor := messages.Get(i)
			fields := descriptor.Fields()
			for j := 0; j < fields.Len(); j++ {
				field := fields.Get(j)
				oneof := field.ContainingOneof()
				if oneof == nil || oneof.IsSynthetic() || field.Kind() != protoreflect.MessageKind {
					continue
				}
				t.Run(string(field.FullName()), func(t *testing.T) {
					child := fastMessage(t, field.Message())
					populateWireMessage(t, child.ProtoReflect(), nil)
					payload, err := child.MarshalVT()
					if err != nil {
						t.Fatal(err)
					}
					number := protowire.Number(field.Number())
					wire := protowire.AppendTag(nil, number, protowire.BytesType)
					wire = protowire.AppendBytes(wire, payload)
					wire = protowire.AppendTag(wire, number, protowire.BytesType)
					wire = protowire.AppendBytes(wire, nil)
					decoded := fastMessage(t, descriptor)
					if err := decoded.UnmarshalVT(wire); err != nil {
						t.Fatal(err)
					}
					choice := decoded.ProtoReflect().WhichOneof(oneof)
					if choice != field || !proto.Equal(decoded.ProtoReflect().Get(field).Message().Interface(), child) {
						t.Fatalf("repeated empty %s replaced previously decoded fields", field.Name())
					}
				})
			}
		}
	}
}

func TestGeneratedEnvelopeMergesProtocolFieldMaps(t *testing.T) {
	first := &Envelope{ProtocolFields: map[string]*FieldValue{
		"review":  {Value: &FieldValue_StringValue{StringValue: "draft"}},
		"attempt": {Value: &FieldValue_IntValue{IntValue: 1}},
	}}
	second := &Envelope{ProtocolFields: map[string]*FieldValue{
		"review":  {Value: &FieldValue_StringValue{StringValue: "approved"}},
		"visible": {Value: &FieldValue_BoolValue{BoolValue: true}},
	}}
	var encoded []byte
	for _, frame := range []*Envelope{first, second} {
		part, err := frame.MarshalVT()
		if err != nil {
			t.Fatal(err)
		}
		encoded = append(encoded, part...)
	}
	fast, standard := new(Envelope), new(Envelope)
	if err := fast.UnmarshalVT(encoded); err != nil {
		t.Fatal(err)
	}
	if err := proto.Unmarshal(encoded, standard); err != nil {
		t.Fatal(err)
	}
	fields := fast.GetProtocolFields()
	if !proto.Equal(fast, standard) || len(fields) != 3 || fields["review"].GetStringValue() != "approved" ||
		fields["attempt"].GetIntValue() != 1 || !fields["visible"].GetBoolValue() {
		t.Fatalf("duplicate map key lost the last value or an unrelated entry: %v", fast)
	}
	clone := fast.CloneVT()
	clone.ProtocolFields["review"].Value = &FieldValue_StringValue{StringValue: "changed"}
	delete(clone.ProtocolFields, "visible")
	if !proto.Equal(fast, standard) {
		t.Fatal("updating a cloned protocol field mutated the original message")
	}
}
