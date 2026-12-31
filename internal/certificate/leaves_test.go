package certificate

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestLeafClientIssueLeaf(t *testing.T) {
	notAfter := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/certificates/api/leaves" {
			t.Fatalf("unexpected %s %s", r.Method, r.URL.Path)
		}
		var req struct {
			CSR string `json:"csr"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatal(err)
		}
		if req.CSR == "refused" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"name refused","name":"bad.internal"}`))
			return
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"certificate": "-----BEGIN CERTIFICATE-----\nCERT\n-----END CERTIFICATE-----\n",
			"chain":       "-----BEGIN CERTIFICATE-----\nCERT\n-----END CERTIFICATE-----\n-----BEGIN CERTIFICATE-----\nCA\n-----END CERTIFICATE-----\n",
			"serial":      "abc123",
			"notAfter":    notAfter,
			"anchorId":    "00000000-0000-4000-8000-000000000001",
		})
	}))
	defer srv.Close()

	c := &LeafClient{Base: srv.URL + "/certificates", HTTP: srv.Client()}
	leaf, err := c.IssueLeaf(context.Background(), "-----BEGIN CERTIFICATE REQUEST-----\nCSR\n-----END CERTIFICATE REQUEST-----\n")
	if err != nil {
		t.Fatal(err)
	}
	if leaf.Serial != "abc123" || !leaf.NotAfter.Equal(notAfter) || !strings.Contains(leaf.Chain, "CA") {
		t.Fatalf("unexpected leaf %+v", leaf)
	}
	if _, err := c.IssueLeaf(context.Background(), "refused"); err == nil || !strings.Contains(err.Error(), "name refused (bad.internal)") {
		t.Fatalf("expected name refused error, got %v", err)
	}
}
