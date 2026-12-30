package release

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestDaemonSigningKeys(t *testing.T) {
	pub1 := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x01}, ed25519.PublicKeySize))
	pub2 := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x02}, ed25519.PublicKeySize))

	t.Run("valid active-first keys", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/release/api/signing-keys/daemon" {
				http.NotFound(w, r)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"keys": []map[string]any{
					{"fingerprint": "aaa", "publicKey": pub1, "active": true},
					{"fingerprint": "bbb", "publicKey": pub2, "active": false},
				},
			})
		}))
		defer srv.Close()

		c := &Client{Base: srv.URL + "/release", HTTP: srv.Client()}
		got, err := c.DaemonSigningKeys(t.Context())
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(got) != 2 || got[0] != pub1 || got[1] != pub2 {
			t.Fatalf("got %v, want [%s %s]", got, pub1, pub2)
		}
	})

	t.Run("empty list fails closed", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"keys":[]}`))
		}))
		defer srv.Close()

		c := &Client{Base: srv.URL, HTTP: srv.Client()}
		if _, err := c.DaemonSigningKeys(t.Context()); err == nil {
			t.Fatal("expected error for empty keys list")
		}
	})

	t.Run("invalid key fails closed", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"keys":[{"publicKey":"not-a-valid-key"}]}`))
		}))
		defer srv.Close()

		c := &Client{Base: srv.URL, HTTP: srv.Client()}
		if _, err := c.DaemonSigningKeys(t.Context()); err == nil {
			t.Fatal("expected error for invalid key")
		}
	})

	t.Run("non-200 fails closed", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		defer srv.Close()

		c := &Client{Base: srv.URL, HTTP: srv.Client()}
		if _, err := c.DaemonSigningKeys(t.Context()); err == nil {
			t.Fatal("expected error for 503")
		}
	})
}
