package backupstore

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"strings"
)

// The backup store binary is embedded in the agent so both are always of the same release
// and no external registry pull is needed to run the :443 restic store.
//
//go:embed program
var embedded embed.FS

const (
	programName = "nodes-backup-store"
	maxProgram  = 64 << 20
)

var errNoProgram = errors.New("this build of the agent has no backup store binary in it")

func embeddedProgram() ([]byte, error) {
	f, err := embedded.Open("program/" + programName + ".gz")
	if errors.Is(err, fs.ErrNotExist) {
		return nil, errNoProgram
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	in, err := gzip.NewReader(f)
	if err != nil {
		return nil, err
	}
	defer in.Close()
	return io.ReadAll(io.LimitReader(in, maxProgram))
}

func hash(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func image(program []byte) ([]byte, error) {
	var out bytes.Buffer
	w := tar.NewWriter(&out)
	err := w.WriteHeader(&tar.Header{Name: programName, Mode: 0o555, Size: int64(len(program)), Typeflag: tar.TypeReg})
	if err == nil {
		_, err = w.Write(program)
	}
	return out.Bytes(), errors.Join(err, w.Close())
}

func short(h string) string {
	s := strings.TrimPrefix(h, "sha256:")
	if len(s) > 12 {
		return s[:12]
	}
	return s
}
