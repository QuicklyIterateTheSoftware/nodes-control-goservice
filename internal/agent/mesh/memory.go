package mesh

import (
	"fmt"
	"unsafe"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/wireguard/device"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/wireguard/udp"
)

const (
	// maxGateways is through how many gateways a pair of nodes has a path, and maxTunnels how many WireGuard
	// devices that needs: one for the outside, and one for each gateway that some pair uses. The pairs with one of
	// the first three gateways use the fourth.
	maxGateways = 3
	maxTunnels  = 1 + maxGateways + 1

	batch = udp.Batch
	// MinLimit is the smallest memory limit of an agent.
	MinLimit = 64 << 20
	// room is the least between the soft limit and the limit, for what Go does not count: the kernel's socket
	// buffers, also those of the calls that the agent passes on (at most 4 MiB), and page tables.
	room = 16 << 20
	// base is what the agent needs without packets: the runtime, 253 nodes on every path, and the calls that it passes on.
	base = 35 << 20
)

// Memory is how an agent divides its memory limit.
type Memory struct {
	// Soft is for debug.SetMemoryLimit.
	Soft int64

	receive, send, waiting int
}

// Divide divides a limit in bytes. All tunnels share the buffers, so the limit holds for them together.
func Divide(limit int64) (Memory, error) {
	if limit < MinLimit {
		return Memory{}, fmt.Errorf("a memory limit of %d MiB is too small: the agent needs %d MiB", limit>>20, MinLimit>>20)
	}
	m := Memory{Soft: limit - max(limit/6, room)}
	packets := (m.Soft - base) * 3 / 4
	m.receive = int(min(packets*2/5/int64(device.BufferBytes), 1<<17))
	m.send = int(min(packets*3/10/int64(device.BufferBytes), 1<<17))
	m.waiting = int(min(packets*3/10/int64(unsafe.Sizeof(pkt{})), 1<<16))
	if least := device.MinBuffers(maxTunnels, maxTunnels+1, batch); m.receive < least || m.send < least {
		return Memory{}, fmt.Errorf("%d MiB are too few packet buffers: %d and %d, and %d are needed", limit>>20, m.receive, m.send, least)
	}
	return m, nil
}
