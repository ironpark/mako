package main

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

const (
	// SchemaVersion is the on-disk format version shared by index and plan files.
	SchemaVersion = 2

	// maxRunArgBytes matches tools/testfast's per-argument regexp cap.
	maxRunArgBytes = 32 * 1024
)

// BuildIdentity uniquely identifies the Go toolchain and build configuration
// used to produce an index. Any mismatch invalidates exact index reuse.
type BuildIdentity struct {
	GoVersion    string `json:"go_version"`
	GOOS         string `json:"goos"`
	GOARCH       string `json:"goarch"`
	CGOEnabled   string `json:"cgo_enabled"`
	BuildTags    string `json:"build_tags"`
	GoExperiment string `json:"goexperiment"`
	GoWork       string `json:"gowork"`
}

func currentBuildIdentity(ctx context.Context, buildTags string) (BuildIdentity, error) {
	cmd := exec.CommandContext(ctx, "go", "env", "-json",
		"GOVERSION", "GOOS", "GOARCH", "CGO_ENABLED", "GOEXPERIMENT", "GOWORK",
	)
	out, err := cmd.Output()
	if err != nil {
		return BuildIdentity{}, fmt.Errorf("go env -json: %w", err)
	}
	var env struct {
		GOVERSION    string `json:"GOVERSION"`
		GOOS         string `json:"GOOS"`
		GOARCH       string `json:"GOARCH"`
		CGO_ENABLED  string `json:"CGO_ENABLED"`
		GOEXPERIMENT string `json:"GOEXPERIMENT"`
		GOWORK       string `json:"GOWORK"`
	}
	if err := json.Unmarshal(out, &env); err != nil {
		return BuildIdentity{}, fmt.Errorf("decode go env: %w", err)
	}
	gowork := "off"
	if env.GOWORK != "" && env.GOWORK != "off" {
		gowork = "on"
	}
	return BuildIdentity{
		GoVersion:    env.GOVERSION,
		GOOS:         env.GOOS,
		GOARCH:       env.GOARCH,
		CGOEnabled:   env.CGO_ENABLED,
		BuildTags:    strings.TrimSpace(buildTags),
		GoExperiment: env.GOEXPERIMENT,
		GoWork:       gowork,
	}, nil
}

// Cohort is a deterministic, process-level group of tests within one package.
type Cohort struct {
	ID              int      `json:"id"`
	PkgID           int      `json:"pkg_id"`
	Name            string   `json:"name"`
	Tests           []string `json:"tests"`
	Uncertain       bool     `json:"uncertain,omitempty"`
	UncertainReason string   `json:"uncertain_reason,omitempty"`
}

// Index stores the cohort-level dynamic coverage inverted index.
type Index struct {
	SchemaVersion     int                 `json:"schema_version"`
	BuildIdentity     BuildIdentity       `json:"build_identity"`
	BaseCommit        string              `json:"base_commit"`
	GeneratedAt       string              `json:"generated_at"`
	Shards            []string            `json:"shards,omitempty"`
	Packages          []string            `json:"packages"`
	Cohorts           []Cohort            `json:"cohorts"`
	Symbols           map[string][]int    `json:"symbols"`
	PkgAllTests       map[string][]string `json:"pkg_all_tests"`
	UnindexedPackages []string            `json:"unindexed_packages"`
}

// Plan matches tools/testfast's -plan JSON contract.
type Plan struct {
	SchemaVersion  int                    `json:"schema_version"`
	Mode           string                 `json:"mode"` // "impact" | "full" | "shadow"
	BaseCommit     string                 `json:"base_commit,omitempty"`
	HeadCommit     string                 `json:"head_commit,omitempty"`
	FallbackReason string                 `json:"fallback_reason,omitempty"`
	Packages       map[string]PackagePlan `json:"packages"`
}

// PackagePlan controls how testfast handles a single package.
type PackagePlan struct {
	Mode   string   `json:"mode"` // "all" | "select" | "build_only"
	Tests  []string `json:"tests,omitempty"`
	Reason string   `json:"reason,omitempty"`
}

// defaultUnindexedSuffixes are packages that inspect the whole repository AST,
// spawn external uninstrumented binaries end-to-end, or check global contracts.
// Whenever present in the target scope, they always run in full.
var defaultUnindexedSuffixes = []string{
	"e2e/core",
	"e2e/gui",
	"internal/sys/makoenv",
	"internal/wire/apicatalog",
}

// ExecutableConsumer declares an external Go binary built via `go build` inside
// tests (no Go import edge exists between the test package and the binary).
type ExecutableConsumer struct {
	BinaryPkgSuffix   string
	ConsumerPkgSuffix []string
}

// defaultExecutableConsumers captures Mako's subprocess binaries built by tests.
var defaultExecutableConsumers = []ExecutableConsumer{
	{
		BinaryPkgSuffix: "cmd/mako-core",
		ConsumerPkgSuffix: []string{
			"internal/app/daemon",
			"internal/agent/core",
			"internal/agent/session",
			"e2e/core",
		},
	},
	{
		BinaryPkgSuffix: "cmd/makod",
		ConsumerPkgSuffix: []string{
			"cmd/makod",
			"cmd/mako-gui",
			"e2e/core",
		},
	},
	{
		BinaryPkgSuffix: "internal/app/daemon/testdata/fakecodex",
		ConsumerPkgSuffix: []string{
			"internal/app/daemon",
		},
	},
	{
		BinaryPkgSuffix: "internal/app/daemon/testdata/mockacp",
		ConsumerPkgSuffix: []string{
			"internal/app/daemon",
		},
	},
}

// NonImportAssetRule maps non-Go repository files read directly via os.ReadFile
// or filepath walks in tests to their consuming package suffixes.
type NonImportAssetRule struct {
	Prefix            string
	Exact             string
	ConsumerPkgSuffix []string
}

var defaultNonImportAssetRules = []NonImportAssetRule{
	{
		Exact:             "docs/plugins.md",
		ConsumerPkgSuffix: []string{"internal/plugin"},
	},
	{
		Prefix:            "examples/",
		ConsumerPkgSuffix: []string{"internal/plugin"},
	},
	{
		Prefix: "app/android/app/src/test/resources/",
		ConsumerPkgSuffix: []string{
			"internal/wire/layoutdoc",
			"internal/wire/uiblock",
			"internal/wire/workspace",
			"internal/app/gui",
		},
	},
	{
		Prefix:            "internal/plugin/builtin/",
		ConsumerPkgSuffix: []string{"internal/plugin/builtin"},
	},
	{
		Prefix:            "internal/plugin/hostapi/",
		ConsumerPkgSuffix: []string{"internal/plugin/builtin", "internal/plugin/hostapi"},
	},
}

func isGlobalInvalidationFile(relPath string) bool {
	switch relPath {
	case "go.mod", "go.sum", "go.work", "go.work.sum",
		"release/toolchain.env",
		".github/workflows/go.yml",
		".github/workflows/tia-index.yml",
		".github/ci-scope.sh",
		".github/test-shard.sh":
		return true
	}
	for _, prefix := range []string{
		".github/actions/",
		"tools/testfast/",
		"tools/testimpact/",
	} {
		if strings.HasPrefix(relPath, prefix) {
			return true
		}
	}
	return false
}

func isUnindexedPackage(importPath, modPath string) bool {
	rel := strings.TrimPrefix(importPath, modPath+"/")
	return slices.Contains(defaultUnindexedSuffixes, rel)
}

func writeIndexGzip(path string, idx *Index) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp." + strconv.Itoa(os.Getpid())
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	gz, err := gzip.NewWriterLevel(f, gzip.BestCompression)
	if err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	enc := json.NewEncoder(gz)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(idx); err != nil {
		_ = gz.Close()
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := gz.Close(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}

func readIndexGzip(path string) (*Index, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return nil, fmt.Errorf("gzip reader: %w", err)
	}
	defer gz.Close()
	var idx Index
	if err := json.NewDecoder(gz).Decode(&idx); err != nil {
		return nil, fmt.Errorf("decode index: %w", err)
	}
	if idx.SchemaVersion != SchemaVersion {
		return nil, fmt.Errorf("unsupported index schema_version %d (want %d)", idx.SchemaVersion, SchemaVersion)
	}
	return &idx, nil
}

func writePlanJSON(path string, p *Plan) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmp := path + ".tmp." + strconv.Itoa(os.Getpid())
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func readPlanJSON(path string) (*Plan, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var p Plan
	if err := json.Unmarshal(data, &p); err != nil {
		return nil, err
	}
	if p.SchemaVersion != SchemaVersion {
		return nil, fmt.Errorf("unsupported plan schema_version %d (want %d)", p.SchemaVersion, SchemaVersion)
	}
	return &p, nil
}
