package engine

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
)

var (
	repositories = regexp.MustCompile(`^(?:(?:[a-zA-Z0-9._-]+|\[[0-9a-fA-F:]+\])(?::[0-9]+)?/)?[a-zA-Z0-9._-]+(?:/[a-zA-Z0-9._-]+)*$`)
	tags         = regexp.MustCompile(`^\w[\w.-]{0,127}$`)
	digests      = regexp.MustCompile(`^[a-z0-9]+(?:[.+_-][a-z0-9]+)*:[0-9a-fA-F]{32,}$`)
	imageIDs     = regexp.MustCompile(`^(?:sha256:)?[0-9a-f]{64}$`)
)

// Reference is the name of an image, taken apart.
type Reference struct {
	// Repository has the registry, also with a port: "registry.example:5000/team/app".
	Repository string
	// Tag is latest when the name had neither tag nor digest; "" when there is only a digest.
	Tag string
	// Digest is like "sha256:..."; with one the tag does not count.
	Digest string
}

// ParseReference takes a name apart: "app", "app:1", "host:5000/app", "app@sha256:...", "app:1@sha256:...".
func ParseReference(image string) (Reference, error) {
	var r Reference
	var hasDigest bool
	r.Repository, r.Digest, hasDigest = strings.Cut(image, "@")
	// A colon before the last slash is that of a port.
	if colon := strings.LastIndexByte(r.Repository, ':'); colon > strings.LastIndexByte(r.Repository, '/') {
		r.Repository, r.Tag = r.Repository[:colon], r.Repository[colon+1:]
		if !tags.MatchString(r.Tag) {
			return Reference{}, fmt.Errorf("%q is not the name of an image", clip(image, 200))
		}
	}
	if !repositories.MatchString(r.Repository) || strings.Contains(r.Repository, "..") || hasDigest && !digests.MatchString(r.Digest) {
		return Reference{}, fmt.Errorf("%q is not the name of an image", clip(image, 200))
	}
	if r.Tag == "" && !hasDigest {
		r.Tag = "latest"
	}
	return r, nil
}

// String is the name with the digest, or else with the tag.
func (r Reference) String() string {
	if r.Digest != "" {
		return r.Repository + "@" + r.Digest
	}
	return r.Repository + ":" + r.Tag
}

// Image is one that Docker has.
type Image struct {
	ID string `json:"Id"`
	// RepoTags are like "app:1", RepoDigests like "app@sha256:...". An image that was built here may have no digest.
	RepoTags, RepoDigests []string
	// Architecture is like "amd64".
	Architecture, Os string
	// Variant is that of the processor, "v7"; mostly "".
	Variant string
	Size    int64
	// ContentKey is a hash of what a container of it runs: the layers, the configuration and the platform. Two builds of the same content have the same key,
	// though not the same digest: the image's own document also has the history and the cache of the build. It is "" when Docker names no layers.
	ContentKey string `json:"-"`
	// Health is its own health check, the zero value when it has none; nil when Docker's answer cannot be understood.
	Health *HealthCheck `json:"-"`
	// User is Config.User from the image, empty when unset or unreadable.
	User string `json:"-"`
}

type imageBody struct {
	Image
	RootFS struct{ Layers []string }
	Config json.RawMessage
}

func (b imageBody) image() Image {
	i := b.Image
	var own struct {
		Healthcheck healthBody
		User        string
	}
	if len(b.Config) == 0 || json.Unmarshal(b.Config, &own) == nil {
		h := own.Healthcheck
		i.Health = &HealthCheck{Test: h.Test, Interval: h.Interval, Timeout: h.Timeout, StartPeriod: h.StartPeriod, StartInterval: h.StartInterval, Retries: h.Retries}
		i.User = own.User
	}
	if len(b.RootFS.Layers) == 0 {
		return i
	}
	// Written again, so that neither the order of the fields nor null instead of nothing counts.
	config, ok := decodeAny(b.Config)
	if !ok && len(b.Config) > 0 {
		return i
	}
	raw, err := json.Marshal([]any{b.RootFS.Layers, compact(config), i.Os, i.Architecture, i.Variant})
	if err != nil {
		return i
	}
	i.ContentKey = fmt.Sprintf("%x", sha256.Sum256(raw))
	return i
}

// Digest is that of the image in the repository of a reference, else the first that there is, else "".
func (i Image) Digest(image string) string {
	want, _ := ParseReference(image)
	first := ""
	for _, d := range i.RepoDigests {
		repository, digest, _ := strings.Cut(d, "@")
		if familiar(repository) == familiar(want.Repository) {
			return digest
		}
		if first == "" {
			first = digest
		}
	}
	return first
}

// familiar is a repository as Docker shows it: without its own registry.
func familiar(repository string) string {
	repository = strings.TrimPrefix(strings.TrimPrefix(repository, "index.docker.io/"), "docker.io/")
	return strings.TrimPrefix(repository, "library/")
}

// Familiar is the repository as Docker shows it, so that two names of the same one are equal: "docker.io/library/app" and "app".
func (r Reference) Familiar() string { return familiar(r.Repository) }

// IsImageID reports whether a name is the whole ID of an image, and no name.
func IsImageID(name string) bool { return imageIDs.MatchString(name) }

// ListedImage is an image in the list of all. It has no date: Docker has only that of the build, and the platform's images, which are built reproducibly, all say 1970-01-01.
type ListedImage struct {
	ID string
	// RepoTags and RepoDigests are its names, as those of Image. Both are empty for one that has lost its last name. With the containerd store a name that was pulled by its digest is in
	// RepoTags, and RepoDigests has only one of the repositories; with the other store each has its own.
	RepoTags, RepoDigests []string
	// Size has the layers that other images have too, SharedSize is only those; -1 when Docker does not know it. The containerd store counts the compressed layers in Size and never in
	// SharedSize: the difference is then more than a removal frees, when layers are shared.
	Size, SharedSize int64
	// Created is when the image was built, zero when Docker reports 0 or negative.
	Created time.Time
}

// Names are all names of the image.
func (i ListedImage) Names() []string { return slices.Concat(i.RepoTags, i.RepoDigests) }

// Images lists all, without the nameless ones that others were built on.
func (c *Client) Images(ctx context.Context) ([]ListedImage, error) {
	var list []struct {
		ID                    string `json:"Id"`
		RepoTags, RepoDigests []string
		Size                  int64
		SharedSize            *int64
		Created               int64
	}
	if _, err := c.call(ctx, c.within(imagesTimeout), request{op: "list images", method: http.MethodGet, path: "/images/json", query: url.Values{"shared-size": {"1"}}}, maxList, &list); err != nil {
		return nil, err
	}
	// "<none>:<none>" is of API 1.42 and before. A digest without a repository is not a name: the containerd store has it for an image of which nothing is there for this processor.
	noName := func(name string) bool {
		return name == "" || strings.HasPrefix(name, "<none>") || IsImageID(name)
	}
	out, at := make([]ListedImage, 0, len(list)), map[string]int{}
	for _, l := range list {
		one := ListedImage{ID: l.ID, RepoTags: slices.DeleteFunc(l.RepoTags, noName), RepoDigests: slices.DeleteFunc(l.RepoDigests, noName), Size: l.Size, SharedSize: -1}
		if l.SharedSize != nil && *l.SharedSize >= 0 {
			one.SharedSize = *l.SharedSize
		}
		if l.Created > 0 {
			one.Created = time.Unix(l.Created, 0).UTC()
		}
		n, again := at[l.ID]
		if !again {
			at[l.ID] = len(out)
			out = append(out, one)
			continue
		}
		// Docker 25 with the containerd store lists an image once for each platform that is there, with the same ID and names.
		before := &out[n]
		before.Size += one.Size
		if before.SharedSize < 0 || one.SharedSize < 0 {
			before.SharedSize = -1
		} else {
			before.SharedSize += one.SharedSize
		}
	}
	return out, nil
}

// RemoveImage takes a name away from an image, or removes the image with its whole ID. It never forces anything, and leaves the images that this one was built on.
//
//   - A tag goes, and with the last tag of a repository its digests too. With its last name the image goes.
//   - Without an error the image can still be there: it has other names, or, without a word, others were built on it.
//   - 409: it is the last name, or the ID, and a container has the image, also one that does not run. By its ID also when it has names in several repositories, two tags, or, with the containerd
//     store, any two names.
//   - A name that is one of several goes though a container has the image, also when the container was created with that name.
//   - 404: there is no such name.
func (c *Client) RemoveImage(ctx context.Context, image string) error {
	const op = "remove image"
	name := image
	if !imageIDs.MatchString(image) {
		ref, err := ParseReference(image)
		if err != nil {
			return &Error{Op: op, Message: err.Error()}
		}
		// With the tag Docker does not take a short name for the beginning of an ID.
		name = ref.String()
	}
	_, err := c.call(ctx, c.within(workTimeout), request{op: op, method: http.MethodDelete, path: "/images/" + name, query: url.Values{"force": {"0"}, "noprune": {"1"}}}, 0, nil)
	return err
}

// Image reads one by its name or its whole ID. 404: it has to be pulled.
func (c *Client) Image(ctx context.Context, image string) (Image, error) {
	const op = "inspect image"
	name := image
	if !imageIDs.MatchString(image) {
		ref, err := ParseReference(image)
		if err != nil {
			return Image{}, &Error{Op: op, Message: err.Error()}
		}
		// With the tag Docker does not take a short name for the beginning of an ID.
		name = ref.String()
	}
	var doc imageBody
	_, err := c.call(ctx, c.within(callTimeout), request{op: op, method: http.MethodGet, path: "/images/" + name + "/json"}, maxInspect, &doc)
	return doc.image(), err
}

// Import makes an image without a name from a tar of its files, and gives its ID. The changes are lines of a Dockerfile such as LABEL a=b.
// Each time it is another image, also from the same tar.
func (c *Client) Import(ctx context.Context, tar []byte, changes ...string) (id string, err error) {
	const op = "import image"
	ctx, cancel := context.WithTimeoutCause(ctx, c.within(workTimeout), errTimeout)
	defer cancel()
	res, err := c.send(ctx, request{op: op, method: http.MethodPost, path: "/images/create", query: url.Values{"fromSrc": {"-"}, "changes": changes}, tar: tar})
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	in := newMessages(res.Body)
	for {
		var m pullMessage
		switch err := in.next(&m); {
		case errors.Is(err, io.EOF) && id != "":
			return id, nil
		case errors.Is(err, io.EOF):
			return "", &Error{Op: op, Message: "the answer has no ID"}
		case err != nil:
			return "", c.unread(ctx, op, err)
		}
		if text := m.failure(); text != "" {
			return "", &Error{Op: op, Status: http.StatusOK, Message: clip(text, maxMessage)}
		}
		if imageIDs.MatchString(m.Status) {
			id = m.Status
		}
	}
}

// Login is one for a registry. It prints as ***.
type Login struct{ Username, Password string }

func (Login) String() string { return "***" }

// GoString too.
func (Login) GoString() string { return "***" }

// header is the login as X-Registry-Auth: base64url with padding. No serveraddress in it: the daemon then uses it for the image's own registry.
func (l Login) header() string {
	raw, _ := json.Marshal(struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}{l.Username, l.Password})
	return base64.URLEncoding.EncodeToString(raw)
}

func (l Login) hidden() hidden {
	return hidden{
		values: []string{l.Password, l.header(), base64.StdEncoding.EncodeToString([]byte(l.Username + ":" + l.Password))},
		words:  []string{l.Username},
	}
}

// Progress is how far a pull is.
type Progress struct {
	Layers, LayersDone int
	// Bytes are those of the layers whose size is known by now, so it grows. They are compressed ones.
	Bytes, BytesDone int64
}

const opPull = "pull image"

// Pull pulls an image, and calls progress (which may be nil) after each change, from the same goroutine. Its login (which may be nil) is only for this call.
//
// An error with status 200 came after the pull had begun. It has the registry's words and no status of its own: Docker gives none.
func (c *Client) Pull(ctx context.Context, image string, login *Login, progress func(Progress)) error {
	ref, err := ParseReference(image)
	if err != nil {
		return &Error{Op: opPull, Message: err.Error()}
	}
	query := url.Values{"fromImage": {ref.Repository}}
	// The digest goes where the tag does. Without either, Docker would pull all tags.
	if ref.Digest != "" {
		query.Set("tag", ref.Digest)
	} else {
		query.Set("tag", ref.Tag)
	}
	r := request{op: opPull, method: http.MethodPost, path: "/images/create", query: query}
	if login != nil {
		r.login, r.secrets = login.header(), login.hidden()
	}

	silence := c.PullSilence
	if silence <= 0 {
		silence = pullSilence
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	timer := time.AfterFunc(silence, func() { cancel(errSilent) })
	defer timer.Stop()
	res, err := c.send(ctx, r)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	return c.follow(ctx, res.Body, func() { timer.Reset(silence) }, r.secrets, progress)
}

func (c *Client) follow(ctx context.Context, body io.Reader, alive func(), secrets hidden, progress func(Progress)) error {
	in := newMessages(&heard{r: body, alive: alive})
	layers, last := layers{}, Progress{}
	tell := func() {
		if now := layers.sum(); now != last {
			last = now
			if progress != nil {
				progress(now)
			}
		}
	}
	for {
		var m pullMessage
		err := in.next(&m)
		if errors.Is(err, io.EOF) && ctx.Err() == nil {
			layers.finish()
			tell()
			return nil
		}
		if err != nil {
			return c.unread(ctx, opPull, err)
		}
		if text := m.failure(); text != "" {
			return &Error{Op: opPull, Status: http.StatusOK, Message: clip(secrets.blank(text), maxMessage)}
		}
		layers.note(m)
		tell()
	}
}

// heard says each time that something came.
type heard struct {
	r     io.Reader
	alive func()
}

func (h *heard) Read(p []byte) (int, error) {
	n, err := h.r.Read(p)
	if n > 0 {
		h.alive()
	}
	return n, err
}

type pullMessage struct {
	ID       string `json:"id"`
	Status   string `json:"status"`
	Progress struct {
		Current int64  `json:"current"`
		Total   int64  `json:"total"`
		Units   string `json:"units"`
	} `json:"progressDetail"`
	Error  string `json:"error"`
	Detail *struct {
		Message string `json:"message"`
	} `json:"errorDetail"`
}

func (m pullMessage) failure() string {
	switch {
	case m.Detail != nil && m.Detail.Message != "":
		return m.Detail.Message
	case m.Error != "":
		return m.Error
	case m.Detail != nil:
		return "it failed without a reason"
	}
	return ""
}

// maxLayers is far more than an image can have (127).
const maxLayers = 1000

type layer struct {
	total, current int64
	done           bool
}

type layers map[string]*layer

// note takes a line of the pull. Both stores of images (overlay2 and containerd) use these words; "Extracting" has the seconds in the one and the bytes
// again in the other, so only "Downloading" counts bytes.
func (l layers) note(m pullMessage) {
	switch m.Status {
	case "Pulling fs layer", "Waiting", "Downloading", "Verifying Checksum", "Download complete", "Extracting", "Pull complete", "Already exists":
	default:
		// "Pulling from library/app" has the tag as its id.
		return
	}
	one := l[m.ID]
	if one == nil {
		if m.ID == "" || len(l) >= maxLayers {
			return
		}
		one = &layer{}
		l[m.ID] = one
	}
	switch m.Status {
	case "Downloading":
		one.total = max(one.total, m.Progress.Total, m.Progress.Current)
		// It falls when Docker begins a layer again.
		one.current = max(m.Progress.Current, 0)
	case "Download complete", "Extracting":
		one.current = one.total
	case "Pull complete", "Already exists":
		one.current, one.done = one.total, true
	}
}

// finish is for the end: the last lines of a pull may be missing.
func (l layers) finish() {
	for _, one := range l {
		one.current, one.done = one.total, true
	}
}

func (l layers) sum() Progress {
	p := Progress{Layers: len(l)}
	for _, one := range l {
		p.Bytes += one.total
		p.BytesDone += one.current
		if one.done {
			p.LayersDone++
		}
	}
	return p
}
