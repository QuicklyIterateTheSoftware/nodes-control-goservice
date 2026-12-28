package engine

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// How something differs.
const (
	DifferenceAdded   = "added"
	DifferenceRemoved = "removed"
	DifferenceChanged = "changed"
)

// Difference is one between two specifications. It names what differs, and has no value of it: that could be a secret.
type Difference struct {
	// Field is the path in the specification, like "TaskTemplate.ContainerSpec.Env". That of a mount ends with its type.
	Field string
	// Name is that of the variable, the label or the sysctl, the target of a mount or a network, the file of a secret, the group, the capability, or a port like "53:5353/udp". It is ""
	// for a field that is one thing.
	Name string
	// Change is one of the constants above.
	Change string
	// Tasks says that this alone replaces the tasks.
	Tasks bool
}

// Differences are all between two specifications, by field and name. What comes to the same as SameTemplate has it is none. What the Ignoring leaves out is one, but not of the Tasks:
// so SameTasks holds when no difference is of them. false: one of the two cannot be read.
func Differences(from, to ServiceDocument, but Ignoring) ([]Difference, bool) {
	all := Ignoring{Health: but.Health}
	one, two, oneTasks, twoTasks := map[spot]string{}, map[spot]string{}, map[spot]string{}, map[spot]string{}
	if !from.flatten(one, all, false) || !to.flatten(two, all, false) || !from.flatten(oneTasks, but, true) || !to.flatten(twoTasks, but, true) {
		return nil, false
	}
	var out []Difference
	add := func(at spot, change string) {
		before, had := oneTasks[at]
		after, has := twoTasks[at]
		out = append(out, Difference{Field: at.field, Name: at.name, Change: change, Tasks: had != has || before != after})
	}
	for at, before := range one {
		if after, ok := two[at]; !ok {
			add(at, DifferenceRemoved)
		} else if after != before {
			add(at, DifferenceChanged)
		}
	}
	for at := range two {
		if _, ok := one[at]; !ok {
			add(at, DifferenceAdded)
		}
	}
	slices.SortFunc(out, func(a, b Difference) int {
		return cmp.Or(strings.Compare(a.Field, b.Field), strings.Compare(a.Name, b.Name))
	})
	return out, true
}

// spot is where a value of a specification is.
type spot struct{ field, name string }

// flatten writes each value to where it is: those of the tasks only, or all.
func (d ServiceDocument) flatten(out map[spot]string, but Ignoring, tasks bool) bool {
	v, ok := decodeAny(d)
	root := of(v)
	if !ok || root == nil {
		return false
	}
	root["TaskTemplate"], root["EndpointSpec"] = template(root["TaskTemplate"], but), endpoint(root["EndpointSpec"])
	if tasks {
		root = object{"TaskTemplate": root["TaskTemplate"], "EndpointSpec": root["EndpointSpec"]}
	}
	for _, name := range []string{"UpdateConfig", "RollbackConfig"} {
		u := of(root, name)
		without(u, "FailureAction", "", OnFailurePause)
		without(u, "Order", "", StopFirst)
		without(u, "Monitor", zero, json.Number("5000000000"))
		without(u, "Delay", zero)
		without(u, "MaxFailureRatio", zero)
	}
	flatten(out, "", compact(root))
	return true
}

// byName are the lists whose elements have a name, by their fields.
var byName = map[string]func(v any) spot{
	"TaskTemplate.ContainerSpec.Env": func(v any) spot {
		s, _ := v.(string)
		name, _, _ := strings.Cut(s, "=")
		return spot{"", name}
	},
	"TaskTemplate.ContainerSpec.Mounts": func(v any) spot {
		kind, _ := of(v)["Type"].(string)
		return spot{"." + kind, word(of(v)["Target"])}
	},
	"TaskTemplate.ContainerSpec.Secrets":        func(v any) spot { return spot{"", word(of(v, "File")["Name"])} },
	"TaskTemplate.ContainerSpec.Configs":        func(v any) spot { return spot{"", word(of(v, "File")["Name"])} },
	"TaskTemplate.ContainerSpec.Groups":         func(v any) spot { return spot{"", word(v)} },
	"TaskTemplate.ContainerSpec.CapabilityAdd":  func(v any) spot { return spot{"", word(v)} },
	"TaskTemplate.ContainerSpec.CapabilityDrop": func(v any) spot { return spot{"", word(v)} },
	"TaskTemplate.Networks":                     func(v any) spot { return spot{"", word(of(v)["Target"])} },
	"EndpointSpec.Ports": func(v any) spot {
		p := of(v)
		name := word(p["TargetPort"]) + "/" + cmp.Or(word(p["Protocol"]), "tcp")
		if published := word(p["PublishedPort"]); published != "" {
			name = published + ":" + name
		}
		return spot{"", name}
	},
}

// named are the objects whose fields somebody has named.
var named = []string{"Labels", "TaskTemplate.ContainerSpec.Labels", "TaskTemplate.ContainerSpec.Sysctls"}

func word(v any) string {
	if v == nil {
		return ""
	}
	return fmt.Sprint(v)
}

func flatten(out map[spot]string, field string, v any) {
	write := func(at spot, v any) {
		raw, _ := json.Marshal(v)
		out[at] += string(raw) + "\n"
	}
	switch v := v.(type) {
	case nil:
	case object:
		for name, value := range v {
			switch {
			case slices.Contains(named, field):
				write(spot{field, name}, value)
			case field == "":
				flatten(out, name, value)
			default:
				flatten(out, field+"."+name, value)
			}
		}
	case []any:
		if name := byName[field]; name != nil {
			for _, one := range v {
				at := name(one)
				write(spot{field + at.field, at.name}, one)
			}
			return
		}
		write(spot{field: field}, v)
	default:
		write(spot{field: field}, v)
	}
}
