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
	"slices"
	"strings"
	"time"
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
	// Created is when it was built; without it, it is 1970-01-01, as for all that are built reproducibly.
	Created time.Time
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
	delete(e.nameless, im)
	e.images[name] = im
	e.images[im.repository+"@"+im.digest] = im
}

// RemoveImage takes one from the machine, not from the registry.
func (e *Engine) RemoveImage(name string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	im := e.findImage(name)
	delete(e.nameless, im)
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
	for im := range e.nameless {
		if im.files != nil {
			ids = append(ids, im.id)
		}
	}
	return ids
}

// Files is what was in the tar of an imported image: each path with its content.
func (e *Engine) Files(id string) map[string]string {
	e.mu.Lock()
	defer e.mu.Unlock()
	if im := e.findImage(id); im != nil {
		return im.files
	}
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
	e.nameless[im] = true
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
	for _, im := range e.onMachine() {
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
	repoTags, repoDigests := e.names(im)
	layers := im.layers()
	doc := map[string]any{"RootFS": map[string]any{"Type": "layers", "Layers": layers}, "Id": im.id, "RepoTags": repoTags, "RepoDigests": repoDigests, "Architecture": "amd64", "Os": "linux",
		"Size": im.size(), "Created": stamp(im.created()), "Config": map[string]any{"Cmd": im.Cmd, "Entrypoint": im.Entrypoint, "Env": []string{"PATH=/usr/bin:/bin"}}}
	e.mu.Unlock()
	answer(c.w, 200, doc)
	return nil
}

func (im *image) created() time.Time {
	if im.Created.IsZero() {
		return time.Unix(0, 0).UTC()
	}
	return im.Created
}

func (im *image) size() (sum int64) {
	for _, l := range im.Layers {
		sum += l
	}
	return sum
}

// layers are the IDs of its layers. Images with the same Content share those that both have.
func (im *image) layers() []string {
	content := im.Content
	if content == "" {
		content = im.digest + im.id
	}
	ids := []string{}
	for i := range im.Layers {
		ids = append(ids, hash(fmt.Sprint("layer ", content, i)))
	}
	return ids
}

// names are those of an image on the machine, as Docker shows them.
func (e *Engine) names(im *image) (tags, digests []string) {
	tags, digests = []string{}, []string{}
	for k, other := range e.images {
		if other != im {
			continue
		}
		if repository, digest, ok := strings.Cut(k, "@"); ok {
			digests = append(digests, short(repository)+"@"+digest)
		} else {
			tags = append(tags, short(k))
		}
	}
	slices.Sort(tags)
	slices.Sort(digests)
	return tags, digests
}

// onMachine are the images on the machine, also those without a name.
func (e *Engine) onMachine() []*image {
	var all []*image
	add := func(im *image) {
		if !slices.Contains(all, im) {
			all = append(all, im)
		}
	}
	for _, im := range e.images {
		add(im)
	}
	for im := range e.nameless {
		add(im)
	}
	slices.SortFunc(all, func(a, b *image) int {
		if n := b.created().Compare(a.created()); n != 0 {
			return n
		}
		return strings.Compare(a.id, b.id)
	})
	return all
}

// Tag gives an image on the machine another name, as docker tag does.
func (e *Engine) Tag(name, another string) {
	e.t.Helper()
	e.mu.Lock()
	defer e.mu.Unlock()
	im := e.findImage(name)
	if im == nil {
		e.t.Errorf("the fake Docker: %v", noImage(name))
		return
	}
	e.images[key(another)] = im
	delete(e.nameless, im)
}

// Untag takes all names from an image, which stays: as when another one was built or loaded under its only name.
func (e *Engine) Untag(name string) {
	e.t.Helper()
	e.mu.Lock()
	defer e.mu.Unlock()
	im := e.findImage(name)
	if im == nil {
		e.t.Errorf("the fake Docker: %v", noImage(name))
		return
	}
	for k, other := range e.images {
		if other == im {
			delete(e.images, k)
		}
	}
	e.nameless[im] = true
}

// ImageID is the ID of an image on the machine; "" when it is not there.
func (e *Engine) ImageID(name string) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	if im := e.findImage(name); im != nil {
		return im.id
	}
	return ""
}

func (e *Engine) listImages(c call) error {
	e.mu.Lock()
	all := e.onMachine()
	count := map[string]int{}
	for _, im := range all {
		for _, l := range im.layers() {
			count[l]++
		}
	}
	list := []map[string]any{}
	for _, im := range all {
		tags, digests := e.names(im)
		shared := int64(-1)
		if c.flag("shared-size") {
			shared = 0
			for i, l := range im.layers() {
				if count[l] > 1 {
					shared += im.Layers[i]
				}
			}
		}
		list = append(list, map[string]any{"Id": im.id, "ParentId": "", "RepoTags": tags, "RepoDigests": digests, "Created": im.created().Unix(), "Size": im.size(), "SharedSize": shared, "Containers": -1, "Labels": nil})
	}
	e.mu.Unlock()
	answer(c.w, 200, list)
	return nil
}

// single says whether all names are of one repository, with at most one tag.
func single(tags, digests []string) bool {
	repositories := map[string]bool{}
	for _, t := range tags {
		repositories[t[:strings.LastIndex(t, ":")]] = true
	}
	for _, d := range digests {
		repository, _, _ := strings.Cut(d, "@")
		repositories[repository] = true
	}
	return len(tags) <= 1 && len(repositories) == 1
}

func (e *Engine) deleteImage(c call, name string) error {
	if c.flag("force") || !c.flag("noprune") {
		return refuse(501, "the fake removes no image by force, and none that others were built on")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	im := e.findImage(name)
	if im == nil {
		return noImage(name)
	}
	cut := func(id string) string { return strings.TrimPrefix(id, "sha256:")[:12] }
	var user *container
	for _, one := range e.sorted() {
		if one.image == im && (user == nil || one.state.Running) {
			user = one
		}
	}
	tags, digests := e.names(im)
	byID := strings.HasPrefix(im.id, name) || strings.HasPrefix(strings.TrimPrefix(im.id, "sha256:"), name)
	records := []map[string]string{}
	untag := func(k string) {
		delete(e.images, k)
		records = append(records, map[string]string{"Untagged": short(k)})
	}
	switch {
	case byID && len(tags)+len(digests) > 0 && !single(tags, digests):
		return refuse(409, "conflict: unable to delete %s (must be forced) - image is referenced in multiple repositories", cut(im.id))
	case byID && user != nil && user.state.Running:
		return refuse(409, "conflict: unable to delete %s (cannot be forced) - image is being used by running container %s", cut(im.id), user.id[:12])
	case byID && user != nil:
		return refuse(409, "conflict: unable to delete %s (must be forced) - image is being used by stopped container %s", cut(im.id), user.id[:12])
	case !byID && single(tags, digests) && user != nil:
		return refuse(409, "conflict: unable to remove repository reference %q (must force) - container %s is using its referenced image %s", name, user.id[:12], cut(im.id))
	case byID:
		for k, other := range e.images {
			if other == im {
				untag(k)
			}
		}
	default:
		k := key(name)
		untag(k)
		if strings.Contains(k, "@") {
			break
		}
		repository := k[:strings.LastIndex(k, ":")]
		more := slices.ContainsFunc(tags, func(t string) bool { return key(t) != k && strings.HasPrefix(key(t), repository+":") })
		for other, of := range e.images {
			if of == im && !more && strings.HasPrefix(other, repository+"@") {
				untag(other)
			}
		}
	}
	if tags, digests = e.names(im); len(tags)+len(digests) == 0 {
		delete(e.nameless, im)
		records = append(records, map[string]string{"Deleted": im.id})
	}
	answer(c.w, 200, records)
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
