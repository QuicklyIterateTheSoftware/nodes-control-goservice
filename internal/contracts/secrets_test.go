package contracts_test

import (
	"encoding/base64"
	"encoding/hex"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

// No recording has the private key that signs the download keys, in no spelling. The golden masters and the pacts go
// to other repositories.
func TestNoRecordingHasTheIssuerKey(t *testing.T) {
	key := testkit.IssuerKey()
	var texts []string
	for _, raw := range [][]byte{key.Seed(), key} {
		for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.URLEncoding, base64.RawStdEncoding, base64.RawURLEncoding} {
			texts = append(texts, enc.EncodeToString(raw))
		}
		texts = append(texts, hex.EncodeToString(raw), strings.ToUpper(hex.EncodeToString(raw)))
	}
	files := 0
	for _, dir := range []string{"../../golden-masters", "../../pacts"} {
		err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			files++
			for _, text := range texts {
				if strings.Contains(string(raw), text) {
					t.Errorf("%s has the issuer's private key", path)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if files < 10 {
		t.Errorf("only %d files were read", files)
	}
}

// The secrets of a requested container or service are in no answer, and in no pact. The index has them, as the requests of the
// recordings need some value.
func TestNoRecordingHasTheSecretsOfAContainer(t *testing.T) {
	const index = "../../golden-masters/index.json"
	secrets := []string{secretValue, secretPassword, secretContent}
	raw, err := os.ReadFile(index)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range secrets {
		if !strings.Contains(string(raw), secret) {
			t.Errorf("no request has %s: this test looks for the wrong text", secret)
		}
	}
	for _, dir := range []string{"../../golden-masters", "../../pacts"} {
		err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || path == index {
				return err
			}
			raw, err := os.ReadFile(path)
			for _, secret := range secrets {
				if strings.Contains(string(raw), secret) {
					t.Errorf("%s has %s", path, secret)
				}
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}
