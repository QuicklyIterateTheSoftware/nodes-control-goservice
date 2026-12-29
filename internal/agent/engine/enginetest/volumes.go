package enginetest

import (
	"maps"
	"net/http"
	"net/netip"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

type volume struct {
	name, driver string
	labels       map[string]string
	created      time.Time
	size         int64
	paths        map[string]bool
	anonymous    bool
	options      map[string]string
	mounted      int // which of the directories at its path it was last mounted on (Engine.replaced)
}

func (v *volume) document() map[string]any {
	return map[string]any{"Name": v.name, "Driver": v.driver, "Labels": v.labels, "Options": v.options, "Scope": "local",
		"Mountpoint": "/var/lib/docker/volumes/" + v.name + "/_data", "CreatedAt": v.created.UTC().Format(time.RFC3339)}
}

func (e *Engine) sortedVolumes() []*volume {
	return slices.SortedFunc(maps.Values(e.volumes), func(a, b *volume) int { return strings.Compare(a.name, b.name) })
}

// mounting are the IDs of the containers that mount a volume, whether they run or not.
func (e *Engine) mounting(name string) []string {
	var ids []string
	for id, c := range e.containers {
		if slices.ContainsFunc(c.mounts(), func(m Mount) bool { return m.Type == "volume" && m.Source == name }) {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids
}

var volumeNames = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]+$`)

// makeVolume makes one, or gives the one that is there. The lock is held.
func (e *Engine) makeVolume(name string, labels map[string]string) (*volume, error) {
	if len(name) == 1 {
		return nil, refuse(400, "create %s: volume name is too short, names should be at least two alphanumeric characters", name)
	}
	if name != "" && !volumeNames.MatchString(name) {
		return nil, refuse(400, `create %s: "%s" includes invalid characters for a local volume name, only "[a-zA-Z0-9][a-zA-Z0-9_.-]" are allowed. If you intended to pass a host directory, use absolute path`, name, name)
	}
	if v := e.volumes[name]; v != nil {
		return v, nil
	}
	v := &volume{name: name, driver: "local", labels: labels, created: e.now(), paths: map[string]bool{}}
	if name == "" {
		v.name, v.anonymous = newID(), true
	}
	e.volumes[v.name] = v
	e.emit("volume", "create", v.name, map[string]string{"driver": v.driver})
	return v, nil
}

func (e *Engine) listVolumes(c call) error {
	want, err := c.filters("dangling", "driver", "label", "name")
	if err != nil {
		return err
	}
	e.mu.Lock()
	var list []map[string]any // null when there are none
	for _, v := range e.sortedVolumes() {
		if labelled(want["label"], v.labels) {
			list = append(list, v.document())
		}
	}
	e.mu.Unlock()
	answer(c.w, 200, map[string]any{"Volumes": list, "Warnings": nil})
	return nil
}

func (e *Engine) createVolume(c call) error {
	var body struct {
		Name, Driver       string
		Labels, DriverOpts map[string]string
	}
	if err := readBody(c.r, &body); err != nil {
		return err
	}
	if body.Driver != "" && body.Driver != "local" {
		return refuse(404, "create %s: error looking up volume plugin %s: plugin %q not found", body.Name, body.Driver, body.Driver)
	}
	e.mu.Lock()
	was := e.volumes[body.Name]
	v, err := e.makeVolume(body.Name, body.Labels)
	if err == nil && was == nil {
		v.options = body.DriverOpts
	}
	var doc map[string]any
	if err == nil {
		doc = v.document()
	}
	e.mu.Unlock()
	if err != nil {
		return err
	}
	answer(c.w, 201, doc)
	return nil
}

func (e *Engine) inspectVolume(c call, name string) error {
	e.mu.Lock()
	v := e.volumes[name]
	if v == nil {
		e.mu.Unlock()
		return refuse(404, "get %s: no such volume", name)
	}
	doc := v.document()
	e.mu.Unlock()
	answer(c.w, 200, doc)
	return nil
}

func (e *Engine) removeVolume(c call, name string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.volumes[name] == nil {
		return refuse(404, "get %s: no such volume", name)
	}
	if users := e.mounting(name); len(users) > 0 {
		return refuse(409, "remove %s: volume is in use - [%s]", name, strings.Join(users, ", "))
	}
	e.dropVolume(name)
	c.w.WriteHeader(http.StatusNoContent)
	return nil
}

func (e *Engine) dropVolume(name string) {
	delete(e.volumes, name)
	e.emit("volume", "destroy", name, map[string]string{"driver": "local"})
}

// VolumeNames are all volumes, sorted.
func (e *Engine) VolumeNames() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Sorted(maps.Keys(e.volumes))
}

// SetVolume says how large a volume is (-1: Docker does not know it), and which directories are in it, for subpaths. Those above them are there too.
func (e *Engine) SetVolume(name string, size int64, paths ...string) {
	e.t.Helper()
	e.mu.Lock()
	defer e.mu.Unlock()
	v := e.volumes[name]
	if v == nil {
		e.t.Errorf("there is no volume %s", name)
		return
	}
	v.size = size
	for _, p := range paths {
		for p = path.Clean(p); p != "." && p != "/"; p = path.Dir(p) {
			v.paths[p] = true
		}
	}
}

// RemoveVolume removes a volume behind the client's back.
func (e *Engine) RemoveVolume(name string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.volumes[name] != nil {
		e.dropVolume(name)
	}
}

func (v *volume) has(sub string) bool {
	return v.paths[filepath.Clean(sub)] || filepath.Clean(sub) == "."
}

type network struct {
	ID              string `json:"Id"`
	Name, Driver    string
	Labels, Options map[string]string
	Internal        bool
	Scope           string
	Attachable      bool
	Ingress         bool
	IPAM            networkPlan

	subnet netip.Prefix
	used   int // of its addresses
	unseen int // so many looks do not find it yet
}

// ShowNetworksLate makes the first looks at each overlay that is made from now on not find it, as Docker does for a moment.
func (e *Engine) ShowNetworksLate(looks int) { e.mu.Lock(); defer e.mu.Unlock(); e.unseen = looks }

type networkPlan struct {
	Driver  string
	Options map[string]string
	Config  []networkRange
}

type networkRange struct {
	Subnet, IPRange, Gateway string `json:",omitempty"`
}

// findNetwork finds by ID, name or the beginning of an ID. The lock is held.
func (e *Engine) findNetwork(term string) *network {
	if n := e.networks[term]; n != nil {
		return n
	}
	for _, n := range e.networks {
		if n.Name == term {
			return n
		}
	}
	for id, n := range e.networks {
		if strings.HasPrefix(id, term) {
			return n
		}
	}
	return nil
}

func (e *Engine) createNetwork(c call) error {
	var body struct {
		Name, Driver    string
		Labels, Options map[string]string
		Internal        bool
		Attachable      bool
		IPAM            *networkPlan
	}
	if err := readBody(c.r, &body); err != nil {
		return err
	}
	if strings.TrimSpace(body.Name) == "" {
		return refuse(400, "invalid name: name is empty")
	}
	if slices.Contains([]string{"bridge", "host", "none", "default"}, body.Name) {
		return refuse(403, "operation is not permitted on predefined %s network ", body.Name)
	}
	if body.Driver == "" {
		body.Driver = "bridge"
	}
	n := &network{ID: newID(), Name: body.Name, Driver: body.Driver, Labels: body.Labels, Options: body.Options, Internal: body.Internal, Attachable: body.Attachable, Scope: "local"}
	if body.IPAM != nil {
		n.IPAM = *body.IPAM
	}
	if len(n.IPAM.Config) > 1 {
		return refuse(501, "the fake knows one subnet of a network")
	}
	for _, r := range n.IPAM.Config {
		p, err := netip.ParsePrefix(r.Subnet)
		if err != nil {
			return refuse(400, "invalid JSON: %v", err)
		}
		if p != p.Masked() {
			return refuse(400, "invalid network config:\ninvalid subnet %s: it should be %s", p, p.Masked())
		}
		n.subnet = p
	}
	e.mu.Lock()
	for _, n := range e.networks {
		if n.Name == body.Name {
			e.mu.Unlock()
			return refuse(409, "network with name %s already exists", body.Name)
		}
	}
	if n.Driver == "overlay" {
		if err := e.managed(); err != nil {
			e.mu.Unlock()
			return err
		}
		n.ID, n.Scope, n.Options, n.unseen = newSwarmID(), "swarm", maps.Clone(body.Options), e.unseen
		if n.Options == nil {
			n.Options = map[string]string{}
		}
		if n.Labels == nil {
			n.Labels = map[string]string{}
		}
		if !n.subnet.IsValid() {
			n.subnet = e.cluster.subnet()
		}
		n.IPAM = plan(n.subnet.String())
		n.Options["com.docker.network.driver.overlay.vxlanid_list"] = strconv.Itoa(4096 + len(e.networks))
	}
	if n.Driver == "bridge" {
		overlaps := func(p netip.Prefix) bool {
			for _, other := range e.networks {
				if other.subnet.IsValid() && other.subnet.Overlaps(p) {
					return true
				}
			}
			return false
		}
		if !n.subnet.IsValid() { // Docker takes the next free one of its pools
			for i := 18; !n.subnet.IsValid() || overlaps(n.subnet); i++ {
				n.subnet = netip.PrefixFrom(netip.AddrFrom4([4]byte{172, byte(i), 0, 0}), 16)
			}
			n.IPAM = plan(n.subnet.String())
		} else if overlaps(n.subnet) {
			e.mu.Unlock()
			return refuse(403, "invalid pool request: Pool overlaps with other one on this address space")
		}
	}
	e.networks[n.ID] = n
	e.emit("network", "create", n.ID, map[string]string{"name": n.Name, "type": n.Driver})
	e.mu.Unlock()
	answer(c.w, 201, map[string]string{"Id": n.ID, "Warning": ""})
	return nil
}

// plan is the IPAM of a network with one subnet.
func plan(subnet string) networkPlan {
	return networkPlan{Driver: "default", Config: []networkRange{{Subnet: subnet, Gateway: netip.MustParsePrefix(subnet).Addr().Next().String()}}}
}

// listNetworks leaves out those of a swarm that does not answer, without a word, as Docker does.
func (e *Engine) listNetworks(c call) error {
	e.mu.Lock()
	all := []network{}
	for _, n := range e.networks {
		if n.Scope != "swarm" || e.managed() == nil {
			all = append(all, *n)
		}
	}
	e.mu.Unlock()
	answer(c.w, 200, all)
	return nil
}

func (e *Engine) inspectNetwork(c call, name string) error {
	e.mu.Lock()
	n := e.findNetwork(name)
	if n != nil && n.Scope == "swarm" && e.managed() != nil {
		n = nil // the answer is the same as when it is not there
	}
	if n != nil && n.unseen > 0 {
		n.unseen--
		n = nil
	}
	e.mu.Unlock()
	if n == nil {
		return refuse(404, "network %s not found", name)
	}
	answer(c.w, 200, n)
	return nil
}

// removeNetwork refuses one that a service or a container that runs has. A stopped container does not keep it.
func (e *Engine) removeNetwork(c call, name string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	n := e.findNetwork(name)
	if n == nil || n.Scope == "swarm" && e.managed() != nil {
		return refuse(404, "network %s not found", name)
	}
	for _, s := range e.cluster.sorted() {
		for _, t := range s.spec.TaskTemplate.Networks {
			if t.Target == n.ID {
				return refuse(400, "rpc error: code = FailedPrecondition desc = network %s is in use by service %s", n.ID, s.id)
			}
		}
	}
	for _, one := range e.sorted() {
		if e.attached(one)[n.Name] != nil && one.state.Running {
			return refuse(403, "error while removing network: network %s has active endpoints (name:%q id:%q)", n.Name, one.name, one.id[:12])
		}
	}
	delete(e.networks, n.ID)
	e.emit("network", "remove", n.ID, map[string]string{"name": n.Name, "type": n.Driver})
	c.w.WriteHeader(204)
	return nil
}

// AddNetwork makes a bridge behind the client's back, with the subnet and the gateway that Docker itself chooses when nobody names them.
func (e *Engine) AddNetwork(name, subnet string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	n := &network{ID: newID(), Name: name, Driver: "bridge", Scope: "local", IPAM: plan(subnet), subnet: netip.MustParsePrefix(subnet)}
	e.networks[n.ID] = n
	e.emit("network", "create", n.ID, map[string]string{"name": n.Name, "type": n.Driver})
}

// RemoveNetwork removes one behind the client's back.
func (e *Engine) RemoveNetwork(name string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if n := e.findNetwork(name); n != nil {
		delete(e.networks, n.ID)
		e.emit("network", "destroy", n.ID, map[string]string{"name": n.Name, "type": n.Driver})
	}
}
