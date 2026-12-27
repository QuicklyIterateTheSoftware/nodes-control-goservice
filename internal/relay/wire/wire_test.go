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
