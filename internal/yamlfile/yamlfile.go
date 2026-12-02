// Package yamlfile is how PetalBook reads and writes the YAML it keeps in
// files: page headers, space.yml, tags.yml and the preferences. The files live
// in git and are edited by hand as well, so the writing is fixed here once,
// with every choice spelled out rather than left to the defaults of the YAML
// package (which change between its major versions):
//
//   - Two spaces of indentation, and a list under a key is indented under it
//     (`key:` then `  - item`), as people write it.
//   - No line is ever wrapped. A long title, or a list written on one line
//     (`tags: [a, b]`), stays on its line, so that a change to a file shows in
//     a diff only where its content changed, and writing a file again never
//     moves text to other lines.
//   - Text that has to be quoted to stay text is quoted with double quotes.
//     Text PetalBook writes that a YAML 1.1 reader (PyYAML, say) would take for
//     something else, `yes` or `1:20`, is quoted too (Text); YAML 1.2, which
//     PetalBook reads, takes it for text either way.
//   - A float is written in a form that reads as a float with no tag (Float):
//     `1.0`, not `1`, which is an integer to every reader. The YAML package
//     takes out a tag it thinks a reader would infer, so a float written
//     `!!float 1` would come out `1`.
//   - Unicode is written as it is, line ends are LF, and there are no `---` or
//     `...` markers around a document.
//
// Reading takes one document: a second one would not be written back, and
// what is in it is someone's. Duplicate keys in a mapping are kept in the node
// tree (the readers of the tree say which one counts); the limits of what a
// settings file may hold are the readers' (see internal/space/anchors.go).
package yamlfile

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v4"
)

// Indent is the indentation of what PetalBook writes.
const Indent = 2

// dumpOptions are the options every write uses (see the package comment).
func dumpOptions() []yaml.Option {
	return []yaml.Option{
		yaml.WithIndent(Indent),
		yaml.WithCompactSeqIndent(false),
		// -1 is "never wrap"; 0 would be taken for the default of 80.
		yaml.WithLineWidth(-1),
		yaml.WithQuotePreference(yaml.QuoteDouble),
		yaml.WithFlowSimpleCollections(false),
		yaml.WithUnicode(true),
		yaml.WithLineBreak(yaml.LineBreakLN),
		yaml.WithExplicitStart(false),
		yaml.WithExplicitEnd(false),
	}
}

// Encode is the text of a node (a document, or a node written as one).
//
// The YAML package works on the tree it is given while it writes it (it takes
// the tags out that a reader would infer, and marks the text that has to be
// quoted), so it is given a copy: the caller's tree stays as it was, and what
// is compared with it after the write (the meaning of its aliases, say) is what
// was meant, not what the writer made of it.
func Encode(n *yaml.Node) ([]byte, error) {
	var buf bytes.Buffer
	d, err := yaml.NewDumper(&buf, dumpOptions()...)
	if err != nil {
		return nil, err
	}
	if err := d.Dump(Clone(n)); err != nil {
		return nil, err
	}
	if err := d.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// EncodeValue is the text of a Go value, written as Encode writes a node.
func EncodeValue(v any) ([]byte, error) {
	n, err := ValueNode(v)
	if err != nil {
		return nil, err
	}
	return Encode(n)
}

// ValueNode is the node of a Go value, its styles (the quoting of text) chosen
// by the options Encode writes with. A float64 in it is written as Float
// writes it.
func ValueNode(v any) (*yaml.Node, error) {
	var n yaml.Node
	if err := n.Dump(floatsAsNodes(v), dumpOptions()...); err != nil {
		return nil, err
	}
	quoteAmbiguous11(&n)
	return &n, nil
}

// quoteAmbiguous11 quotes the plain text in a tree that Text would quote (the
// YAML package quotes most of it, `=` not).
func quoteAmbiguous11(n *yaml.Node) {
	if n.Kind == yaml.ScalarNode && n.Style == 0 && Ambiguous11(n.Value) {
		n.Style = yaml.DoubleQuotedStyle
	}
	for _, c := range n.Content {
		quoteAmbiguous11(c)
	}
}

// floatsAsNodes is v with each float64 in its maps and lists made a
// floatValue, which the YAML package writes through MarshalYAML.
func floatsAsNodes(v any) any {
	switch x := v.(type) {
	case float64:
		return floatValue(x)
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = floatsAsNodes(e)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = floatsAsNodes(e)
		}
		return out
	}
	return v
}

type floatValue float64

func (f floatValue) MarshalYAML() (any, error) { return Float(float64(f)), nil }

// Float is the node of a float. Its text reads as a float under YAML 1.2's
// core schema with no tag: the shortest digits that give the number back,
// with `.0` added to a whole number (`1.0`, `-0.0`), an exponent where Go
// writes one (`1e+21`), and `.inf`, `-.inf`, `.nan`.
func Float(f float64) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!float", Value: FloatText(f)}
}

// FloatText is the text Float writes for f.
func FloatText(f float64) string {
	switch {
	case math.IsNaN(f):
		return ".nan"
	case math.IsInf(f, 1):
		return ".inf"
	case math.IsInf(f, -1):
		return "-.inf"
	}
	s := strconv.FormatFloat(f, 'g', -1, 64)
	if !strings.ContainsAny(s, ".e") {
		s += ".0"
	}
	return s
}

// ShortTag is the tag of n as YAML 1.2's core schema reads it. It is the YAML
// package's, but for a plain `-0`: that is the integer 0 to the core schema
// (and to YAML 1.1 readers), which the package takes for the float -0.
func ShortTag(n *yaml.Node) string {
	t := n.ShortTag()
	if t == "!!float" && n.Kind == yaml.ScalarNode && n.Style == 0 && n.Value == "-0" {
		return "!!int"
	}
	return t
}

// Clone is a copy of a tree. An alias in it refers to the copy of its anchor
// when that is in the tree; the copy is as large as what is written, not as
// what the aliases stand for.
func Clone(n *yaml.Node) *yaml.Node {
	if n == nil {
		return nil
	}
	copies := map[*yaml.Node]*yaml.Node{}
	var aliases []*yaml.Node
	var walk func(n *yaml.Node) *yaml.Node
	walk = func(n *yaml.Node) *yaml.Node {
		c := *n
		copies[n] = &c
		if n.Kind == yaml.AliasNode {
			aliases = append(aliases, &c)
		}
		if len(n.Content) > 0 {
			c.Content = make([]*yaml.Node, len(n.Content))
			for i, k := range n.Content {
				c.Content[i] = walk(k)
			}
		}
		return &c
	}
	out := walk(n)
	for _, a := range aliases {
		if to, ok := copies[a.Alias]; ok {
			a.Alias = to
		}
	}
	return out
}

// Parse reads the one document of data. It is nil, with no error, when data
// has no document (it is empty, or only comments).
func Parse(data []byte) (*yaml.Node, error) {
	l, err := yaml.NewLoader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	var doc yaml.Node
	switch err := l.Load(&doc); {
	case errors.Is(err, io.EOF):
		return nil, nil
	case err != nil:
		return nil, err
	}
	var more yaml.Node
	if err := l.Load(&more); !errors.Is(err, io.EOF) {
		if err == nil {
			return nil, ErrSecondDocument
		}
		return nil, err
	}
	return &doc, nil
}

// ErrSecondDocument is the error of Parse for text with more than one document.
var ErrSecondDocument = errors.New("there is more than one YAML document")

// ParseInto reads the one document of data into v; v is left as it is when
// data has no document.
func ParseInto(data []byte, v any) error {
	doc, err := Parse(data)
	if err != nil || doc == nil {
		return err
	}
	return doc.Load(v)
}

// Problem is what a person is told of text that is not YAML, with the line it
// points at, counted from 1 (0 when it is not known).
//
// When the reader stops inside something left open (a list or mapping in
// brackets, quoted text, a key), it says where it stopped, which is often far
// below the mistake: at the end of the text for a `[` that is never closed.
// The line pointed at is then the one where what was left open starts.
func Problem(err error) (line int, msg string) {
	var le *yaml.LoadError
	if !errors.As(err, &le) {
		if errors.Is(err, ErrSecondDocument) {
			return 0, err.Error()
		}
		return 0, strings.TrimPrefix(err.Error(), "yaml: ")
	}
	line, msg = le.Mark.Line, le.Message
	if le.ContextMsg != "" && le.ContextMark.Line > 0 && opensSomething.MatchString(le.ContextMsg) {
		if le.ContextMark.Line != le.Mark.Line && le.Mark.Line > 0 {
			msg = fmt.Sprintf("%s %s that starts on this line (the reader stopped at line %d)", msg, le.ContextMsg, le.Mark.Line)
		} else {
			msg = msg + " " + le.ContextMsg
		}
		line = le.ContextMark.Line
	}
	return line, msg
}

// opensSomething is a context of the reader that starts with something that
// has to be closed, or a key that has to end with a colon.
var opensSomething = regexp.MustCompile(`^while (parsing a flow (sequence|mapping)|scanning a (quoted scalar|simple key))$`)

// Text is a node for text PetalBook writes, a value or a key. Text that a
// YAML 1.1 reader would take for a bool (`yes`, `off`), a number in base 60
// (`1:20`) or its value key (`=`) is quoted, so that the file means the same
// to such a reader; plain text needs no tag to be text, and text that would
// read as something else under YAML 1.2 (`null`, `~`, `0x10`, `2026-12-02`)
// is quoted by the writer.
func Text(v string) *yaml.Node {
	n := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: v}
	if Ambiguous11(v) {
		n.Style = yaml.DoubleQuotedStyle
	}
	return n
}

// Ambiguous11 reports whether text written without quotes is something other
// than text to a YAML 1.1 reader while YAML 1.2 reads it as text.
func Ambiguous11(s string) bool {
	switch s {
	case "y", "Y", "yes", "Yes", "YES", "n", "N", "no", "No", "NO",
		"on", "On", "ON", "off", "Off", "OFF", "=":
		return true
	}
	return base60.MatchString(s)
}

// base60 is a YAML 1.1 number in base 60 (`1:20`, `-190:20:30.15`).
var base60 = regexp.MustCompile(`^[-+]?[0-9][0-9_]*(?::[0-5]?[0-9])+(?:\.[0-9_]*)?$`)
