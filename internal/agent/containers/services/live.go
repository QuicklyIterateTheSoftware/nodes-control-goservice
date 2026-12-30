package services

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
)

func when(at time.Time) *time.Time {
	if at.IsZero() {
		return nil
	}
	return &at
}

// live is what may be shown of a service as Swarm has it. nil when that is too much: a part of it would look like the whole.
func (l *Loop) live(ctx context.Context, s *engine.Service) *control.ServiceLive {
	out := &control.ServiceLive{Labels: map[string]string{}, Image: s.Image, Ports: []control.LivePort{}, Networks: []control.LiveNetwork{}, DNS: s.Spec.DNS(), UpdatedAt: when(s.UpdatedAt)}
	for name, value := range s.Labels {
		if strings.HasPrefix(name, control.PlatformLabels) {
			out.Labels[name] = value
		}
	}
	if s.Replicated {
		n := int(min(s.Replicas, 1<<20))
		out.Replicas = &n
	}
	for _, p := range s.Spec.Ports() {
		if p.Published == 0 { // the endpoint has the one that Swarm chose
			for _, e := range s.Ports {
				if e.Target == p.Target && e.Protocol == p.Protocol && e.Mode == p.Mode {
					p.Published = e.Published
				}
			}
		}
		one := control.LivePort{Target: int(p.Target), Protocol: p.Protocol, Mode: p.Mode}
		if p.Published != 0 {
			n := int(p.Published)
			one.Published = &n
		}
		out.Ports = append(out.Ports, one)
	}
	for _, id := range s.Spec.NetworkIDs() {
		one := control.LiveNetwork{Name: l.networkName(ctx, id)}
		for _, v := range s.VirtualIPs {
			if v.NetworkID == id {
				address := v.Addr.Addr().String()
				one.Address = &address
			}
		}
		out.Networks = append(out.Networks, one)
	}
	if out.DNS == nil {
		out.DNS = []string{}
	}
	out.Mounts = []control.LiveMount{}
	for _, m := range s.Spec.Mounts() {
		out.Mounts = append(out.Mounts, control.LiveMount{Type: m.Type, Source: m.Source, Target: m.Target, ReadOnly: m.ReadOnly})
	}
	raw, err := json.Marshal(out)
	small := err == nil && len(raw) <= control.MaxServiceLive
	l.mu.Lock()
	defer l.mu.Unlock()
	if small {
		delete(l.tooLarge, s.ID)
		return out
	}
	if l.tooLarge[s.ID] != s.Version {
		l.tooLarge[s.ID] = s.Version
		l.log.Warn("the labels, ports and networks of a service are too much to report, so they count as not known", "service", s.Name, "bytes", len(raw), "most", control.MaxServiceLive)
	}
	return nil
}

// networkName is nil when it cannot be read now.
func (l *Loop) networkName(ctx context.Context, id string) *string {
	l.mu.Lock()
	name, ok := l.networks[id]
	l.mu.Unlock()
	if ok {
		return &name
	}
	n, err := l.docker.Network(ctx, id)
	if err != nil || n.Name == "" {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.networks[id] = n.Name
	return &n.Name
}
