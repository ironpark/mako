// Package icon holds the rules for the SVG icons a plugin ships
// (docs/plugins.md, "Icons"). A window draws an icon on its UI thread, and
// the renderer bounds neither the time nor the memory a drawing takes, so
// what a plugin may ship is a small subset of SVG whose cost is known from
// its source: shapes and paths, without anything that repeats, filters or
// embeds, of a bounded number of segments that stay near the viewBox.
package icon

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math"
	"path"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/ironpark/ggrep/regexp"

	"github.com/ironpark/mako/internal/plugin/manifest"
)

// Dir is the folder of a plugin its icons are in, each <name>.svg.
const Dir = "icons"

// The bounds of a plugin's icons. MaxTotalBytes keeps a listing of many
// plugins well within a protocol frame.
const (
	MaxBytes      = 16 << 10
	MaxTotalBytes = 64 << 10
	MaxCount      = 32
)

// The bounds of one icon's drawing.
const (
	maxSegments = 1000
	maxDepth    = 16
	minViewBox  = 1
	maxViewBox  = 1 << 16
	// maxReach is how far from zero a coordinate or length may be, in
	// viewBoxes: a curve's cost grows with its size on the screen, seen or
	// not.
	maxReach = 8
)

const (
	svgNamespace = "http://www.w3.org/2000/svg"
	xmlNamespace = "http://www.w3.org/XML/1998/namespace"
)

// CheckEntry refuses an entry at the top of a plugin's folder that passes
// for its folder of icons and is not. Its name is compared as the folder
// spells it, as an icon's is.
func CheckEntry(name string, isDir bool) error {
	switch {
	case name == Dir && !isDir:
		return fmt.Errorf("%s is not a folder", name)
	case name != Dir && isDir && strings.EqualFold(name, Dir):
		return fmt.Errorf("the folder %s is not read: a plugin's icons are in %s, in lowercase", name, Dir)
	}
	return nil
}

// Collect reads a plugin's icons, by name, from files, the names of the
// files directly in Dir. Those that first names are taken first, for when
// not all fit. An icon that breaks a rule is left out, and why is in
// problems.
func Collect(files, first []string, read func(file string) ([]byte, error)) (icons map[string]string, problems []error) {
	files = slices.DeleteFunc(slices.Clone(files), func(f string) bool { return !strings.EqualFold(path.Ext(f), ".svg") })
	rank := func(f string) int {
		if slices.Contains(first, strings.TrimSuffix(f, ".svg")) {
			return 0
		}
		return 1
	}
	slices.SortFunc(files, func(a, b string) int {
		if d := rank(a) - rank(b); d != 0 {
			return d
		}
		return strings.Compare(a, b)
	})
	icons = map[string]string{}
	total := 0
	for _, f := range files {
		data, err := one(f, read)
		switch {
		case err != nil:
		case len(icons) == MaxCount:
			err = fmt.Errorf("a plugin ships at most %d icons", MaxCount)
		case total+len(data) > MaxTotalBytes:
			err = fmt.Errorf("a plugin's icons are at most %d KiB in all", MaxTotalBytes>>10)
		}
		if err != nil {
			problems = append(problems, fmt.Errorf("the icon %s/%s: %w", Dir, f, err))
			continue
		}
		total += len(data)
		icons[strings.TrimSuffix(f, ".svg")] = string(data)
	}
	return icons, problems
}

func one(file string, read func(string) ([]byte, error)) ([]byte, error) {
	// Compared as the folder spells it, so that a name matches alike on a
	// disk that tells upper case from lower and on one that does not.
	if name, ok := strings.CutSuffix(file, ".svg"); !ok || !manifest.ValidIconName(name) {
		return nil, errors.New("the file's name is not an icon's: lowercase letters, digits and inner hyphens, then .svg")
	}
	data, err := read(file)
	if err != nil {
		return nil, err
	}
	return data, Check(data)
}

// Check refuses an SVG that is not an icon a plugin may ship.
func Check(data []byte) error {
	if len(data) > MaxBytes {
		return fmt.Errorf("it is over %d KiB", MaxBytes>>10)
	}
	if !utf8.Valid(data) {
		return errors.New("it is not UTF-8")
	}
	var c checker
	d := xml.NewDecoder(bytes.NewReader(data))
	for {
		tok, err := d.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("it is not XML that reads: %w", err)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if err := c.start(t); err != nil {
				return err
			}
		case xml.EndElement:
			c.depth--
		case xml.Directive:
			return errors.New("it has a <!DOCTYPE>, which an icon may not")
		}
	}
	if c.segments == 0 {
		return errors.New("it draws nothing")
	}
	return nil
}

// checker is an icon as read so far.
type checker struct {
	seen     bool // its root
	depth    int
	reach    float64 // the furthest a number may be from zero
	segments int
}

// segmentsOf is what each shape is drawn as, but for path, polyline and
// polygon, which are counted by their points.
var segmentsOf = map[string]int{"path": 0, "polyline": 0, "polygon": 0, "line": 1, "circle": 4, "ellipse": 4, "rect": 8}

func (c *checker) start(e xml.StartElement) error {
	tag := e.Name.Local
	if e.Name.Space != svgNamespace {
		return fmt.Errorf("<%s> is not of the SVG namespace, %s", tag, svgNamespace)
	}
	if c.depth++; c.depth > maxDepth {
		return fmt.Errorf("its elements are nested deeper than %d", maxDepth)
	}
	if !c.seen {
		if tag != "svg" {
			return fmt.Errorf("its root is <%s>, not <svg>", tag)
		}
		c.seen = true
		if err := c.viewBox(e.Attr); err != nil {
			return err
		}
	} else if n, ok := segmentsOf[tag]; ok {
		if err := c.add(n); err != nil {
			return err
		}
	} else if tag != "g" && tag != "title" && tag != "desc" {
		return fmt.Errorf("<%s> is not allowed: an icon is made of <g>, <path>, <rect>, <circle>, <ellipse>, <line>, <polyline> and <polygon>", tag)
	}
	for i, a := range e.Attr {
		// The decoder takes an attribute given twice, of which this would
		// check one and the renderer draw by the other.
		if slices.ContainsFunc(e.Attr[:i], func(b xml.Attr) bool { return b.Name.Local == a.Name.Local }) {
			return fmt.Errorf("<%s %s>: this attribute is there more than once", tag, a.Name.Local)
		}
		if err := c.attr(a); err != nil {
			return fmt.Errorf("<%s %s>: %w", tag, a.Name.Local, err)
		}
	}
	return nil
}

func (c *checker) add(segments int) error {
	if c.segments += segments; c.segments > maxSegments {
		return fmt.Errorf("it is drawn in more than %d segments", maxSegments)
	}
	return nil
}

func (c *checker) viewBox(attrs []xml.Attr) error {
	i := slices.IndexFunc(attrs, func(a xml.Attr) bool { return a.Name.Space == "" && a.Name.Local == "viewBox" })
	if i < 0 {
		return errors.New("it has no viewBox")
	}
	s := scanner{s: attrs[i].Value}
	var box [4]float64
	for i := range box {
		var err error
		if box[i], err = s.number(); err != nil {
			return fmt.Errorf("its viewBox: %w", err)
		}
	}
	w, h := box[2], box[3]
	if !s.end() || min(w, h) < minViewBox || max(w, h) > maxViewBox {
		return fmt.Errorf("its viewBox is not four numbers, the width and height %d to %d", minViewBox, maxViewBox)
	}
	c.reach = maxReach * max(w, h)
	if max(math.Abs(box[0]), math.Abs(box[1])) > c.reach {
		return errors.New("its viewBox is too far from 0,0")
	}
	return nil
}

var (
	paint   = regexp.MustCompile(`^(?:none|currentColor|black|white|#(?:[0-9a-fA-F]{3,4}|[0-9a-fA-F]{6}|[0-9a-fA-F]{8}))$`)
	keyword = regexp.MustCompile(`^[a-zA-Z]+(?:[ -][a-zA-Z]+)*$`)
)

// attr checks an attribute by a list of those allowed: what is not on it
// may be one the renderer draws by, such as filter, transform or style. The
// renderer goes by the name in any case and largely whatever its namespace,
// so that xmlns:STYLE is a style to it: only names spelled out here pass.
func (c *checker) attr(a xml.Attr) error {
	name, v := a.Name.Local, strings.TrimSpace(a.Value)
	switch {
	case a.Name == xml.Name{Space: "xmlns", Local: "xlink"}, a.Name == xml.Name{Space: xmlNamespace, Local: "space"}:
		return nil
	case a.Name.Space != "":
		return errors.New("this attribute is not allowed in an icon")
	case strings.HasPrefix(name, "aria-"), strings.HasPrefix(name, "data-"):
		return nil
	}
	switch name {
	case "xmlns", "viewBox", "id", "class", "role", "version", "baseProfile", "focusable":
		return nil
	case "width", "height", "x", "y", "rx", "ry", "cx", "cy", "r", "x1", "y1", "x2", "y2", "stroke-width":
		s := scanner{s: strings.TrimSuffix(v, "px")}
		return s.only(c.reach)
	case "opacity", "fill-opacity", "stroke-opacity":
		s := scanner{s: v}
		return s.only(1)
	case "stroke-miterlimit":
		s := scanner{s: v}
		return s.only(100)
	case "fill", "stroke", "color":
		if !paint.MatchString(v) {
			return fmt.Errorf("%.40q is not none, currentColor, black, white or a #hex color", v)
		}
		return nil
	case "fill-rule", "clip-rule", "stroke-linecap", "stroke-linejoin", "shape-rendering", "preserveAspectRatio":
		if !keyword.MatchString(v) {
			return fmt.Errorf("%.40q is not a value it takes", v)
		}
		return nil
	case "points":
		return c.points(v)
	case "d":
		return c.path(v)
	}
	return errors.New("this attribute is not allowed in an icon")
}

func (c *checker) points(v string) error {
	s := scanner{s: v}
	n := 0
	for ; !s.end(); n++ {
		if err := s.within(c.reach); err != nil {
			return err
		}
	}
	if n%2 != 0 {
		return errors.New("a point has no y")
	}
	return c.add(n / 2)
}

// pathArgs is how many numbers each command of a path takes.
var pathArgs = map[byte]int{'m': 2, 'l': 2, 'h': 1, 'v': 1, 'c': 6, 's': 4, 'q': 4, 't': 2, 'a': 7, 'z': 0}

func (c *checker) path(v string) error {
	s := scanner{s: v}
	for first := true; !s.end(); first = false {
		cmd := s.s[s.i]
		n, ok := pathArgs[cmd|0x20]
		if !ok || first && cmd|0x20 != 'm' {
			return fmt.Errorf("no command of a path at %.20q", s.s[s.i:])
		}
		s.i++
		for again := true; again; again = n > 0 && s.moreNumbers() {
			if err := c.add(1); err != nil {
				return err
			}
			for i := range n {
				var err error
				switch arc := cmd|0x20 == 'a'; {
				case arc && i == 2: // its turn, in degrees
					err = s.within(360)
				case arc && (i == 3 || i == 4):
					err = s.flag()
				default:
					err = s.within(c.reach)
				}
				if err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// scanner reads the numbers of an attribute, which may run together, as in
// "1-2" and "1.5.5".
type scanner struct {
	s string
	i int
}

// skip passes white space and one comma, as may stand between numbers.
func (s *scanner) skip() {
	comma := false
	for s.i < len(s.s) && (strings.IndexByte(" \t\r\n", s.s[s.i]) >= 0 || s.s[s.i] == ',' && !comma) {
		comma = comma || s.s[s.i] == ','
		s.i++
	}
}

func (s *scanner) end() bool {
	s.skip()
	return s.i == len(s.s)
}

func (s *scanner) moreNumbers() bool {
	return !s.end() && strings.IndexByte("+-.0123456789", s.s[s.i]) >= 0
}

var numberRe = regexp.MustCompile(`^[+-]?(?:[0-9]+(?:\.[0-9]*)?|\.[0-9]+)(?:[eE][+-]?[0-9]+)?`)

func (s *scanner) number() (float64, error) {
	s.skip()
	text := numberRe.FindString(s.s[s.i:])
	if text == "" {
		return 0, fmt.Errorf("no number at %.20q", s.s[s.i:])
	}
	s.i += len(text)
	return strconv.ParseFloat(text, 64) // out of range is an error
}

func (s *scanner) within(reach float64) error {
	v, err := s.number()
	if err == nil && math.Abs(v) > reach {
		err = fmt.Errorf("%g is over %g", v, reach)
	}
	return err
}

// only reads the one number an attribute is.
func (s *scanner) only(reach float64) error {
	if err := s.within(reach); err != nil {
		return err
	}
	if !s.end() {
		return fmt.Errorf("%.20q follows the number", s.s[s.i:])
	}
	return nil
}

// flag reads an arc's flag, one digit, which the next number may follow
// directly.
func (s *scanner) flag() error {
	if s.end() || s.s[s.i] != '0' && s.s[s.i] != '1' {
		return errors.New("an arc's flag is not 0 or 1")
	}
	s.i++
	return nil
}
