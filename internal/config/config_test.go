package config

import (
	"strings"
	"testing"
	"time"
)

func required(t *testing.T) {
	t.Setenv("QITS_DOMAIN", "example.test")
	t.Setenv("QITS_ENVIRONMENT", "dev")
}

func TestDefaults(t *testing.T) {
	required(t)
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	want := Config{
		Domain: "example.test", Environment: "dev", Addr: ":8080", TLSAddr: ":443", TLS: true, Gate: true, CORS: true,
		SystemURL: "https://system.qits.example.test/system", StoreURL: "https://registry.qits.example.test/artifacts",
		SyncEvery: 3 * time.Minute, OrphanVolumesFor: 7 * 24 * time.Hour,
	}
	if c != want {
		t.Fatalf("got %+v", c)
	}
}

func TestSettings(t *testing.T) {
	required(t)
	t.Setenv("QITS_NODES_SYNC_EVERY", "1m")
	t.Setenv("QITS_NODES_ORPHAN_VOLUMES_FOR", "24h")
	t.Setenv("QITS_INGRESS_AUTH_ENABLED", "false")
	t.Setenv("QITS_NODES_SYSTEM_URL", "http://system:8080/system/")
	c, err := Load()
	if err != nil || c.SyncEvery != time.Minute || c.OrphanVolumesFor != 24*time.Hour || c.Gate || c.SystemURL != "http://system:8080/system" {
		t.Fatalf("got %+v, %v", c, err)
	}
}

func TestRefusals(t *testing.T) {
	for key, value := range map[string]string{
		"QITS_DOMAIN":                   "",
		"QITS_ENVIRONMENT":              "",
		"QITS_INGRESS_TLS_ENABLED":      "perhaps",
		"QITS_NODES_SYNC_EVERY":         "0s",
		"QITS_NODES_ORPHAN_VOLUMES_FOR": "7d",
	} {
		t.Run(key, func(t *testing.T) {
			required(t)
			t.Setenv(key, value)
			if _, err := Load(); err == nil || !strings.Contains(err.Error(), key) {
				t.Fatalf("got %v", err)
			}
		})
	}
}
