package idp

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func answering(t *testing.T, status int, body string) (*Client, *string) {
	seen := new(string)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		id, secret, _ := r.BasicAuth()
		*seen = strings.Join([]string{r.Method, r.URL.EscapedPath(), id, secret, string(raw)}, " ")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return &Client{Base: srv.URL + "/idp", ID: "me", Secret: "mine", HTTP: srv.Client()}, seen
}

func TestCommission(t *testing.T) {
	c, seen := answering(t, 201, `{"clientId":"dyn-1","secret":"s","more":1}`)
	if id, secret, err := c.Commission(t.Context(), "n1"); id != "dyn-1" || secret != "s" || err != nil {
		t.Errorf("%s %s %v", id, secret, err)
	}
	if want := `POST /idp/api/clients me mine {"contextId":"n1","contextKind":"node-mirror"}`; *seen != want {
		t.Errorf("%s", *seen)
	}
	for name, answer := range map[int]string{201: `{"clientId":"","secret":"hush"}`, 403: `{"secret":"hush"}`, 200: `{"clientId":"a","secret":"hush"}`} {
		c, _ := answering(t, name, answer)
		if _, _, err := c.Commission(t.Context(), "n1"); err == nil || strings.Contains(err.Error(), "hush") {
			t.Errorf("%d: %v", name, err)
		}
	}
	if _, _, err := (&Client{Base: c.Base, HTTP: c.HTTP}).Commission(t.Context(), "n1"); err == nil {
		t.Error("without a client of its own")
	}
}

func TestDecommission(t *testing.T) {
	for status, fine := range map[int]bool{204: true, 404: true, 401: false, 500: false} {
		c, seen := answering(t, status, "")
		if err := c.Decommission(t.Context(), "a/b"); (err == nil) != fine || *seen != "DELETE /idp/api/clients/a%2Fb me mine " {
			t.Errorf("%d: %v, %q", status, err, *seen)
		}
	}
}

func TestCommissionImagePull(t *testing.T) {
	c, seen := answering(t, 201, `{"tokenId":"tok-1","token":"jwt-secret","subject":"image-pull:glances n1"}`)
	if id, tok, err := c.CommissionImagePull(t.Context(), "glances n1"); id != "tok-1" || tok != "jwt-secret" || err != nil {
		t.Errorf("got id=%q tok=%q err=%v", id, tok, err)
	}
	if want := `POST /idp/api/tokens me mine {"contextKind":"image-pull","contextId":"glances n1","gitRefs":[],"expiresIn":300}`; *seen != want {
		t.Errorf("got %s, want %s", *seen, want)
	}
	for status, answer := range map[int]string{
		201: `{"tokenId":"","token":"hush"}`,
		403: `{"token":"hush"}`,
		200: `{"tokenId":"tok-1","token":"hush"}`,
	} {
		c, _ := answering(t, status, answer)
		if _, _, err := c.CommissionImagePull(t.Context(), "glances n1"); err == nil || strings.Contains(err.Error(), "hush") {
			t.Errorf("%d: %v", status, err)
		}
	}
	if _, _, err := (&Client{Base: c.Base, HTTP: c.HTTP}).CommissionImagePull(t.Context(), "glances n1"); err == nil {
		t.Error("expected error without a client of its own")
	}
}

func TestRevokeToken(t *testing.T) {
	for status, fine := range map[int]bool{204: true, 404: true, 401: false, 500: false} {
		c, seen := answering(t, status, "")
		if err := c.RevokeToken(t.Context(), "a/b"); (err == nil) != fine || *seen != "DELETE /idp/api/tokens/a%2Fb me mine " {
			t.Errorf("%d: %v, %q", status, err, *seen)
		}
	}
	c, seen := answering(t, 500, "")
	if err := c.RevokeToken(t.Context(), ""); err != nil || *seen != "" {
		t.Errorf("empty id should be a no-op: err=%v seen=%q", err, *seen)
	}
}
