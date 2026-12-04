// protoc-gen-makoplugin generates the selected plugin API. The default v1
// template and the version=v2 template can run independently in one checkout.
package main

import (
	"fmt"
	"io"
	"os"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/pluginpb"

	"github.com/ironpark/mako/internal/plugin/apigen"
)

func main() {
	if err := run(os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "protoc-gen-makoplugin:", err)
		os.Exit(1)
	}
}

func run(in io.Reader, out io.Writer) error {
	data, err := io.ReadAll(in)
	if err != nil {
		return err
	}
	req := &pluginpb.CodeGeneratorRequest{}
	if err := proto.Unmarshal(data, req); err != nil {
		return err
	}
	resp := &pluginpb.CodeGeneratorResponse{
		SupportedFeatures: proto.Uint64(uint64(pluginpb.CodeGeneratorResponse_FEATURE_PROTO3_OPTIONAL)),
	}
	// The files to generate for are the module's; the API is those of its
	// package, and the rest is passed over.
	generate := map[string]bool{}
	for _, name := range req.GetFileToGenerate() {
		generate[name] = true
	}
	version := apigen.V1
	switch req.GetParameter() {
	case "", "version=v1":
	case "version=v2":
		version = apigen.V2
	default:
		return fmt.Errorf("unknown generator option %q", req.GetParameter())
	}
	files := req.GetProtoFile()
	mine := false
	for _, f := range files {
		if generate[f.GetName()] && f.GetPackage() == version.ProtoPackage() {
			mine = true
		}
	}
	if mine {
		gen, err := version.Generate(files)
		if err != nil {
			resp.Error = new(err.Error())
		}
		for _, f := range gen {
			resp.File = append(resp.File, &pluginpb.CodeGeneratorResponse_File{Name: new(f.Name), Content: new(string(f.Content))})
		}
	}
	b, err := proto.Marshal(resp)
	if err != nil {
		return err
	}
	_, err = out.Write(b)
	return err
}
