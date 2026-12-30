// Package programs has the nodes' agent in memory, for machines that join and for the updates of the nodes: they have no
// credential for the platform's store of artifacts, and this service has one.
//
// It is the agent that was built with this service, and no other (nodes-61): the image has its build, and the store has
// the program. So a release whose deployment is held, or fails, rolls out no agent.
package programs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

// Platforms are what the agent is built for. .config/qits/release.yml releases it as nodes-agent-<platform>.
var Platforms = []string{"linux-amd64", "linux-arm64"}

const (
	maxList    = 8 << 20
	maxProgram = 64 << 20
)

// Program is one released file.
type Program struct {
	Version, SHA256 string
	// Build is the same in every release that does not change the agent: docker/Dockerfile takes it from a program
	// without a version. "" when the program names none.
	Build   string
	Content []byte
}

var build = regexp.MustCompile(`nodes-agent-build:([0-9a-f]{64})`)

// BuildOf is the build that a program names, or "".
func BuildOf(content []byte) string {
	if m := build.FindSubmatch(content); m != nil {
		return string(m[1])
	}
	return ""
}

// BuildIn is the build in a file of the image, "" without the file.
func BuildIn(file string) (string, error) {
	raw, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	text := strings.TrimSpace(string(raw))
	if BuildOf([]byte("nodes-agent-build:"+text)) != text || text == "" {
		return "", fmt.Errorf("%s has no build of the agent", file)
	}
	return text, nil
}

// Programs keeps them.
type Programs struct {
	// Own is the build of the agent that belongs to this service: only a release with it is taken. "" takes the newest
	// release, for a service that was built by hand.
	Own string

	// Base is the store with its path prefix: https://registry.qits.<domain>/artifacts.
	Base string
	// HTTP sends the service's bearer.
	HTTP *http.Client
	Log  *slog.Logger

	mu  sync.RWMutex
	got map[string]Program

	builds map[string]string // of each file that was read, by its SHA-256. Only Refresh has it
}

// Get is the program for a platform, once there is one.
func (p *Programs) Get(platform string) (Program, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	program, ok := p.got[platform]
	return program, ok
}

// Keep reads the store now and then, until ctx ends. What it has stays when the store does not answer.
func (p *Programs) Keep(ctx context.Context, every time.Duration) {
	said := ""
	for ctx.Err() == nil {
		err := p.Refresh(ctx)
		if err != nil && err.Error() != said && ctx.Err() == nil {
			said = err.Error()
			p.Log.WarnContext(ctx, "the agent's releases cannot be read as they should", "error", err)
		} else if err == nil {
			said = ""
		}
		select {
		case <-ctx.Done():
		case <-time.After(every):
		}
	}
}

// Release is one entry of the store's list.
type Release struct{ Version, SHA256 string }

// Refresh looks once for the newest release with the own build. Only one runs at a time.
func (p *Programs) Refresh(ctx context.Context) error {
	lists := map[string][]Release{}
	for _, platform := range Platforms {
		list, err := p.List(ctx, "nodes-agent-"+platform)
		if err != nil {
			return fmt.Errorf("nodes-agent-%s: %w", platform, err)
		}
		lists[platform] = list
	}
	if p.Own == "" {
		return p.take(ctx, lists[Platforms[0]][0].Version, lists, Program{})
	}
	var errs []error
	found := false
	for _, r := range lists[Platforms[0]] {
		if !slices.ContainsFunc(lists[Platforms[1]], func(o Release) bool { return o.Version == r.Version }) {
			continue // it is being published
		}
		var program Program
		build, read := p.builds[r.SHA256]
		if !read {
			var err error
			if program, err = p.program(ctx, Platforms[0], r); err != nil {
				errs = append(errs, err) // an older one may be the own one
				continue
			}
			build = program.Build
		}
		if build != p.Own {
			continue
		}
		found = true
		err := p.take(ctx, r.Version, lists, program)
		if err == nil {
			return errors.Join(errs...)
		}
		errs = append(errs, err)
	}
	_, offered := p.Get(Platforms[0])
	switch {
	case found: // and not read: errs says why
	case offered:
		errs = append(errs, errors.New("the store has the agent of this service no more: it is still offered, but not after a restart"))
	default:
		errs = append(errs, fmt.Errorf("the store has no release with the build %s, which this service was built with: no agent is offered, and no machine can join", p.Own))
	}
	return errors.Join(errs...)
}

// take makes version the one that is offered, for all platforms or for none. read is its program for the first platform, when
// that was read just now.
func (p *Programs) take(ctx context.Context, version string, lists map[string][]Release, read Program) error {
	got, changed := map[string]Program{}, false
	for _, platform := range Platforms {
		i := slices.IndexFunc(lists[platform], func(r Release) bool { return r.Version == version })
		if i < 0 {
			return fmt.Errorf("nodes-agent-%s: version %s is not there yet", platform, version)
		}
		r := lists[platform][i]
		if have, ok := p.Get(platform); ok && have.Version == r.Version && have.SHA256 == r.SHA256 {
			got[platform] = have
			continue
		}
		program := read
		if platform != Platforms[0] || read.SHA256 != r.SHA256 {
			var err error
			if program, err = p.program(ctx, platform, r); err != nil {
				return err
			}
		}
		if p.Own != "" && program.Build != p.Own {
			return fmt.Errorf("nodes-agent-%s: version %s has another build than that for %s", platform, version, Platforms[0])
		}
		got[platform], changed = program, true
	}
	if !changed {
		return nil
	}
	p.mu.Lock()
	p.got = got
	p.mu.Unlock()
	for _, platform := range Platforms {
		p.Log.InfoContext(ctx, "a release of the agent", "platform", platform, "version", version, "build", got[platform].Build, "sha256", got[platform].SHA256)
	}
	return nil
}

// A version and a digest go into the script that root runs.
var (
	versions = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,127}$`)
	digests  = regexp.MustCompile(`^sha256:([0-9a-f]{64})$`)
)

// ValidVersion is whether v is a release version of the store.
func ValidVersion(v string) bool { return versions.MatchString(v) }

// program reads one release, and notes its build.
func (p *Programs) program(ctx context.Context, platform string, r Release) (none Program, _ error) {
	name := "nodes-agent-" + platform
	content, err := p.Read(ctx, name, r.Version)
	if err != nil {
		return none, fmt.Errorf("%s: version %s: %w", name, r.Version, err)
	}
	if sum := sha256.Sum256(content); hex.EncodeToString(sum[:]) != r.SHA256 {
		return none, fmt.Errorf("%s: version %s is not what its digest says", name, r.Version)
	}
	out := Program{Version: r.Version, SHA256: r.SHA256, Build: BuildOf(content), Content: content}
	if p.builds == nil {
		p.builds = map[string]string{}
	}
	p.builds[r.SHA256] = out.Build
	return out, nil
}

// List is the versions of name in the store, the newest first.
func (p *Programs) List(ctx context.Context, name string) ([]Release, error) {
	raw, err := p.get(ctx, "/api/repositories/daemons/daemons/"+name+"/versions", maxList)
	if err != nil {
		return nil, err
	}
	var list struct {
		Versions []struct{ Version, Digest string } // the newest first
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, fmt.Errorf("the store's list cannot be read: %w", err)
	}
	if len(list.Versions) == 0 {
		return nil, errors.New("nothing is released")
	}
	var out []Release
	for i, v := range list.Versions {
		digest := digests.FindStringSubmatch(v.Digest)
		if digest == nil || !versions.MatchString(v.Version) {
			if i == 0 {
				return nil, errors.New("the newest in the store's list has no digest, or is no version")
			}
			continue
		}
		out = append(out, Release{Version: v.Version, SHA256: digest[1]})
	}
	return out, nil
}

// ErrNotFound is returned by Open when the store answers 404 for a version (for example because it was pruned).
var ErrNotFound = errors.New("the store has no such version")

// Open streams one version of name from the store without buffering it in memory. The caller closes the body.
// length is -1 when the store sent no Content-Length.
func (p *Programs) Open(ctx context.Context, name, version string) (body io.ReadCloser, length int64, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.Base+"/daemons/"+name+"/"+version, nil)
	if err != nil {
		return nil, 0, err
	}
	res, err := p.HTTP.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("the store did not answer: %w", err)
	}
	if res.StatusCode == http.StatusNotFound {
		_ = res.Body.Close()
		return nil, 0, ErrNotFound
	}
	if res.StatusCode != http.StatusOK {
		_ = res.Body.Close()
		return nil, 0, fmt.Errorf("the store answered %d", res.StatusCode)
	}
	return res.Body, res.ContentLength, nil
}

// Read is one version of name.
func (p *Programs) Read(ctx context.Context, name, version string) ([]byte, error) {
	return p.get(ctx, "/daemons/"+name+"/"+version, maxProgram)
}

func (p *Programs) get(ctx context.Context, path string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.Base+path, nil)
	if err != nil {
		return nil, err
	}
	res, err := p.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("the store did not answer: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("the store answered %d", res.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err == nil && int64(len(body)) > limit {
		err = fmt.Errorf("more than %d bytes", limit)
	}
	if err != nil {
		return nil, fmt.Errorf("the store's answer cannot be read: %w", err)
	}
	return body, nil
}
