package wire

import (
	"net/netip"
	"strings"
	"testing"
	"time"
)

func TestStatus(t *testing.T) {
	s := Status{Services: 3, Check: netip.MustParseAddrPort("10.231.7.33:443"), Connected: true, Worked: time.Date(2026, 12, 27, 1, 2, 3, 0, time.UTC), Problem: "one\n\x1b[2Jtwo" + strings.Repeat("ü", 4000)}
	raw := s.Text()
	if !IsStatus(raw) || IsStatus([]byte{0x45, 0}) || IsStatus(nil) || len(raw) > MaxStatus {
		t.Errorf("%d bytes: %s", len(raw), raw)
	}
	got, err := ParseStatus(raw)
	if err != nil || got.Check != s.Check || got.Services != 3 || !got.Worked.Equal(s.Worked) || strings.ContainsAny(got.Problem, "\n\x1b") || len([]rune(got.Problem)) != maxProblem {
		t.Errorf("%+v, %v", got, err)
	}
	if got, err := ParseStatus(Status{}.Text()); err != nil || got != (Status{}) {
		t.Errorf("%+v, %v", got, err)
	}
	if got, err := ParseStatus([]byte(`{"services":-5,"problem":"a\u001bb"}`)); err != nil || got.Services != 0 || got.Problem != "a b" {
		t.Errorf("%+v, %v", got, err)
	}
	for _, bad := range []string{"", "{", `{"check":"x"}`, `{"problem":"` + strings.Repeat("a", MaxStatus) + `"}`} {
		if _, err := ParseStatus([]byte(bad)); err == nil {
			t.Errorf("%.40q is taken", bad)
		}
	}
}

// The addresses of a full network always fit; the names go when they do not.
func TestUploads(t *testing.T) {
	u := Uploads{Mbit: 60, Until: time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC)}
	for i := range 254 {
		u.Nodes = append(u.Nodes, UploadNode{Name: "n", Addr: netip.AddrFrom4([4]byte{100, 97, 0, byte(i)}), At: netip.MustParseAddr("2001:db8:1234:5678:9abc:def0:1234:5678")})
	}
	same := func(name string) {
		t.Helper()
		raw := u.Text()
		got, err := ParseUploads(raw)
		if err != nil || len(raw) > MaxUploads || !IsStatus(raw) || got.Mbit != 60 || !got.Until.Equal(u.Until) || len(got.Nodes) != 254 || got.Nodes[253].Name != name || got.Nodes[253].Addr != u.Nodes[253].Addr {
			t.Errorf("%d bytes, %v, %+v", len(raw), err, got.Nodes[253])
		}
	}
	same("n")
	for i := range u.Nodes {
		u.Nodes[i].Name = strings.Repeat("n", 300)
	}
	same("")
	for _, bad := range []string{`{"mbit":-1}`, `{"mbit":"x"}`, `{"nodes":[{"at":"x"}]}`, ``} {
		if _, err := ParseUploads([]byte(bad)); err == nil {
			t.Errorf("%s is taken", bad)
		}
	}
}
