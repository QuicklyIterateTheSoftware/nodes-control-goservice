package enginetest

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

type apiVersion struct{ major, minor int }

func (v apiVersion) String() string         { return fmt.Sprintf("%d.%d", v.major, v.minor) }
func (v apiVersion) atLeast(minor int) bool { return v.major > 1 || v.minor >= minor }
func (v apiVersion) less(w apiVersion) bool { return !w.atMost(v) }
func (v apiVersion) atMost(w apiVersion) bool {
	return v.major < w.major || v.major == w.major && v.minor <= w.minor
}

func parseVersion(s string) (v apiVersion, ok bool) {
	major, minor, ok := strings.Cut(s, ".")
	var e1, e2 error
	v.major, e1 = strconv.Atoi(major)
	v.minor, e2 = strconv.Atoi(minor)
	return v, ok && e1 == nil && e2 == nil
}

// refused is an error of the API.
type refused struct {
	status  int
	message string
}

func (r *refused) Error() string { return r.message }

func refuse(status int, format string, a ...any) error {
	return &refused{status, fmt.Sprintf(format, a...)}
}

// notModified is an answer, not a failure.
var notModified = &refused{status: http.StatusNotModified}

func answer(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

func answerError(w http.ResponseWriter, err error) {
	r := &refused{http.StatusInternalServerError, err.Error()}
	errors.As(err, &r)
	if r.status == http.StatusNotModified {
		w.WriteHeader(r.status)
		return
	}
	answer(w, r.status, map[string]string{"message": r.message})
}

func readBody(r *http.Request, out any) error {
	if kind, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); kind != "application/json" {
		return refuse(400, "unsupported Content-Type header (%s): must be 'application/json'", r.Header.Get("Content-Type"))
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(out); err != nil {
		return refuse(400, "invalid JSON: %v", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return refuse(400, "unexpected content after JSON")
	}
	return nil
}

var versioned = regexp.MustCompile(`^/v([0-9.]+)(/.*)$`)

// call is one request, with its version.
type call struct {
	w       http.ResponseWriter
	r       *http.Request
	version apiVersion
	path    string
}

func (c call) query(name string) string { return c.r.URL.Query().Get(name) }

func (c call) flag(name string) bool {
	switch strings.ToLower(strings.TrimSpace(c.query(name))) {
	case "", "0", "no", "false", "none":
		return false
	}
	return true
}

func (e *Engine) serve(w http.ResponseWriter, r *http.Request) {
	if !e.pass(r.Context()) {
		return
	}
	e.mu.Lock()
	c := call{w: w, r: r, version: e.api, path: r.URL.Path}
	least, newest := e.least, e.api
	w.Header().Set("Api-Version", e.api.String())
	w.Header().Set("Server", "Docker/"+e.version+" (linux)")
	e.mu.Unlock()
	if m := versioned.FindStringSubmatch(c.path); m != nil {
		v, ok := parseVersion(m[1])
		if !ok {
			answerError(w, refuse(400, "invalid API version"))
			return
		}
		c.version, c.path = v, m[2]
	}
	e.mu.Lock()
	e.calls = append(e.calls, r.Method+" "+c.path)
	do := func() {}
	for i, m := range e.meanwhile {
		if m.method == r.Method && strings.HasPrefix(c.path, m.path) {
			do = m.do
			e.meanwhile = append(e.meanwhile[:i], e.meanwhile[i+1:]...)
			break
		}
	}
	var fail *failure
	for i, f := range e.failures {
		if f.method == r.Method && strings.HasPrefix(c.path, f.path) {
			fail = f
			e.failures = append(e.failures[:i], e.failures[i+1:]...)
			break
		}
	}
	e.mu.Unlock()
	do()
	switch {
	case c.version.less(least):
		answerError(w, refuse(400, "client version %s is too old. Minimum supported API version is %s, please upgrade your client to a newer version", c.version, least))
	case newest.less(c.version):
		answerError(w, refuse(400, "client version %s is too new. Maximum supported API version is %s", c.version, newest))
	case fail != nil:
		answerError(w, &refused{fail.status, fail.message})
	default:
		if err := e.route(c); err != nil {
			answerError(w, err)
		}
	}
}

// route calls what belongs to the path. An error of it is the answer; after nil it has answered itself.
func (e *Engine) route(c call) error {
	parts := strings.Split(strings.TrimPrefix(c.path, "/"), "/")
	is := func(method string, pattern ...string) bool {
		if c.r.Method != method || len(parts) != len(pattern) {
			return false
		}
		for i, p := range pattern {
			if p != "*" && p != parts[i] || parts[i] == "" {
				return false
			}
		}
		return true
	}
	switch {
	case is("GET", "version"):
		return e.getVersion(c)
	case is("GET", "info"):
		return e.getInfo(c)
	case is("GET", "events"):
		return e.getEvents(c)
	case is("GET", "system", "df"):
		return e.getSizes(c)
	case is("GET", "containers", "json"):
		return e.listContainers(c)
	case is("POST", "containers", "create"):
		return e.createContainer(c)
	case is("GET", "containers", "*", "json"):
		return e.inspectContainer(c, parts[1])
	case is("GET", "containers", "*", "stats"):
		return e.getStats(c, parts[1])
	case is("GET", "containers", "*", "logs"):
		return e.getLogs(c, parts[1])
	case is("POST", "containers", "*", "start"):
		return e.startContainer(c, parts[1])
	case is("POST", "containers", "*", "stop"):
		return e.stopContainer(c, parts[1])
	case is("POST", "containers", "*", "rename"):
		return e.renameContainer(c, parts[1])
	case is("GET", "containers", "*", "top"):
		return e.topContainer(c, parts[1])
	case is("POST", "containers", "*", "update"):
		return e.updateContainer(c, parts[1])
	case is("POST", "containers", "*", "exec"):
		return e.createExec(c, parts[1])
	case is("POST", "containers", "*", "attach"):
		return e.attachContainer(c, parts[1])
	case is("POST", "containers", "*", "resize"):
		return e.resizeContainer(c, parts[1])
	case is("POST", "exec", "*", "start"):
		return e.startExec(c, parts[1])
	case is("POST", "exec", "*", "resize"):
		return e.resizeExec(c, parts[1])
	case is("GET", "exec", "*", "json"):
		return e.inspectExec(c, parts[1])
	case is("DELETE", "containers", "*"):
		return e.removeContainer(c, parts[1])
	case is("POST", "images", "create"):
		return e.pullImage(c)
	case is("GET", "images", "json"):
		return e.listImages(c)
	case c.r.Method == "DELETE" && strings.HasPrefix(c.path, "/images/"):
		return e.deleteImage(c, strings.TrimPrefix(c.path, "/images/"))
	case c.r.Method == "GET" && strings.HasPrefix(c.path, "/images/") && strings.HasSuffix(c.path, "/json"):
		return e.inspectImage(c, strings.TrimSuffix(strings.TrimPrefix(c.path, "/images/"), "/json"))
	case is("GET", "volumes"):
		return e.listVolumes(c)
	case is("POST", "volumes", "create"):
		return e.createVolume(c)
	case is("GET", "volumes", "*"):
		return e.inspectVolume(c, parts[1])
	case is("DELETE", "volumes", "*"):
		return e.removeVolume(c, parts[1])
	case is("GET", "networks"):
		return e.listNetworks(c)
	case is("POST", "networks", "create"):
		return e.createNetwork(c)
	case is("GET", "networks", "*"):
		return e.inspectNetwork(c, parts[1])
	case is("DELETE", "networks", "*"):
		return e.removeNetwork(c, parts[1])
	}
	switch {
	case is("POST", "swarm", "init"):
		return e.initSwarm(c)
	case is("GET", "services"):
		return e.listServices(c)
	case is("POST", "services", "create"):
		return e.createService(c)
	case is("GET", "services", "*"):
		return e.inspectService(c, parts[1])
	case is("POST", "services", "*", "update"):
		return e.updateService(c, parts[1])
	case is("DELETE", "services", "*"):
		return e.removeService(c, parts[1])
	case is("GET", "tasks"):
		return e.listTasks(c)
	case is("GET", "tasks", "*"):
		return e.inspectTask(c, parts[1])
	case is("GET", "tasks", "*", "logs"):
		return e.getTaskLogs(c, parts[1])
	case is("GET", "nodes"):
		return e.listNodes(c)
	case is("GET", "secrets"):
		return e.listSecrets(c)
	case is("POST", "secrets", "create"):
		return e.createSecret(c)
	case is("DELETE", "secrets", "*"):
		return e.removeSecret(c, parts[1])
	case is("GET", "configs"):
		return e.listConfigs(c)
	}
	return refuse(404, "page not found")
}

// filters reads both forms that Docker takes: {"label":{"a":true}} and {"label":["a"]}.
func (c call) filters(known ...string) (map[string][]string, error) {
	raw := c.query("filters")
	out := map[string][]string{}
	if raw == "" {
		return out, nil
	}
	var sets map[string]map[string]bool
	if json.Unmarshal([]byte(raw), &sets) == nil {
		for key, set := range sets {
			for v := range set {
				out[key] = append(out[key], v)
			}
		}
	} else if json.Unmarshal([]byte(raw), &out) != nil {
		return nil, refuse(400, "invalid filter")
	}
	for key := range out {
		found := len(known) == 0
		for _, k := range known {
			found = found || k == key
		}
		if !found {
			return nil, refuse(400, "invalid filter '%s'", key)
		}
	}
	return out, nil
}

// labelled reports whether the labels have all that are wanted, each "name" or "name=value".
func labelled(want []string, labels map[string]string) bool {
	for _, w := range want {
		name, value, exact := strings.Cut(w, "=")
		if v, ok := labels[name]; !ok || exact && v != value {
			return false
		}
	}
	return true
}

func parseUnix(s string) (time.Time, error) {
	if s == "" || s == "0" {
		return time.Time{}, nil
	}
	seconds, fraction, _ := strings.Cut(s, ".")
	sec, err := strconv.ParseInt(seconds, 10, 64)
	if err != nil {
		return time.Time{}, refuse(400, "invalid time %q", s)
	}
	nano, err := strconv.ParseInt((fraction + "000000000")[:9], 10, 64)
	if err != nil {
		return time.Time{}, refuse(400, "invalid time %q", s)
	}
	return time.Unix(sec, nano), nil
}
