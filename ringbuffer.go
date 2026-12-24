// Package locklessgenericringbuffer implements a single-producer, multi-consumer
// broadcast ring buffer: every consumer receives every value written, in order.
//
// Design (in the style of the LMAX Disruptor):
//
//   - Positions are monotonically increasing uint64 sequence numbers, so they never
//     wrap in practice (2^64 writes at 1ns each is ~580 years).
//   - Each slot carries its own publication marker next to its value, so a consumer
//     learns that a value is ready from the same cache line it reads the value from.
//     There is no shared "head" on the hot path.
//   - A marker holds the last sequence of the write that started at that slot: one
//     atomic store publishes a single Write or a whole WriteBatch. A slot only ever
//     holds markers below any sequence a consumer could still be waiting for there, so a
//     stale marker never looks ready.
//   - Every piece of state written on the hot path by different goroutines lives on its
//     own cache line: the producer's private state, each consumer's published position
//     and each consumer's private state.
//   - The producer caches a "gate" (the furthest sequence it may write without
//     overwriting unread data) and only rescans consumer positions when it reaches it.
//   - Consumers publish their position lazily (every few reads, and always before
//     blocking), so the producer's rescans rarely contend with them.
//
// In steady state a Write is one store into a slot plus one atomic store, and a Get is
// one atomic load and one load from the same slot. Neither allocates.
package locklessgenericringbuffer

import (
	"errors"
	"sync/atomic"
)

var (
	MaxConsumerError  = errors.New("max amount of consumers reached cannot create any more")
	InvalidBufferSize = errors.New("buffer must be of size 2^n")
)

// cacheLinePad separates fields written by different goroutines. 128 bytes rather than
// 64 so that adjacent-line hardware prefetchers do not re-introduce false sharing.
type cacheLinePad [128]byte

const (
	slotFree uint32 = iota
	slotJoining
	slotActive
)

// slot is one buffer entry. seq is the publication marker: the last sequence of the
// write that started here (see package doc).
type slot[T any] struct {
	seq atomic.Uint64
	val T
}

// readerSlot is a consumer's published position, on its own cache line. Written only by
// that consumer, read by the producer when it rescans.
type readerSlot struct {
	pos   atomic.Uint64 // last sequence this consumer has released
	state atomic.Uint32
	_     [128 - 12]byte
}

type RingBuffer[T any] struct {
	_ cacheLinePad

	// Immutable after creation, read by everyone.
	slots    []slot[T]
	mask     uint64
	size     uint64
	readers  []readerSlot
	wait     WaitStrategy
	signaler Signaler // nil unless the wait strategy needs to be woken

	_ cacheLinePad

	// Producer-private.
	writePos uint64 // last sequence published
	gate     uint64 // the producer may write any sequence <= gate without rescanning

	_ cacheLinePad

	// readerHigh is one past the highest reader slot ever used; the producer only scans
	// slots below it. It only ever grows.
	readerHigh atomic.Uint32

	_ cacheLinePad
}

// Consumer reads every value written to its RingBuffer after the consumer was created.
// A Consumer must only be used by one goroutine at a time.
type Consumer[T any] struct {
	_ cacheLinePad

	slots       []slot[T]
	mask        uint64
	pos         uint64 // last sequence read
	ready       uint64 // values up to here are known to be published
	publishMask uint64 // publish pos to the producer when pos&publishMask == 0
	slot        *readerSlot
	ring        *RingBuffer[T]

	_ cacheLinePad
}

// Option configures a RingBuffer.
type Option func(*options)

type options struct {
	wait WaitStrategy
}

// WithWaitStrategy sets how blocked Writes and Gets wait. The default is
// Yielding{Spins: 64}.
func WithWaitStrategy(w WaitStrategy) Option {
	return func(o *options) { o.wait = w }
}

// CreateBuffer creates a ring buffer holding size values (a power of two) that supports
// up to maxReaders concurrent consumers.
func CreateBuffer[T any](size uint32, maxReaders uint32, opts ...Option) (*RingBuffer[T], error) {
	if size == 0 || size&(size-1) != 0 {
		return nil, InvalidBufferSize
	}
	o := options{wait: Yielding{Spins: defaultSpins}}
	for _, opt := range opts {
		opt(&o)
	}
	r := &RingBuffer[T]{
		slots:   make([]slot[T], size),
		mask:    uint64(size) - 1,
		size:    uint64(size),
		readers: make([]readerSlot, maxReaders),
		wait:    o.wait,
		gate:    uint64(size),
	}
	r.signaler, _ = o.wait.(Signaler)
	return r, nil
}

// CreateConsumer registers a new consumer. It receives every value written after
// CreateConsumer returns. It is safe to call concurrently with Write and with other
// CreateConsumer and Remove calls.
func (r *RingBuffer[T]) CreateConsumer() (*Consumer[T], error) {
	for i := range r.readers {
		s := &r.readers[i]
		if !s.state.CompareAndSwap(slotFree, slotJoining) {
			continue
		}
		s.pos.Store(r.publishedEnd(0))
		s.state.Store(slotActive)
		for {
			high := r.readerHigh.Load()
			if high > uint32(i) || r.readerHigh.CompareAndSwap(high, uint32(i)+1) {
				break
			}
		}
		// Any rescan that missed this slot happened before the walk below, so its gate is
		// at most (the producer's position then) + size <= pos + size: a consumer starting
		// at pos can never be lapped. The position stored above may be stale; the
		// producer only treats it as more conservative.
		pos := r.publishedEnd(s.pos.Load())
		s.pos.Store(pos)
		return &Consumer[T]{
			slots:       r.slots,
			mask:        r.mask,
			pos:         pos,
			ready:       pos,
			publishMask: publishInterval(r.size) - 1,
			slot:        s,
			ring:        r,
		}, nil
	}
	return nil, MaxConsumerError
}

// Remove unregisters the consumer so it no longer holds back the producer. The consumer
// must not be used after Remove.
func (c *Consumer[T]) Remove() {
	c.slot.state.Store(slotFree)
	if c.ring.signaler != nil {
		c.ring.signaler.Signal()
	}
}

// ---------------------------------------------------------------------------------------
// Producer

// Write publishes value to all consumers, blocking while the slowest consumer is a full
// buffer behind. Only one goroutine may write to a RingBuffer.
func (r *RingBuffer[T]) Write(value T) {
	next := r.writePos + 1
	if next > r.gate {
		r.waitForSpace()
	}
	s := &r.slots[next&r.mask]
	s.val = value
	s.seq.Store(next)
	r.writePos = next
	if r.signaler != nil {
		r.signaler.Signal()
	}
}

// TryWrite is Write without blocking: it reports false, writing nothing, if the buffer
// is full.
func (r *RingBuffer[T]) TryWrite(value T) bool {
	next := r.writePos + 1
	if next > r.gate && !r.refreshGate(next) {
		return false
	}
	s := &r.slots[next&r.mask]
	s.val = value
	s.seq.Store(next)
	r.writePos = next
	if r.signaler != nil {
		r.signaler.Signal()
	}
	return true
}

// Claim returns a pointer to the next slot so a value can be built in place without
// copying, blocking while the buffer is full. The slot holds an old value: overwrite
// every field you rely on. Call Publish to make it visible; do not call Write,
// WriteBatch or Claim in between.
func (r *RingBuffer[T]) Claim() *T {
	next := r.writePos + 1
	if next > r.gate {
		r.waitForSpace()
	}
	return &r.slots[next&r.mask].val
}

// TryClaim is Claim without blocking: it returns nil if the buffer is full.
func (r *RingBuffer[T]) TryClaim() *T {
	next := r.writePos + 1
	if next > r.gate && !r.refreshGate(next) {
		return nil
	}
	return &r.slots[next&r.mask].val
}

// Publish makes the value in the slot returned by the last Claim visible to consumers.
func (r *RingBuffer[T]) Publish() {
	next := r.writePos + 1
	if next > r.gate {
		panic("locklessgenericringbuffer: Publish without a successful Claim")
	}
	r.slots[next&r.mask].seq.Store(next)
	r.writePos = next
	if r.signaler != nil {
		r.signaler.Signal()
	}
}

// WriteBatch publishes values in order, as successive Writes would, but publishes each
// run that fits in the buffer with a single atomic store.
func (r *RingBuffer[T]) WriteBatch(values []T) {
	for len(values) > 0 {
		next := r.writePos + 1
		if next+uint64(len(values))-1 > r.gate {
			// Try to extend the gate to fit the whole batch; block only if nothing fits.
			if !r.refreshGate(next) {
				r.waitForSpace()
			}
		}
		n := min(uint64(len(values)), r.gate-r.writePos)
		for i := uint64(1); i < n; i++ {
			r.slots[(next+i)&r.mask].val = values[i]
		}
		first := &r.slots[next&r.mask]
		first.val = values[0]
		first.seq.Store(next + n - 1) // publishes next..next+n-1
		r.writePos += n
		values = values[n:]
		if r.signaler != nil {
			r.signaler.Signal()
		}
	}
}

// publishedEnd returns the producer's current position, found by following publication
// markers from from, which must be 0 or the last sequence of some write.
//
// The marker in slot (p+1) is the end of the latest write that started at that slot.
// Markers in a slot only increase, and once the write after p has stored a marker >= p+1
// there, it stays >= p+1. So from any write boundary the chain only stops at the end of
// the most recent write. Each hop lands in the producer's latest lap, so it takes at
// most about size hops.
func (r *RingBuffer[T]) publishedEnd(from uint64) uint64 {
	p := from
	for {
		m := r.slots[(p+1)&r.mask].seq.Load()
		if m <= p {
			return p
		}
		p = m
	}
}

// refreshGate rescans consumer positions once and reports whether sequence next may be
// written.
func (r *RingBuffer[T]) refreshGate(next uint64) bool {
	r.gate = r.minReaderPos() + r.size
	return next <= r.gate
}

//go:noinline
func (r *RingBuffer[T]) waitForSpace() {
	if !r.refreshGate(r.writePos + 1) {
		r.wait.Wait(writerReady[T]{r})
	}
}

// writerReady is the Condition a blocked producer waits on. It is a single pointer, so
// converting it to an interface does not allocate.
type writerReady[T any] struct{ r *RingBuffer[T] }

func (w writerReady[T]) Ready() bool { return w.r.refreshGate(w.r.writePos + 1) }

// minReaderPos returns the lowest position of any active consumer, or the producer's own
// position if there are none.
func (r *RingBuffer[T]) minReaderPos() uint64 {
	lowest := r.writePos
	high := r.readerHigh.Load()
	for i := uint32(0); i < high; i++ {
		s := &r.readers[i]
		if s.state.Load() == slotActive {
			if p := s.pos.Load(); p < lowest {
				lowest = p
			}
		}
	}
	return lowest
}

// ---------------------------------------------------------------------------------------
// Consumer

// Get returns the next value, blocking until one is written.
func (c *Consumer[T]) Get() T {
	next := c.pos + 1
	if next > c.ready && !c.poll(next) {
		c.waitForData()
	}
	value := c.slots[next&c.mask].val
	c.advance(next)
	return value
}

// TryGet is Get without blocking: ok is false if no value is available.
func (c *Consumer[T]) TryGet() (value T, ok bool) {
	next := c.pos + 1
	if next > c.ready && !c.poll(next) {
		c.publish(c.pos) // caught up: release everything read so far
		return value, false
	}
	value = c.slots[next&c.mask].val
	c.advance(next)
	return value, true
}

// Peek returns a pointer to the next value without copying it, blocking until one is
// written. The pointer is valid until Release; do not modify the value. Calling Peek
// again before Release returns the same value.
func (c *Consumer[T]) Peek() *T {
	next := c.pos + 1
	if next > c.ready && !c.poll(next) {
		c.waitForData()
	}
	return &c.slots[next&c.mask].val
}

// TryPeek is Peek without blocking: it returns nil if no value is available.
func (c *Consumer[T]) TryPeek() *T {
	next := c.pos + 1
	if next > c.ready && !c.poll(next) {
		c.publish(c.pos)
		return nil
	}
	return &c.slots[next&c.mask].val
}

// Release moves past the value returned by the last Peek, letting the producer reuse its
// slot. The pointer from Peek must not be used afterwards.
func (c *Consumer[T]) Release() {
	next := c.pos + 1
	if next > c.ready {
		panic("locklessgenericringbuffer: Release without a successful Peek")
	}
	c.advance(next)
}

// GetBatch blocks until at least one value is available, then copies as many available
// values as fit into dst and returns how many it copied. They are released to the
// producer with a single atomic store.
func (c *Consumer[T]) GetBatch(dst []T) int {
	if len(dst) == 0 {
		return 0
	}
	next := c.pos + 1
	if next > c.ready && !c.poll(next) {
		c.waitForData()
	}
	// Pick up any further batches already published, up to len(dst).
	want := c.pos + uint64(len(dst))
	for c.ready < want && c.poll(c.ready+1) {
	}
	n := min(uint64(len(dst)), c.ready-c.pos)
	for i := uint64(0); i < n; i++ {
		dst[i] = c.slots[(next+i)&c.mask].val
	}
	c.pos += n
	c.publish(c.pos)
	return int(n)
}

// poll checks the marker of the slot for sequence next (which must be c.ready+1) and
// extends c.ready if it has been published.
func (c *Consumer[T]) poll(next uint64) bool {
	if m := c.slots[next&c.mask].seq.Load(); m >= next {
		c.ready = m
		return true
	}
	return false
}

func (c *Consumer[T]) advance(next uint64) {
	c.pos = next
	if next&c.publishMask == 0 {
		c.publish(next)
	}
}

func (c *Consumer[T]) publish(pos uint64) {
	c.slot.pos.Store(pos)
	if c.ring.signaler != nil {
		c.ring.signaler.Signal()
	}
}

//go:noinline
func (c *Consumer[T]) waitForData() {
	// About to block: publish our position first, or the producer could be waiting on
	// us while we wait on it.
	c.publish(c.pos)
	c.ring.wait.Wait(readerReady[T]{c})
}

// readerReady is the Condition a blocked consumer waits on.
type readerReady[T any] struct{ c *Consumer[T] }

func (r readerReady[T]) Ready() bool { return r.c.poll(r.c.pos + 1) }

// publishInterval is how often (in values read) a consumer publishes its position.
// Publishing every read costs a cache-line transfer to the producer per value; batching
// it means a consumer may hold up to interval-1 already-read slots until its next
// publish. It never deadlocks: a consumer always publishes before it blocks.
func publishInterval(size uint64) uint64 {
	return max(1, min(maxPublishInterval, size/8))
}

const maxPublishInterval = 64
