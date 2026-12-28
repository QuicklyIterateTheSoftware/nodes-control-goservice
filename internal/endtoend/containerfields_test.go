package endtoend

import (
	"testing"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine/enginetest"
)

// From the request to Docker, through the real agent and what it says of its abilities.
func TestTmpfsSwapAndSandbox(t *testing.T) {
	w := newWorld(t, "alpha")
	alpha := w.join("alpha", 4000)
	alpha.d.Load("app:1", enginetest.Image{})
	w.ask(201, "PUT", containersPath+"/"+one, request("app:1", 500, map[string]any{"swapMb": 300, "tmpfs": []any{map[string]any{"path": "/go-tmp", "sizeMb": 200}},
		"user": "1001", "dropCapabilities": true, "imageBuilds": true, "processSandbox": true}), nil)
	w.reaches(one, "running", 1)
	c := alpha.of(one)
	h := c.Config.HostConfig
	if h.Memory != 500*mebi || h.MemorySwap != 800*mebi || h.Tmpfs["/go-tmp"] != "rw,exec,nosuid,nodev,mode=1777,size=209715200" || h.ReadonlyPaths == nil || len(h.ReadonlyPaths) != 0 {
		t.Errorf("%+v", h)
	}
	w.ask(200, "PUT", containersPath+"/"+one+"/memory", map[string]any{"memoryMb": 600}, nil)
	w.until("the memory is another, and the swap beside it is not", func() bool {
		h := alpha.of(one).Config.HostConfig
		return h.Memory == 600*mebi && h.MemorySwap == 900*mebi
	})
	if alpha.of(one).ID != c.ID {
		t.Error("it is another container")
	}
}
