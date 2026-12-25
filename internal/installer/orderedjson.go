package installer

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"
)

type orderedEntry struct {
	key   string
	raw   json.RawMessage
	dirty bool
}

func marshalNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	b := buf.Bytes()
	if len(b) > 0 && b[len(b)-1] == '\n' {
		b = b[:len(b)-1]
	}
	return b, nil
}

// orderedObject represents a JSON object while preserving original key order
// and keeping untouched values byte-for-byte intact as json.RawMessage.
type orderedObject struct {
	entries []orderedEntry
	index   map[string]int
}

func newOrderedObject() *orderedObject {
	return &orderedObject{index: map[string]int{}}
}

func parseOrderedObject(data []byte) (*orderedObject, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("empty JSON file")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	tok, err := dec.Token()
	if err != nil {
		return nil, fmt.Errorf("invalid JSON: %w", err)
	}
	delim, ok := tok.(json.Delim)
	if !ok || delim != '{' {
		return nil, fmt.Errorf("expected top-level JSON object")
	}

	obj := newOrderedObject()
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, fmt.Errorf("invalid JSON key: %w", err)
		}
		key, ok := keyTok.(string)
		if !ok {
			return nil, fmt.Errorf("expected string JSON key")
		}
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return nil, fmt.Errorf("invalid JSON value for %q: %w", key, err)
		}
		obj.setParsedRaw(key, raw)
	}
	endTok, err := dec.Token()
	if err != nil {
		return nil, fmt.Errorf("invalid JSON object end: %w", err)
	}
	if endDelim, ok := endTok.(json.Delim); !ok || endDelim != '}' {
		return nil, fmt.Errorf("expected closing brace")
	}
	// Reject trailing garbage after the root object.
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, fmt.Errorf("unexpected trailing content after JSON object")
	}
	return obj, nil
}

func (o *orderedObject) get(key string) (json.RawMessage, bool) {
	idx, ok := o.index[key]
	if !ok {
		return nil, false
	}
	return o.entries[idx].raw, true
}

func (o *orderedObject) setParsedRaw(key string, raw json.RawMessage) {
	if idx, ok := o.index[key]; ok {
		o.entries[idx].raw = raw
		o.entries[idx].dirty = false
		return
	}
	o.index[key] = len(o.entries)
	o.entries = append(o.entries, orderedEntry{key: key, raw: raw, dirty: false})
}

func (o *orderedObject) setRaw(key string, raw json.RawMessage) {
	if idx, ok := o.index[key]; ok {
		o.entries[idx].raw = raw
		o.entries[idx].dirty = true
		return
	}
	o.index[key] = len(o.entries)
	o.entries = append(o.entries, orderedEntry{key: key, raw: raw, dirty: true})
}

func (o *orderedObject) setValue(key string, val any) error {
	b, err := marshalNoEscape(val)
	if err != nil {
		return err
	}
	o.setRaw(key, b)
	return nil
}

func (o *orderedObject) delete(key string) bool {
	idx, ok := o.index[key]
	if !ok {
		return false
	}
	o.entries = append(o.entries[:idx], o.entries[idx+1:]...)
	delete(o.index, key)
	for i := idx; i < len(o.entries); i++ {
		o.index[o.entries[i].key] = i
	}
	return true
}

func (o *orderedObject) len() int {
	return len(o.entries)
}

func (o *orderedObject) MarshalJSON() ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, e := range o.entries {
		if i > 0 {
			buf.WriteByte(',')
		}
		kb, err := marshalNoEscape(e.key)
		if err != nil {
			return nil, err
		}
		buf.Write(kb)
		buf.WriteByte(':')
		raw := bytes.TrimSpace(e.raw)
		if len(raw) == 0 {
			raw = []byte("null")
		}
		buf.Write(raw)
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

type jsonStyle struct {
	indent          string
	trailingNewline bool
	multiline       bool
}

func detectJSONStyle(data []byte) jsonStyle {
	style := jsonStyle{
		indent:          "  ",
		trailingNewline: true,
		multiline:       true,
	}
	if len(data) == 0 {
		return style
	}
	style.trailingNewline = data[len(data)-1] == '\n'
	trimmed := bytes.TrimSpace(data)
	style.multiline = bytes.Contains(trimmed, []byte("\n"))
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "\t") {
			style.indent = "\t"
			break
		}
		if strings.HasPrefix(line, "    ") {
			style.indent = "    "
			break
		}
		if strings.HasPrefix(line, "  ") {
			style.indent = "  "
			break
		}
	}
	return style
}

func formatOrderedJSON(obj *orderedObject, style jsonStyle) ([]byte, error) {
	if !style.multiline {
		compact, err := marshalNoEscape(obj)
		if err != nil {
			return nil, err
		}
		var buf bytes.Buffer
		if err := json.Indent(&buf, compact, "", style.indent); err != nil {
			return nil, err
		}
		if style.trailingNewline {
			buf.WriteByte('\n')
		}
		return buf.Bytes(), nil
	}

	var buf bytes.Buffer
	if len(obj.entries) == 0 {
		buf.WriteString("{}")
		if style.trailingNewline {
			buf.WriteByte('\n')
		}
		return buf.Bytes(), nil
	}
	buf.WriteString("{\n")
	for i, e := range obj.entries {
		kb, err := marshalNoEscape(e.key)
		if err != nil {
			return nil, err
		}
		buf.WriteString(style.indent)
		buf.Write(kb)
		buf.WriteString(": ")
		raw := bytes.TrimSpace(e.raw)
		if len(raw) == 0 {
			raw = []byte("null")
		}
		if e.dirty {
			var indented bytes.Buffer
			if err := json.Indent(&indented, raw, style.indent, style.indent); err != nil {
				return nil, err
			}
			buf.Write(indented.Bytes())
		} else {
			buf.Write(raw)
		}
		if i < len(obj.entries)-1 {
			buf.WriteByte(',')
		}
		buf.WriteByte('\n')
	}
	buf.WriteByte('}')
	if style.trailingNewline {
		buf.WriteByte('\n')
	}
	return buf.Bytes(), nil
}

// canonicalJSONHash returns the SHA-256 hex digest of canonical JSON encoding
// (no whitespace, sorted object keys) for semantic equality checks.
func canonicalJSONHash(raw json.RawMessage) (string, error) {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return "", err
	}
	canonical, err := marshalNoEscape(v)
	if err != nil {
		return "", err
	}
	return sha256Hex(canonical), nil
}

// unifiedLineDiff produces a concise human-readable line diff using '-' and '+'
// prefixes with small context windows around changed lines.
func unifiedLineDiff(before, after []byte) string {
	oldLines := splitLinesForDiff(before)
	newLines := splitLinesForDiff(after)

	ops := diffLines(oldLines, newLines)
	hasChange := false
	for _, op := range ops {
		if op.kind != ' ' {
			hasChange = true
			break
		}
	}
	if !hasChange {
		return ""
	}

	const ctx = 2
	keep := make([]bool, len(ops))
	for i, op := range ops {
		if op.kind != ' ' {
			start := i - ctx
			if start < 0 {
				start = 0
			}
			end := i + ctx
			if end >= len(ops) {
				end = len(ops) - 1
			}
			for j := start; j <= end; j++ {
				keep[j] = true
			}
		}
	}

	var b strings.Builder
	skipped := false
	for i, op := range ops {
		if !keep[i] {
			if !skipped {
				b.WriteString("  ...\n")
				skipped = true
			}
			continue
		}
		skipped = false
		b.WriteByte(op.kind)
		b.WriteByte(' ')
		b.WriteString(op.text)
		b.WriteByte('\n')
	}
	return strings.TrimRight(b.String(), "\n")
}

type diffOp struct {
	kind byte // ' ', '-', '+'
	text string
}

func splitLinesForDiff(data []byte) []string {
	if len(data) == 0 {
		return nil
	}
	s := strings.TrimSuffix(string(data), "\n")
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

func diffLines(a, b []string) []diffOp {
	n, m := len(a), len(b)
	// Fast path for create/remove.
	if n == 0 {
		ops := make([]diffOp, 0, m)
		for _, line := range b {
			ops = append(ops, diffOp{kind: '+', text: line})
		}
		return ops
	}
	if m == 0 {
		ops := make([]diffOp, 0, n)
		for _, line := range a {
			ops = append(ops, diffOp{kind: '-', text: line})
		}
		return ops
	}

	// Trim common prefix and suffix to keep the DP table tiny.
	prefix := 0
	for prefix < n && prefix < m && a[prefix] == b[prefix] {
		prefix++
	}
	suffix := 0
	for suffix < n-prefix && suffix < m-prefix && a[n-1-suffix] == b[m-1-suffix] {
		suffix++
	}

	ops := make([]diffOp, 0, n+m)
	for i := 0; i < prefix; i++ {
		ops = append(ops, diffOp{kind: ' ', text: a[i]})
	}

	midA := a[prefix : n-suffix]
	midB := b[prefix : m-suffix]
	ma, mb := len(midA), len(midB)

	// Guard against huge files blowing up memory by anchoring on patience-style unique matching lines.
	if ma*mb > 250000 {
		anchors := findUniqueAnchors(midA, midB)
		if len(anchors) == 0 {
			for _, line := range midA {
				ops = append(ops, diffOp{kind: '-', text: line})
			}
			for _, line := range midB {
				ops = append(ops, diffOp{kind: '+', text: line})
			}
		} else {
			prevA, prevB := 0, 0
			for _, anc := range anchors {
				if anc.ia > prevA || anc.ib > prevB {
					ops = append(ops, diffLines(midA[prevA:anc.ia], midB[prevB:anc.ib])...)
				}
				ops = append(ops, diffOp{kind: ' ', text: midA[anc.ia]})
				prevA = anc.ia + 1
				prevB = anc.ib + 1
			}
			if prevA < ma || prevB < mb {
				ops = append(ops, diffLines(midA[prevA:ma], midB[prevB:mb])...)
			}
		}
	} else {
		dp := make([][]int, ma+1)
		for i := range dp {
			dp[i] = make([]int, mb+1)
		}
		for i := ma - 1; i >= 0; i-- {
			for j := mb - 1; j >= 0; j-- {
				if midA[i] == midB[j] {
					dp[i][j] = dp[i+1][j+1] + 1
				} else if dp[i+1][j] >= dp[i][j+1] {
					dp[i][j] = dp[i+1][j]
				} else {
					dp[i][j] = dp[i][j+1]
				}
			}
		}
		i, j := 0, 0
		for i < ma && j < mb {
			if midA[i] == midB[j] {
				ops = append(ops, diffOp{kind: ' ', text: midA[i]})
				i++
				j++
			} else if dp[i+1][j] >= dp[i][j+1] {
				ops = append(ops, diffOp{kind: '-', text: midA[i]})
				i++
			} else {
				ops = append(ops, diffOp{kind: '+', text: midB[j]})
				j++
			}
		}
		for ; i < ma; i++ {
			ops = append(ops, diffOp{kind: '-', text: midA[i]})
		}
		for ; j < mb; j++ {
			ops = append(ops, diffOp{kind: '+', text: midB[j]})
		}
	}

	for i := n - suffix; i < n; i++ {
		ops = append(ops, diffOp{kind: ' ', text: a[i]})
	}
	return ops
}

type lineAnchor struct {
	ia int
	ib int
}

func findUniqueAnchors(a, b []string) []lineAnchor {
	type occ struct {
		count int
		idx   int
	}
	posA := make(map[string]occ, len(a))
	for i, line := range a {
		o := posA[line]
		o.count++
		o.idx = i
		posA[line] = o
	}
	posB := make(map[string]occ, len(b))
	for j, line := range b {
		o := posB[line]
		o.count++
		o.idx = j
		posB[line] = o
	}
	var matches []lineAnchor
	for i, line := range a {
		if posA[line].count != 1 {
			continue
		}
		ob, ok := posB[line]
		if !ok || ob.count != 1 {
			continue
		}
		matches = append(matches, lineAnchor{ia: i, ib: ob.idx})
	}
	if len(matches) == 0 {
		return nil
	}
	tails := make([]int, 0, len(matches))
	prev := make([]int, len(matches))
	for i := range prev {
		prev[i] = -1
	}
	for i, m := range matches {
		lo, hi := 0, len(tails)
		for lo < hi {
			mid := lo + (hi-lo)/2
			if matches[tails[mid]].ib < m.ib {
				lo = mid + 1
			} else {
				hi = mid
			}
		}
		if lo > 0 {
			prev[i] = tails[lo-1]
		}
		if lo == len(tails) {
			tails = append(tails, i)
		} else {
			tails[lo] = i
		}
	}
	lis := make([]lineAnchor, len(tails))
	idx := tails[len(tails)-1]
	for pos := len(tails) - 1; pos >= 0; pos-- {
		lis[pos] = matches[idx]
		idx = prev[idx]
	}
	return lis
}
