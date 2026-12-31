package control

import (
	"encoding/json"
	"net/netip"
	"path"
	"strings"
)

// Backup store states reported by the agent.
const (
	BackupStorePending = "pending"
	BackupStoreRunning = "running"
	BackupStoreStopped = "stopped"
	BackupStoreError   = "error"
)

// WantedBackupStore is the managed :443 mTLS backup store configuration delivered to the backup host.
type WantedBackupStore struct {
	BindAddress     string  `json:"bindAddress"`
	Path            string  `json:"path"`
	CertificatePEM  *string `json:"certificatePem"`
	TrustAnchorsPEM string  `json:"trustAnchorsPem"`
	Sealed          *string `json:"sealed"`
	SealedFor       *string `json:"sealedFor"`
}

// ReportedBackupStore is the live state of the managed backup store container on the backup host.
type ReportedBackupStore struct {
	State   string  `json:"state"`
	Problem *string `json:"problem,omitempty"`
}

// parseBackupStore parses and validates WantedBackupStore, returning nil if absent or invalid.
func parseBackupStore(raw json.RawMessage) *WantedBackupStore {
	var b *WantedBackupStore
	if len(raw) == 0 || json.Unmarshal(raw, &b) != nil || b == nil {
		return nil
	}
	addr, err := netip.ParseAddr(b.BindAddress)
	if err != nil || !addr.Is4() || addr.Zone() != "" || addr.Is4In6() {
		return nil
	}
	if !absolute(b.Path) || path.Clean(b.Path) != b.Path || !strings.HasPrefix(b.Path, "/srv/") {
		return nil
	}
	parts := strings.Split(strings.TrimPrefix(b.Path, "/srv/"), "/")
	if len(parts) != 3 {
		return nil
	}
	if checkSealed(nil, b.Sealed, b.SealedFor) != nil {
		return nil
	}
	return b
}
