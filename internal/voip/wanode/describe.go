package wanode

import (
	"fmt"
	"sort"
	"strings"

	waBinary "go.mau.fi/whatsmeow/binary"
)

// Describe renders a stanza's structure for the log: tags and attributes, but only the size of any content,
// so keys and relay tokens never end up in a log file.
func Describe(n *waBinary.Node) string {
	if n == nil {
		return "<nil>"
	}
	var b strings.Builder
	describe(&b, n, 0)
	if s := b.String(); len(s) > 900 {
		return strings.ToValidUTF8(s[:900], "") + "…"
	}
	return b.String()
}

func describe(b *strings.Builder, n *waBinary.Node, depth int) {
	b.WriteString("<" + n.Tag)
	keys := make([]string, 0, len(n.Attrs))
	for k := range n.Attrs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(b, " %s=%v", k, n.Attrs[k])
	}
	b.WriteString(">")
	switch c := n.Content.(type) {
	case []waBinary.Node:
		if depth >= 5 {
			fmt.Fprintf(b, "(%d nodes)", len(c))
			return
		}
		b.WriteString("[")
		for i := range c {
			describe(b, &c[i], depth+1)
		}
		b.WriteString("]")
	case []byte:
		fmt.Fprintf(b, "(%dB)", len(c))
	case string:
		fmt.Fprintf(b, "(%d chars)", len(c))
	}
}
