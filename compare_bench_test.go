package locklessgenericringbuffer

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

// Per-message benchmarks: b.N is the number of messages, so ns/op is ns per message
// and results are comparable across buffer sizes, consumer counts and implementations.

const benchBufferSize = 1024

var consumerCounts = []int{1, 2, 4, 8}

// BenchmarkSPSC: one producer goroutine, one consumer goroutine.
func BenchmarkSPSC(b *testing.B) {
	b.Run("ring", func(b *testing.B) {
		buffer, _ := CreateBuffer[int](benchBufferSize, 16)
		consumer, _ := buffer.CreateConsumer()
		b.ReportAllocs()
		b.ResetTimer()
		done := make(chan struct{})
		go func() {
			for i := 0; i < b.N; i++ {
				if v := consumer.Get(); v != i {
					panic(fmt.Sprintf("got %d want %d", v, i))
				}
			}
			close(done)
		}()
		for i := 0; i < b.N; i++ {
			buffer.Write(i)
		}
		<-done
	})
	b.Run("chan", func(b *testing.B) {
		ch := make(chan int, benchBufferSize)
		b.ReportAllocs()
		b.ResetTimer()
		done := make(chan struct{})
		go func() {
			for i := 0; i < b.N; i++ {
				if v := <-ch; v != i {
					panic(fmt.Sprintf("got %d want %d", v, i))
				}
			}
			close(done)
		}()
		for i := 0; i < b.N; i++ {
			ch <- i
		}
		<-done
	})
	b.Run("mutex-queue", func(b *testing.B) {
		q := newMutexQueue[int](benchBufferSize)
		b.ReportAllocs()
		b.ResetTimer()
		done := make(chan struct{})
		go func() {
			for i := 0; i < b.N; i++ {
				if v := q.pop(); v != i {
					panic(fmt.Sprintf("got %d want %d", v, i))
				}
			}
			close(done)
		}()
		for i := 0; i < b.N; i++ {
			q.push(i)
		}
		<-done
	})
}

// BenchmarkBroadcast: one producer, N consumers that each receive every message.
// The channel equivalent is one channel per consumer (fan-out).
func BenchmarkBroadcast(b *testing.B) {
	for _, n := range consumerCounts {
		b.Run(fmt.Sprintf("ring/consumers=%d", n), func(b *testing.B) {
			buffer, _ := CreateBuffer[int](benchBufferSize, 16)
			var wg sync.WaitGroup
			for c := 0; c < n; c++ {
				consumer, _ := buffer.CreateConsumer()
				wg.Add(1)
				go func() {
					defer wg.Done()
					for i := 0; i < b.N; i++ {
						if v := consumer.Get(); v != i {
							panic(fmt.Sprintf("got %d want %d", v, i))
						}
					}
				}()
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				buffer.Write(i)
			}
			wg.Wait()
		})
		b.Run(fmt.Sprintf("chan/consumers=%d", n), func(b *testing.B) {
			chans := make([]chan int, n)
			var wg sync.WaitGroup
			for c := range chans {
				ch := make(chan int, benchBufferSize)
				chans[c] = ch
				wg.Add(1)
				go func() {
					defer wg.Done()
					for i := 0; i < b.N; i++ {
						if v := <-ch; v != i {
							panic(fmt.Sprintf("got %d want %d", v, i))
						}
					}
				}()
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				for _, ch := range chans {
					ch <- i
				}
			}
			wg.Wait()
		})
	}
}

// BenchmarkSequential: write then read on one goroutine (no contention, pure overhead).
func BenchmarkSequential(b *testing.B) {
	b.Run("ring", func(b *testing.B) {
		buffer, _ := CreateBuffer[int](benchBufferSize, 16)
		consumer, _ := buffer.CreateConsumer()
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			buffer.Write(i)
			consumer.Get()
		}
	})
	b.Run("chan", func(b *testing.B) {
		ch := make(chan int, benchBufferSize)
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			ch <- i
			<-ch
		}
	})
}

// mutexQueue is a plain bounded FIFO guarded by sync.Mutex + sync.Cond, the
// "obvious" hand-written alternative to a channel.
type mutexQueue[T any] struct {
	mu       sync.Mutex
	notEmpty sync.Cond
	notFull  sync.Cond
	buf      []T
	head     int
	n        int
}

func newMutexQueue[T any](size int) *mutexQueue[T] {
	q := &mutexQueue[T]{buf: make([]T, size)}
	q.notEmpty.L = &q.mu
	q.notFull.L = &q.mu
	return q
}

func (q *mutexQueue[T]) push(v T) {
	q.mu.Lock()
	for q.n == len(q.buf) {
		q.notFull.Wait()
	}
	q.buf[(q.head+q.n)%len(q.buf)] = v
	q.n++
	q.mu.Unlock()
	q.notEmpty.Signal()
}

func (q *mutexQueue[T]) pop() T {
	q.mu.Lock()
	for q.n == 0 {
		q.notEmpty.Wait()
	}
	v := q.buf[q.head]
	q.head = (q.head + 1) % len(q.buf)
	q.n--
	q.mu.Unlock()
	q.notFull.Signal()
	return v
}

// BenchmarkBatch: SPSC and 4-consumer broadcast using WriteBatch/GetBatch. ns/op is still
// per message.
func BenchmarkBatch(b *testing.B) {
	const batch = 64
	for _, n := range []int{1, 4} {
		b.Run(fmt.Sprintf("ring/consumers=%d", n), func(b *testing.B) {
			buffer, _ := CreateBuffer[int](benchBufferSize, 16)
			var wg sync.WaitGroup
			for c := 0; c < n; c++ {
				consumer, _ := buffer.CreateConsumer()
				wg.Add(1)
				go func() {
					defer wg.Done()
					dst := make([]int, batch)
					for i := 0; i < b.N; {
						got := consumer.GetBatch(dst[:min(batch, b.N-i)])
						for _, v := range dst[:got] {
							if v != i {
								panic(fmt.Sprintf("got %d want %d", v, i))
							}
							i++
						}
					}
				}()
			}
			src := make([]int, batch)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; {
				k := min(batch, b.N-i)
				for j := 0; j < k; j++ {
					src[j] = i + j
				}
				buffer.WriteBatch(src[:k])
				i += k
			}
			wg.Wait()
		})
	}
}

type bigMessage struct {
	id      int
	payload [63]int // 512 bytes total
}

// BenchmarkLargeValue: 512-byte values, SPSC. Copying (Write/Get, chan) vs in place
// (Claim/Publish + Peek/Release).
func BenchmarkLargeValue(b *testing.B) {
	b.Run("ring-copy", func(b *testing.B) {
		buffer, _ := CreateBuffer[bigMessage](benchBufferSize, 1)
		consumer, _ := buffer.CreateConsumer()
		done := make(chan struct{})
		b.ReportAllocs()
		b.ResetTimer()
		go func() {
			for i := 0; i < b.N; i++ {
				if v := consumer.Get(); v.id != i {
					panic("bad value")
				}
			}
			close(done)
		}()
		var m bigMessage
		for i := 0; i < b.N; i++ {
			m.id = i
			buffer.Write(m)
		}
		<-done
	})
	b.Run("ring-zerocopy", func(b *testing.B) {
		buffer, _ := CreateBuffer[bigMessage](benchBufferSize, 1)
		consumer, _ := buffer.CreateConsumer()
		done := make(chan struct{})
		b.ReportAllocs()
		b.ResetTimer()
		go func() {
			for i := 0; i < b.N; i++ {
				if consumer.Peek().id != i {
					panic("bad value")
				}
				consumer.Release()
			}
			close(done)
		}()
		for i := 0; i < b.N; i++ {
			buffer.Claim().id = i
			buffer.Publish()
		}
		<-done
	})
	b.Run("chan", func(b *testing.B) {
		ch := make(chan bigMessage, benchBufferSize)
		done := make(chan struct{})
		b.ReportAllocs()
		b.ResetTimer()
		go func() {
			for i := 0; i < b.N; i++ {
				if v := <-ch; v.id != i {
					panic("bad value")
				}
			}
			close(done)
		}()
		var m bigMessage
		for i := 0; i < b.N; i++ {
			m.id = i
			ch <- m
		}
		<-done
	})
}

// BenchmarkWaitStrategy: 4-consumer broadcast under each wait strategy.
func BenchmarkWaitStrategy(b *testing.B) {
	for name, mk := range map[string]func() WaitStrategy{
		"BusySpin": func() WaitStrategy { return BusySpin{} },
		"Yielding": func() WaitStrategy { return Yielding{Spins: 64} },
		"Sleeping": func() WaitStrategy { return Sleeping{Spins: 64, Yields: 16, Sleep: 50 * time.Microsecond} },
		"Blocking": func() WaitStrategy { return NewBlocking(64, 16) },
	} {
		b.Run(name, func(b *testing.B) {
			buffer, _ := CreateBuffer[int](benchBufferSize, 4, WithWaitStrategy(mk()))
			var wg sync.WaitGroup
			for c := 0; c < 4; c++ {
				consumer, _ := buffer.CreateConsumer()
				wg.Add(1)
				go func() {
					defer wg.Done()
					for i := 0; i < b.N; i++ {
						if consumer.Get() != i {
							panic("bad value")
						}
					}
				}()
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				buffer.Write(i)
			}
			wg.Wait()
		})
	}
}
