package apigen_test

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"

	"github.com/ironpark/mako/internal/plugin/apigen"
	_ "github.com/ironpark/mako/internal/plugin/hostapi"
	_ "github.com/ironpark/mako/internal/plugin/hostapiv2"
)

// root is the module's root, from this package's folder.
const root = "../../.."

// schema is the Host API's schema as `make proto` kept it, comments and
// all.
func schema(t *testing.T, v apigen.Version) *descriptorpb.FileDescriptorSet {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, v.OutDir(), "hostapi.binpb"))
	if err != nil {
		t.Fatal(err)
	}
	set := &descriptorpb.FileDescriptorSet{}
	if err := proto.Unmarshal(data, set); err != nil {
		t.Fatal(err)
	}
	return set
}

// Regenerate both SDKs and verify that the compiled protobuf descriptors also
// match the generator inputs. Loading both packages checks extension isolation.
func TestDrift(t *testing.T) {
	for _, v := range []apigen.Version{apigen.V1, apigen.V2} {
		t.Run(string(v), func(t *testing.T) {
			set := schema(t, v)
			command := "buf generate"
			if v == apigen.V2 {
				command += " --template buf.gen.v2.yaml"
			}
			files, err := v.Generate(set.GetFile())
			if err != nil {
				t.Fatal(err)
			}
			for _, f := range files {
				have, err := os.ReadFile(filepath.Join(root, f.Name))
				if err != nil {
					t.Errorf("%s: %v; run %s", f.Name, err, command)
					continue
				}
				if !bytes.Equal(have, f.Content) {
					t.Errorf("%s differs from what the schema generates; run %s", f.Name, command)
				}
			}
			checkDescriptors(t, set)
		})
	}
}

func checkDescriptors(t *testing.T, set *descriptorpb.FileDescriptorSet) {
	t.Helper()
	if len(set.GetFile()) == 0 {
		t.Fatal("no files kept")
	}
	for _, kept := range set.GetFile() {
		fd, err := protoregistry.GlobalFiles.FindFileByPath(kept.GetName())
		if err != nil {
			t.Fatalf("%s: %v", kept.GetName(), err)
		}
		embedded := protodesc.ToFileDescriptorProto(fd)
		stripped := proto.CloneOf(kept)
		stripped.SourceCodeInfo = nil
		if !proto.Equal(embedded, stripped) {
			t.Errorf("%s: descriptor set differs from compiled Go descriptor", kept.GetName())
		}
	}
}
