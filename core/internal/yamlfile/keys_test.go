package yamlfile

import (
	"strings"
	"testing"

	"go.yaml.in/yaml/v4"
)

// A key PetalBook writes reads as its text to a YAML 1.1 and a 1.2 reader,
// whether it comes from a node (Text) or a Go value (preferences).
func TestKeysAreQuotedWhereAReaderWouldTakeThemForSomethingElse(t *testing.T) {
	keys := []string{"yes", "on", "y", "no", "Off", "null", "~", "1:20", "0x10", "2026-12-02", "2026-1-2", "true", "12", "1.5", "=", "<<"}
	for _, k := range keys {
		doc := &yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{{Kind: yaml.MappingNode, Tag: "!!map", Content: []*yaml.Node{Text(k), Text("v")}}}}
		if got := encode(t, doc); !strings.HasPrefix(got, `"`+k+`": `) {
			t.Errorf("node key %q: %q", k, got)
		}
		b, err := EncodeValue(map[string]any{k: 1.0})
		if err != nil {
			t.Fatal(err)
		}
		if got := string(b); got != `"`+k+"\": 1.0\n" {
			t.Errorf("value key %q: %q", k, got)
		}
		var m map[string]any
		if err := ParseInto(b, &m); err != nil || m[k] != 1.0 {
			t.Errorf("value key %q reads back as %v (%v)", k, m, err)
		}
	}
}
