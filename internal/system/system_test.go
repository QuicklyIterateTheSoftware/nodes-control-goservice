package system

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func client(t *testing.T, status int, body string) *Client {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return &Client{Base: srv.URL + "/system", HTTP: srv.Client()}
}

func TestTargets(t *testing.T) {
	got, err := client(t, 200, `[{"id":"1","name":"a","more":true}]`).Targets(t.Context())
	if err != nil || len(got) != 1 || got[0] != (Target{"1", "a"}) {
		t.Errorf("%v, %v", got, err)
	}
	for name, c := range map[string]*Client{
		"an error": client(t, 500, "[]"), "not found": client(t, 404, `{"message":"no"}`), "a refusal": client(t, 403, "[]"),
		"no list": client(t, 200, "null"), "no JSON": client(t, 200, "<html>"), "too large": client(t, 200, strings.Repeat(" ", maxAnswer+1)),
		"nobody": {Base: "http://127.0.0.1:1", HTTP: http.DefaultClient},
	} {
		if got, err := c.Targets(t.Context()); err == nil {
			t.Errorf("%s: %v", name, got)
		}
	}
}

// Only qits-system's own "no" deletes a node.
func TestExists(t *testing.T) {
	if yes, err := client(t, 200, `{"id":"1","name":"a"}`).Exists(t.Context(), "1"); !yes || err != nil {
		t.Errorf("%v, %v", yes, err)
	}
	if yes, err := client(t, 404, `{"message":"No target 1"}`).Exists(t.Context(), "1"); yes || err != nil {
		t.Errorf("%v, %v", yes, err)
	}
	for name, c := range map[string]*Client{
		"a proxy's 404": client(t, 404, "404 page not found"), "an error": client(t, 503, ""), "another target": client(t, 200, `{"id":"2"}`),
	} {
		if _, err := c.Exists(t.Context(), "1"); err == nil {
			t.Error(name, "is an answer")
		}
	}
}
