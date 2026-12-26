// Package redact takes secrets out of texts before they leave the machine: values that are known, in every spelling, and then whatever has the shape of a
// credential. In doubt it blanks too much. It is that of qits-deployments, whose texts these were before.
package redact

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Blank stands in the place of a secret.
const Blank = "***"

// shortest is the length from which on a value is blanked wherever it is. A shorter one is only where it stands alone.
const shortest = 4

// shapes are credentials that are recognised by their form, for the ones that nobody here handed out.
var shapes = []struct {
	re   *regexp.Regexp
	with string
}{
	{regexp.MustCompile(`(?s)-----BEGIN [A-Z ]*PRIVATE KEY(?: BLOCK)?-----.*?(?:-----END [A-Z ]*PRIVATE KEY(?: BLOCK)?-----|\z)`), Blank},
	// A log cut inside a key starts with its body: everything before a lone END line is the key.
	{regexp.MustCompile(`(?s)\A.*-----END [A-Z ]*PRIVATE KEY(?: BLOCK)?-----`), Blank},
	{regexp.MustCompile(`eyJ[A-Za-z0-9_-]{5,}\.[A-Za-z0-9_-]+(?:\.[A-Za-z0-9_-]*)?`), Blank},
	{regexp.MustCompile(`qits_tok_[A-Za-z0-9_-]+`), Blank},
	{regexp.MustCompile(`(?i)\b(bearer|basic)\s+[A-Za-z0-9._~+/=-]{8,}`), "$1 " + Blank},
	// A URL's password runs to the last @ before a space or a quote: it may hold a / or an @.
	{regexp.MustCompile("(://[^/\\s:@\"'`]*:)[^\\s\"'`]+@"), "${1}" + Blank + "@"},
	{regexp.MustCompile("(://)[^/\\s:@\"'`]+@"), "${1}" + Blank + "@"},
	{regexp.MustCompile(`(?i)(--[\w-]*(?:password|passwd|secret|token|key|credentials?)[\w-]*[ \t]+)\S+`), "${1}" + Blank},
}

var (
	// secretField is the name of a credential and its separator, in any of `password=`,
	// `password : `, `X-Api-Key: `, `"clientSecret":` and `\"clientSecret\":`.
	secretField = regexp.MustCompile("(?i)[\\w.-]*(?:password|passwd|passphrase|pwd|secret|token|credential|api[_-]?key|access[_-]?key|private[_-]?key|[_-]key\\b|[_-]auth\\b|authorization|cookie)" +
		"[\\w.-]*\\\\*[\"'`]?[ \\t]*(?::=|=>|[:=])[ \\t]*")
	// A PEM body line without its BEGIN or END, or a wrapped base64 blob.
	base64Run = regexp.MustCompile(`[A-Za-z0-9+/]{60,}={0,2}`)
	hexOnly   = regexp.MustCompile(`^[0-9a-fA-F]+$`)
	percent   = regexp.MustCompile(`%[0-9A-F]{2}`)
	wordChar  = regexp.MustCompile(`[\pL\pN]`)
)

// Redactor knows the secret values of one service. It shows itself nowhere.
type Redactor struct {
	long  []string
	short []*regexp.Regexp
}

// New makes one for these values. Of one with several lines each line is a secret too, but for those that say what it is.
func New(values ...string) *Redactor {
	seen := map[string]bool{}
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		for _, form := range forms(value) {
			seen[form] = true
		}
		if !strings.Contains(value, "\n") {
			continue
		}
		for line := range strings.SplitSeq(value, "\n") {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, "-----") || !wordChar.MatchString(line) {
				continue
			}
			for _, form := range forms(line) {
				seen[form] = true
			}
		}
	}
	r := &Redactor{}
	for v := range seen {
		if len(v) < shortest {
			r.short = append(r.short, standingAlone(v))
		} else {
			r.long = append(r.long, v)
		}
	}
	// The longest first: a secret that contains another one is blanked whole.
	slices.SortFunc(r.long, func(a, b string) int {
		if len(a) != len(b) {
			return len(b) - len(a)
		}
		return strings.Compare(a, b)
	})
	return r
}

// Format is of fmt.Formatter: no verb shows a value.
func (*Redactor) Format(f fmt.State, _ rune) { _, _ = f.Write([]byte(Blank)) }

// LogValue is of slog.LogValuer.
func (*Redactor) LogValue() slog.Value { return slog.StringValue(Blank) }

// Values blanks the long ones of the known values and nothing else, for a document that is no text of a program.
func (r *Redactor) Values(text string) string {
	for _, v := range r.long {
		text = strings.ReplaceAll(text, v, Blank)
	}
	return text
}

// Text blanks the known values and all that looks like a credential.
func (r *Redactor) Text(text string) string {
	text = r.Values(text)
	for _, re := range r.short {
		text = re.ReplaceAllLiteralString(text, Blank)
	}
	for _, shape := range shapes {
		text = shape.re.ReplaceAllString(text, shape.with)
	}
	text = base64Run.ReplaceAllStringFunc(text, func(run string) string {
		if hexOnly.MatchString(run) { // the digest of an image, or a commit
			return run
		}
		return Blank
	})
	return strings.TrimSpace(fields(text))
}

// IsSwitch says that a value is one of the words that say yes or no: as a secret it would blank every "true".
func IsSwitch(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "true", "false", "yes", "no", "on", "off", "none":
		return true
	}
	return false
}

func standingAlone(v string) *regexp.Regexp {
	pattern := regexp.QuoteMeta(v)
	if regexp.MustCompile(`^\w`).MatchString(v) {
		pattern = `\b` + pattern
	}
	if regexp.MustCompile(`\w$`).MatchString(v) {
		pattern += `\b`
	}
	return regexp.MustCompile(pattern)
}

// forms are the spellings a secret can appear in: itself, escaped for JSON or a Go string,
// percent-encoded, in hex, and in base64, alone or inside a longer encoded text such as a
// `user:password` pair.
func forms(v string) []string {
	all := []string{v}
	for _, html := range []bool{true, false} {
		escaped := jsonBody(v, html)
		// Some writers escape a slash, and a JSON text inside a JSON text escapes the escapes.
		all = append(all, escaped, strings.ReplaceAll(escaped, "/", `\/`), jsonBody(escaped, html))
	}
	all = append(all, strings.TrimSuffix(strings.TrimPrefix(strconv.Quote(v), `"`), `"`))
	var strict strings.Builder
	for i := 0; i < len(v); i++ {
		if c := v[i]; c < 0x80 && (c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte("-._~", c) >= 0) {
			strict.WriteByte(c)
		} else {
			strict.WriteString("%" + strings.ToUpper(hex.EncodeToString([]byte{c})))
		}
	}
	for _, esc := range []string{url.QueryEscape(v), url.PathEscape(v), url.UserPassword("", v).String()[1:], strict.String()} {
		all = append(all, esc, percent.ReplaceAllStringFunc(esc, strings.ToLower))
	}
	if len(v) >= shortest {
		all = append(all, hex.EncodeToString([]byte(v)), strings.ToUpper(hex.EncodeToString([]byte(v))))
		for _, b64 := range []*base64.Encoding{base64.RawStdEncoding, base64.RawURLEncoding} {
			all = append(all, b64.EncodeToString([]byte(v)))
			// Inside a longer text the secret starts at any of three offsets, and only the
			// characters made of its own bits are the same every time.
			for before := 0; before < 3; before++ {
				text := b64.EncodeToString(append(make([]byte, before), v...))
				from, to := (before*8+5)/6, (before+len(v))*8/6
				if to-from >= 5 {
					all = append(all, text[from:to])
				}
			}
		}
	}
	return slices.DeleteFunc(all, func(f string) bool { return f == "" })
}

// jsonBody is v as it stands between the quotes of a JSON string; html escapes <, > and & too,
// which is Go's default.
func jsonBody(v string, html bool) string {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(html)
	_ = enc.Encode(v) // a string always encodes
	return strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(b.String()), `"`), `"`)
}

// fields blanks the value after every credential's name: up to the closing quote when it is
// quoted, else to the end of the line, since a value may hold spaces, commas and semicolons.
func fields(text string) string {
	var b strings.Builder
	for {
		at := secretField.FindStringIndex(text)
		if at == nil {
			b.WriteString(text)
			return b.String()
		}
		b.WriteString(text[:at[1]])
		text = text[at[1]:]
		line := text
		if i := strings.IndexByte(text, '\n'); i >= 0 {
			line = text[:i]
		}
		open := line[:len(line)-len(strings.TrimLeft(line, `\`))]
		if rest := line[len(open):]; rest != "" && strings.IndexByte("\"'`", rest[0]) >= 0 {
			quote := open + rest[:1]
			b.WriteString(quote)
			if end := closingQuote(line[len(quote):], quote); end >= 0 {
				if end > 0 {
					b.WriteString(Blank)
				}
				text = text[len(quote)+end:]
				continue
			}
		}
		if strings.TrimSpace(line) != "" {
			b.WriteString(Blank)
		}
		text = text[len(line):]
	}
}

// closingQuote is where quote, with exactly its own number of backslashes, ends value, or -1.
func closingQuote(value, quote string) int {
	slashes, mark := len(quote)-1, quote[len(quote)-1]
	run := 0
	for i := 0; i < len(value); i++ {
		switch value[i] {
		case '\\':
			run++
			continue
		case mark:
			if run == slashes {
				return i - run
			}
		}
		run = 0
	}
	return -1
}
