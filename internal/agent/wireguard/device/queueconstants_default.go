//go:build !android && !ios && !windows

/* SPDX-License-Identifier: MIT
 *
 * Copyright (C) 2017-2025 WireGuard LLC. All Rights Reserved.
 */

package device

import (
	"sync"
	"time"
	"unsafe"

	"golang.zx2c4.com/wireguard/conn"
	"golang.zx2c4.com/wireguard/tun"
)

// CHANGED for the agent of the nodes network (qits-5013): upstream's buffers have 64 KiB each, whatever
// the packet's size, and its queues take thousands of them. ../README.md has the list of changes.
const (
	QueueStagedSize            = 2
	QueueOutboundSize          = 128
	QueueInboundSize           = 128
	QueueHandshakeSize         = 128
	MaxSegmentSize             = 2048 // a tunnel packet of at most 1500 bytes with WireGuard's 32 around it
	PreallocatedBuffersPerPool = 0
)

// BufferBytes is the memory of one packet buffer with what belongs to it in the queues.
const BufferBytes = MaxMessageSize + int(unsafe.Sizeof(QueueInboundElement{})) + 64

// Buffers are the packet buffers of all devices of an agent together, for each direction its own: what waits
// to be sent can never keep an answer out. At the limit a device waits, so packets are lost before it, in the
// kernel's socket buffer or the queue of the tunnel device.
type Buffers struct{ receive, send *WaitPool }

// NewBuffers makes the buffers for each direction. Both numbers must be at least MinBuffers.
func NewBuffers(receive, send int) *Buffers {
	return &Buffers{newBufferPool(receive), newBufferPool(send)}
}

func newBufferPool(most int) *WaitPool {
	return NewWaitPool(uint32(most), func() any { return new([MaxMessageSize]byte) })
}

// Used is how many buffers are in use, for tests.
func (b *Buffers) Used() (receive, send int) {
	used := func(p *WaitPool) int { p.lock.Lock(); defer p.lock.Unlock(); return int(p.count) }
	return used(b.receive), used(b.send)
}

// crowded says that half of the buffers for sending are in use. From then on no packet waits for a session: whoever
// keeps sessions from being made can take half of them, whatever number of peers it is.
func (device *Device) crowded() bool {
	p := device.pool.messageBuffers
	p.lock.Lock()
	defer p.lock.Unlock()
	return p.count > p.max/2
}

// HasSession says that packets for the peer leave at once, and will for some time more. Without a session they wait for one.
func (peer *Peer) HasSession() bool {
	const more = 10 * time.Second
	k := peer.keypairs.Current()
	return k != nil && k.sendNonce.Load() < RekeyAfterMessages && time.Since(k.created) < RejectAfterTime-more
}

// MinBuffers is what devices can hold for long, and what they need beside it to go on: readers is how many
// routines read packets, and each has up to two batches in hand, one read and one to read into. With fewer the
// readers can wait for each other for ever. The queues after them empty without needing a buffer.
func MinBuffers(devices, readers, batch int) int {
	return devices*(QueueHandshakeSize+64) + readers*2*batch + 256
}

var making struct {
	sync.Mutex
	buffers *Buffers
}

// NewDeviceWith is NewDevice with shared buffers. Every device has to be made with it.
func NewDeviceWith(b *Buffers, t tun.Device, bind conn.Bind, log *Logger) *Device {
	making.Lock()
	defer making.Unlock()
	making.buffers = b
	return NewDevice(t, bind, log)
}

func sharedBuffers() (send, receive *WaitPool) { return making.buffers.send, making.buffers.receive }

func (device *Device) GetReceiveBuffer() *[MaxMessageSize]byte {
	return device.pool.receiveBuffers.Get().(*[MaxMessageSize]byte)
}

func (device *Device) PutReceiveBuffer(msg *[MaxMessageSize]byte) {
	device.pool.receiveBuffers.Put(msg)
}
