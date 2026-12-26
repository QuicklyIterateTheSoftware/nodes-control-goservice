package redact

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"testing"
)

func TestASecretIsBlankedInEverySpelling(t *testing.T) {
	const secret = `p"a/s\s w&rd+<ü`
	r := New(secret)
	inJSON, _ := json.Marshal(secret)
	twice, _ := json.Marshal(string(inJSON))
	for name, form := range map[string]string{
		"plain": secret, "json": string(inJSON), "json in json": string(twice),
		"query": url.QueryEscape(secret), "path": url.PathEscape(secret),
		"lower-case percent": strings.NewReplacer("%2F", "%2f", "%5C", "%5c", "%2B", "%2b", "%3C", "%3c", "%C3%BC", "%c3%bc").Replace(url.QueryEscape(secret)),
		"base64":             base64.StdEncoding.EncodeToString([]byte(secret)), "base64url": base64.RawURLEncoding.EncodeToString([]byte(secret)),
		"basic pair": base64.StdEncoding.EncodeToString([]byte("u:" + secret)), "basic pair 2": base64.StdEncoding.EncodeToString([]byte("us:" + secret)),
	} {
		got := r.Text("got <" + form + "> end")
		if !strings.Contains(got, Blank) || strings.Contains(got, "w&rd") || strings.Contains(got, "w%26rd") || strings.Contains(got, form) {
			t.Errorf("%s: %q from %q", name, got, form)
		}
		if !strings.HasPrefix(got, "got <") || !strings.HasSuffix(got, "> end") {
			t.Errorf("%s: lost the text around it: %q", name, got)
		}
	}
}

func TestShortSecretsAreBlankedWhereTheyStandAlone(t *testing.T) {
	r := New("42", "alpha-line\nxy\n{\n", "abc12", "", "  ")
	if got := r.Text("pin 42, 1421 rows, xy and alpha-line, abc12 is true {"); got != "pin ***, 1421 rows, *** and ***, *** is true {" {
		t.Errorf("got %q", got)
	}
	if got := r.Values("pin 42, xy, abc12, token: x"); got != "pin 42, xy, ***, token: x" {
		t.Errorf("only the long values: %q", got)
	}
}

func TestAKeyCutByTheEndOfTheLogIsBlanked(t *testing.T) {
	r := New()
	body := strings.Repeat("MIIEvQIBADANBgkqhkiG9w0BAQEFAASC", 2)
	for name, log := range map[string]string{
		"without its first line": body + "\nshortEnd==\n-----END PRIVATE KEY-----\nafter",
		"without either line":    "svc.1.x@node    | " + body + "\nafter",
		"whole":                  "-----BEGIN EC PRIVATE KEY-----\n" + body + "\n-----END EC PRIVATE KEY-----\nafter",
	} {
		if got := r.Text(log); strings.Contains(got, "MIIE") || strings.Contains(got, "shortEnd") || !strings.Contains(got, "after") {
			t.Errorf("%s: %q", name, got)
		}
	}
	digest := "r/app@sha256:" + strings.Repeat("0123abcd", 8)
	if got := r.Text("image " + digest); got != "image "+digest {
		t.Errorf("a digest is no secret: %q", got)
	}
}

func TestNamedCredentialsAreBlankedToTheEndOfTheirValue(t *testing.T) {
	r := New()
	for in, want := range map[string]string{
		"password: hunter2":                               "password: ***",
		"password = hunter2":                              "password = ***",
		"DB_PASSWORD=hun,ter;2&x y":                       "DB_PASSWORD=***",
		"X-Api-Key: hunter2":                              "X-Api-Key: ***",
		"Authorization: Digest hunter2":                   "Authorization: ***",
		`{"clientSecret": "hun,ter 2\"x","a":1}`:          `{"clientSecret": "***","a":1}`,
		`{"m":"{\"password\":\"hunter2\",\"a\":1}"}`:      `{"m":"{\"password\":\"***\",\"a\":1}"}`,
		"dsn postgres://u:hun/t@er2@db/x and more":        "dsn postgres://u:***@db/x and more",
		"clone https://hunter2@git/x":                     "clone https://***@git/x",
		"run --api-token hunter2 --port 80":               "run --api-token *** --port 80",
		"password: \nnext line":                           "password: \nnext line",
		"password authentication failed for user \"app\"": "password authentication failed for user \"app\"",
		"GET http://localhost:8080/q/health/ready 503":    "GET http://localhost:8080/q/health/ready 503",
	} {
		if got := r.Text(in); got != want {
			t.Errorf("%q\n got %q\nwant %q", in, got, want)
		}
	}
}

func TestItShowsItselfNowhere(t *testing.T) {
	r := New("hush-hush", "ab")
	var shown bytes.Buffer
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q"} {
		fmt.Fprintf(&shown, verb, r)
	}
	slog.New(slog.NewJSONHandler(&shown, nil)).Info("x", "redactor", r)
	if strings.Contains(shown.String(), "hush") {
		t.Error(shown.String())
	}
}
