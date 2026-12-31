package protocol

import (
	"testing"

	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
)

// Every request that can ask for its stream packed as one is asked so by a
// relay that unpacks it: a pack_stream no one sets would save nothing.
func TestARelayAsksForEveryStreamThatCanBePacked(t *testing.T) {
	found := 0
	protoregistry.GlobalTypes.RangeMessages(func(mt protoreflect.MessageType) bool {
		fd := mt.Descriptor().Fields().ByName("pack_stream")
		if fd == nil {
			return true
		}
		found++
		m := mt.New()
		AskPackedStream(m.Interface())
		if !m.Get(fd).Bool() {
			t.Errorf("%s has a pack_stream, and AskPackedStream does not set it", mt.Descriptor().Name())
		}
		return true
	})
	if found == 0 {
		t.Fatal("no request has a pack_stream")
	}
}
