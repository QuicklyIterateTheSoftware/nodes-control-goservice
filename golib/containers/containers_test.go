package containers

import "testing"

func TestWhatAServiceCanGet(t *testing.T) {
	mb := func(n int64) *int64 { return &n }
	services := []ServiceMemory{{Service: "a", NewPermanentMb: mb(10), NewJobMb: mb(20)}, {Service: "b"}}
	for _, c := range []struct {
		what    string
		node    Node
		service string
		job     bool
		want    int64
	}{
		{"a node that is away", Node{AllotmentsApply: true, Services: services}, "a", true, 0},
		{"before allotments", Node{FreeMemoryMb: mb(30)}, "a", true, 30},
		{"permanent", Node{FreeMemoryMb: mb(30), AllotmentsApply: true, Services: services}, "a", false, 10},
		{"a job", Node{FreeMemoryMb: mb(30), AllotmentsApply: true, Services: services}, "a", true, 20},
		{"without a row", Node{FreeMemoryMb: mb(30), AllotmentsApply: true, Services: services}, "c", true, 0},
		{"without numbers", Node{FreeMemoryMb: mb(30), AllotmentsApply: true, Services: services}, "b", true, 0},
	} {
		if got := c.node.NewContainerMb(c.service, c.job); got != c.want {
			t.Errorf("%s: %d, want %d", c.what, got, c.want)
		}
	}
}
