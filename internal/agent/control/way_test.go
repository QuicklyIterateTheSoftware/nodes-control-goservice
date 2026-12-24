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

// The same address in every way to write it, and what is none.
func TestOneFormOfAnAddress(t *testing.T) {
	const private, public = "https://nodes.example.org", "https://nodes.public.example.org:8443"
	for raw, want := range map[string]string{
		private: private, public: public,
		"https://Nodes.Public.Example.ORG:8443":      public,
		"HTTPS://NODES.PUBLIC.EXAMPLE.ORG.:08443//":  public,
		"https://nodes.example.org.:443/":            private,
		"https://nodes.example.org:":                 private,
		"https://nodes.public.example.org..:8443":    "",
		"https://nodes..public.example.org:8443":     "",
		"https://nodes.\uff50ublic.example.org:8443": "", // a letter that a resolver turns into p
		"https://nodes\u3002public.example.org:8443": "", // and a dot
		"https://nodes%2Epublic.example.org:8443":    "",
		"https://a@nodes.public.example.org:8443":    "",
		"https://nodes.public.example.org:99999":     "",
		"https://nodes.public.example.org:0":         "",
		"http://nodes.example.org":                   "",
		"https://nodes.example.org/x":                "",
		"https://nodes.example.org?x":                "",
		"nodes.example.org":                          "",
		"https://":                                   "",
		"":                                           "",
	} {
		got, err := control.Clean(raw)
		if got != want || (err == nil) != (want != "") {
			t.Errorf("%s: %q %v", raw, got, err)
		}
	}
	for _, raw := range []string{"https://Nodes.Public.example.org:8443", "https://nodes.PUBLIC.example.org.", "https://nodes.public.example.org..:1"} {
		if !control.Public(raw) || control.OtherWay(raw) != private {
			t.Errorf("%s is not seen as the public address", raw)
		}
	}
}
