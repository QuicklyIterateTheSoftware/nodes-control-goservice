package server_test

import (
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/nodes"
	"qits.wohlben.eu/nodes-control-goservice/internal/system"
	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

func selfSignedCertDER(t *testing.T) []byte {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(42),
		Subject:      pkix.Name{CommonName: "mgmt-host"},
		NotBefore:    time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC),
		NotAfter:     time.Date(2035, 1, 1, 0, 0, 0, 0, time.UTC),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, pub, priv)
	if err != nil {
		t.Fatal(err)
	}
	return der
}

func enrollHMAC(enrollToken string, certDER []byte) string {
	key := sha256.Sum256([]byte(enrollToken))
	mac := hmac.New(sha256.New, key[:])
	mac.Write(certDER)
	return hex.EncodeToString(mac.Sum(nil))
}

func TestPublicEndpointLifecycleAndStreaming(t *testing.T) {
	e := testkit.Start(t)
	e.Store.ReleasePublicIngress("2026.1230.150000", true)

	// 1. Create public-endpoint with outside=true (default).
	status, hdr, raw := e.Call(t, "admin", http.MethodPost, "/nodes/api/public-endpoints", map[string]any{
		"name":      "edge-eu",
		"addresses": []string{"203.0.113.10", "203.0.113.11"},
	})
	if status != http.StatusCreated {
		t.Fatalf("create: %d %s", status, raw)
	}
	if hdr.Get("Cache-Control") != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", hdr.Get("Cache-Control"))
	}
	var inv apigen.PublicEndpointInvitation
	if err := json.Unmarshal(raw, &inv); err != nil {
		t.Fatal(err)
	}
	if inv.Node.Kind != apigen.NodeKindPublicEndpoint {
		t.Fatalf("kind = %q, want public-endpoint", inv.Node.Kind)
	}
	if inv.Node.PublicEndpoint == nil || inv.Node.PublicEndpoint.ManagementPort != 8443 || inv.Node.PublicEndpoint.CertFingerprint != nil {
		t.Fatalf("unexpected publicEndpoint status: %+v", inv.Node.PublicEndpoint)
	}
	if !strings.HasPrefix(inv.EnrollToken, nodes.PublicEndpointTokenPrefix) {
		t.Fatalf("enrollToken = %q", inv.EnrollToken)
	}
	if inv.PinnedVersion != "2026.1230.150000" {
		t.Fatalf("pinnedVersion = %q", inv.PinnedVersion)
	}
	if inv.Line == "" || inv.SshFallback != "" {
		t.Fatalf("want line only for outside=true: line=%q ssh=%q", inv.Line, inv.SshFallback)
	}
	if len(inv.Node.PublicAddresses) != 2 || inv.Node.PublicAddresses[0].Port != nil {
		t.Fatalf("publicAddresses should omit port: %+v", inv.Node.PublicAddresses)
	}

	// Verify /join/sh/<sha256> matches the hash in line and embeds --mgmt-ca, --signing-key-file, --sig, and fails closed.
	m := regexp.MustCompile(`/join/sh/([0-9a-f]{64})`).FindStringSubmatch(inv.Line)
	if m == nil {
		t.Fatalf("line has no /join/sh/<sha256>: %s", inv.Line)
	}
	scriptHash := m[1]
	status, _, scriptBytes := e.Call(t, "", http.MethodGet, "/join/sh/"+scriptHash, nil)
	if status != http.StatusOK {
		t.Fatalf("GET /join/sh/%s: %d %s", scriptHash, status, scriptBytes)
	}
	gotHash := sha256.Sum256(scriptBytes)
	if hex.EncodeToString(gotHash[:]) != scriptHash {
		t.Fatalf("script hash mismatch: got %x, want %s", gotHash, scriptHash)
	}
	scriptText := string(scriptBytes)
	for _, want := range []string{
		"--mgmt-ca",
		"--ca-sha256",
		"--signing-key-file",
		"--sig",
		"--version",
		"BEGIN CERTIFICATE",
		e.SigningKeys.Keys[0],
		"the signature download failed",
	} {
		if !strings.Contains(scriptText, want) {
			t.Errorf("rendered install script missing %q", want)
		}
	}

	// 2. DNS /nodes/api/names emits public.edge-eu only (no private edge-eu).
	status, _, raw = e.Call(t, "", http.MethodGet, "/nodes/api/names?project=nodes", nil)
	if status != http.StatusOK {
		t.Fatalf("names: %d %s", status, raw)
	}
	var names apigen.NameList
	if err := json.Unmarshal(raw, &names); err != nil {
		t.Fatal(err)
	}
	if len(names.Names) != 1 || names.Names[0].Name != "public.edge-eu" || names.Names[0].Exposure != apigen.NameExposurePublic {
		t.Fatalf("names = %+v, want only public.edge-eu", names.Names)
	}

	// 3. Stream binary + .sig for pinned version; survive a newer public-ingress release.
	e.Store.ReleasePublicIngress("2026.1230.160000", true)
	for _, file := range []string{"linux-amd64", "linux-arm64", "linux-amd64.sig", "linux-arm64.sig"} {
		status, hdr, body := e.Call(t, "", http.MethodGet, "/join/public-ingress/2026.1230.150000/"+file, nil)
		if status != http.StatusOK {
			t.Fatalf("GET /join/public-ingress/2026.1230.150000/%s: %d %s", file, status, body)
		}
		if hdr.Get("Cache-Control") != "no-store" || hdr.Get("Referrer-Policy") != "no-referrer" {
			t.Errorf("headers for %s: Cache-Control=%q Referrer-Policy=%q", file, hdr.Get("Cache-Control"), hdr.Get("Referrer-Policy"))
		}
	}
	// Unreferenced version (even if released) returns 404.
	if status, _, _ := e.Call(t, "", http.MethodGet, "/join/public-ingress/2026.1230.160000/linux-amd64", nil); status != http.StatusNotFound {
		t.Fatalf("unreferenced version: %d, want 404", status)
	}
	// Unknown file returns 404.
	if status, _, _ := e.Call(t, "", http.MethodGet, "/join/public-ingress/2026.1230.150000/darwin-arm64", nil); status != http.StatusNotFound {
		t.Fatalf("unknown file: %d, want 404", status)
	}

	// 4. Pin with wrong HMAC -> 403 hmac-mismatch.
	certDER := selfSignedCertDER(t)
	certB64 := base64.StdEncoding.EncodeToString(certDER)
	e.Refused(t, http.StatusForbidden, "hmac-mismatch", "admin", http.MethodPut, "/nodes/api/public-endpoints/edge-eu/pin", map[string]any{
		"certDer": certB64,
		"hmac":    strings.Repeat("0", 64),
	})

	// 5. Pin with valid HMAC -> 200 OK, certFingerprint derived, enrollment cleared, download key revoked, downloads 404.
	validMAC := enrollHMAC(inv.EnrollToken, certDER)
	status, _, raw = e.Call(t, "admin", http.MethodPut, "/nodes/api/public-endpoints/edge-eu/pin", map[string]any{
		"certDer": certB64,
		"hmac":    validMAC,
	})
	if status != http.StatusOK {
		t.Fatalf("pin: %d %s", status, raw)
	}
	var pinned apigen.Node
	if err := json.Unmarshal(raw, &pinned); err != nil {
		t.Fatal(err)
	}
	wantFP := sha256.Sum256(certDER)
	if pinned.PublicEndpoint == nil || pinned.PublicEndpoint.CertFingerprint == nil || *pinned.PublicEndpoint.CertFingerprint != hex.EncodeToString(wantFP[:]) {
		t.Fatalf("unexpected pinned status: %+v", pinned.PublicEndpoint)
	}
	if pinned.PublicEndpoint.PinnedAt == nil || pinned.PublicEndpoint.EnrollExpiresAt != nil || pinned.PublicEndpoint.PinnedVersion != nil {
		t.Fatalf("enrollment state should be cleared after pin: %+v", pinned.PublicEndpoint)
	}
	if len(e.Ended.Take()) == 0 {
		t.Error("expected download key to be revoked on pin")
	}
	// After pinning, binary download returns 404.
	if status, _, _ := e.Call(t, "", http.MethodGet, "/join/public-ingress/2026.1230.150000/linux-amd64", nil); status != http.StatusNotFound {
		t.Fatalf("download after pin: %d, want 404", status)
	}
	// Second pin attempt -> 409 enrollment-not-open.
	e.Refused(t, http.StatusConflict, "enrollment-not-open", "admin", http.MethodPut, "/nodes/api/public-endpoints/edge-eu/pin", map[string]any{
		"certDer": certB64,
		"hmac":    validMAC,
	})

	// 6. PUT /nodes/api/nodes/{node}/public-addresses for public-endpoint.
	status, _, raw = e.Call(t, "admin", http.MethodPut, "/nodes/api/nodes/edge-eu/public-addresses", map[string]any{
		"addresses": []map[string]any{{"address": "203.0.113.20"}},
	})
	if status != http.StatusOK {
		t.Fatalf("put public-addresses: %d %s", status, raw)
	}
	// Rejects non-null port, empty list, IPv6.
	e.Refused(t, http.StatusBadRequest, "invalid-request", "admin", http.MethodPut, "/nodes/api/nodes/edge-eu/public-addresses", map[string]any{
		"addresses": []map[string]any{{"address": "203.0.113.20", "port": 8443}},
	})
	e.Refused(t, http.StatusBadRequest, "invalid-request", "admin", http.MethodPut, "/nodes/api/nodes/edge-eu/public-addresses", map[string]any{
		"addresses": []map[string]any{},
	})

	// 7. DELETE /nodes/api/nodes/{node}/entry without leaveBehind=true succeeds.
	status, _, raw = e.Call(t, "admin", http.MethodDelete, "/nodes/api/nodes/edge-eu/entry", nil)
	if status != http.StatusOK {
		t.Fatalf("delete public-endpoint: %d %s", status, raw)
	}
}

func TestPublicEndpointOutsideFalseAndFailClosed(t *testing.T) {
	e := testkit.Start(t)

	// Fail closed when no signed release exists (only unsigned binaries).
	e.Store.ReleasePublicIngress("2026.1230.140000", false)
	e.Refused(t, http.StatusServiceUnavailable, "unavailable", "admin", http.MethodPost, "/nodes/api/public-endpoints", map[string]any{
		"name":      "edge-dr",
		"addresses": []string{"203.0.113.30"},
		"outside":   false,
	})

	// Publish a signed release, but break SigningKeys -> 503.
	e.Store.ReleasePublicIngress("2026.1230.150000", true)
	e.SigningKeys.Err = errors.New("release down")
	e.Refused(t, http.StatusServiceUnavailable, "unavailable", "admin", http.MethodPost, "/nodes/api/public-endpoints", map[string]any{
		"name":      "edge-dr",
		"addresses": []string{"203.0.113.30"},
		"outside":   false,
	})
	e.SigningKeys.Err = nil

	// Valid outside=false -> returns sshFallback with --mgmt-ca, --ca-sha256, --signing-key-file, --sig, --version.
	status, _, raw := e.Call(t, "admin", http.MethodPost, "/nodes/api/public-endpoints", map[string]any{
		"name":      "edge-dr",
		"addresses": []string{"203.0.113.30"},
		"outside":   false,
	})
	if status != http.StatusCreated {
		t.Fatalf("create outside=false: %d %s", status, raw)
	}
	var inv apigen.PublicEndpointInvitation
	if err := json.Unmarshal(raw, &inv); err != nil {
		t.Fatal(err)
	}
	if inv.Line != "" || inv.SshFallback == "" {
		t.Fatalf("want sshFallback only: line=%q ssh=%q", inv.Line, inv.SshFallback)
	}
	for _, want := range []string{"--mgmt-ca", "--ca-sha256", "--signing-key-file", "--sig", "--version", "BEGIN CERTIFICATE", e.SigningKeys.Keys[0]} {
		if !strings.Contains(inv.SshFallback, want) {
			t.Errorf("sshFallback missing %q", want)
		}
	}
}

func TestPublicEndpointStrictExclusionsAndWriteRefusals(t *testing.T) {
	e := testkit.Start(t)
	e.Store.ReleasePublicIngress("2026.1230.150000", true)

	// Create one ordinary node and one public-endpoint.
	status, _, raw := e.Call(t, "admin", http.MethodPost, "/nodes/api/nodes", map[string]any{"name": "box"})
	if status != http.StatusCreated {
		t.Fatalf("create node: %d %s", status, raw)
	}
	status, _, raw = e.Call(t, "admin", http.MethodPost, "/nodes/api/public-endpoints", map[string]any{
		"name":      "edge-1",
		"addresses": []string{"203.0.113.40"},
		"outside":   false,
	})
	if status != http.StatusCreated {
		t.Fatalf("create public-endpoint: %d %s", status, raw)
	}

	// Pinning an ordinary node -> 409 not-a-public-endpoint.
	certB64 := base64.StdEncoding.EncodeToString(selfSignedCertDER(t))
	e.Refused(t, http.StatusConflict, "not-a-public-endpoint", "admin", http.MethodPut, "/nodes/api/public-endpoints/box/pin", map[string]any{
		"certDer": certB64,
		"hmac":    strings.Repeat("a", 64),
	})

	// Ordinary-node write routes must refuse public-endpoint with 409 public-endpoint-unsupported.
	cases := []struct {
		caller, method, path string
		body                 any
	}{
		{"admin", http.MethodPost, "/nodes/api/join-tokens", map[string]any{"target": "edge-1"}},
		{"admin", http.MethodDelete, "/nodes/api/nodes/edge-1/join-token", nil},
		{"admin", http.MethodDelete, "/nodes/api/nodes/edge-1", nil},
		{"admin", http.MethodPut, "/nodes/api/nodes/edge-1/allowed-ports", map[string]any{"ports": []any{}}},
		{"admin", http.MethodPut, "/nodes/api/nodes/edge-1/memory-limit", map[string]any{"memoryLimitMb": 256}},
		{"admin", http.MethodPut, "/nodes/api/nodes/edge-1/usable-memory", map[string]any{"usableMemoryMb": 1024}},
		{"admin", http.MethodDelete, "/nodes/api/nodes/edge-1/usable-memory", nil},
		{"admin", http.MethodPut, "/nodes/api/nodes/edge-1/proxy", map[string]any{"state": "on"}},
		{"admin", http.MethodPut, "/nodes/api/nodes/edge-1/swarm-subnet", map[string]any{"subnet": "10.200.0.0/16", "networkSize": 24}},
		{"admin", http.MethodPost, "/nodes/api/nodes/edge-1/swarm", map[string]any{"subnet": "10.200.0.0/16", "networkSize": 24}},
		{"admin", http.MethodPut, "/nodes/api/nodes/edge-1/share", map[string]any{"network": "shared", "subnet": "192.168.10.0/24", "ports": []int{443}}},
		{"admin", http.MethodDelete, "/nodes/api/nodes/edge-1/share", nil},
		{"admin", http.MethodPut, "/nodes/api/nodes/edge-1/share/upload-limit", map[string]any{"megabitsPerSecond": 10}},
		{"admin", http.MethodPut, "/nodes/api/nodes/edge-1/shares/box", map[string]any{"state": "off"}},
		{"admin", http.MethodPut, "/nodes/api/device-entrance", map[string]any{"node": "edge-1"}},
		{"admin", http.MethodPut, "/nodes/api/direct-connections/edge-1/box", map[string]any{"address": "192.168.1.5"}},
		{"admin", http.MethodDelete, "/nodes/api/direct-connections/edge-1/box", nil},
		{"admin", http.MethodPut, "/nodes/api/nodes/edge-1/mirror", map[string]any{"manager": "agent"}},
		{"admin", http.MethodPost, "/nodes/api/nodes/edge-1/mirror/resets", map[string]any{"part": "images"}},
		{"admin", http.MethodDelete, "/nodes/api/nodes/edge-1/mirror/resets/images", nil},
		{"admin", http.MethodPost, "/nodes/api/nodes/edge-1/cleanup/runs", nil},
		{"admin", http.MethodPut, "/nodes/api/nodes/edge-1/allotments/svc", map[string]any{"percent": 50}},
		{"admin", http.MethodDelete, "/nodes/api/nodes/edge-1/allotments/svc", nil},
		{"admin", http.MethodPut, "/nodes/api/nodes/edge-1/allotments", map[string]any{"state": "on"}},
		{"admin", http.MethodPut, "/nodes/api/nodes/edge-1/maintenance", map[string]any{"reason": "test"}},
		{"admin", http.MethodDelete, "/nodes/api/nodes/edge-1/maintenance", nil},
		{"admin", http.MethodPost, "/nodes/api/nodes/edge-1/maintenance/schedules", map[string]any{"days": []string{"monday"}, "start": "03:00", "end": "04:00", "zone": "UTC", "reason": "test"}},
		{"admin", http.MethodDelete, "/nodes/api/nodes/edge-1/maintenance/schedules/00000000-0000-0000-0000-000000000001", nil},
		{"admin", http.MethodDelete, "/nodes/api/nodes/edge-1/maintenance/schedules/00000000-0000-0000-0000-000000000001/occurrence", nil},
	}
	for _, tc := range cases {
		e.Refused(t, http.StatusConflict, "public-endpoint-unsupported", tc.caller, tc.method, tc.path, tc.body)
	}

	// Subsystems exclude public-endpoint: resources, cleanups, mirrors.
	for _, path := range []string{"/nodes/api/resources", "/nodes/api/mirrors"} {
		status, _, raw := e.Call(t, "admin", http.MethodGet, path, nil)
		if status != http.StatusOK {
			t.Fatalf("GET %s: %d %s", path, status, raw)
		}
		if strings.Contains(string(raw), "edge-1") {
			t.Errorf("GET %s should exclude public-endpoint edge-1: %s", path, raw)
		}
	}
	status, _, raw = e.Call(t, "admin", http.MethodGet, "/nodes/api/cleanups", nil)
	if status != http.StatusOK || strings.Contains(string(raw), "edge-1") {
		t.Errorf("GET /nodes/api/cleanups should exclude public-endpoint edge-1: %d %s", status, raw)
	}

	// Sync must never bind a qits-system target with the same name to a public-endpoint.
	e.System.Set(system.Target{ID: "11111111-1111-1111-1111-111111111111", Name: "edge-1"})
	if err := e.Nodes.Sync(t.Context()); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	got, err := e.Nodes.Get(t.Context(), "11111111-1111-1111-1111-111111111111")
	if err != nil {
		t.Fatalf("target node not created separately: %v", err)
	}
	if got.Kind != apigen.NodeKindNode {
		t.Fatalf("synced target bound to public-endpoint instead of ordinary node: %+v", got)
	}
}

func TestPublicEndpointDatabaseCheckConstraints(t *testing.T) {
	e := testkit.Start(t)
	e.Store.ReleasePublicIngress("2026.1230.150000", true)

	status, _, raw := e.Call(t, "admin", http.MethodPost, "/nodes/api/public-endpoints", map[string]any{
		"name":      "edge-db",
		"addresses": []string{"203.0.113.50"},
		"outside":   false,
	})
	if status != http.StatusCreated {
		t.Fatalf("create: %d %s", status, raw)
	}
	var inv apigen.PublicEndpointInvitation
	if err := json.Unmarshal(raw, &inv); err != nil {
		t.Fatal(err)
	}

	// Every forbidden column on a public-endpoint row must be rejected by DB CHECK constraint.
	badUpdates := []string{
		`UPDATE node SET proxy = true WHERE id = $1`,
		`UPDATE node SET wsl2_nat = true WHERE id = $1`,
		`UPDATE node SET allotments_apply = true WHERE id = $1`,
		`UPDATE node SET usable_memory_mb = 1024 WHERE id = $1`,
		`UPDATE node SET swarm_subnet = '10.200.0.0/16' WHERE id = $1`,
		`UPDATE node SET address = '100.97.0.5', public_key = 'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa=', signing_key = 'bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb=', joined_at = now() WHERE id = $1`,
	}
	for _, q := range badUpdates {
		if _, err := e.Pool.Exec(t.Context(), q, inv.Node.ID); err == nil {
			t.Errorf("expected DB CHECK failure for: %s", q)
		}
	}
}
