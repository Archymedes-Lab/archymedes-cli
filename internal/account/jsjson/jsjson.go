// Package jsjson reads and writes JSON the way JavaScript's JSON.parse and JSON.stringify do:
// object keys keep the order they were written in, numbers and strings are spelled as V8 spells
// them. The TypeScript engine wrote every file and wire message in internal/account by parsing and
// re-stringifying; reproducing its bytes needs its rules, which encoding/json does not follow
// (sorted map keys, escaped <, > and &, escaped U+2028).
package jsjson

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"math"
	"sort"
	"strconv"
	"strings"
)

// Object is a JSON object whose keys keep their order. A value is nil, bool, float64, string,
// []any or *Object.
type Object struct {
	keys []string
	vals map[string]any
}

// NewObject is an empty object; pairs are key, value, key, value…
func NewObject(pairs ...any) *Object {
	o := &Object{vals: map[string]any{}}
	for i := 0; i+1 < len(pairs); i += 2 {
		o.Set(pairs[i].(string), pairs[i+1])
	}
	return o
}

// Set puts a value under key: in place when the key exists, at the end when it is new.
func (o *Object) Set(key string, value any) *Object {
	if _, ok := o.vals[key]; !ok {
		o.keys = append(o.keys, key)
	}
	o.vals[key] = value
	return o
}

// Get is the value under key.
func (o *Object) Get(key string) (any, bool) {
	if o == nil {
		return nil, false
	}
	v, ok := o.vals[key]
	return v, ok
}

// String is the string under key, "" and false when there is none or it is not a string.
func (o *Object) String(key string) (string, bool) {
	v, _ := o.Get(key)
	s, ok := v.(string)
	return s, ok
}

// Delete removes key.
func (o *Object) Delete(key string) {
	if _, ok := o.vals[key]; !ok {
		return
	}
	delete(o.vals, key)
	for i, k := range o.keys {
		if k == key {
			o.keys = append(o.keys[:i:i], o.keys[i+1:]...)
			break
		}
	}
}

// Len is how many keys the object has.
func (o *Object) Len() int { return len(o.keys) }

// Clone is a shallow copy.
func (o *Object) Clone() *Object {
	c := &Object{keys: append([]string(nil), o.keys...), vals: make(map[string]any, len(o.vals))}
	for k, v := range o.vals {
		c.vals[k] = v
	}
	return c
}

// Keys are the keys in JavaScript's order: array indices ascending, then the rest as written.
func (o *Object) Keys() []string {
	var index, rest []string
	for _, k := range o.keys {
		if isIndex(k) {
			index = append(index, k)
		} else {
			rest = append(rest, k)
		}
	}
	if len(index) == 0 {
		return rest
	}
	sort.SliceStable(index, func(a, b int) bool {
		x, _ := strconv.ParseUint(index[a], 10, 64)
		y, _ := strconv.ParseUint(index[b], 10, 64)
		return x < y
	})
	return append(index, rest...)
}

func isIndex(key string) bool {
	if key == "" || len(key) > 10 || (key[0] == '0' && len(key) > 1) {
		return false
	}
	for _, c := range []byte(key) {
		if c < '0' || c > '9' {
			return false
		}
	}
	n, err := strconv.ParseUint(key, 10, 64)
	return err == nil && n <= 4294967294
}

// MarshalJSON lets an Object sit inside encoding/json values.
func (o *Object) MarshalJSON() ([]byte, error) { return []byte(Stringify(o, "")), nil }

// Parse is JSON.parse: one value and nothing after it.
func Parse(text string) (any, error) {
	dec := json.NewDecoder(strings.NewReader(text))
	dec.UseNumber()
	value, err := parseValue(dec)
	if err != nil {
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("jsjson: text after the value")
	}
	return value, nil
}

// ParseObject is Parse for text that must be an object.
func ParseObject(text string) (*Object, error) {
	value, err := Parse(text)
	if err != nil {
		return nil, err
	}
	object, ok := value.(*Object)
	if !ok {
		return nil, errors.New("jsjson: not an object")
	}
	return object, nil
}

func parseValue(dec *json.Decoder) (any, error) {
	tok, err := dec.Token()
	if err != nil {
		if errors.Is(err, io.EOF) {
			return nil, io.ErrUnexpectedEOF
		}
		return nil, err
	}
	switch t := tok.(type) {
	case json.Delim:
		switch t {
		case '{':
			o := NewObject()
			for dec.More() {
				keyTok, err := dec.Token()
				if err != nil {
					return nil, err
				}
				key, ok := keyTok.(string)
				if !ok {
					return nil, errors.New("jsjson: object key is not a string")
				}
				value, err := parseValue(dec)
				if err != nil {
					return nil, err
				}
				o.Set(key, value)
			}
			if _, err := dec.Token(); err != nil {
				return nil, err
			}
			return o, nil
		case '[':
			list := []any{}
			for dec.More() {
				value, err := parseValue(dec)
				if err != nil {
					return nil, err
				}
				list = append(list, value)
			}
			if _, err := dec.Token(); err != nil {
				return nil, err
			}
			return list, nil
		}
		return nil, errors.New("jsjson: unexpected delimiter")
	case json.Number:
		f, err := strconv.ParseFloat(string(t), 64)
		if err != nil && !errors.Is(err, strconv.ErrRange) {
			return nil, err
		}
		return f, nil // out of range is ±Infinity, as in JavaScript
	default:
		return tok, nil // string, bool, nil
	}
}

// Stringify is JSON.stringify(value, null, indent): compact when indent is "".
func Stringify(value any, indent string) string {
	var b bytes.Buffer
	write(&b, value, indent, "")
	return b.String()
}

func write(b *bytes.Buffer, value any, indent, current string) {
	switch v := value.(type) {
	case nil:
		b.WriteString("null")
	case bool:
		if v {
			b.WriteString("true")
		} else {
			b.WriteString("false")
		}
	case string:
		quote(b, v)
	case float64:
		b.WriteString(Number(v))
	case int:
		b.WriteString(Number(float64(v)))
	case int64:
		b.WriteString(Number(float64(v)))
	case []string:
		list := make([]any, len(v))
		for i, s := range v {
			list[i] = s
		}
		write(b, list, indent, current)
	case []any:
		if len(v) == 0 {
			b.WriteString("[]")
			return
		}
		inner := current + indent
		b.WriteByte('[')
		for i, item := range v {
			if i > 0 {
				b.WriteByte(',')
			}
			if indent != "" {
				b.WriteByte('\n')
				b.WriteString(inner)
			}
			write(b, item, indent, inner)
		}
		if indent != "" {
			b.WriteByte('\n')
			b.WriteString(current)
		}
		b.WriteByte(']')
	case *Object:
		if v == nil {
			b.WriteString("null")
			return
		}
		keys := v.Keys()
		if len(keys) == 0 {
			b.WriteString("{}")
			return
		}
		inner := current + indent
		b.WriteByte('{')
		for i, key := range keys {
			if i > 0 {
				b.WriteByte(',')
			}
			if indent != "" {
				b.WriteByte('\n')
				b.WriteString(inner)
			}
			quote(b, key)
			b.WriteByte(':')
			if indent != "" {
				b.WriteByte(' ')
			}
			write(b, v.vals[key], indent, inner)
		}
		if indent != "" {
			b.WriteByte('\n')
			b.WriteString(current)
		}
		b.WriteByte('}')
	default:
		b.WriteString("null")
	}
}

// Number is a number as JavaScript prints it; NaN and the infinities are null, as in JSON.stringify.
func Number(f float64) string {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return "null"
	}
	if f == 0 {
		return "0"
	}
	abs := math.Abs(f)
	if abs < 1e-6 || abs >= 1e21 {
		s := strconv.FormatFloat(f, 'e', -1, 64)
		if n := len(s); n >= 4 && s[n-4] == 'e' && s[n-3] == '-' && s[n-2] == '0' {
			s = s[:n-2] + s[n-1:]
		}
		return s
	}
	return strconv.FormatFloat(f, 'f', -1, 64)
}

const hex = "0123456789abcdef"

func quote(b *bytes.Buffer, s string) {
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if r < 0x20 {
				b.WriteString(`\u00`)
				b.WriteByte(hex[r>>4])
				b.WriteByte(hex[r&0xf])
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
}
