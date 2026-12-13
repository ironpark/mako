package gui

import (
	"cmp"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"

	"github.com/ironpark/ggui"
	xfont "golang.org/x/image/font"
	"golang.org/x/image/font/sfnt"
	"golang.org/x/image/math/fixed"
)

// fontEnvSig records the active resolved UI, code and terminal font handles
// on the root Env so switching fonts always advances Env.rev and repaints
// every window.
type fontEnvSig struct {
	ui, code, term *ggui.Font
}

var fontEnvKey = ggui.NewEnvKey[fontEnvSig]("mako fonts")

// fontFaceSpec describes one face inside an installed font file or collection.
type fontFaceSpec struct {
	Path   string
	Index  int
	Weight ggui.FontWeight
	Italic bool
}

// fontFamily groups the faces of one installed font family.
type fontFamily struct {
	Name  string
	Mono  bool
	Faces []fontFaceSpec
}

// fontCatalog holds the installed system font families discovered on disk.
type fontCatalog struct {
	Families []fontFamily
	byName   map[string]int // lowercased family name -> index in Families
	ready    bool
}

func (c fontCatalog) Equal(o fontCatalog) bool {
	if c.ready != o.ready || len(c.Families) != len(o.Families) {
		return false
	}
	for i := range c.Families {
		if c.Families[i].Name != o.Families[i].Name ||
			c.Families[i].Mono != o.Families[i].Mono ||
			len(c.Families[i].Faces) != len(o.Families[i].Faces) {
			return false
		}
	}
	return true
}

func (c fontCatalog) lookup(name string) (fontFamily, bool) {
	if name == "" || len(c.byName) == 0 {
		return fontFamily{}, false
	}
	idx, ok := c.byName[strings.ToLower(strings.TrimSpace(name))]
	if !ok || idx < 0 || idx >= len(c.Families) {
		return fontFamily{}, false
	}
	return c.Families[idx], true
}

// fontLoader caches loaded ggui.Font families on the UI thread.
type fontLoader struct {
	catGen uint64
	loaded map[string]*ggui.Font
}

func newFontLoader() *fontLoader {
	return &fontLoader{
		loaded: map[string]*ggui.Font{},
	}
}

func (l *fontLoader) resetCatalog(gen uint64) {
	if l.catGen == gen {
		return
	}
	l.catGen = gen
	// Clear negative cache entries when a fresh catalog arrives; keep already
	// loaded fonts so existing handles remain stable.
	for k, v := range l.loaded {
		if v == nil {
			delete(l.loaded, k)
		}
	}
}

// resolve loads (or returns from cache) the ggui.Font for family name.
// Empty name returns nil so ggui uses the platform's default font.
// Must be called on the UI thread because WithWeight and WithItalic require it.
func (l *fontLoader) resolve(cat fontCatalog, name string) *ggui.Font {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil
	}
	key := strings.ToLower(name)
	if f, ok := l.loaded[key]; ok {
		return f
	}
	var f *ggui.Font
	if fam, ok := cat.lookup(name); ok {
		f = l.loadFamily(fam)
	} else if looksLikeFontPath(name) {
		if loaded, err := ggui.LoadFontFile(name); err == nil {
			f = loaded
		}
	}
	if f != nil || cat.ready {
		l.loaded[key] = f
	}
	return f
}

// retain drops cached font families not named in names so switching fonts in
// Settings releases previously loaded faces and glyph caches for GC.
func (l *fontLoader) retain(names ...string) {
	if len(l.loaded) == 0 {
		return
	}
	keep := make(map[string]struct{}, len(names))
	for _, name := range names {
		if key := strings.ToLower(strings.TrimSpace(name)); key != "" {
			keep[key] = struct{}{}
		}
	}
	for k := range l.loaded {
		if _, ok := keep[k]; !ok {
			delete(l.loaded, k)
		}
	}
}

func looksLikeFontPath(name string) bool {
	if !strings.ContainsAny(name, `/\`) {
		return false
	}
	if !isSupportedFontExt(filepath.Ext(name)) {
		return false
	}
	info, err := os.Stat(name)
	return err == nil && info.Mode().IsRegular()
}

func (l *fontLoader) loadFamily(fam fontFamily) *ggui.Font {
	var upright, italic []fontFaceSpec
	for _, spec := range fam.Faces {
		if spec.Italic {
			italic = append(italic, spec)
		} else {
			upright = append(upright, spec)
		}
	}
	// If a family only ships italic/oblique faces, treat them as its primary faces.
	if len(upright) == 0 {
		upright, italic = italic, nil
	}
	base := l.loadWeightGroup(upright)
	if base == nil {
		return nil
	}
	if it := l.loadWeightGroup(italic); it != nil {
		base.WithItalic(it)
	}
	return base
}

func (l *fontLoader) loadWeightGroup(specs []fontFaceSpec) *ggui.Font {
	if len(specs) == 0 {
		return nil
	}
	ordered := slices.Clone(specs)
	slices.SortStableFunc(ordered, func(a, b fontFaceSpec) int {
		da := absWeightDist(a.Weight, ggui.WeightRegular)
		db := absWeightDist(b.Weight, ggui.WeightRegular)
		if da != db {
			return cmp.Compare(da, db)
		}
		return cmp.Compare(a.Weight, b.Weight)
	})
	var base *ggui.Font
	seenWeights := map[ggui.FontWeight]bool{}
	for _, spec := range ordered {
		if seenWeights[spec.Weight] {
			continue
		}
		face := l.loadFace(spec)
		if face == nil {
			continue
		}
		seenWeights[spec.Weight] = true
		if base == nil {
			base = face
		} else {
			base.WithWeight(spec.Weight, face)
		}
	}
	return base
}

func (l *fontLoader) loadFace(spec fontFaceSpec) *ggui.Font {
	// LoadFontFileIndex opens only the requested face index from TTF/OTF/TTC/OTC
	// files and parses its outlines lazily on first draw, avoiding eager parsing
	// of unused sibling faces in large CJK/system font collections.
	f, err := ggui.LoadFontFileIndex(spec.Path, max(spec.Index, 0))
	if err != nil {
		return nil
	}
	return f
}

func absWeightDist(w, target ggui.FontWeight) int {
	if w >= target {
		return int(w - target)
	}
	return int(target - w)
}

// Options & labels ------------------------------------------------------------

// fontOptionLabel formats a font family preference value for dropdowns.
func fontOptionLabel(name string) string {
	if strings.TrimSpace(name) == "" {
		return T("System default")
	}
	return name
}

// uiFontOptions returns the selectable UI font values: system default ("")
// followed by all discovered families, preserving current if absent.
func uiFontOptions(cat fontCatalog, current string) []string {
	out := make([]string, 1, 1+len(cat.Families)+1)
	out[0] = ""
	found := current == ""
	for _, fam := range cat.Families {
		out = append(out, fam.Name)
		if strings.EqualFold(fam.Name, current) {
			found = true
		}
	}
	if !found && strings.TrimSpace(current) != "" {
		out = append(out, current)
	}
	return out
}

// monoFontOptions returns the selectable code or terminal font values: ""
// for the default, then the discovered monospaced families, preserving
// current if absent.
func monoFontOptions(cat fontCatalog, current string) []string {
	out := make([]string, 1, 32)
	out[0] = ""
	found := current == ""
	for _, fam := range cat.Families {
		if !fam.Mono {
			continue
		}
		out = append(out, fam.Name)
		if strings.EqualFold(fam.Name, current) {
			found = true
		}
	}
	if !found && strings.TrimSpace(current) != "" {
		out = append(out, current)
	}
	return out
}

// System font discovery -------------------------------------------------------

var (
	systemFontCatalogMu    sync.Mutex
	systemFontCatalogCache *fontCatalog
)

// cachedSystemFonts returns the cached system font catalog, scanning disk once.
func cachedSystemFonts() fontCatalog {
	systemFontCatalogMu.Lock()
	if systemFontCatalogCache != nil {
		cat := *systemFontCatalogCache
		systemFontCatalogMu.Unlock()
		return cat
	}
	systemFontCatalogMu.Unlock()

	cat := discoverSystemFonts()

	systemFontCatalogMu.Lock()
	systemFontCatalogCache = &cat
	systemFontCatalogMu.Unlock()
	return cat
}

// refreshSystemFonts rescans the system font directories and updates the cache.
func refreshSystemFonts() fontCatalog {
	cat := discoverSystemFonts()
	systemFontCatalogMu.Lock()
	systemFontCatalogCache = &cat
	systemFontCatalogMu.Unlock()
	return cat
}

func discoverSystemFonts() fontCatalog {
	paths := systemFontFilePaths()
	return scanFontFiles(paths)
}

func systemFontFilePaths() []string {
	var paths []string
	seen := map[string]bool{}
	addPath := func(p string) {
		if p == "" || !isSupportedFontExt(filepath.Ext(p)) {
			return
		}
		clean := filepath.Clean(p)
		if seen[clean] {
			return
		}
		seen[clean] = true
		paths = append(paths, clean)
	}
	walkDir := func(root string) {
		if root == "" {
			return
		}
		_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if d.IsDir() {
				return nil
			}
			addPath(path)
			return nil
		})
	}

	home, _ := os.UserHomeDir()
	switch runtime.GOOS {
	case "darwin":
		if home != "" {
			walkDir(filepath.Join(home, "Library", "Fonts"))
		}
		walkDir("/Library/Fonts")
		walkDir("/System/Library/Fonts")
	case "windows":
		if local := os.Getenv("LOCALAPPDATA"); local != "" {
			walkDir(filepath.Join(local, "Microsoft", "Windows", "Fonts"))
		}
		if winDir := os.Getenv("WINDIR"); winDir != "" {
			walkDir(filepath.Join(winDir, "Fonts"))
		}
	default:
		if fcPaths := fcListFontPaths(); len(fcPaths) > 0 {
			for _, p := range fcPaths {
				addPath(p)
			}
			return paths
		}
		if home != "" {
			walkDir(filepath.Join(home, ".local", "share", "fonts"))
			walkDir(filepath.Join(home, ".fonts"))
		}
		walkDir("/usr/local/share/fonts")
		walkDir("/usr/share/fonts")
	}
	return paths
}

func fcListFontPaths() []string {
	out, err := exec.Command("fc-list", "--format=%{file}\n").Output()
	if err != nil {
		return nil
	}
	var paths []string
	for line := range strings.SplitSeq(string(out), "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			paths = append(paths, line)
		}
	}
	return paths
}

func isSupportedFontExt(ext string) bool {
	switch strings.ToLower(ext) {
	case ".ttf", ".otf", ".ttc", ".otc":
		return true
	}
	return false
}

func scanFontFiles(paths []string) fontCatalog {
	type famEntry struct {
		fam      fontFamily
		seenFace map[faceKey]bool
	}
	entries := map[string]*famEntry{}
	var buf sfnt.Buffer

	for _, path := range paths {
		inspectFontFile(path, &buf, func(family string, mono bool, spec fontFaceSpec) {
			key := strings.ToLower(family)
			ent := entries[key]
			if ent == nil {
				ent = &famEntry{
					fam:      fontFamily{Name: family, Mono: mono},
					seenFace: map[faceKey]bool{},
				}
				entries[key] = ent
			}
			if mono {
				ent.fam.Mono = true
			}
			fk := faceKey{weight: spec.Weight, italic: spec.Italic}
			if ent.seenFace[fk] {
				return
			}
			ent.seenFace[fk] = true
			ent.fam.Faces = append(ent.fam.Faces, spec)
		})
	}

	families := make([]fontFamily, 0, len(entries))
	for _, ent := range entries {
		if len(ent.fam.Faces) == 0 {
			continue
		}
		families = append(families, ent.fam)
	}
	slices.SortFunc(families, func(a, b fontFamily) int {
		la, lb := strings.ToLower(a.Name), strings.ToLower(b.Name)
		if la != lb {
			return cmp.Compare(la, lb)
		}
		return cmp.Compare(a.Name, b.Name)
	})
	byName := make(map[string]int, len(families))
	for i, fam := range families {
		byName[strings.ToLower(fam.Name)] = i
	}
	return fontCatalog{
		Families: families,
		byName:   byName,
		ready:    true,
	}
}

type faceKey struct {
	weight ggui.FontWeight
	italic bool
}

func inspectFontFile(path string, buf *sfnt.Buffer, emit func(family string, mono bool, spec fontFaceSpec)) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()

	col, err := sfnt.ParseCollectionReaderAt(f)
	if err != nil {
		return
	}
	n := col.NumFonts()
	for i := range n {
		face, err := col.Font(i)
		if err != nil {
			continue
		}
		family := fontFamilyName(face, buf)
		if skipSystemFontFamily(family) {
			continue
		}
		subfamily := fontSubfamilyName(face, buf)
		weight, italic := parseSubfamilyStyle(subfamily)
		if post := face.PostTable(); post != nil && post.ItalicAngle != 0 {
			italic = true
		}
		mono := isMonospaceSFNT(face, buf)
		emit(family, mono, fontFaceSpec{
			Path:   path,
			Index:  i,
			Weight: weight,
			Italic: italic,
		})
	}
}

func fontFamilyName(face *sfnt.Font, buf *sfnt.Buffer) string {
	for _, id := range []sfnt.NameID{sfnt.NameIDTypographicFamily, sfnt.NameIDFamily} {
		if s, err := face.Name(buf, id); err == nil {
			if s = strings.TrimSpace(s); s != "" {
				return s
			}
		}
	}
	return ""
}

func fontSubfamilyName(face *sfnt.Font, buf *sfnt.Buffer) string {
	for _, id := range []sfnt.NameID{sfnt.NameIDTypographicSubfamily, sfnt.NameIDSubfamily} {
		if s, err := face.Name(buf, id); err == nil {
			if s = strings.TrimSpace(s); s != "" {
				return s
			}
		}
	}
	return ""
}

func skipSystemFontFamily(name string) bool {
	if name == "" || strings.HasPrefix(name, ".") {
		return true
	}
	lower := strings.ToLower(name)
	switch {
	case lower == "lastresort", strings.Contains(lower, "emoji"),
		lower == "symbol", lower == "zapf dingbats", lower == "webdings", lower == "wingdings":
		return true
	}
	return false
}

// isMonospaceSFNT reports whether face is monospaced: either its post table
// declares IsFixedPitch or representative narrow and wide ASCII letters share
// the exact same horizontal advance width.
func isMonospaceSFNT(face *sfnt.Font, buf *sfnt.Buffer) bool {
	if post := face.PostTable(); post != nil && post.IsFixedPitch {
		return true
	}
	ppem := fixed.Int26_6(face.UnitsPerEm())
	if ppem <= 0 {
		return false
	}
	var want fixed.Int26_6
	for _, r := range [4]rune{'i', 'l', 'M', 'W'} {
		gid, err := face.GlyphIndex(buf, r)
		if err != nil || gid == 0 {
			return false
		}
		adv, err := face.GlyphAdvance(buf, gid, ppem, xfont.HintingNone)
		if err != nil || adv <= 0 {
			return false
		}
		if want == 0 {
			want = adv
		} else if adv != want {
			return false
		}
	}
	return want > 0
}

// parseSubfamilyStyle extracts CSS font weight and italic style from an
// OpenType subfamily string such as "Bold Italic", "SemiBold", or "Thin".
func parseSubfamilyStyle(subfamily string) (ggui.FontWeight, bool) {
	lower := strings.ToLower(subfamily)
	italic := strings.Contains(lower, "italic") || strings.Contains(lower, "oblique") || strings.Contains(lower, "slanted")
	// Normalize separators so "Extra Bold", "Extra-Bold", and "ExtraBold" match alike.
	compact := strings.NewReplacer(" ", "", "-", "", "_", "").Replace(lower)
	switch {
	case strings.Contains(compact, "hairline"), strings.Contains(compact, "thin"):
		return ggui.WeightThin, italic
	case strings.Contains(compact, "extralight"), strings.Contains(compact, "ultralight"):
		return ggui.WeightExtraLight, italic
	case strings.Contains(compact, "light"):
		return ggui.WeightLight, italic
	case strings.Contains(compact, "medium"):
		return ggui.WeightMedium, italic
	case strings.Contains(compact, "semibold"), strings.Contains(compact, "demibold"), strings.Contains(compact, "demi"):
		return ggui.WeightSemibold, italic
	case strings.Contains(compact, "extrabold"), strings.Contains(compact, "ultrabold"):
		return ggui.WeightExtraBold, italic
	case strings.Contains(compact, "heavy"), strings.Contains(compact, "black"), strings.Contains(compact, "ultra"):
		return ggui.WeightBlack, italic
	case strings.Contains(compact, "bold"):
		return ggui.WeightBold, italic
	default:
		return ggui.WeightRegular, italic
	}
}
