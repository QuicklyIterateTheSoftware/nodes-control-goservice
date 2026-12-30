package contracts_test

import (
	"bytes"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

const publicIngressContractVersion = "2026.1230.150000"

func contractPublicEndpointCertDER(t *testing.T) []byte {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(bytes.NewReader(bytes.Repeat([]byte{0x55}, ed25519.SeedSize)))
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(99),
		Subject:      pkix.Name{CommonName: "contract-mgmt-host"},
		NotBefore:    time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC),
		NotAfter:     time.Date(2035, 1, 1, 0, 0, 0, 0, time.UTC),
	}
	der, err := x509.CreateCertificate(bytes.NewReader(bytes.Repeat([]byte{0x66}, 64)), tmpl, tmpl, pub, priv)
	if err != nil {
		t.Fatal(err)
	}
	return der
}

func contractEnrollHMAC(enrollToken string, certDER []byte) string {
	key := sha256.Sum256([]byte(enrollToken))
	mac := hmac.New(sha256.New, key[:])
	mac.Write(certDER)
	return hex.EncodeToString(mac.Sum(nil))
}

func publicEndpointStates(t *testing.T, e *platform, network func()) map[string]func() map[string]any {
	certDER := contractPublicEndpointCertDER(t)
	certB64 := base64.StdEncoding.EncodeToString(certDER)

	createPE := func(name, addr string) apigen.PublicEndpointInvitation {
		e.Store.ReleasePublicIngress(publicIngressContractVersion, true)
		var inv apigen.PublicEndpointInvitation
		e.Must(t, testkit.Admin, "POST", "/nodes/api/public-endpoints", map[string]any{
			"name":      name,
			"addresses": []string{addr},
			"outside":   true,
		}, &inv)
		return inv
	}

	return map[string]func() map[string]any{
		"a signed public-ingress release, asked by an admin": func() map[string]any {
			network()
			e.Store.ReleasePublicIngress(publicIngressContractVersion, true)
			return map[string]any{"authorization": admin, "certDer": certB64}
		},
		"a signed public-ingress release, asked without sign-in": func() map[string]any {
			network()
			e.Store.ReleasePublicIngress(publicIngressContractVersion, true)
			return map[string]any{}
		},
		"a signed public-ingress release, asked without role": func() map[string]any {
			network()
			e.Store.ReleasePublicIngress(publicIngressContractVersion, true)
			return map[string]any{"authorization": nobody}
		},
		"a signed public-ingress release without a public address, asked by an admin": func() map[string]any {
			network()
			e.Store.ReleasePublicIngress(publicIngressContractVersion, true)
			e.now.Store(e.closed)
			return map[string]any{"authorization": admin, "certDer": certB64}
		},
		"no signed public-ingress release, asked by an admin": func() map[string]any {
			network()
			return map[string]any{"authorization": admin}
		},
		"the gateway limit is reached for public endpoints, asked by an admin": func() map[string]any {
			network()
			e.Store.ReleasePublicIngress(publicIngressContractVersion, true)
			for i := 1; i <= 45; i++ {
				e.Must(t, testkit.Admin, "POST", "/nodes/api/public-endpoints", map[string]any{
					"name":      fmt.Sprintf("gw-%02d", i),
					"addresses": []string{fmt.Sprintf("198.51.100.%d", i)},
					"outside":   false,
				}, nil)
			}
			return map[string]any{"authorization": admin}
		},
		"an unpinned public-endpoint, asked by an admin": func() map[string]any {
			network()
			inv := createPE("edge-eu", "203.0.113.10")
			return map[string]any{
				"authorization": admin,
				"node":          "edge-eu",
				"certDer":       certB64,
				"hmac":          contractEnrollHMAC(inv.EnrollToken, certDER),
				"version":       publicIngressContractVersion,
			}
		},
		"an unpinned public-endpoint, asked with a wrong hmac": func() map[string]any {
			network()
			createPE("edge-eu", "203.0.113.10")
			return map[string]any{
				"authorization": admin,
				"node":          "edge-eu",
				"certDer":       certB64,
				"hmac":          "0000000000000000000000000000000000000000000000000000000000000000",
			}
		},
		"an unpinned public-endpoint, asked without sign-in": func() map[string]any {
			network()
			createPE("edge-eu", "203.0.113.10")
			return map[string]any{"node": "edge-eu", "certDer": certB64, "hmac": "0000000000000000000000000000000000000000000000000000000000000000"}
		},
		"an unpinned public-endpoint, asked without role": func() map[string]any {
			network()
			createPE("edge-eu", "203.0.113.10")
			return map[string]any{"authorization": nobody, "node": "edge-eu", "certDer": certB64, "hmac": "0000000000000000000000000000000000000000000000000000000000000000"}
		},
		"a pinned public-endpoint, asked by an admin": func() map[string]any {
			network()
			inv := createPE("edge-eu", "203.0.113.10")
			raw, _ := json.Marshal(map[string]any{"certDer": certB64, "hmac": contractEnrollHMAC(inv.EnrollToken, certDER)})
			e.Must(t, testkit.Admin, "PUT", "/nodes/api/public-endpoints/edge-eu/pin", json.RawMessage(raw), nil)
			return map[string]any{
				"authorization": admin,
				"node":          "edge-eu",
				"certDer":       certB64,
				"hmac":          contractEnrollHMAC(inv.EnrollToken, certDER),
			}
		},
		"an unpinned public-endpoint while downloads are rate limited": func() map[string]any {
			network()
			createPE("edge-eu", "203.0.113.10")
			e.now.Store(e.busy)
			return map[string]any{"version": publicIngressContractVersion}
		},
		"an unpinned public-endpoint while the store is unavailable": func() map[string]any {
			network()
			createPE("edge-eu", "203.0.113.10")
			e.Store.OpenErr = errors.New("store down")
			return map[string]any{"version": publicIngressContractVersion}
		},
	}
}
