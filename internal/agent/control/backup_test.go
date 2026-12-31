package control

import (
	"encoding/base64"
	"encoding/json"
	"testing"
)

func TestParseBackupStore(t *testing.T) {
	validKey := base64.StdEncoding.EncodeToString(make([]byte, 32))
	validBox := base64.StdEncoding.EncodeToString([]byte("sealed-box"))

	raw, err := json.Marshal(map[string]any{
		"bindAddress":     "100.97.0.2",
		"path":            "/srv/qits/orchestrator/backup",
		"certificatePem":  "CERT",
		"trustAnchorsPem": "CA",
		"sealed":          validBox,
		"sealedFor":       validKey,
	})
	if err != nil {
		t.Fatal(err)
	}
	got := parseBackupStore(raw)
	if got == nil || got.BindAddress != "100.97.0.2" || got.Path != "/srv/qits/orchestrator/backup" {
		t.Fatalf("unexpected parseBackupStore = %+v", got)
	}

	for name, bad := range map[string]map[string]any{
		"ipv6":       {"bindAddress": "::1", "path": "/srv/qits/orchestrator/backup"},
		"bad path":   {"bindAddress": "100.97.0.2", "path": "/etc/passwd"},
		"traversal":  {"bindAddress": "100.97.0.2", "path": "/srv/qits/../etc"},
		"two segs":   {"bindAddress": "100.97.0.2", "path": "/srv/qits/backup"},
		"bad sealed": {"bindAddress": "100.97.0.2", "path": "/srv/qits/orchestrator/backup", "sealed": validBox},
	} {
		b, _ := json.Marshal(bad)
		if parseBackupStore(b) != nil {
			t.Errorf("case %s should have been rejected", name)
		}
	}
}
