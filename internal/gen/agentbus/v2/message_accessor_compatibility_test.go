package agentbusv2

import (
	"reflect"
	"strings"
	"testing"

	"google.golang.org/protobuf/reflect/protoreflect"
)

func TestGeneratedScalarAccessorsMatchDescriptors(t *testing.T) {
	files := []protoreflect.FileDescriptor{
		File_agentbus_v2_backbone_proto,
		File_agentbus_v2_envelope_proto,
		File_agentbus_v2_protocol_proto,
		File_agentbus_v2_rpc_proto,
	}
	for _, file := range files {
		messages := file.Messages()
		for i := 0; i < messages.Len(); i++ {
			descriptor := messages.Get(i)
			t.Run(string(descriptor.Name()), func(t *testing.T) {
				empty := fastMessage(t, descriptor)
				populated := fastMessage(t, descriptor)
				populateWireMessage(t, populated.ProtoReflect(), nil)
				absent := reflect.Zero(reflect.TypeOf(empty))
				fields := descriptor.Fields()
				for j := 0; j < fields.Len(); j++ {
					field := fields.Get(j)
					if field.IsList() || field.IsMap() || field.Kind() == protoreflect.MessageKind || field.ContainingOneof() != nil {
						continue
					}
					for _, receiver := range []reflect.Value{absent, reflect.ValueOf(empty), reflect.ValueOf(populated)} {
						message, ok := receiver.Interface().(fastWireMessage)
						if !ok {
							t.Fatalf("%s does not implement fastWireMessage", receiver.Type())
						}
						name := field.JSONName()
						getter := receiver.MethodByName("Get" + strings.ToUpper(name[:1]) + name[1:])
						if !getter.IsValid() {
							t.Fatalf("missing getter for %s", field.FullName())
						}
						results := getter.Call(nil)
						if len(results) != 1 {
							t.Fatalf("getter for %s returned %d values", field.FullName(), len(results))
						}
						value := message.ProtoReflect().Get(field)
						if field.Kind() == protoreflect.EnumKind {
							if got := results[0].Int(); got != int64(value.Enum()) {
								t.Errorf("%s = %d, descriptor = %d", field.FullName(), got, value.Enum())
							}
							continue
						}
						if !reflect.DeepEqual(results[0].Interface(), value.Interface()) {
							t.Errorf("%s = %v, descriptor = %v", field.FullName(), results[0], value)
						}
					}
				}
			})
		}
	}
}
