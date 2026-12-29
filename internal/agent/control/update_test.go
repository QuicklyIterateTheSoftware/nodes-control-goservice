package control

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

// The door of the updates as the updater of a node sees it. An old agent goes on asking like this.
func TestTheQuestionAboutUpdates(t *testing.T) {
	const zeros, ones = "0000000000000000000000000000000000000000000000000000000000000000", "1111111111111111111111111111111111111111111111111111111111111111"
	status, answer, asked := 200, "", ""
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		asked = r.Method + " " + r.URL.Path + " " + r.Header.Get("Content-Type") + " " + string(raw)
		if r.Header.Get("Nodes-Agent-Token") == "" {
			t.Error("not signed")
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, answer)
	}))
	defer server.Close()
	_, key, _ := ed25519.GenerateKey(nil)
	c := &Client{Base: server.URL, Audience: "x", HTTP: server.Client(), Now: time.Now, ID: "x", Key: key}
	at := time.Date(2026, 12, 29, 9, 0, 0, 0, time.UTC)
	offer := `{"state":"install","version":"2026.1229.90000","build":"` + zeros + `","sha256":"` + ones + `","offeredAt":"2026-12-29T09:00:00Z","expectReport":true,"confirmed":false,"reason":null,"more":1}`
	for _, one := range []struct {
		answer string
		want   *UpdateAnswer // nil is ErrNoAnswer
	}{
		{offer, &UpdateAnswer{State: "install", Offer: &UpdateOffer{Version: "2026.1229.90000", Build: zeros, SHA256: ones, OfferedAt: at}}},
		{`{"state":"current","version":null,"build":null,"sha256":null,"offeredAt":null,"expectReport":false,"confirmed":true,"reason":null}`, &UpdateAnswer{State: "current"}},
		{`{"state":"wait","reason":"it is the turn of laptop"}`, &UpdateAnswer{State: "wait", Reason: "it is the turn of laptop"}},
		{`{"state":"dance"}`, &UpdateAnswer{State: "dance"}},
		{strings.Replace(offer, zeros, "x", 1), nil},
		{strings.Replace(offer, `"`+ones+`"`, "null", 1), nil},
		{strings.Replace(offer, "2026.1229.90000", "a b", 1), nil},
		{strings.Replace(offer, `"2026-12-29T09:00:00Z"`, "null", 1), nil},
		{`{}`, nil}, {`<html>`, nil}, {``, nil}, {`null`, nil}, {`[]`, nil},
	} {
		answer = one.answer
		got, err := c.Update(t.Context(), UpdateQuestion{Platform: "linux-amd64", Installed: ones})
		if one.want == nil && !errors.Is(err, ErrNoAnswer) || one.want != nil && (err != nil || !reflect.DeepEqual(got, *one.want)) {
			t.Errorf("%s: %+v, %v", one.answer, got, err)
		}
	}
	if want := `POST /nodes/api/agent/update application/json {"platform":"linux-amd64","installed":"` + ones + `","proven":false,"failed":null}`; asked != want {
		t.Errorf("asked %s", asked)
	}
	_, _ = c.Update(t.Context(), UpdateQuestion{Platform: "linux-arm64", Installed: ones, Failed: &UpdateFailure{OfferedAt: at, Reason: "it ended"}})
	if !strings.HasSuffix(asked, `"failed":{"offeredAt":"2026-12-29T09:00:00Z","reason":"it ended"}}`) {
		t.Errorf("asked %s", asked)
	}
	status, answer = 404, `{"code":"not-found","message":"no"}`
	if _, err := c.Update(t.Context(), UpdateQuestion{}); !Is(err, 404, "not-found") {
		t.Error(err)
	}
	if raw, _ := json.Marshal(UpdateQuestion{}); string(raw) != `{"platform":"","installed":"","proven":false,"failed":null}` {
		t.Errorf("%s", raw)
	}
}

func TestTheDownloadOfAProgram(t *testing.T) {
	mode := ""
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method+" "+r.URL.Path != "GET /join/nodes-agent/linux-amd64" {
			t.Error(r.Method, r.URL.Path)
		}
		switch mode {
		case "404":
			w.WriteHeader(404)
		case "cut":
			w.Header().Set("Content-Length", "100")
			_, _ = io.WriteString(w, "half")
		case "endless":
			for part := make([]byte, 1<<20); ; {
				if _, err := w.Write(part); err != nil {
					return
				}
			}
		default:
			_, _ = io.WriteString(w, "all of it")
		}
	}))
	defer server.Close()
	c := &Client{Base: server.URL, HTTP: server.Client()}
	get := func(m string, to io.Writer) error { mode = m; return c.Program(t.Context(), "linux-amd64", to) }
	var got bytes.Buffer
	if err := get("", &got); err != nil || got.String() != "all of it" {
		t.Errorf("%q, %v", got.String(), err)
	}
	if err := get("404", io.Discard); !Is(err, 404, "") {
		t.Error(err)
	}
	if err := get("cut", io.Discard); err == nil || errors.Is(err, ErrWrite) {
		t.Error(err)
	}
	if err := get("endless", io.Discard); err == nil || !strings.Contains(err.Error(), "more than") {
		t.Error(err)
	}
	if err := get("", full{}); !errors.Is(err, ErrWrite) {
		t.Error(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := c.Program(ctx, "linux-amd64", io.Discard); err == nil {
		t.Error("it goes on")
	}
}

type full struct{}

func (full) Write([]byte) (int, error) { return 0, errors.New("no space") }
