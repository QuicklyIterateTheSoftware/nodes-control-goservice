package control_test

import (
	"slices"
	"testing"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
)

func TestTheTwoAddresses(t *testing.T) {
	for base, want := range map[string]struct{ other, domain string }{
		"https://nodes.example.org":             {"https://nodes.public.example.org:8443", "example.org"},
		"https://nodes.example.org:443":         {"https://nodes.public.example.org:8443", "example.org"},
		"https://nodes.public.example.org:8443": {"https://nodes.example.org", "example.org"},
		"https://nodes.public.example.org":      {"https://nodes.example.org", "example.org"},
		"https://nodes.example.org:8444":        {"", "example.org"},
		"https://mynodes.example.org":           {"", ""},
		"https://example.org":                   {"", ""},
		"https://127.0.0.1:8080":                {"", ""},
		"":                                      {"", ""},
	} {
		if other, domain := control.OtherWay(base), control.Domain(base); other != want.other || domain != want.domain {
			t.Errorf("%s: %q of %q", base, other, domain)
		}
	}
	if names := control.Names("https://nodes.example.org"); !slices.Equal(names, []string{"nodes.example.org", "nodes.public.example.org"}) {
		t.Errorf("%q", names)
	}
}
