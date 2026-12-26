// Package docjson takes Docker's inspect documents apart, so that they can leave the machine: without secrets, and not too large.
package docjson

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"unicode/utf8"
)

// CutKey is in a document that was too large.
const CutKey = "qits.nodes.cut"

// Decode reads a document with its numbers as they are.
func Decode(raw []byte) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var doc map[string]any
	if dec.Decode(&doc) != nil || doc == nil {
		return nil, errors.New("Docker's inspect document cannot be read") // not the error, which may quote it
	}
	return doc, nil
}

// Encode writes it.
func Encode(v any) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	err := enc.Encode(v)
	return bytes.TrimSpace(b.Bytes()), err
}

// EachText changes all texts in a document: keys, values, and numbers too.
func EachText(v any, change func(string) string) any {
	switch v := v.(type) {
	case string:
		return change(v)
	case json.Number:
		if text := change(v.String()); text != v.String() {
			return text
		}
	case []any:
		for i := range v {
			v[i] = EachText(v[i], change)
		}
	case map[string]any:
		out := make(map[string]any, len(v))
		for key, value := range v {
			out[change(key)] = EachText(value, change)
		}
		return out
	}
	return v
}

// Fit writes a document in at most so many bytes: texts and lists are cut until it fits. When nothing helps, the fields of names are all that is left.
func Fit(doc map[string]any, most int, names ...string) ([]byte, error) {
	out, err := Encode(doc)
	for _, longest := range []int{4096, 512, 64, 8} {
		if err != nil || len(out) <= most {
			return out, err
		}
		small, _ := shorten(doc, longest).(map[string]any)
		small[CutKey] = fmt.Sprintf("this document had %d bytes: texts of more than %d bytes and lists of more than %d entries are cut", len(out), longest, longest)
		if out, err = Encode(small); err == nil && len(out) <= most {
			return out, nil
		}
		if out, err = Encode(doc); err != nil {
			return nil, err
		}
	}
	least := map[string]any{CutKey: "this document was too large"}
	for _, name := range names {
		text, _ := doc[name].(string)
		least[name] = Clip(text, 512)
	}
	return Encode(least)
}

// shorten gives a copy in which no text has more bytes and no list more entries than most.
func shorten(v any, most int) any {
	switch v := v.(type) {
	case string:
		return Clip(v, most)
	case []any:
		out := []any{}
		for _, one := range v[:min(len(v), most)] {
			out = append(out, shorten(one, most))
		}
		return out
	case map[string]any:
		keys := make([]string, 0, len(v))
		for key := range v {
			keys = append(keys, key)
		}
		slices.Sort(keys)
		out := map[string]any{}
		for _, key := range keys[:min(len(keys), max(most, 64))] {
			out[Clip(key, max(most, 64))] = shorten(v[key], most)
		}
		return out
	}
	return v
}

// Clip cuts a text to so many bytes, and marks that.
func Clip(s string, most int) string {
	if len(s) <= most {
		return s
	}
	for most > 0 && !utf8.RuneStart(s[most]) {
		most--
	}
	return s[:most] + "…"
}
