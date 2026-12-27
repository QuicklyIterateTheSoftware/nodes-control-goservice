package relays

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"strings"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/statefile"
)

// The program of the relay is a part of the agent, so that both are always of the same release, and no registry is asked: that one is a service behind
// this very relay.
//
//go:embed program
var embedded embed.FS

const (
	programName = "nodes-relay"
	maxProgram  = 64 << 20
)

var errNoProgram = errors.New("this build of the agent has no relay in it")

func embeddedProgram() ([]byte, error) {
	f, err := embedded.Open("program/" + programName + ".gz")
	if errors.Is(err, fs.ErrNotExist) {
		return nil, errNoProgram
	}
	if err != nil {
		return nil, err
	}
	in, err := gzip.NewReader(f)
	if err != nil {
		return nil, err
	}
	return io.ReadAll(io.LimitReader(in, maxProgram))
}

func hash(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// kept is the file of a program that has worked here, by its hash. It is kept beside the images, which anybody may clean up.
func (l *Loop) kept(program string) string { return filepath.Join(l.dir, "programs", program) }

// program gives one by its hash: that of this agent, or one that has worked.
func (l *Loop) program(want string) ([]byte, error) {
	raw, err := l.o.Program()
	if err == nil && hash(raw) == want {
		return raw, nil
	}
	if raw, err = statefile.Read(l.kept(want), maxProgram); err != nil {
		return nil, err
	}
	if hash(raw) != want {
		return nil, fmt.Errorf("%s is damaged", l.kept(want))
	}
	return raw, nil
}

// image is a tar with nothing but the program.
func image(program []byte) ([]byte, error) {
	var out bytes.Buffer
	w := tar.NewWriter(&out)
	err := w.WriteHeader(&tar.Header{Name: programName, Mode: 0o555, Size: int64(len(program)), Typeflag: tar.TypeReg})
	if err == nil {
		_, err = w.Write(program)
	}
	return out.Bytes(), errors.Join(err, w.Close())
}

func short(hash string) string { return strings.TrimPrefix(hash, "sha256:")[:12] }
