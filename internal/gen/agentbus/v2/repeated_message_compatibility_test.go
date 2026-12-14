package agentbusv2

import (
	"testing"

	"google.golang.org/protobuf/proto"
)

func TestRepeatedMessageWireKeepsEmptySlots(t *testing.T) {
	for _, source := range []fastWireMessage{
		&HistoryResponse{Rows: []*HistoryRow{nil, {}, nil}},
		&InviteResponse{Failed: []*InviteFailure{nil, {}, nil}},
		&MembersResponse{Members: []*RoomMember{nil, {}, nil}},
		&ListRoomsResponse{Rooms: []*Room{nil, {}, nil}},
		&MembersEvent{Changes: []*MemberChange{nil, {}, nil}},
		&FieldSpec{EnumValues: []*FieldValue{nil, {}, nil}},
	} {
		descriptor := source.ProtoReflect().Descriptor()
		t.Run(string(descriptor.Name()), func(t *testing.T) {
			standardBytes, err := proto.Marshal(source)
			if err != nil {
				t.Fatal(err)
			}
			fastBytes, err := source.MarshalVT()
			if err != nil {
				t.Fatal(err)
			}
			standard := fastMessage(t, descriptor)
			if err := proto.Unmarshal(fastBytes, standard); err != nil {
				t.Fatal(err)
			}
			fast := fastMessage(t, descriptor)
			if err := fast.UnmarshalVT(standardBytes); err != nil {
				t.Fatal(err)
			}
			if !proto.Equal(standard, fast) {
				t.Fatal("codecs disagree on repeated empty message slots")
			}
			clone := source.CloneMessageVT()
			for i := 0; i < descriptor.Fields().Len(); i++ {
				field := descriptor.Fields().Get(i)
				if field.IsList() && source.ProtoReflect().Get(field).List().Len() != 0 {
					if got := fast.ProtoReflect().Get(field).List().Len(); got != 3 {
						t.Fatalf("%s decoded %d slots, want 3", field.Name(), got)
					}
					cloned := clone.ProtoReflect().Mutable(field).List()
					if cloned.Len() != 3 || cloned.Get(0).Message().IsValid() || !cloned.Get(1).Message().IsValid() {
						t.Fatalf("%s clone changed nil or explicit-empty entries", field.Name())
					}
					cloned.Truncate(0)
					if got := source.ProtoReflect().Get(field).List().Len(); got != 3 {
						t.Fatalf("%s clone truncation changed source to %d slots", field.Name(), got)
					}
				}
			}
		})
	}
}
