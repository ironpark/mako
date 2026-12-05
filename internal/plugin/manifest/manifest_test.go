package manifest

import (
	"errors"
	"strings"
	"testing"
)

func testManifest(id string, perms []string, extra string) string {
	q := make([]string, len(perms))
	for i, p := range perms {
		q[i] = `"` + p + `"`
	}
	return `id = "` + id + `"
version = "0.1.0"
publisher = "test"
api = 2
entry = "main.js"
permissions = [` + strings.Join(q, ", ") + `]

[[contributes.block]]
id = "ui"
title = "Test"

[[contributes.command]]
id = "go"
title = "Go"
` + extra
}

func TestExampleManifest(t *testing.T) {
	data := []byte(testManifest("ci-status", []string{"net:api.github.com", "storage", "sessions:read"}, `
[contributes.settings]
repo = { type = "string" }
token = { type = "secret" }
`))
	m, err := ParseManifest(data)
	if err != nil {
		t.Fatal(err)
	}
	if m.ID != "ci-status" || m.Entry != "main.js" || len(m.Blocks) != 1 || len(m.Commands) != 1 || len(m.Settings) != 2 {
		t.Fatalf("%+v", m)
	}
	if m.Settings[0].Key != "repo" || m.Settings[1].Key != "token" || m.Settings[1].Type != SettingSecret {
		t.Fatalf("settings out of the file's order: %+v", m.Settings)
	}
	if strings.Join(m.Permissions, ",") != "net:api.github.com,storage,sessions:read" {
		t.Fatalf("permissions %v", m.Permissions)
	}
}

func TestManifestIsReadStrictly(t *testing.T) {
	good := testManifest("good", []string{"storage", "net:api.github.com"}, `
[contributes.settings]
mode = { type = "select", label = "Mode", options = ["a", "b"], default = "a" }
n = { type = "number", default = 3 }
on = { type = "boolean", default = true }
`)
	if _, err := ParseManifest([]byte(good)); err != nil {
		t.Fatal(err)
	}
	swap := func(old, new string) string {
		if !strings.Contains(good, old) {
			t.Fatalf("the manifest has no %q", old)
		}
		return strings.Replace(good, old, new, 1)
	}
	cases := map[string]struct{ manifest, want string }{
		"unknown key":       {"extra = 1\n" + good, "unknown keys"},
		"unknown table key": {swap(`title = "Test"`, "title = \"Test\"\ncolor = \"#f00\""), "unknown keys"},
		"wrong type":        {swap(`api = 2`, `api = "1"`), ""},
		"api":               {swap(`api = 2`, `api = 3`), "api 3 is not supported"},
		"id":                {swap(`id = "good"`, `id = "Good"`), "id"},
		"id dots":           {swap(`id = "good"`, `id = "../good"`), "id"},
		"mako id":           {swap(`id = "good"`, `id = "mako-core"`), "mako's own"},
		"version":           {swap(`version = "0.1.0"`, `version = "1"`), "version"},
		"publisher":         {swap(`publisher = "test"`, `publisher = "Te st"`), "publisher"},
		"entry up":          {swap(`entry = "main.js"`, `entry = "../main.js"`), "entry"},
		"entry abs":         {swap(`entry = "main.js"`, `entry = "/main.js"`), "entry"},
		"entry not js":      {swap(`entry = "main.js"`, `entry = "main.sh"`), "entry"},
		"entry unclean":     {swap(`entry = "main.js"`, `entry = "./main.js"`), "entry"},
		"exec":              {swap(`"storage"`, `"exec"`), "not one mako knows"},
		"bare net":          {swap(`"storage"`, `"net"`), "names its host"},
		"net ip":            {swap(`"net:api.github.com"`, `"net:140.82.112.6"`), "IP address"},
		"net localhost":     {swap(`"net:api.github.com"`, `"net:localhost"`), "host name"},
		"net port":          {swap(`"net:api.github.com"`, `"net:api.github.com:443"`), "host name"},
		"net wildcard":      {swap(`"net:api.github.com"`, `"net:*.github.com"`), "host name"},
		"net upper":         {swap(`"net:api.github.com"`, `"net:API.github.com"`), "host name"},
		"net scheme":        {swap(`"net:api.github.com"`, `"net:https://api.github.com"`), "host name"},
		"implicit":          {swap(`"storage"`, `"ui"`), "every plugin has it"},
		"unknown perm":      {swap(`"storage"`, `"root"`), "not one mako knows"},
		"twice":             {swap(`"storage"`, `"net:api.github.com"`), "twice"},
		"block id":          {swap(`id = "ui"`, `id = "mako.sidebar"`), "block id"},
		"block title":       {swap(`title = "Test"`, `title = ""`), "empty"},
		"spoofed title":     {swap(`title = "Test"`, "title = \"Settings\u202e\""), "reordering"},
		"slot":              {swap(`title = "Test"`, "title = \"Test\"\nslots = [\"center\"]"), "slot"},
		"command id":        {swap(`id = "go"`, `id = "go now"`), "command id"},
		"setting key":       {swap(`mode = {`, `Mode = {`), "keys are"},
		"setting type":      {swap(`type = "number"`, `type = "color"`), "type"},
		"select options":    {swap(`type = "select", label = "Mode", options = ["a", "b"], default = "a"`, `type = "select"`), "options"},
		"default type":      {swap(`default = true`, `default = "yes"`), "default"},
		"default option":    {swap(`default = "a"`, `default = "c"`), "default"},
		"block scope":       {swap(`title = "Test"`, "title = \"Test\"\nscope = \"workspace\""), "scope"},
		"setting scope":     {swap(`type = "boolean", default = true`, `type = "boolean", default = true, scope = "org"`), "scope"},
		"mako publisher":    {swap(`publisher = "test"`, `publisher = "mako"`), "mako's own"},
		"hidden user block": {swap(`title = "Test"`, "title = \"Test\"\nhidden = true"), "hidden"},
		"invalid chrome":    {swap(`title = "Test"`, "title = \"Test\"\nchrome = \"weird\""), "chrome"},
	}
	for name, c := range cases {
		_, err := ParseManifest([]byte(c.manifest))
		if err == nil {
			t.Errorf("%s: taken", name)
			continue
		}
		if !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: refused with %q; want %q", name, err, c.want)
		}
	}
	if _, err := ParseManifest(make([]byte, MaxManifest+1)); err == nil {
		t.Error("a huge manifest was taken")
	}
}

func TestManifestScopesNormalized(t *testing.T) {
	raw := testManifest("scoped", nil, `
[[contributes.block]]
id = "proj"
title = "Project"
scope = "project"

[[contributes.tool]]
id = "t_def"
description = "Default scope tool"

[[contributes.tool]]
id = "t_space"
description = "Space scope tool"
scope = "space"

[contributes.settings]
a = { type = "string" }
b = { type = "string", scope = "session" }
`)
	m, err := ParseManifest([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if m.Blocks[0].Scope != "global" || m.Blocks[1].Scope != "project" {
		t.Fatalf("block scopes = %+v", m.Blocks)
	}
	if m.Tools[0].Scope != "global" || m.Tools[1].Scope != "space" {
		t.Fatalf("tool scopes = %+v", m.Tools)
	}
	if m.Settings[0].Scope != "global" || m.Settings[1].Scope != "session" {
		t.Fatalf("setting scopes = %+v", m.Settings)
	}
	// Invalid tool scope rejected strictly.
	badTool := strings.Replace(raw, `scope = "space"`, `scope = "cluster"`, 1)
	if _, err := ParseManifest([]byte(badTool)); err == nil || !strings.Contains(err.Error(), "scope") {
		t.Fatalf("expected invalid tool scope error, got %v", err)
	}
	// Folder scope is rejected on tools.
	folderTool := strings.Replace(raw, `scope = "space"`, `scope = "folder"`, 1)
	if _, err := ParseManifest([]byte(folderTool)); err == nil || !strings.Contains(err.Error(), "folder") {
		t.Fatalf("expected folder tool scope error, got %v", err)
	}
	// Folder scope + chrome + hidden work on bundled manifests.
	bundledRaw := `id = "mako-git"
version = "1.0.0"
publisher = "mako"
api = 2
entry = "main.js"
permissions = ["git:read", "git:write", "forge:read"]

[[contributes.block]]
id = "panel"
title = "Git"
scope = "folder"
chrome = "toolbar"
hidden = true
`
	if _, err := ParseManifest([]byte(bundledRaw)); err == nil {
		t.Fatal("ParseManifest unexpectedly accepted bundled-only manifest")
	}
	bm, err := ParseBundled([]byte(bundledRaw))
	if err != nil {
		t.Fatalf("ParseBundled failed: %v", err)
	}
	if bm.Blocks[0].Scope != "folder" || bm.Blocks[0].Chrome != BlockChromeToolbar || !bm.Blocks[0].Hidden {
		t.Fatalf("bundled block = %+v", bm.Blocks[0])
	}
}

func TestLegacyManifestPreflight(t *testing.T) {
	_, err := ParseManifest([]byte("api = 1\nremoved_v1_field = true"))
	var legacy *LegacyAPIError
	if !errors.As(err, &legacy) || legacy.Got != 1 || legacy.Want != 2 {
		t.Fatalf("legacy diagnostic: %v", err)
	}
}

func TestManifestEventDeclarations(t *testing.T) {
	good := testManifest("listener", []string{"sessions:read"}, `
[[contributes.events]]
id="feed"
topics=["session.*"]
optional=true
wake=true
filter.sessions=["s1","s2"]
`)
	m, err := ParseManifest([]byte(good))
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Events) != 1 || !m.Events[0].Optional || len(m.Events[0].Filter.Sessions) != 2 {
		t.Fatalf("event declaration: %+v", m.Events)
	}
	for _, tc := range []struct{ from, to string }{
		{"sessions:read", "storage"}, {"session.*", "session.unknown"}, {"session.*", "job.unknown"}, {"filter.sessions", "filter.bogus"}, {`"s1","s2"`, `"["`},
	} {
		raw := strings.Replace(good, tc.from, tc.to, 1)
		if tc.to == `"["` {
			raw = strings.Replace(raw, "filter.sessions", "filter.path_globs", 1)
		}
		if _, err := ParseManifest([]byte(raw)); err == nil {
			t.Errorf("accepted %s", raw)
		}
	}
}

// A sidebar view's aside is a block the window puts beside it, in its right
// panel: the manifest is refused unless the two can stand together.
func TestManifestAside(t *testing.T) {
	blocks := func(view, aside string) string {
		return testManifest("good", nil, `
[[contributes.block]]
id = "view"
title = "View"
`+view+`

[[contributes.block]]
id = "detail"
title = "Detail"
`+aside+`
`)
	}
	m, err := ParseManifest([]byte(blocks(`slots = ["sidebar"]`+"\n"+`aside = "detail"`, `slots = ["right", "left"]`)))
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range m.Blocks {
		if want := map[string]string{"view": "detail"}[b.ID]; b.Aside != want {
			t.Errorf("block %s: aside %q, want %q", b.ID, b.Aside, want)
		}
	}
	cases := map[string]struct{ view, aside, want string }{
		"no such block":        {`slots = ["sidebar"]` + "\n" + `aside = "nowhere"`, `slots = ["right"]`, "not another block"},
		"itself":               {`slots = ["sidebar", "right"]` + "\n" + `aside = "view"`, `slots = ["right"]`, "not another block"},
		"another plugin's":     {`slots = ["sidebar"]` + "\n" + `aside = "plugin:other/detail"`, `slots = ["right"]`, "not another block"},
		"of no sidebar view":   {`slots = ["tab"]` + "\n" + `aside = "detail"`, `slots = ["right"]`, "sidebar slot"},
		"not for the right":    {`slots = ["sidebar"]` + "\n" + `aside = "detail"`, `slots = ["bottom"]`, "right slot"},
		"of another scope":     {`slots = ["sidebar"]` + "\n" + `aside = "detail"`, `slots = ["right"]` + "\n" + `scope = "project"`, "another scope"},
		"an aside's own aside": {`slots = ["sidebar"]` + "\n" + `aside = "detail"`, `slots = ["right"]` + "\n" + `aside = "view"`, "sidebar slot"},
	}
	for name, c := range cases {
		_, err := ParseManifest([]byte(blocks(c.view, c.aside)))
		if err == nil {
			t.Errorf("%s: taken", name)
		} else if !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: refused with %q; want %q", name, err, c.want)
		}
	}
}
