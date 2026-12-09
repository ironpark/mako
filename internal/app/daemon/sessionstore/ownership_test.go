package sessionstore

import (
	"reflect"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// TestRecordOwnershipTableComplete verifies via reflection that:
//  1. Every field of Record has an explicit entry in OwnershipTable with a
//     non-empty Owner and capability Witness.
//  2. OwnershipTable contains no stale fields absent from Record.
//  3. Record and all its nested aspect structs contain ZERO persisted
//     protocol.SessionInfo or ephemeral UI fields (State, Busy, Idle, Status,
//     Approval, Dialog, AuthError, ProgramStatus, Tasks, Caps) (Invariant I2).
func TestRecordOwnershipTableComplete(t *testing.T) {
	rt := reflect.TypeOf(Record{})
	table := make(map[string]FieldOwnership, len(OwnershipTable))
	for _, entry := range OwnershipTable {
		if entry.Field == "" || entry.Owner == "" || entry.Witness == "" {
			t.Fatalf("incomplete OwnershipTable entry: %+v", entry)
		}
		if _, dup := table[entry.Field]; dup {
			t.Fatalf("duplicate OwnershipTable entry for field %q", entry.Field)
		}
		table[entry.Field] = entry
	}

	seen := map[string]bool{}
	for i := range rt.NumField() {
		f := rt.Field(i)
		entry, ok := table[f.Name]
		if !ok {
			t.Errorf("Record.%s is missing from OwnershipTable", f.Name)
			continue
		}
		if entry.Owner == "" || entry.Witness == "" {
			t.Errorf("Record.%s has empty Owner or Witness in OwnershipTable", f.Name)
		}
		seen[f.Name] = true
	}
	for name := range table {
		if !seen[name] {
			t.Errorf("OwnershipTable contains stale field %q not on Record", name)
		}
	}

	// Verify 9 single-owner aspects + ID + Rev = 11 fields.
	wantFields := []string{"ID", "Rev", "Def", "Meta", "Place", "Conv", "Provider", "Restore", "Outbox", "Checkpoint", "Last"}
	for _, wf := range wantFields {
		if !seen[wf] {
			t.Errorf("expected Record field %q not found", wf)
		}
	}

	// Recursively verify zero persisted protocol.SessionInfo or ephemeral UI types/fields.
	forbiddenTypes := map[reflect.Type]string{
		reflect.TypeOf(protocol.SessionInfo{}):    "protocol.SessionInfo",
		reflect.TypeOf(protocol.Approval{}):       "protocol.Approval",
		reflect.TypeOf(protocol.ScreenDialog{}):   "protocol.ScreenDialog",
		reflect.TypeOf(protocol.AuthError{}):      "protocol.AuthError",
		reflect.TypeOf(protocol.ProgramStatus{}):  "protocol.ProgramStatus",
		reflect.TypeOf(protocol.BackgroundTask{}): "protocol.BackgroundTask",
	}
	forbiddenFieldNames := map[string]bool{
		"State": true, "Busy": true, "Idle": true, "Status": true,
		"StatusAt": true, "Approval": true, "Dialog": true, "Caps": true,
		"AuthError": true, "ProgramStatus": true, "Tasks": true,
	}

	visited := map[reflect.Type]bool{}
	var walk func(typ reflect.Type, path string, checkNames bool)
	walk = func(typ reflect.Type, path string, checkNames bool) {
		for typ.Kind() == reflect.Pointer || typ.Kind() == reflect.Slice || typ.Kind() == reflect.Array {
			typ = typ.Elem()
		}
		if bad, isBad := forbiddenTypes[typ]; isBad {
			t.Errorf("Record contains forbidden ephemeral UI type %s at %s", bad, path)
			return
		}
		if typ.Kind() != reflect.Struct {
			return
		}
		// Do not recurse into external protobuf generated structs (e.g. OpenSession,
		// Worktree, AgentControls, GoalStatus) for field-name checks, only check
		// their top-level type above.
		if strings.HasPrefix(typ.PkgPath(), "github.com/ironpark/mako/internal/wire/protocol") {
			return
		}
		if visited[typ] {
			return
		}
		visited[typ] = true
		for i := range typ.NumField() {
			f := typ.Field(i)
			if !f.IsExported() {
				continue
			}
			fp := path + "." + f.Name
			if checkNames && forbiddenFieldNames[f.Name] {
				t.Errorf("Record contains forbidden ephemeral UI field %q at %s", f.Name, fp)
			}
			walk(f.Type, fp, true)
		}
	}
	walk(rt, "Record", true)
}
