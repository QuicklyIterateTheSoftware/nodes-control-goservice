package enginetest

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"time"
)

func (e *Engine) getVersion(c call) error {
	e.mu.Lock()
	doc := map[string]any{
		"Platform": map[string]string{"Name": "Docker Engine - Community"}, "Version": e.version, "ApiVersion": e.api.String(), "MinAPIVersion": e.least.String(),
		"Os": "linux", "Arch": "amd64", "KernelVersion": "6.12.0", "GoVersion": "go1.25.4", "GitCommit": "198b5e3", "BuildTime": "2025-11-27T17:35:04.000000000+00:00",
		"Components": []map[string]any{{"Name": "Engine", "Version": e.version, "Details": map[string]string{"ApiVersion": e.api.String()}}},
	}
	e.mu.Unlock()
	answer(c.w, 200, doc)
	return nil
}

func (e *Engine) getInfo(c call) error {
	e.mu.Lock()
	swarm := map[string]any{"NodeID": "", "NodeAddr": "", "LocalNodeState": "inactive", "ControlAvailable": false, "Error": "", "RemoteManagers": nil}
	if e.state != "" {
		swarm["LocalNodeState"], swarm["Error"] = e.state, e.stateError
	} else if e.swarm != "none" {
		swarm["NodeID"], swarm["LocalNodeState"], swarm["ControlAvailable"] = e.local, "active", e.swarm == "manager"
	}
	if err := e.managed(); err != nil && e.swarm == "manager" && e.state == "" {
		swarm["Error"], swarm["Cluster"] = err.Error(), map[string]any{"ID": ""}
	} else if err == nil {
		managers := 0
		for _, n := range e.cluster.nodes {
			if n.Role == "manager" {
				managers++
			}
		}
		swarm["Managers"], swarm["Nodes"], swarm["Cluster"] = managers, len(e.cluster.nodes), map[string]any{"ID": e.swarmID, "Version": map[string]int{"Index": 11},
			"DefaultAddrPool": e.cluster.pools, "SubnetSize": e.cluster.size}
	}
	doc := map[string]any{
		"ID": "6a5ae7f7-9b3c-4d9b-8a7c-000000000000", "ServerVersion": e.version, "Architecture": "x86_64", "OSType": "linux", "CgroupVersion": "2",
		"DockerRootDir": "/var/lib/docker", "CgroupDriver": "systemd", "LiveRestoreEnabled": false, "SecurityOptions": e.security, "Swarm": swarm, "Containers": len(e.containers), "Name": "node", "Warnings": nil,
	}
	e.mu.Unlock()
	answer(c.w, 200, doc)
	return nil
}

func (e *Engine) getSizes(c call) error {
	types := c.r.URL.Query()["type"]
	for _, t := range types {
		if !slices.Contains([]string{"container", "image", "volume", "build-cache"}, t) {
			return refuse(400, "unknown object type: %s", t)
		}
	}
	e.mu.Lock()
	items := []map[string]any{}
	if len(types) == 0 || slices.Contains(types, "volume") {
		for _, v := range e.sortedVolumes() {
			doc := v.document()
			doc["UsageData"] = map[string]int64{"Size": v.size, "RefCount": int64(len(e.mounting(v.name)))}
			items = append(items, doc)
		}
	}
	e.mu.Unlock()
	legacy := map[string]any{"LayersSize": 0, "Images": nil, "Containers": nil, "Volumes": items, "BuildCache": nil}
	if !c.version.atLeast(52) {
		answer(c.w, 200, legacy)
		return nil
	}
	usage := map[string]any{"TotalCount": len(items)}
	doc := map[string]any{"VolumeUsage": usage}
	if c.flag("verbose") {
		usage["Items"] = items
	} else {
		doc["Volumes"] = items
	}
	answer(c.w, 200, doc)
	return nil
}

type actor struct {
	ID         string
	Attributes map[string]string
}

type event struct {
	// The first three are of old versions, until 1.51.
	OldStatus string `json:"status,omitempty"`
	OldID     string `json:"id,omitempty"`
	OldFrom   string `json:"from,omitempty"`

	Type, Action string
	Actor        actor
	Scope        string `json:"scope"`
	Time         int64  `json:"time"`
	TimeNano     int64  `json:"timeNano"`
}

// keptEvents is how many Docker keeps for "since".
const keptEvents = 256

type listener struct {
	want map[string][]string
	in   chan event
}

// emit tells everybody of an event. The lock is held.
func (e *Engine) emit(kind, action, id string, attributes map[string]string) {
	at := e.now()
	ev := event{Type: kind, Action: action, Actor: actor{id, attributes}, Scope: "local", Time: at.Unix(), TimeNano: at.UnixNano()}
	e.events = append(e.events, ev)
	if len(e.events) > keptEvents {
		e.events = e.events[1:]
	}
	for l := range e.listeners {
		if !chosen(l.want, ev) {
			continue
		}
		select {
		case l.in <- ev:
		default: // nobody reads; Docker loses them too
		}
	}
}

// chosen filters as the daemon does: the alternatives of one key, and all keys together.
func chosen(want map[string][]string, ev event) bool {
	exact := func(key, value string) bool { return len(want[key]) == 0 || slices.Contains(want[key], value) }
	prefix := func(key, value string) bool {
		return exact(key, value) || slices.ContainsFunc(want[key], func(w string) bool { return strings.HasPrefix(value, w) })
	}
	action := exact("event", ev.Action)
	if slices.Contains(want["event"], "health_status") || slices.Contains(want["event"], "exec_create") || slices.Contains(want["event"], "exec_start") {
		action = prefix("event", ev.Action)
	}
	if !action || !exact("type", ev.Type) || !exact("scope", ev.Scope) {
		return false
	}
	for _, kind := range []string{"daemon", "container", "volume", "network"} {
		if !prefix(kind, ev.Actor.ID) && !prefix(kind, ev.Actor.Attributes["name"]) {
			return false
		}
	}
	return labelled(want["label"], ev.Actor.Attributes)
}

func (e *Engine) getEvents(c call) error {
	want, err := c.filters()
	if err != nil {
		return err
	}
	since, err := parseUnix(c.query("since"))
	if err != nil {
		return err
	}
	l := &listener{want: want, in: make(chan event, 4096)}
	e.mu.Lock()
	if !since.IsZero() {
		for _, ev := range e.events {
			if ev.TimeNano >= since.UnixNano() && chosen(want, ev) {
				l.in <- ev
			}
		}
	}
	e.listeners[l] = true
	e.mu.Unlock()
	defer func() {
		e.mu.Lock()
		delete(e.listeners, l)
		e.mu.Unlock()
	}()
	c.w.Header().Set("Content-Type", "application/json")
	c.w.WriteHeader(200)
	flush := http.NewResponseController(c.w)
	_ = flush.Flush()
	enc := json.NewEncoder(c.w)
	for {
		select {
		case <-c.r.Context().Done():
			return nil
		case ev := <-l.in:
			if !e.pass(c.r.Context()) {
				return nil
			}
			if !c.version.atLeast(52) && ev.Type == "container" {
				ev.OldStatus, ev.OldID, ev.OldFrom = ev.Action, ev.Actor.ID, ev.Actor.Attributes["image"]
			}
			if enc.Encode(ev) != nil || flush.Flush() != nil {
				return nil
			}
		}
	}
}

// ReloadConfig is an event of the daemon itself, as after systemctl reload docker.
func (e *Engine) ReloadConfig() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.emit("daemon", "reload", "6a5ae7f7-9b3c-4d9b-8a7c-000000000000", map[string]string{"name": "node"})
}

// EmitEvent emits a synthetic Docker event through the normal event filter and stream.
func (e *Engine) EmitEvent(kind, action, id string, attributes map[string]string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.emit(kind, action, id, attributes)
}

// WaitListening waits until so many follow the events: a client knows that it does a moment before it is so.
func (e *Engine) WaitListening(followers int) {
	e.t.Helper()
	for range 2000 {
		e.mu.Lock()
		n := len(e.listeners)
		e.mu.Unlock()
		if n >= followers {
			return
		}
		time.Sleep(time.Millisecond)
	}
	e.t.Error("too few follow the events")
}
