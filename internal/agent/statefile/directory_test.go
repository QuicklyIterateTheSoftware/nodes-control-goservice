package statefile

import (
	"os"
	"path/filepath"
	"testing"
)

// For root the directory itself must be one, too.
func TestTheDirectoryIsNoLink(t *testing.T) {
	top := t.TempDir()
	_ = os.Mkdir(filepath.Join(top, "real"), 0o700)
	_ = os.Symlink("real", filepath.Join(top, "link"))
	if _, err := open(filepath.Join(top, "link"), true); err == nil {
		t.Error("root follows a link")
	}
	for _, c := range []struct {
		dir    string
		strict bool
	}{{"real", true}, {"link", false}} {
		d, err := open(filepath.Join(top, c.dir), c.strict)
		if err != nil {
			t.Error(err)
			continue
		}
		_ = d.Close()
	}
}
