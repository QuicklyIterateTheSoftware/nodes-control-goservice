package engine

import (
	"bytes"
	"cmp"
	"encoding/json"
	"io"
	"net/netip"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Ignoring is what a comparison of two specifications leaves out.
type Ignoring struct {
	// Env are names of variables, ContainerLabels names of labels of the containers.
	Env, ContainerLabels []string
	// Image leaves out the image's name: for when the content of both images is known to be the same (Image.ContentKey).
	Image bool
	// Placement leaves out where the tasks may run: Swarm lets a task run on whose node fits the new one, with the old template.
	Placement bool
	// Health is the health check of the image, its zero value when it has none; nil when that is not known. Docker takes the image's number where a service says none or 0,
	// and its own default where the image has none either. When that is known, a number that is written out and one that comes out the same are no difference.
	Health *HealthCheck
}

// SameTasks says whether two specifications ask for the same tasks: SameTemplate for their templates, and the same ports. The ports count because Swarm
// replaces the tasks for another EndpointSpec too. Name, labels, replicas and the way of updating are no part of a task.
func SameTasks(a, b ServiceDocument, but Ignoring) bool {
	one, ok1 := decodeAny(a.EndpointSpec())
	two, ok2 := decodeAny(b.EndpointSpec())
	return ok1 && ok2 && reflect.DeepEqual(endpoint(one), endpoint(two)) && SameTemplate(a.TaskTemplate(), b.TaskTemplate(), but)
}

// SameTemplate says whether two TaskTemplates ask for the same tasks, so that nothing has to be replaced. It never takes different ones for the same.
//
// Swarm itself is stricter: it replaces tasks when anything of the two is written differently, be it the order of the variables or {} instead of nothing. So whoever finds two
// to be the same and wants the tasks to run on has to send back the template that the service HAS, not the other one. (Swarm is more lenient in one thing: when only
// the placement differs, it leaves a task whose node fits. Here that is a difference.)
//
// These are the same:
//   - null, {} and [] as the value of a field, and no such field;
//   - what Docker fills in, and no such field: Runtime container, Isolation default, ForceUpdate 0;
//   - what Swarm takes when nothing is given, and no such field: StopGracePeriod 10 s, and of the RestartPolicy Condition any, Delay 5 s, MaxAttempts 0 and Window 0;
//     bind propagation rprivate; an Init that is missing is NOT false, as the daemon may have another default;
//   - 0, false and "" in the fields where Docker itself leaves them out: limits, the numbers of the health check, TTY, ReadOnly, User and others;
//   - Env in another order, as long as the values of one name keep theirs; Mounts, Secrets, Configs, Networks, their Aliases, Placement.Constraints, Groups,
//     CapabilityAdd, CapabilityDrop and Ulimits in another order; "a==b" and "a == b" in a constraint; NET_ADMIN and CAP_NET_ADMIN;
//   - a mount's Consistency, which Docker drops;
//   - with Ignoring.Health, a number of the health check that is left out, and the one that Docker takes then;
//   - with Ignoring.Image, the platforms of the image in the Placement, which the docker command writes down when it asks the registry.
//
// Everything else counts as it is written. The order counts for Command, Args, the DNS servers, Hosts and the test of the health check. The targets of networks
// and secrets are compared as given: a service that Docker shows has the IDs of its networks, so the other side needs IDs too, not names.
func SameTemplate(a, b json.RawMessage, but Ignoring) bool {
	one, ok1 := decodeAny(a)
	two, ok2 := decodeAny(b)
	return ok1 && ok2 && reflect.DeepEqual(template(one, but), template(two, but))
}

// decodeAny reads a document with its numbers as they are written. Nothing at all is null.
func decodeAny(raw []byte) (any, bool) {
	if len(raw) == 0 {
		return nil, true
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if dec.Decode(&v) != nil {
		return nil, false
	}
	_, err := dec.Token()
	return v, err == io.EOF
}

// compact takes out the fields without a value. Elements of lists stay, since their place counts.
func compact(v any) any {
	switch v := v.(type) {
	case map[string]any:
		for name, value := range v {
			if value = compact(value); value == nil {
				delete(v, name)
			} else {
				v[name] = value
			}
		}
		if len(v) == 0 {
			return nil
		}
		return v
	case []any:
		for i := range v {
			if inner := compact(v[i]); inner != nil {
				v[i] = inner
			}
		}
		if len(v) == 0 {
			return nil
		}
		return v
	}
	return v
}

// numbers are what Docker takes for the numbers that a service leaves out, as they are written. Of an image that is not known they are 0.
func (h *HealthCheck) numbers() map[string]any {
	out := map[string]any{"Interval": zero, "Timeout": zero, "StartPeriod": zero, "StartInterval": zero, "Retries": zero}
	if h == nil {
		return out
	}
	write := func(n int64) any { return json.Number(strconv.FormatInt(n, 10)) }
	for name, d := range map[string]time.Duration{"Interval": cmp.Or(h.Interval, 30*time.Second), "Timeout": cmp.Or(h.Timeout, 30*time.Second), "StartPeriod": h.StartPeriod,
		"StartInterval": cmp.Or(h.StartInterval, 5*time.Second)} {
		out[name] = write(int64(d))
	}
	out["Retries"] = write(int64(cmp.Or(h.Retries, 3)))
	return out
}

type object = map[string]any

// of gives an object within another one; a nil one can be read and deleted from.
func of(v any, path ...string) object {
	o, _ := v.(object)
	for _, name := range path {
		o, _ = o[name].(object)
	}
	return o
}

func each(v any, do func(o object)) {
	list, _ := v.([]any)
	for _, one := range list {
		if o := of(one); o != nil {
			do(o)
		}
	}
}

// without deletes a field that has one of these values.
func without(o object, name string, defaults ...any) {
	if v, ok := o[name]; ok && slices.Contains(defaults, any(scalar(v))) {
		delete(o, name)
	}
}

// scalar is what can be compared; anything else is itself no default.
func scalar(v any) any {
	switch v.(type) {
	case string, bool, json.Number:
		return v
	}
	return struct{}{}
}

const zero = json.Number("0")

func template(v any, but Ignoring) any {
	root := of(v)
	if root == nil {
		return v
	}
	without(root, "Runtime", "", "container")
	without(root, "ForceUpdate", zero)

	c := of(root, "ContainerSpec")
	without(c, "Isolation", "", "default")
	for _, name := range []string{"Hostname", "Dir", "User", "StopSignal"} {
		without(c, name, "")
	}
	for _, name := range []string{"TTY", "OpenStdin", "ReadOnly"} {
		without(c, name, false)
	}
	without(c, "OomScoreAdj", zero)
	without(c, "StopGracePeriod", json.Number("10000000000"))
	for name, number := range but.Health.numbers() {
		without(of(c, "Healthcheck"), name, zero, number)
	}
	without(of(c, "Privileges"), "NoNewPrivileges", false)
	if but.Image {
		delete(c, "Image")
		delete(of(root, "Placement"), "Platforms")
	}
	if but.Placement {
		delete(root, "Placement")
	}
	for _, name := range but.ContainerLabels {
		delete(of(c, "Labels"), name)
	}
	environment(c, but.Env)
	each(c["Mounts"], func(m object) {
		delete(m, "Consistency")
		without(m, "ReadOnly", false)
		if t, _ := m["Type"].(string); t == "" {
			m["Type"] = "bind" // what Docker makes of none
		}
		without(of(m, "BindOptions"), "Propagation", "", "rprivate")
		for _, name := range []string{"NonRecursive", "CreateMountpoint", "ReadOnlyNonRecursive", "ReadOnlyForceRecursive"} {
			without(of(m, "BindOptions"), name, false)
		}
		without(of(m, "VolumeOptions"), "NoCopy", false)
		without(of(m, "VolumeOptions"), "Subpath", "")
	})
	servers, _ := of(c, "DNSConfig")["Nameservers"].([]any)
	for i := range servers {
		if s, ok := servers[i].(string); ok {
			if a, err := netip.ParseAddr(s); err == nil {
				servers[i] = a.String()
			}
		}
	}
	for _, name := range []string{"CapabilityAdd", "CapabilityDrop"} {
		list, _ := c[name].([]any)
		for i := range list {
			if s, ok := list[i].(string); ok {
				list[i] = strings.TrimPrefix(strings.ToUpper(s), "CAP_")
			}
		}
	}
	for _, name := range []string{"Mounts", "Secrets", "Configs", "Groups", "CapabilityAdd", "CapabilityDrop", "Ulimits"} {
		unordered(c, name)
	}

	for _, part := range []string{"Limits", "Reservations"} {
		for _, name := range []string{"NanoCPUs", "MemoryBytes", "Pids"} {
			without(of(root, "Resources", part), name, zero)
		}
	}
	restart := of(root, "RestartPolicy")
	without(restart, "Condition", "", "any")
	without(restart, "Delay", json.Number("5000000000"))
	without(restart, "MaxAttempts", zero)
	without(restart, "Window", zero)

	placement := of(root, "Placement")
	without(placement, "MaxReplicas", zero)
	constraints, _ := placement["Constraints"].([]any)
	for i := range constraints {
		if s, ok := constraints[i].(string); ok {
			constraints[i] = constraint(s)
		}
	}
	unordered(placement, "Constraints")
	each(root["Networks"], func(n object) { unordered(n, "Aliases") })
	unordered(root, "Networks")
	return compact(root)
}

// environment sorts the variables by their names only: which of two with the same name counts depends on the program.
func environment(c object, but []string) {
	list, ok := c["Env"].([]any)
	if !ok {
		return
	}
	name := func(v any) string {
		s, _ := v.(string)
		n, _, _ := strings.Cut(s, "=")
		return n
	}
	list = slices.DeleteFunc(list, func(v any) bool { return slices.Contains(but, name(v)) })
	slices.SortStableFunc(list, func(a, b any) int { return strings.Compare(name(a), name(b)) })
	c["Env"] = list
}

// constraint takes the spaces around the operator away.
func constraint(s string) string {
	for _, operator := range []string{"==", "!="} {
		if key, value, ok := strings.Cut(s, operator); ok {
			return strings.TrimSpace(key) + operator + strings.TrimSpace(value)
		}
	}
	return s
}

// unordered sorts a list by how its elements are written.
func unordered(o object, name string) {
	list, ok := o[name].([]any)
	if !ok {
		return
	}
	written := func(v any) string {
		raw, _ := json.Marshal(compact(v))
		return string(raw)
	}
	slices.SortFunc(list, func(a, b any) int { return strings.Compare(written(a), written(b)) })
}

func endpoint(v any) any {
	o := of(v)
	if o == nil {
		return v
	}
	without(o, "Mode", "", "vip")
	each(o["Ports"], func(p object) {
		without(p, "Name", "")
		without(p, "Protocol", "", "tcp")
		without(p, "PublishMode", "", "ingress")
		without(p, "PublishedPort", zero)
	})
	unordered(o, "Ports")
	return compact(o)
}
