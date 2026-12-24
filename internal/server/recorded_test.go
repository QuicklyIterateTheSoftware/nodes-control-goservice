package server_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"

	"qits.wohlben.eu/nodes-control-goservice/internal/server"
	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

// recordedJoin is one public join, byte for byte.
type recordedJoin struct {
	Request string            `json:"request"`
	Status  int               `json:"status"`
	Headers map[string]string `json:"headers"`
	Answer  string            `json:"answer"`
	// Key is the service's public key, as in the join token.
	Key string `json:"key"`
}

// TestTheRecordedPublicJoin holds testdata/public-join.json to what this service answers. public-ingress-goservice has a
// copy (internal/story/testdata/nodes-control-join.json) and sends it through itself: it passes only headers whose form
// it knows. So when this test fails, no machine outside may be able to join any more. Write the file anew with
// QITS_GOLDEN_UPDATE=true, copy it there, and release the ingress before this service.
func TestTheRecordedPublicJoin(t *testing.T) {
	const file = "testdata/public-join.json"
	e := testkit.Start(t)
	e.Sync(t, "laptop")
	token := e.Token(t, "laptop")
	_, key, _ := strings.Cut(token, ".")
	body, _ := json.Marshal(testkit.JoinBody(token, "laptop"))
	e.URL = e.Public(t, server.NewLimits())
	status, header, answer := e.Call(t, "", "POST", "/join", string(body))
	got := recordedJoin{Request: string(body), Status: status, Headers: map[string]string{}, Answer: string(answer), Key: key}
	for name, values := range header {
		if name != "Date" && name != "Content-Length" {
			got.Headers[name] = strings.Join(values, ", ")
		}
	}
	if status != http.StatusOK || header.Get("Answer-Signature") == "" {
		t.Fatalf("%d, %v", status, header)
	}
	raw, _ := json.MarshalIndent(got, "", "  ")
	raw = append(raw, '\n')
	if os.Getenv("QITS_GOLDEN_UPDATE") == "true" {
		if err := os.WriteFile(file, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if want, err := os.ReadFile(file); err != nil || !bytes.Equal(raw, want) {
		t.Errorf("the answer to a public join is another one than in %s (%v): see the comment of this test\n%s", file, err, raw)
	}
}
