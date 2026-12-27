package engine_test

import (
	"archive/tar"
	"bytes"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine/enginetest"
)

func listed(t *testing.T, c *engine.Client) map[string]engine.ListedImage {
	t.Helper()
	all, err := c.Images(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]engine.ListedImage{}
	for _, i := range all {
		out[i.ID] = i
	}
	return out
}

func TestImages(t *testing.T) {
	d, c := setup(t)
	built := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	digest := d.Load("web:1", enginetest.Image{Content: "x", Layers: []int64{1000, 200}, Created: built})
	d.Load("web:2", enginetest.Image{Content: "x", Layers: []int64{1000, 200, 30}})
	d.Tag("web:1", "registry.example:5000/web:1")
	all := listed(t, c)
	one := all[d.ImageID("web:1")]
	if len(all) != 3 || !slices.Equal(one.RepoTags, []string{"registry.example:5000/web:1", "web:1"}) || !slices.Equal(one.RepoDigests, []string{"web@" + digest}) || !one.Created.Equal(built) || one.Size != 1200 || one.SharedSize != 1200 {
		t.Errorf("%+v", all)
	}
	if two := all[d.ImageID("web:2")]; two.Size != 1230 || two.SharedSize != 1200 {
		t.Errorf("%+v", two)
	}
	if app := all[d.ImageID("app:1")]; app.SharedSize != 0 {
		t.Errorf("%+v", app)
	}
	d.Untag("web:2")
	if two := listed(t, c); len(two) != 3 {
		t.Errorf("%+v", two)
	}
}

func TestRemoveImage(t *testing.T) {
	d, c := setup(t)
	ctx := t.Context()
	d.Load("web:1", enginetest.Image{})
	id := d.ImageID("web:1")
	d.Tag("web:1", "web:2")
	d.Tag("web:1", "other:1")
	check(t, "by its ID with several names", c.RemoveImage(ctx, id), engine.IsConflict)
	box := create(t, c, engine.Spec{Name: "box", Image: "web:1"})
	if err := c.RemoveImage(ctx, "web:1"); err != nil {
		t.Errorf("one of several names: %v", err)
	}
	if one := listed(t, c)[id]; !slices.Equal(one.RepoTags, []string{"other:1", "web:2"}) || len(one.RepoDigests) != 1 {
		t.Errorf("%+v", one)
	}
	if err := c.RemoveImage(ctx, "web:2"); err != nil {
		t.Error(err)
	}
	if one := listed(t, c)[id]; !slices.Equal(one.Names(), []string{"other:1"}) {
		t.Errorf("with the last tag of a repository its digests go: %+v", one)
	}
	check(t, "the last name, with a container that does not run", c.RemoveImage(ctx, "other:1"), engine.IsConflict)
	check(t, "its ID", c.RemoveImage(ctx, id), engine.IsConflict)
	d.Vanish(box)
	if err := c.RemoveImage(ctx, "other:1"); err != nil {
		t.Error(err)
	}
	_, err := c.Image(ctx, id)
	check(t, "it is gone", err, engine.IsNotFound)
	check(t, "again", c.RemoveImage(ctx, "other:1"), engine.IsNotFound)

	d.Load("web:3", enginetest.Image{})
	id = d.ImageID("web:3")
	d.Untag("web:3")
	if err := c.RemoveImage(ctx, id); err != nil {
		t.Error(err)
	}
	if len(listed(t, c)) != 1 {
		t.Error("one without a name goes by its ID")
	}

	calls := len(d.Calls())
	for _, bad := range []string{"", "../containers/x", "a/../b", "web:1?force=1", "web 1", "sha256:abc@", "/x"} {
		if err := c.RemoveImage(ctx, bad); err == nil {
			t.Errorf("%q was asked for", bad)
		}
	}
	if now := d.Calls(); len(now) != calls {
		t.Errorf("%q", now[calls:])
	}
	// What could be the beginning of an ID is a name.
	check(t, "a short ID", c.RemoveImage(ctx, strings.TrimPrefix(d.ImageID("app:1"), "sha256:")[:12]), engine.IsNotFound)
	if d.ImageID("app:1") == "" {
		t.Error("it was taken for an ID")
	}
}

func TestWrittenBytes(t *testing.T) {
	d, c := setup(t)
	id := create(t, c, engine.Spec{Name: "box", Image: "app:1"})
	d.SetWritten(id, 77)
	if n, err := c.WrittenBytes(t.Context(), id); err != nil || n != 77 {
		t.Errorf("%d %v", n, err)
	}
	if n, err := c.WrittenBytes(t.Context(), "nobody"); !engine.IsNotFound(err) || n != -1 {
		t.Errorf("%d %v", n, err)
	}
}

// Docker makes an image from a tar, without a name: a container is made by its ID.
func TestImport(t *testing.T) {
	d, c := setup(t)
	var raw bytes.Buffer
	w := tar.NewWriter(&raw)
	_ = w.WriteHeader(&tar.Header{Name: "program", Mode: 0o555, Size: 2})
	_, _ = w.Write([]byte("it"))
	_ = w.Close()
	id, err := c.Import(t.Context(), raw.Bytes(), "LABEL a=b")
	if err != nil || d.Files(id)["program"] != "it" {
		t.Fatalf("%q, %v", id, err)
	}
	if one, err := c.Image(t.Context(), id); err != nil || len(one.RepoTags) != 0 {
		t.Errorf("%+v, %v", one, err)
	}
	if again, err := c.Import(t.Context(), raw.Bytes(), "LABEL a=b"); err != nil || again == id {
		t.Errorf("%q, %v", again, err)
	}
	box, _, err := c.Create(t.Context(), engine.Spec{Name: "box", Image: id, Entrypoint: []string{"/program"}, ReadOnly: true, Log: &engine.LogConfig{Type: "json-file", Config: map[string]string{"max-size": "1m"}}})
	if err != nil {
		t.Fatal(err)
	}
	if one, _ := d.Container("box"); one.ID != box || !one.Config.HostConfig.ReadonlyRootfs || one.Config.HostConfig.LogConfig.Config["max-size"] != "1m" {
		t.Errorf("%+v", one)
	}
	check(t, "a container has it", c.RemoveImage(t.Context(), id), engine.IsConflict)
	if _, err := c.Import(t.Context(), []byte("no tar at all"), "LABEL a=b"); err == nil {
		t.Error("something else was imported")
	}
}
