package locklessgenericringbuffer

import (
	"runtime"
	"sync"
	"testing"
	"time"
)

func TestInvalidSizes(t *testing.T) {
	for _, size := range []uint32{0, 3, 6, 100} {
		if _, err := CreateBuffer[int](size, 1); err != InvalidBufferSize {
			t.Errorf("size %d: got err %v, want InvalidBufferSize", size, err)
		}
	}
	if _, err := CreateBuffer[int](1, 1); err != nil {
		t.Errorf("size 1: unexpected error %v", err)
	}
}

func TestMaxConsumers(t *testing.T) {
	buffer, _ := CreateBuffer[int](4, 2)
	a, _ := buffer.CreateConsumer()
	if _, err := buffer.CreateConsumer(); err != nil {
		t.Fatal(err)
	}
	if _, err := buffer.CreateConsumer(); err != MaxConsumerError {
		t.Fatalf("got %v, want MaxConsumerError", err)
	}
	a.Remove()
	if _, err := buffer.CreateConsumer(); err != nil {
		t.Fatalf("slot not reused after Remove: %v", err)
	}
}

// Regression: the old uint32 indices wrapped after 2^32 messages, after which Get on an
// empty buffer returned stale data instead of blocking.
func TestGetBlocksWhenEmptyAtLargeSequence(t *testing.T) {
	buffer, _ := CreateBuffer[int](16, 2)
	const start = 1<<32 - 8 // just before where uint32 indices used to wrap
	// Fake the history of `start` single writes: each slot's marker is the latest
	// sequence that landed in it.
	for seq := uint64(start - 15); seq <= start; seq++ {
		buffer.slots[seq&buffer.mask].seq.Store(seq)
	}
	buffer.writePos, buffer.gate = start, start+16
	c, _ := buffer.CreateConsumer()
	if c.pos != start {
		t.Fatalf("consumer joined at %d, want %d", c.pos, start)
	}
	for i := 0; i < 32; i++ {
		buffer.Write(i)
		if v := c.Get(); v != i {
			t.Fatalf("got %d want %d", v, i)
		}
	}
	if v, ok := c.TryGet(); ok {
		t.Fatalf("TryGet on empty buffer returned %d", v)
	}
}

// Regression: concurrent CreateConsumer calls could leave a consumer outside the range
// the producer scans, letting the producer overwrite data it had not read.
func TestConcurrentCreateConsumerAllVisible(t *testing.T) {
	for iter := 0; iter < 5000; iter++ {
		buffer, _ := CreateBuffer[int](16, 8)
		var wg sync.WaitGroup
		for g := 0; g < 4; g++ {
			wg.Add(1)
			go func() { defer wg.Done(); buffer.CreateConsumer() }()
		}
		wg.Wait()
		if got := buffer.readerHigh.Load(); got != 4 {
			t.Fatalf("iteration %d: producer scans %d slots, want 4", iter, got)
		}
	}
}

// Regression: the producer only blocked when a consumer was exactly one buffer behind, so
// a consumer further behind was silently lapped.
func TestWriterNeverLapsConsumer(t *testing.T) {
	buffer, _ := CreateBuffer[int](4, 1)
	c, _ := buffer.CreateConsumer()
	for i := 0; i < 4; i++ {
		buffer.Write(i)
	}
	if buffer.TryWrite(99) {
		t.Fatal("TryWrite succeeded on a full buffer")
	}
	wrote := make(chan struct{})
	go func() { buffer.Write(4); close(wrote) }()
	select {
	case <-wrote:
		t.Fatal("Write did not block on a full buffer")
	case <-time.After(50 * time.Millisecond):
	}
	if v := c.Get(); v != 0 {
		t.Fatalf("got %d want 0", v)
	}
	<-wrote
	for want := 1; want <= 4; want++ {
		if v := c.Get(); v != want {
			t.Fatalf("got %d want %d", v, want)
		}
	}
}

// Consumers joining and leaving while the producer runs flat out must each see a
// contiguous, gap-free run of values (they were never lapped).
func TestConsumersJoiningMidStreamAreNeverLapped(t *testing.T) {
	defer failIfDeadLock(t, 20*time.Second)()
	buffer, _ := CreateBuffer[uint64](8, 8)
	const total = 300_000
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := uint64(1); i <= total; i++ {
			buffer.Write(i)
		}
		close(stop)
	}()
	for g := 0; g < 6; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				c, err := buffer.CreateConsumer()
				if err != nil {
					continue
				}
				prev, n := uint64(0), 0
				for n < 1000 {
					v, ok := c.TryGet()
					if !ok {
						select {
						case <-stop:
							c.Remove()
							return
						default:
							runtime.Gosched() // TryGet never yields; don't starve the producer
							continue
						}
					}
					if prev != 0 && v != prev+1 {
						t.Errorf("gap: got %d after %d", v, prev)
						c.Remove()
						return
					}
					prev, n = v, n+1
				}
				c.Remove()
			}
		}()
	}
	wg.Wait()
}

func TestBatchRoundTrip(t *testing.T) {
	defer failIfDeadLock(t, 20*time.Second)()
	buffer, _ := CreateBuffer[int](64, 4)
	const total = 1_000_000
	consumers := make([]*Consumer[int], 3)
	for i := range consumers {
		consumers[i], _ = buffer.CreateConsumer()
	}
	var wg sync.WaitGroup
	for ci, c := range consumers {
		wg.Add(1)
		go func(c *Consumer[int], batch int) {
			defer wg.Done()
			dst := make([]int, batch)
			for want := 0; want < total; {
				n := c.GetBatch(dst)
				if n < 1 || n > batch {
					t.Errorf("GetBatch returned %d", n)
					return
				}
				for _, v := range dst[:n] {
					if v != want {
						t.Errorf("got %d want %d", v, want)
						return
					}
					want++
				}
			}
		}(c, []int{1, 7, 100}[ci])
	}
	src := make([]int, 0, 37)
	for i := 0; i < total; {
		src = src[:0]
		for j := 0; j < 37 && i < total; j++ {
			src = append(src, i)
			i++
		}
		buffer.WriteBatch(src)
	}
	wg.Wait()
}

func TestNoConsumersDoesNotBlock(t *testing.T) {
	defer failIfDeadLock(t, 5*time.Second)()
	buffer, _ := CreateBuffer[int](4, 2)
	for i := 0; i < 100; i++ {
		buffer.Write(i)
	}
	buffer.WriteBatch(make([]int, 100))
}
