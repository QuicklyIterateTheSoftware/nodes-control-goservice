package runner

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/containers"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
)

const (
	blank = "***"
	// shortest is the length from which on a value is blanked everywhere. A shorter one would take texts apart that have nothing to do with it.
	shortest = 4
	// cutKey is in a document that was too large.
	cutKey = "qits.nodes.cut"
)

// veil takes values out of texts.
type veil []string

func newVeil(values []string) veil {
	var v veil
	for _, s := range values {
		if len(s) < shortest {
			continue
		}
		v = append(v, s)
		quoted := strconv.Quote(s)
		if q := quoted[1 : len(quoted)-1]; q != s { // as Go's errors have it
			v = append(v, q)
		}
		raw, _ := json.Marshal(s)
		if j := string(raw[1 : len(raw)-1]); j != s {
			v = append(v, j)
		}
	}
	// One can be a part of another.
	slices.SortFunc(v, func(a, b string) int { return cmp.Or(cmp.Compare(len(b), len(a)), strings.Compare(a, b)) })
	return slices.Compact(v)
}

func (v veil) text(s string) string {
	for _, value := range v {
		s = strings.ReplaceAll(s, value, blank)
	}
	return s
}

func veilOf(s containers.Secrets) veil {
	var all []string
	for _, value := range s.Values {
		all = append(all, value)
	}
	if s.Login != nil {
		all = append(all, s.Login.Password)
	}
	return newVeil(all)
}

// secretNames are the variables whose values nobody may read. all: the label is missing, so nobody knows which.
func secretNames(labels map[string]string) (names map[string]bool, all bool) {
	text, ok := labels[labelSecrets]
	names = map[string]bool{}
	for name := range strings.SplitSeq(text, ",") {
		names[name] = true
	}
	return names, !ok
}

// secretsIn are the secret values that a container has. Without the label they are all values of its environment.
func secretsIn(d *engine.Details) veil {
	var doc struct{ Config struct{ Env []string } }
	_ = json.Unmarshal(d.Raw, &doc)
	names, all := secretNames(d.Labels)
	var values []string
	for _, e := range doc.Config.Env {
		if name, value, _ := strings.Cut(e, "="); all || names[name] {
			values = append(values, value)
		}
	}
	return newVeil(values)
}

// document is the inspect document as it may leave the machine, and its hash. Left out is what changes all the time without a
// change of the container: the last health checks (their result stays) and the commands that run in it now.
func (r *Runner) document(ctx context.Context, d engine.Details) ([]byte, string, error) {
	select { // each takes several times the size of the document
	case r.papers <- struct{}{}:
		defer func() { <-r.papers }()
	case <-ctx.Done():
		return nil, "", ctx.Err()
	}
	raw, err := document(d.Raw, d.Labels)
	if err != nil {
		return nil, "", err
	}
	sum := sha256.Sum256(raw)
	return raw, hex.EncodeToString(sum[:]), nil
}

func document(raw []byte, labels map[string]string) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber() // as they are
	var doc map[string]any
	if dec.Decode(&doc) != nil || doc == nil {
		return nil, errors.New("Docker's inspect document cannot be read") // not the error, which may quote it
	}
	names, all := secretNames(labels)
	var values []string
	config, _ := doc["Config"].(map[string]any)
	env, _ := config["Env"].([]any)
	for i := range env {
		text, _ := env[i].(string)
		name, value, _ := strings.Cut(text, "=")
		if !all && !names[name] {
			continue
		}
		if !all {
			values = append(values, value)
		}
		env[i] = name + "=" + blank
	}
	if hide := newVeil(values); len(hide) > 0 {
		doc, _ = eachText(doc, hide.text).(map[string]any)
	}
	delete(doc, "ExecIDs")
	if state, ok := doc["State"].(map[string]any); ok {
		if health, ok := state["Health"].(map[string]any); ok {
			delete(health, "Log")
			delete(health, "FailingStreak")
		}
	}
	if mounts, ok := doc["Mounts"].([]any); ok { // Docker has them in another order each time
		slices.SortStableFunc(mounts, func(a, b any) int { return strings.Compare(destination(a), destination(b)) })
	}
	out, err := encode(doc)
	for _, most := range []int{4096, 512, 64, 8} {
		if err != nil || len(out) <= control.MaxInspect {
			return out, err
		}
		small, _ := shorten(doc, most).(map[string]any)
		small[cutKey] = fmt.Sprintf("this document had %d bytes: texts of more than %d bytes and lists of more than %d entries are cut", len(out), most, most)
		if out, err = encode(small); err == nil && len(out) <= control.MaxInspect {
			return out, nil
		}
		if out, err = encode(doc); err != nil {
			return nil, err
		}
	}
	id, _ := doc["Id"].(string)
	name, _ := doc["Name"].(string)
	return encode(map[string]any{"Id": clipBytes(id, 512), "Name": clipBytes(name, 512), cutKey: "this document was too large"})
}

func destination(mount any) string {
	m, _ := mount.(map[string]any)
	text, _ := m["Destination"].(string)
	return text
}

func encode(v any) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	err := enc.Encode(v)
	return bytes.TrimSpace(b.Bytes()), err
}

// eachText changes all texts in a document: keys, values, and numbers too.
func eachText(v any, change func(string) string) any {
	switch v := v.(type) {
	case string:
		return change(v)
	case json.Number:
		if text := change(v.String()); text != v.String() {
			return text
		}
	case []any:
		for i := range v {
			v[i] = eachText(v[i], change)
		}
	case map[string]any:
		out := make(map[string]any, len(v))
		for key, value := range v {
			out[change(key)] = eachText(value, change)
		}
		return out
	}
	return v
}

// shorten gives a copy in which no text has more bytes and no list more entries than most.
func shorten(v any, most int) any {
	switch v := v.(type) {
	case string:
		return clipBytes(v, most)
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
			out[clipBytes(key, max(most, 64))] = shorten(v[key], most)
		}
		return out
	}
	return v
}

func clipBytes(s string, most int) string {
	if len(s) <= most {
		return s
	}
	for most > 0 && !utf8.RuneStart(s[most]) {
		most--
	}
	return s[:most] + "…"
}
