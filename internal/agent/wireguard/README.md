# wireguard

`device/` is a copy of the package `golang.zx2c4.com/wireguard/device`, in the version that `go.mod` requires,
without its tests. `TestTheCopyIsUpstreams` compares it with the module, byte by byte, and knows the changes:

- `queueconstants_default.go` has other sizes, and the packet buffers that all devices of the agent share;
- `pools.go` and `device.go` take the buffers from there;
- `receive.go` and one line of `channels.go` take the buffers of incoming packets from a pool of their own.

**Why a copy.** The sizes are constants, and upstream chooses other ones only for phones. Its buffer for each
packet has 64 KiB, and an offline peer may hold 128 batches of them. With the unchanged library a flood to 20
offline peers took 0.9 to 1.5 GiB within 10 s.

| | Value |
|---|---|
| All packet buffers of all devices | set at the start, from the memory limit (`device.NewBuffers`) |
| One buffer | 2 KiB: a tunnel packet has at most 1500 bytes |
| Waiting for a peer without a session | 2 batches. The agent sends only where an answer came within the last seconds, so almost nothing waits |
| Each queue of a peer, and of the workers | 128 batches |
| Handshakes that wait | 128; from 16 on, WireGuard asks for a cookie, which is its own protection |

**Why there is a smallest number** (`device.MinBuffers`): a reading routine holds a batch that it has read while it
takes buffers for the next one. With fewer than two batches for each of them they can wait for each other for ever.
`TestTheSmallestBuffersStillWork` runs at that number.

`udp/` is the UDP socket for it. Upstream's needs the 64 KiB buffers on Linux, because it lets the kernel join
datagrams (GRO).

To update: raise the version in `go.mod`, copy the non-test files of `device/` over the ones here, make the changes of
`copy_test.go` again, run the tests.
