package engine

import (
	"context"
	"net/http"
	"net/url"
	"time"
)

// Stats is one sample of a container.
type Stats struct {
	// Measured is false when the container does not run: Docker then answers without numbers, not with an error.
	Measured bool
	At       time.Time
	// MemoryUsed is what docker stats shows: the usage without the file cache that the kernel can drop at once.
	MemoryUsed int64
	// MemoryHeld is the usage without every file cache and what else the kernel can take back, as MemAvailable of /proc/meminfo counts it.
	MemoryHeld int64
	// MemoryUnwritten is the part of the file cache that is not in MemoryHeld and has to be written to disk before the kernel can take it back.
	MemoryUnwritten int64
	// MemoryLimit is the machine's memory when the container has none.
	MemoryLimit int64
}

// Stats takes one sample now.
func (c *Client) Stats(ctx context.Context, id string) (Stats, error) {
	const op = "measure container"
	if err := checkName(op, id); err != nil {
		return Stats{}, err
	}
	var doc statsBody
	// Without one-shot Docker would wait a second for another sample.
	_, err := c.call(ctx, c.within(callTimeout), request{op: op, method: http.MethodGet, path: "/containers/" + id + "/stats",
		query: url.Values{"stream": {"false"}, "one-shot": {"true"}}}, maxInspect, &doc)
	if err != nil {
		return Stats{}, err
	}
	return doc.stats(), nil
}

type statsBody struct {
	Read   moment `json:"read"`
	Memory struct {
		Usage *uint64 `json:"usage"`
		Limit uint64  `json:"limit"`
		// Stats are those of the cgroup, with other names in v1 and v2.
		Stats map[string]uint64 `json:"stats"`
	} `json:"memory_stats"`
}

func (b statsBody) stats() Stats {
	if b.Memory.Usage == nil {
		return Stats{}
	}
	// v1 has both names, and there those without total_ are without the groups below.
	prefix := ""
	if _, v1 := b.Memory.Stats["total_inactive_file"]; v1 {
		prefix = "total_"
	}
	inactive, active, slab := b.Memory.Stats[prefix+"inactive_file"], b.Memory.Stats[prefix+"active_file"], b.Memory.Stats["slab_reclaimable"]
	unwritten := b.Memory.Stats["file_dirty"] + b.Memory.Stats["file_writeback"]
	if prefix != "" {
		unwritten = b.Memory.Stats["total_dirty"] + b.Memory.Stats["total_writeback"]
	}
	used, held := *b.Memory.Usage, *b.Memory.Usage
	if inactive < used {
		used -= inactive
	}
	held -= min(held, inactive+active+slab)
	return Stats{Measured: true, At: b.Read.Time, MemoryUsed: int64(used), MemoryHeld: int64(held), MemoryUnwritten: int64(min(unwritten, inactive+active)),
		MemoryLimit: int64(b.Memory.Limit)}
}
