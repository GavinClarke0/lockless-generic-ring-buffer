package locklessgenericringbuffer

import (
	"fmt"
	"runtime"
	"sync"
	"testing"
	"time"
)

func allStrategies() map[string]func() WaitStrategy {
	return map[string]func() WaitStrategy{
		"BusySpin": func() WaitStrategy { return BusySpin{} },
		"Yielding": func() WaitStrategy { return Yielding{Spins: 64} },
		"Sleeping": func() WaitStrategy { return Sleeping{Spins: 64, Yields: 16, Sleep: 10 * time.Microsecond} },
		"Blocking": func() WaitStrategy { return NewBlocking(64, 16) },
	}
}

// Every strategy, every read/write style, several consumers, tiny buffer so both sides
// block constantly.
func TestStrategiesBroadcast(t *testing.T) {
	for name, mk := range allStrategies() {
		t.Run(name, func(t *testing.T) {
			if name == "BusySpin" && runtime.GOMAXPROCS(0) < 5 {
				t.Skip("BusySpin needs a P per spinning goroutine")
			}
			defer failIfDeadLock(t, 30*time.Second)()
			const total = 200_000
			buffer, _ := CreateBuffer[int](8, 4, WithWaitStrategy(mk()))
			readers := []func(c *Consumer[int], want int) int{
				func(c *Consumer[int], want int) int { // Get
					if v := c.Get(); v != want {
						t.Errorf("Get: got %d want %d", v, want)
					}
					return 1
				},
				func(c *Consumer[int], want int) int { // Peek / Release
					if v := *c.Peek(); v != want {
						t.Errorf("Peek: got %d want %d", v, want)
					}
					c.Release()
					return 1
				},
				func(c *Consumer[int], want int) int { // GetBatch
					var dst [5]int
					n := c.GetBatch(dst[:min(5, total-want)])
					for i, v := range dst[:n] {
						if v != want+i {
							t.Errorf("GetBatch: got %d want %d", v, want+i)
						}
					}
					return n
				},
			}
			var wg sync.WaitGroup
			for _, read := range readers {
				c, _ := buffer.CreateConsumer()
				wg.Add(1)
				go func() {
					defer wg.Done()
					for i := 0; i < total; {
						i += read(c, i)
					}
				}()
			}
			batch := make([]int, 0, 3)
			for i := 0; i < total; {
				switch i % 3 {
				case 0:
					buffer.Write(i)
					i++
				case 1:
					*buffer.Claim() = i
					buffer.Publish()
					i++
				default:
					batch = batch[:0]
					for j := 0; j < 3 && i < total; j++ {
						batch = append(batch, i)
						i++
					}
					buffer.WriteBatch(batch)
				}
			}
			wg.Wait()
		})
	}
}

// A parked consumer must wake when a value arrives, and a parked producer when space
// frees up.
func TestBlockingWakes(t *testing.T) {
	defer failIfDeadLock(t, 5*time.Second)()
	buffer, _ := CreateBuffer[int](2, 1, WithWaitStrategy(NewBlocking(0, 0)))
	c, _ := buffer.CreateConsumer()

	got := make(chan int)
	go func() { got <- c.Get() }()
	time.Sleep(50 * time.Millisecond) // let it park
	buffer.Write(42)
	if v := <-got; v != 42 {
		t.Fatalf("got %d", v)
	}

	buffer.Write(1)
	buffer.Write(2) // full
	wrote := make(chan struct{})
	go func() { buffer.Write(3); close(wrote) }()
	time.Sleep(50 * time.Millisecond)
	select {
	case <-wrote:
		t.Fatal("Write did not block on a full buffer")
	default:
	}
	c.Get() // publishes our position before it next blocks, or every interval (1 here)
	<-wrote
	if c.Get() != 2 || c.Get() != 3 {
		t.Fatal("wrong values after wake")
	}
}

func TestZeroCopyLargeStruct(t *testing.T) {
	type big struct {
		id      int
		payload [32]int
	}
	buffer, _ := CreateBuffer[big](4, 1)
	c, _ := buffer.CreateConsumer()
	for i := 0; i < 100; i++ {
		p := buffer.Claim()
		p.id = i
		for j := range p.payload {
			p.payload[j] = i * j
		}
		buffer.Publish()
		v := c.Peek()
		if v.id != i || v.payload[31] != i*31 {
			t.Fatalf("got %d", v.id)
		}
		if c.Peek() != v {
			t.Fatal("second Peek returned a different slot")
		}
		c.Release()
	}
	if c.TryPeek() != nil {
		t.Fatal("TryPeek on empty buffer returned a value")
	}
	for i := 0; i < 4; i++ {
		if buffer.TryClaim() == nil {
			t.Fatal("TryClaim failed with space available")
		}
		buffer.Publish()
	}
	if buffer.TryClaim() != nil {
		t.Fatal("TryClaim succeeded on a full buffer")
	}
}

func TestMisusePanics(t *testing.T) {
	expectPanic := func(name string, f func()) {
		t.Helper()
		defer func() {
			if recover() == nil {
				t.Errorf("%s did not panic", name)
			}
		}()
		f()
	}
	buffer, _ := CreateBuffer[int](2, 1)
	c, _ := buffer.CreateConsumer()
	expectPanic("Release without Peek", c.Release)
	buffer.Write(1)
	buffer.Write(2)
	expectPanic("Publish into a full buffer", buffer.Publish)
}

func TestNoAllocations(t *testing.T) {
	for name, mk := range allStrategies() {
		buffer, _ := CreateBuffer[int](64, 2, WithWaitStrategy(mk()))
		c, _ := buffer.CreateConsumer()
		dst := make([]int, 8)
		src := []int{1, 2, 3, 4, 5, 6, 7, 8}
		allocs := testing.AllocsPerRun(1000, func() {
			buffer.Write(1)
			c.Get()
			*buffer.Claim() = 2
			buffer.Publish()
			_ = *c.Peek()
			c.Release()
			buffer.WriteBatch(src)
			for got := 0; got < len(src); {
				got += c.GetBatch(dst)
			}
			c.TryGet()
		})
		if allocs != 0 {
			t.Errorf("%s: %v allocations per round", name, allocs)
		}
	}
}

// Consumers joining while the producer races ahead with batches must start on a batch
// boundary (never mid-batch) and never be lapped.
func TestJoinDuringBatches(t *testing.T) {
	defer failIfDeadLock(t, 20*time.Second)()
	buffer, _ := CreateBuffer[uint64](16, 8)
	const total = 300_000
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		batch := make([]uint64, 0, 7)
		for i := uint64(1); i <= total; {
			batch = batch[:0]
			for j := 0; j < int(i%7)+1 && i <= total; j++ {
				batch = append(batch, i)
				i++
			}
			buffer.WriteBatch(batch)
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
				prev := uint64(0)
				for n := 0; n < 500; {
					v, ok := c.TryGet()
					if !ok {
						select {
						case <-stop:
							n = 500
						default:
							runtime.Gosched()
						}
						continue
					}
					if prev != 0 && v != prev+1 {
						t.Errorf("gap: got %d after %d", v, prev)
					}
					prev, n = v, n+1
				}
				c.Remove()
			}
		}()
	}
	wg.Wait()
}

func ExampleRingBuffer_Claim() {
	type order struct {
		id    int
		price float64
	}
	buffer, _ := CreateBuffer[order](1024, 1, WithWaitStrategy(NewBlocking(64, 16)))
	consumer, _ := buffer.CreateConsumer()

	o := buffer.Claim() // build the value in place: no copy
	o.id, o.price = 1, 99.5
	buffer.Publish()

	p := consumer.Peek() // read it in place: no copy
	fmt.Println(p.id, p.price)
	consumer.Release()
	// Output: 1 99.5
}
