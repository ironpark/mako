package main

import (
	"flag"
	"fmt"
	"slices"
	"strconv"
	"time"
)

func runMergeCmd(args []string) error {
	fs := flag.NewFlagSet("merge", flag.ContinueOnError)
	outPath := fs.String("out", "tia-index.json.gz", "output path for merged gzipped index")
	if err := fs.Parse(args); err != nil {
		return err
	}
	inputs := fs.Args()
	if len(inputs) == 0 {
		return fmt.Errorf("merge requires at least one shard index path")
	}

	shards := make([]*Index, 0, len(inputs))
	for _, path := range inputs {
		idx, err := readIndexGzip(path)
		if err != nil {
			return fmt.Errorf("read %s: %w", path, err)
		}
		shards = append(shards, idx)
	}

	merged, err := mergeIndexes(shards)
	if err != nil {
		return err
	}
	if err := writeIndexGzip(*outPath, merged); err != nil {
		return fmt.Errorf("write merged index: %w", err)
	}
	fmt.Printf("testimpact merge: %d shards -> %d pkgs (%d unindexed), %d cohorts, %d symbols\n",
		len(shards), len(merged.Packages), len(merged.UnindexedPackages), len(merged.Cohorts), len(merged.Symbols))
	return nil
}

// mergeIndexes combines disjoint shard indexes produced from the same commit
// and build identity, remapping local package and cohort IDs deterministically
// and unioning cross-shard symbol hits.
func mergeIndexes(inputs []*Index) (*Index, error) {
	if len(inputs) == 0 {
		return nil, fmt.Errorf("no indexes to merge")
	}
	ref := inputs[0]
	if ref.SchemaVersion != SchemaVersion {
		return nil, fmt.Errorf("unsupported schema_version %d", ref.SchemaVersion)
	}
	if ref.BaseCommit == "" {
		return nil, fmt.Errorf("shard 0 has empty base_commit")
	}

	pkgSeen := make(map[string]int)
	unindexedSet := make(map[string]struct{})
	shardNamesSet := make(map[string]struct{})

	var mergedPkgs []string
	var mergedCohorts []Cohort
	pkgAllTests := make(map[string][]string)
	symSets := make(map[string]map[int]struct{})

	for si, in := range inputs {
		if in.SchemaVersion != SchemaVersion {
			return nil, fmt.Errorf("shard %d schema_version %d != %d", si, in.SchemaVersion, SchemaVersion)
		}
		if in.BaseCommit != ref.BaseCommit {
			return nil, fmt.Errorf("shard %d base_commit %q != %q", si, in.BaseCommit, ref.BaseCommit)
		}
		if in.BuildIdentity != ref.BuildIdentity {
			return nil, fmt.Errorf("shard %d build_identity %+v != %+v", si, in.BuildIdentity, ref.BuildIdentity)
		}
		for _, sn := range in.Shards {
			if sn != "" {
				shardNamesSet[sn] = struct{}{}
			}
		}
		for _, up := range in.UnindexedPackages {
			unindexedSet[up] = struct{}{}
		}

		// Remap local pkg IDs, rejecting duplicate indexed packages across shards.
		pkgRemap := make(map[int]int, len(in.Packages))
		for localPkgID, pkgPath := range in.Packages {
			if _, dup := pkgSeen[pkgPath]; dup {
				return nil, fmt.Errorf("duplicate indexed package %q across shards", pkgPath)
			}
			newPkgID := len(mergedPkgs)
			pkgSeen[pkgPath] = newPkgID
			mergedPkgs = append(mergedPkgs, pkgPath)
			pkgRemap[localPkgID] = newPkgID

			tests := slices.Clone(in.PkgAllTests[strconv.Itoa(localPkgID)])
			slices.Sort(tests)
			pkgAllTests[strconv.Itoa(newPkgID)] = tests
		}

		// Remap local cohort IDs and validate each cohort's PkgID.
		cohortRemap := make(map[int]int, len(in.Cohorts))
		for _, c := range in.Cohorts {
			newPkgID, ok := pkgRemap[c.PkgID]
			if !ok {
				return nil, fmt.Errorf("shard %d cohort %d references unknown pkg_id %d", si, c.ID, c.PkgID)
			}
			if _, dup := cohortRemap[c.ID]; dup {
				return nil, fmt.Errorf("shard %d has duplicate cohort id %d", si, c.ID)
			}
			newCID := len(mergedCohorts)
			cohortRemap[c.ID] = newCID
			mergedCohorts = append(mergedCohorts, Cohort{
				ID:              newCID,
				PkgID:           newPkgID,
				Name:            c.Name,
				Tests:           slices.Clone(c.Tests),
				Uncertain:       c.Uncertain,
				UncertainReason: c.UncertainReason,
			})
		}

		for sym, localCIDs := range in.Symbols {
			set := symSets[sym]
			if set == nil {
				set = make(map[int]struct{})
				symSets[sym] = set
			}
			for _, oldCID := range localCIDs {
				newCID, ok := cohortRemap[oldCID]
				if !ok {
					return nil, fmt.Errorf("shard %d symbol %q references unknown cohort id %d", si, sym, oldCID)
				}
				set[newCID] = struct{}{}
			}
		}
	}

	// Ensure unindexed packages don't collide with indexed packages.
	for up := range unindexedSet {
		if _, indexed := pkgSeen[up]; indexed {
			return nil, fmt.Errorf("package %q is both indexed and unindexed across shards", up)
		}
	}

	symbols := make(map[string][]int, len(symSets))
	for sym, set := range symSets {
		ids := make([]int, 0, len(set))
		for id := range set {
			ids = append(ids, id)
		}
		slices.Sort(ids)
		symbols[sym] = ids
	}

	shardNames := make([]string, 0, len(shardNamesSet))
	for sn := range shardNamesSet {
		shardNames = append(shardNames, sn)
	}
	slices.Sort(shardNames)

	unindexed := make([]string, 0, len(unindexedSet))
	for up := range unindexedSet {
		unindexed = append(unindexed, up)
	}
	slices.Sort(unindexed)

	return &Index{
		SchemaVersion:     SchemaVersion,
		BuildIdentity:     ref.BuildIdentity,
		BaseCommit:        ref.BaseCommit,
		GeneratedAt:       time.Now().UTC().Format(time.RFC3339),
		Shards:            shardNames,
		Packages:          mergedPkgs,
		Cohorts:           mergedCohorts,
		Symbols:           symbols,
		PkgAllTests:       pkgAllTests,
		UnindexedPackages: unindexed,
	}, nil
}
