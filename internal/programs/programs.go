// Package programs has the newest release of the nodes' agent in memory, for machines that join: they have no
// credential for the platform's store of artifacts, and this service has one.
//
// So a release of the agent changes nothing here: the image of this service does not contain it.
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
	"regexp"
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

// Programs keeps them.
type Programs struct {
	// Base is the store with its path prefix: https://registry.qits.<domain>/artifacts.
	Base string
	// HTTP sends the service's bearer.
	HTTP *http.Client
	Log  *slog.Logger

	mu  sync.RWMutex
	got map[string]Program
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
			p.Log.WarnContext(ctx, "the agent's newest release cannot be read", "error", err)
		} else if err == nil {
			said = ""
		}
		select {
		case <-ctx.Done():
		case <-time.After(every):
		}
	}
}

// Refresh looks once for newer releases.
func (p *Programs) Refresh(ctx context.Context) error {
	var errs []error
	for _, platform := range Platforms {
		have, _ := p.Get(platform)
		program, err := p.newest(ctx, "nodes-agent-"+platform, have)
		if err != nil {
			errs = append(errs, fmt.Errorf("nodes-agent-%s: %w", platform, err))
			continue
		}
		if program.Version == have.Version {
			continue
		}
		p.mu.Lock()
		if p.got == nil {
			p.got = map[string]Program{}
		}
		p.got[platform] = program
		p.mu.Unlock()
		p.Log.InfoContext(ctx, "a release of the agent", "platform", platform, "version", program.Version, "sha256", program.SHA256)
	}
	return errors.Join(errs...)
}

// A version and a digest go into the script that root runs.
var (
	versions = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,127}$`)
	digests  = regexp.MustCompile(`^sha256:([0-9a-f]{64})$`)
)

// newest is the newest release of name, or have when that is it.
func (p *Programs) newest(ctx context.Context, name string, have Program) (none Program, _ error) {
	version, digest, err := p.List(ctx, name)
	if err != nil || version == have.Version {
		return have, err
	}
	content, err := p.Read(ctx, name, version)
	if err != nil {
		return none, err
	}
	if sum := sha256.Sum256(content); hex.EncodeToString(sum[:]) != digest {
		return none, fmt.Errorf("version %s is not what its digest says", version)
	}
	return Program{Version: version, SHA256: digest, Build: BuildOf(content), Content: content}, nil
}

// List is the newest version of name in the store, and its SHA-256.
func (p *Programs) List(ctx context.Context, name string) (version, sum string, err error) {
	raw, err := p.get(ctx, "/api/repositories/daemons/daemons/"+name+"/versions", maxList)
	if err != nil {
		return "", "", err
	}
	var list struct {
		Versions []struct{ Version, Digest string } // the newest first
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		return "", "", fmt.Errorf("the store's list cannot be read: %w", err)
	}
	if len(list.Versions) == 0 {
		return "", "", errors.New("nothing is released")
	}
	digest := digests.FindStringSubmatch(list.Versions[0].Digest)
	if digest == nil || !versions.MatchString(list.Versions[0].Version) {
		return "", "", errors.New("the store's list has no version with a digest")
	}
	return list.Versions[0].Version, digest[1], nil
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
