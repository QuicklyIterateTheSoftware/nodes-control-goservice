package config

import (
	"regexp"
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
	t.Setenv("QITS_TRUST_ANCHORS", "")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	want := Config{
		Domain: "example.test", Environment: "dev", Addr: ":8080", TLSAddr: ":443", TLS: true, Gate: true, CORS: true,
		SystemURL: "https://system.qits.example.test/system", IdpURL: "https://idp.qits.example.test/idp", StoreURL: "https://registry.qits.example.test/artifacts", ReleaseURL: "https://release.qits.example.test/release", CertificatesURL: "https://certificates.qits.example.test/certificates",
		SyncEvery: 3 * time.Minute, OrphanVolumesFor: 7 * 24 * time.Hour, RemoveUnused: true, OwnUpdates: true, UnusedImagesFor: 24 * time.Hour,
		CoreServices: "dev-qits-gateway,dev-qits-idp-goservice,dev-qits-dns,dev-qits-oci-postgresql-private,dev-qits-deployments-goservice,dev-nodes-control",
		GlancesImage: GlancesImage("example.test"),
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

func TestTheCleanup(t *testing.T) {
	required(t)
	t.Setenv("QITS_NODES_CLEANUP", "remove")
	t.Setenv("QITS_NODES_UNUSED_IMAGES_FOR", "1m")
	c, err := Load()
	if err != nil || !c.RemoveUnused || c.UnusedImagesFor != time.Minute {
		t.Fatalf("got %+v, %v", c, err)
	}
	t.Setenv("QITS_NODES_CLEANUP", "report")
	if c, err = Load(); err != nil || c.RemoveUnused {
		t.Fatalf("got %+v, %v", c, err)
	}
	for _, wrong := range []string{"on", "true", "Remove", "remove,report"} {
		t.Setenv("QITS_NODES_CLEANUP", wrong)
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "QITS_NODES_CLEANUP") {
			t.Errorf("%s: %v", wrong, err)
		}
	}
	t.Setenv("QITS_NODES_CLEANUP", "")
	for _, wrong := range []string{"59s", "0", "-24h", "1m0.5s", "1d"} {
		t.Setenv("QITS_NODES_UNUSED_IMAGES_FOR", wrong)
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "QITS_NODES_UNUSED_IMAGES_FOR") {
			t.Errorf("%s: %v", wrong, err)
		}
	}
}

func TestTheCoreServices(t *testing.T) {
	required(t)
	t.Setenv("QITS_NODES_CORE_SERVICES", "dev-one,dev-two")
	c, err := Load()
	if err != nil || c.CoreServices != "dev-one,dev-two" || c.Deployer() != "dev-qits-deployments-goservice" || c.Orchestrator() != "dev-qits-orchestrator-goservice" {
		t.Fatalf("got %+v, %v", c, err)
	}
	for _, wrong := range []string{"dev-one, dev-two", "dev-one,", "*"} {
		t.Setenv("QITS_NODES_CORE_SERVICES", wrong)
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "QITS_NODES_CORE_SERVICES") {
			t.Errorf("%s: %v", wrong, err)
		}
	}
}

func TestWhoUpdatesTheAgents(t *testing.T) {
	required(t)
	for value, own := range map[string]bool{"": true, "runner": false, "agent": true} {
		t.Setenv("QITS_NODES_AGENT_UPDATES", value)
		if c, err := Load(); err != nil || c.OwnUpdates != own {
			t.Errorf("%q: %+v, %v", value, c, err)
		}
	}
	t.Setenv("QITS_NODES_AGENT_UPDATES", "both")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "QITS_NODES_AGENT_UPDATES") {
		t.Error(err)
	}
}

func TestTheMirrorIsPinned(t *testing.T) {
	if v := MirrorVersion(); !regexp.MustCompile(`^\d{4}\.\d+\.\d+$`).MatchString(v) {
		t.Errorf("Dockerfile.pins has the version %q", v)
	}
	if img := GlancesImage("example.test"); !strings.HasPrefix(img, "registry.qits.example.test/hub/nicolargo/glances:") {
		t.Errorf("Dockerfile.pins has the glances image %q", img)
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
