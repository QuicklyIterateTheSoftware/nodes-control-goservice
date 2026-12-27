package enginetest

import (
	"archive/tar"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
)

// Image is one in a registry.
type Image struct {
	// Layers are their sizes; without any it has two.
	Layers []int64
	// Entrypoint and Cmd are its own; without both it has the command /bin/sh.
	Entrypoint, Cmd []string
	// HealthCheck: its containers have a health.
	HealthCheck bool
	// Volumes are the paths of its VOLUME lines.
	Volumes []string
	// Content is a name for what is in it: images with the same one have the same layers, though not the same digest. Without it each has its own.
	Content string
	// Login is what the registry wants for it; nil is nothing.
	Login *Login
}

// Login is what a client gave for a registry.
type Login struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

type image struct {
	Image
	files                       map[string]string
	id, repository, tag, digest string // an imported one has only the id
}

type pullRule struct {
	message string
	hold    chan struct{}
}

// full is the name that Docker keeps: with the registry.
func full(repository string) string {
	first, _, more := strings.Cut(repository, "/")
	switch {
	case !more:
		return "docker.io/library/" + repository
	case !strings.ContainsAny(first, ".:") && first != "localhost":
		return "docker.io/" + repository
	}
	return repository
}

func short(repository string) string {
	return strings.TrimPrefix(strings.TrimPrefix(repository, "docker.io/"), "library/")
}

// key is a name as the maps have it: "docker.io/library/app:latest" or "docker.io/library/app@sha256:...".
func key(name string) string {
	repository, digest, ok := strings.Cut(name, "@")
	tag := "latest"
	if i := strings.LastIndex(repository, ":"); i > strings.LastIndex(repository, "/") {
		repository, tag = repository[:i], repository[i+1:]
	}
	if ok {
		return full(repository) + "@" + digest
	}
	return full(repository) + ":" + tag
}

func hash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// Publish puts an image into the registry, under a name with or without a tag, and gives its digest. Under a name that is there it takes its place.
func (e *Engine) Publish(name string, i Image) (digest string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.publish(name, i).digest
}

func (e *Engine) publish(name string, i Image) *image {
	if i.Layers == nil {
		i.Layers = []int64{3_000_000, 1_000_000}
	}
	if i.Entrypoint == nil && i.Cmd == nil {
		i.Cmd = []string{"/bin/sh"}
	}
	k := key(name)
	repository, digest, ok := strings.Cut(k, "@")
	im := &image{Image: i, repository: repository, digest: digest}
	if !ok {
		at := strings.LastIndex(k, ":")
		im.repository, im.tag = k[:at], k[at+1:]
		im.digest = hash("manifest " + k + newID())
	}
	im.id = hash("config " + im.digest)
	e.registry[k] = im
	e.registry[im.repository+"@"+im.digest] = im
	return im
}

// Load puts an image into the registry and onto the machine.
func (e *Engine) Load(name string, i Image) (digest string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	im := e.publish(name, i)
	e.take(im, key(name))
	return im.digest
}

// take puts an image onto the machine as a pull of that name does: by a digest it gets no tag.
func (e *Engine) take(im *image, name string) {
	e.images[name] = im
	e.images[im.repository+"@"+im.digest] = im
}

// RemoveImage takes one from the machine, not from the registry.
func (e *Engine) RemoveImage(name string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	im := e.findImage(name)
	for k, other := range e.images {
		if other == im {
			delete(e.images, k)
		}
	}
}

// Imported are the IDs of the images that Docker made from a tar and still has.
func (e *Engine) Imported() (ids []string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for k, im := range e.images {
		if k == im.id {
			ids = append(ids, k)
		}
	}
	return ids
}

// Files is what was in the tar of an imported image: each path with its content.
func (e *Engine) Files(id string) map[string]string {
	e.mu.Lock()
	defer e.mu.Unlock()
	if im := e.images[id]; im != nil {
		return im.files
	}
	return nil
}

func (e *Engine) deleteImage(c call, id string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.images[id] == nil {
		return noImage(id)
	}
	for _, one := range e.containers {
		if one.image.id == id {
			return refuse(409, "conflict: unable to delete %s (must be forced) - image is being used by container %s", id[7:19], one.id[:12])
		}
	}
	delete(e.images, id)
	answer(c.w, 200, []map[string]string{{"Deleted": id}})
	return nil
}

func (e *Engine) importImage(c call) error {
	if c.r.Header.Get("Content-Type") != "application/x-tar" || c.query("fromSrc") != "-" {
		return refuse(400, "the fake only imports a tar from the request")
	}
	im := &image{id: hash("import " + newID()), Image: Image{Layers: []int64{1}}, files: map[string]string{}}
	in := tar.NewReader(c.r.Body)
	for {
		h, err := in.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return refuse(500, "Error processing tar file: %v", err)
		}
		raw, err := io.ReadAll(in)
		if err != nil {
			return refuse(500, "Error processing tar file: %v", err)
		}
		im.files[h.Name] = string(raw)
	}
	for _, change := range c.r.URL.Query()["changes"] {
		if !strings.HasPrefix(change, "LABEL ") {
			return refuse(400, "the fake only knows LABEL, not %q", change)
		}
	}
	e.mu.Lock()
	e.images[im.id] = im
	e.mu.Unlock()
	answer(c.w, 200, map[string]string{"status": im.id})
	return nil
}

// FailPull lets pulls of a name begin and then fail with the message, until it is "".
func (e *Engine) FailPull(name, message string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.rule(name).message = message
}

// HoldPull lets pulls of a name stop halfway in their first layer until release is called.
func (e *Engine) HoldPull(name string) (release func()) {
	e.mu.Lock()
	defer e.mu.Unlock()
	hold := make(chan struct{})
	e.rule(name).hold = hold
	return func() {
		e.mu.Lock()
		defer e.mu.Unlock()
		if r := e.rule(name); r.hold == hold {
			r.hold = nil
			close(hold)
		}
	}
}

func (e *Engine) rule(name string) *pullRule {
	k := key(name)
	if e.pulls[k] == nil {
		e.pulls[k] = &pullRule{}
	}
	return e.pulls[k]
}

// PulledWith is the login of the last pull of a name; false when there was none in it.
func (e *Engine) PulledWith(name string) (Login, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	l, ok := e.logins[key(name)]
	return l, ok
}

func (e *Engine) findImage(name string) *image {
	if im := e.images[name]; im != nil {
		return im
	}
	if im := e.images[key(name)]; im != nil {
		return im
	}
	id := strings.TrimPrefix(name, "sha256:")
	for _, im := range e.images {
		if len(id) >= 4 && strings.HasPrefix(strings.TrimPrefix(im.id, "sha256:"), id) {
			return im
		}
	}
	return nil
}

func noImage(name string) error {
	if strings.HasPrefix(name, "sha256:") {
		return refuse(404, "No such image: %s", name)
	}
	repository, rest := key(name), ""
	if i := strings.LastIndexAny(repository, "@"); i >= 0 {
		repository, rest = repository[:i], repository[i:]
	}
	return refuse(404, "No such image: %s%s", short(repository), rest)
}

func (e *Engine) inspectImage(c call, name string) error {
	e.mu.Lock()
	im := e.findImage(name)
	if im == nil {
		e.mu.Unlock()
		return noImage(name)
	}
	repoTags, repoDigests := []string{}, []string{}
	if im.repository != "" {
		repoDigests = append(repoDigests, short(im.repository)+"@"+im.digest)
	}
	if im.tag != "" && e.images[im.repository+":"+im.tag] == im {
		repoTags = append(repoTags, short(im.repository)+":"+im.tag)
	}
	var size int64
	for _, l := range im.Layers {
		size += l
	}
	content := im.Content
	if content == "" {
		content = im.digest + im.id
	}
	layers := []string{}
	for i := range im.Layers {
		layers = append(layers, hash(fmt.Sprint("layer ", content, i)))
	}
	doc := map[string]any{"RootFS": map[string]any{"Type": "layers", "Layers": layers}, "Id": im.id, "RepoTags": repoTags, "RepoDigests": repoDigests, "Architecture": "amd64", "Os": "linux",
		"Size": size, "Created": "2025-10-08T11:04:56Z", "Config": map[string]any{"Cmd": im.Cmd, "Entrypoint": im.Entrypoint, "Env": []string{"PATH=/usr/bin:/bin"}}}
	e.mu.Unlock()
	answer(c.w, 200, doc)
	return nil
}

var digestForm = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

func (e *Engine) pullImage(c call) error {
	if c.query("fromSrc") != "" {
		return e.importImage(c)
	}
	repository, tag := c.query("fromImage"), c.query("tag")
	if repository == "" || strings.ToLower(repository) != repository || strings.ContainsAny(repository, " @") {
		return refuse(400, "invalid reference format")
	}
	if i := strings.LastIndex(repository, ":"); tag == "" && i <= strings.LastIndex(repository, "/") {
		return refuse(400, "neither tag nor digest: Docker would pull every tag of %s", repository)
	}
	name := repository
	if digestForm.MatchString(tag) {
		name += "@" + tag
	} else if tag != "" {
		name += ":" + tag
	}
	k := key(name)
	familiar := short(full(repository))

	// Docker ignores a header that it cannot read.
	var login Login
	given := false
	if raw, err := base64.URLEncoding.DecodeString(c.r.Header.Get("X-Registry-Auth")); err == nil && len(raw) > 0 {
		given = json.Unmarshal(raw, &login) == nil && login != (Login{})
	}
	e.mu.Lock()
	delete(e.logins, k)
	if given {
		e.logins[k] = login
	}
	im, rule, epoch := e.registry[k], *e.rule(name), e.epoch
	present := im != nil && e.images[k] == im
	e.mu.Unlock()
	switch {
	case im == nil && rule.message == "":
		return refuse(404, "failed to resolve reference %q: %s: not found", k, k)
	case im != nil && im.Login != nil && login != *im.Login:
		return refuse(404, "pull access denied for %s, repository does not exist or may require 'docker login'", familiar)
	}

	c.w.Header().Set("Content-Type", "application/json")
	flush := http.NewResponseController(c.w)
	enc := json.NewEncoder(c.w)
	enc.SetEscapeHTML(false)
	say := func(doc map[string]any) {
		_ = enc.Encode(doc)
		_ = flush.Flush()
	}
	step := func(id, status string, current, total int64) {
		detail := map[string]any{}
		if total > 0 {
			detail["current"], detail["total"] = current, total
		}
		say(map[string]any{"status": status, "progressDetail": detail, "id": id})
	}
	say(map[string]any{"status": "Pulling from " + strings.TrimPrefix(full(repository), "docker.io/"), "id": tag})
	if rule.message != "" {
		step("0123456789ab", "Pulling fs layer", 0, 0)
		step("0123456789ab", "Downloading", 10, 1000)
		say(map[string]any{"errorDetail": map[string]string{"message": rule.message}, "error": rule.message})
		return nil
	}
	if present {
		say(map[string]any{"status": "Digest: " + im.digest})
		say(map[string]any{"status": "Status: Image is up to date for " + familiar + ":" + tag})
		return nil
	}
	id := func(i int) string { return hash(fmt.Sprint(im.digest, i))[7:19] }
	for i := range im.Layers {
		step(id(i), "Pulling fs layer", 0, 0)
	}
	for i, size := range im.Layers {
		step(id(i), "Downloading", size/2, size)
		if i == 0 && rule.hold != nil {
			select {
			case <-rule.hold:
			case <-c.r.Context().Done():
				return nil
			}
		}
		step(id(i), "Downloading", size, size)
		step(id(i), "Download complete", 0, 0)
	}
	for i := range im.Layers {
		say(map[string]any{"status": "Extracting", "progressDetail": map[string]any{"current": 1, "units": "s"}, "id": id(i)})
		step(id(i), "Pull complete", 0, 0)
	}
	e.mu.Lock()
	if c.r.Context().Err() == nil && epoch == e.epoch {
		e.take(im, k)
		e.emit("image", "pull", familiar+":"+tag, map[string]string{"name": familiar})
	}
	e.mu.Unlock()
	say(map[string]any{"status": "Digest: " + im.digest})
	say(map[string]any{"status": "Status: Downloaded newer image for " + familiar + ":" + tag})
	return nil
}
