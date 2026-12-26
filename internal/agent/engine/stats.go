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
	used := *b.Memory.Usage
	// v1 has both names, and there inactive_file is without the groups below.
	cache, v1 := b.Memory.Stats["total_inactive_file"]
	if !v1 {
		cache = b.Memory.Stats["inactive_file"]
	}
	if cache < used {
		used -= cache
	}
	return Stats{Measured: true, At: b.Read.Time, MemoryUsed: int64(used), MemoryLimit: int64(b.Memory.Limit)}
}
