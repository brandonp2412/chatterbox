package chatterbox

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// OMap is a JSON object that keeps insertion order, like a Python dict.
// The Glide worker reads its request in wire order, so key order is part of
// the prompt and must match the Python service exactly.
type OMap struct {
	keys []string
	vals map[string]any
}

func NewOMap() *OMap { return &OMap{vals: map[string]any{}} }

// Set adds key at the end, or replaces its value in place.
func (m *OMap) Set(key string, v any) *OMap {
	if _, ok := m.vals[key]; !ok {
		m.keys = append(m.keys, key)
	}
	m.vals[key] = v
	return m
}

func (m *OMap) Get(key string) (any, bool) { v, ok := m.vals[key]; return v, ok }
func (m *OMap) Keys() []string             { return append([]string(nil), m.keys...) }
func (m *OMap) Len() int                   { return len(m.keys) }

func (m *OMap) MarshalJSON() ([]byte, error) {
	var buf bytes.Buffer
	if err := pyEncode(&buf, m); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// PyDumps encodes v the way Python's json.dumps(v, ensure_ascii=False) does:
// ", " and ": " separators, non-ASCII text kept as is.
func PyDumps(v any) ([]byte, error) {
	var buf bytes.Buffer
	err := pyEncode(&buf, v)
	return buf.Bytes(), err
}

func pyEncode(buf *bytes.Buffer, v any) error {
	switch x := v.(type) {
	case nil:
		buf.WriteString("null")
	case bool:
		if x {
			buf.WriteString("true")
		} else {
			buf.WriteString("false")
		}
	case string:
		pyString(buf, x)
	case int:
		buf.WriteString(strconv.Itoa(x))
	case int64:
		buf.WriteString(strconv.FormatInt(x, 10))
	case *int:
		if x == nil {
			buf.WriteString("null")
		} else {
			buf.WriteString(strconv.Itoa(*x))
		}
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return fmt.Errorf("non-finite number")
		}
		buf.WriteString(pyFloat(x))
	case json.Number:
		buf.WriteString(x.String())
	case *OMap:
		buf.WriteByte('{')
		for i, k := range x.keys {
			if i > 0 {
				buf.WriteString(", ")
			}
			pyString(buf, k)
			buf.WriteString(": ")
			if err := pyEncode(buf, x.vals[k]); err != nil {
				return err
			}
		}
		buf.WriteByte('}')
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		o := NewOMap()
		for _, k := range keys {
			o.Set(k, x[k])
		}
		return pyEncode(buf, o)
	case []any:
		buf.WriteByte('[')
		for i, item := range x {
			if i > 0 {
				buf.WriteString(", ")
			}
			if err := pyEncode(buf, item); err != nil {
				return err
			}
		}
		buf.WriteByte(']')
	case []string:
		items := make([]any, len(x))
		for i, s := range x {
			items[i] = s
		}
		return pyEncode(buf, items)
	case []*OMap:
		items := make([]any, len(x))
		for i, s := range x {
			items[i] = s
		}
		return pyEncode(buf, items)
	default:
		return fmt.Errorf("unsupported JSON value %T", v)
	}
	return nil
}

func pyFloat(f float64) string {
	if f == math.Trunc(f) && math.Abs(f) < 1e16 {
		return strconv.FormatFloat(f, 'f', 1, 64)
	}
	return strconv.FormatFloat(f, 'g', -1, 64)
}

func pyString(buf *bytes.Buffer, s string) {
	buf.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			buf.WriteString(`\"`)
		case '\\':
			buf.WriteString(`\\`)
		case '\n':
			buf.WriteString(`\n`)
		case '\r':
			buf.WriteString(`\r`)
		case '\t':
			buf.WriteString(`\t`)
		case '\b':
			buf.WriteString(`\b`)
		case '\f':
			buf.WriteString(`\f`)
		default:
			if r < 0x20 {
				fmt.Fprintf(buf, `\u%04x`, r)
			} else if r == utf8.RuneError {
				buf.WriteString(`�`)
			} else {
				buf.WriteRune(r)
			}
		}
	}
	buf.WriteByte('"')
}

// pyStrip mirrors Python's str.strip(): it also treats \x1c-\x1f as space.
func pyStrip(s string) string {
	return strings.TrimFunc(s, func(r rune) bool {
		return unicode.IsSpace(r) || (r >= 0x1c && r <= 0x1f)
	})
}

// pyPrefix mirrors s[:n] on a Python str (code points, not bytes).
func pyPrefix(s string, n int) string {
	i := 0
	for pos := range s {
		if i == n {
			return s[:pos]
		}
		i++
	}
	return s
}

// pyFormat implements the subset of str.format used by reply templates:
// {name} fields and {{ }} escapes. Unknown fields, positional fields,
// conversions and format specs are errors, so bad config fails at load time.
func pyFormat(template string, values map[string]string) (string, error) {
	var out strings.Builder
	for i := 0; i < len(template); {
		c := template[i]
		switch {
		case c == '{' && i+1 < len(template) && template[i+1] == '{':
			out.WriteByte('{')
			i += 2
		case c == '}' && i+1 < len(template) && template[i+1] == '}':
			out.WriteByte('}')
			i += 2
		case c == '{':
			end := strings.IndexByte(template[i:], '}')
			if end < 0 {
				return "", fmt.Errorf("expected '}' before end of string")
			}
			name := template[i+1 : i+end]
			value, ok := values[name]
			if !ok {
				return "", fmt.Errorf("unknown template field %q", name)
			}
			out.WriteString(value)
			i += end + 1
		case c == '}':
			return "", fmt.Errorf("single '}' encountered in format string")
		default:
			out.WriteByte(c)
			i++
		}
	}
	return out.String(), nil
}

// pyNumber reports whether a decoded JSON value is a Python int or float
// (json.Number), excluding bools.
func pyNumber(v any) (float64, bool) {
	n, ok := v.(json.Number)
	if !ok {
		return 0, false
	}
	f, err := n.Float64()
	return f, err == nil
}

// pyInt reports whether a decoded JSON value would be a Python int.
func pyInt(v any) (int64, bool) {
	n, ok := v.(json.Number)
	if !ok || strings.ContainsAny(string(n), ".eE") {
		return 0, false
	}
	i, err := n.Int64()
	return i, err == nil
}

func priceText(p *int) string {
	if p == nil {
		return "None"
	}
	return strconv.Itoa(*p)
}

func listedText(p *int) string {
	if p == nil {
		return "the advertised price"
	}
	return "$" + strconv.Itoa(*p)
}
