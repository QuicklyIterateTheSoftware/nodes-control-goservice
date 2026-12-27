package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestMerge(t *testing.T) {
	sbom := func(program, components, dependencies string) []byte {
		return []byte(`{"bomFormat":"CycloneDX","serialNumber":"` + program + `","metadata":{"component":{"bom-ref":"` + program + `","name":"n"}},"components":[` + components + `],"dependencies":[` + dependencies + `]}`)
	}
	agent := sbom("agent", `{"bom-ref":"a"},{"bom-ref":"both","name":"first"}`, `{"ref":"agent","dependsOn":["a"]},{"ref":"both"}`)
	relay := sbom("relay", `{"bom-ref":"both","name":"second"},{"bom-ref":"gvisor"}`, `{"ref":"relay","dependsOn":["gvisor"]},{"ref":"both"}`)
	out, err := merge(agent, relay)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		SerialNumber string
		Components   []struct {
			Ref  string `json:"bom-ref"`
			Name string
		}
		Dependencies []struct {
			Ref       string
			DependsOn []string
		}
	}
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatal(err)
	}
	got := ""
	for _, c := range doc.Components {
		got += c.Ref + ":" + c.Name + " "
	}
	for _, d := range doc.Dependencies {
		got += d.Ref + ">" + strings.Join(d.DependsOn, "+") + " "
	}
	if got != "a: both:first relay:n gvisor: agent>a+relay both> relay>gvisor " || doc.SerialNumber != "agent" {
		t.Error(got, doc.SerialNumber)
	}
	if out, err := merge(agent, sbom("agent", `{"bom-ref":"gvisor"}`, "")); err != nil || !strings.Contains(string(out), "gvisor") || strings.Count(string(out), `"agent"`) != 3 {
		t.Errorf("two of one name: %v, %s", err, out)
	}
	if _, err := merge(agent, []byte(`{}`)); err == nil {
		t.Error("an empty one")
	}
}
