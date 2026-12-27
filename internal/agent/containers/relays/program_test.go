package relays

import (
	"archive/tar"
	"bytes"
	"errors"
	"io"
	"testing"
)

// The program that the release puts in is a whole one. In a build without it, the agent says so.
func TestTheEmbeddedProgram(t *testing.T) {
	raw, err := embeddedProgram()
	if errors.Is(err, errNoProgram) {
		t.Skip("no nodes-relay.gz in this tree: docker/Dockerfile makes it")
	}
	if err != nil || !bytes.HasPrefix(raw, []byte("\x7fELF")) {
		t.Errorf("%d bytes, %v", len(raw), err)
	}
}

func TestTheImage(t *testing.T) {
	raw, err := image([]byte("program"))
	if err != nil {
		t.Fatal(err)
	}
	in := tar.NewReader(bytes.NewReader(raw))
	h, err := in.Next()
	if err != nil || h.Name != "nodes-relay" || h.Mode != 0o555 || h.Uid != 0 {
		t.Fatalf("%+v, %v", h, err)
	}
	if content, err := io.ReadAll(in); err != nil || string(content) != "program" {
		t.Errorf("%q, %v", content, err)
	}
	if _, err := in.Next(); err != io.EOF {
		t.Error("something else is in it")
	}
}
