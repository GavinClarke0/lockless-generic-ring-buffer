# LocklessGenericRingBuffer

LocklessGenericRingBuffer is a single producer, multi reader (broadcast) lockless ring buffer utilizing the new generics available in 
`go 1.22+`. Instead of passing typeless `interface{}` or byte arrays we are able to pass serialized structs between go routines in a type safe manner. 

### What is a lockless ringbuffer ?

A ring buffer, also known as a circular buffer, is a fixed-size buffer that can be efficiently appended to and read from. This implementation allows for multiple goroutines to concurrently read and a single goroutine to write to the buffer without the need for locks, ensuring maximum throughput and minimal latency. 


## Benefits

- [x] Zero Heap Allocations, plus a zero-copy Claim/Peek API
- [x] Cache Friendly as underlying structures are continuous in memory
- [x] 6-18x faster than channels (See Benchmarks)
- [x] Zero Dependencies 

## Requirements
- `golang 1.22.x or above`

## Getting started

**Note: there must be only one writer, and each consumer must only be used by one goroutine at a time.**
Every consumer receives every value written after it was created (broadcast, not work-sharing).

### Install 

```
go get github.com/GavinClarke0/lockless-generic-ring-buffer
```

### Create and Consume 
```go
buffer, _ := CreateBuffer[int](16, 4) // size must be a power of 2; up to 4 consumers

consumer, _ := buffer.CreateConsumer()

for _, value := range []int{1, 2, 3, 4, 5, 6, 7, 8, 9} {
	buffer.Write(value) // blocks while the slowest consumer is a full buffer behind
}

for i := 0; i < 9; i++ {
	_ = consumer.Get() // blocks until a value is available
}
```

### Non-blocking and batch operations
```go
ok := buffer.TryWrite(10)      // false if the buffer is full
v, ok := consumer.TryGet()     // ok is false if nothing is available

buffer.WriteBatch(values)      // one atomic publish per run that fits
n := consumer.GetBatch(dst)    // blocks for at least 1, copies up to len(dst)
```

### Zero copy
Build values in place and read them in place: no copy of `T` on either side. For large
structs this is several times faster than `Write`/`Get` (see benchmarks).
```go
o := buffer.Claim()     // pointer to the next slot (blocks while full); holds an old value
o.ID, o.Price = 1, 99.5 // overwrite every field you rely on
buffer.Publish()

p := consumer.Peek()    // pointer to the next value (blocks until available); read only
handle(p)
consumer.Release()      // p must not be used after this
```
`TryClaim` and `TryPeek` return nil instead of blocking.

### Wait strategies
How a blocked `Write`/`Get` waits is pluggable:
```go
buffer, _ := CreateBuffer[int](1024, 4, WithWaitStrategy(NewBlocking(64, 16)))
```

| Strategy | Idle CPU | Notes |
|---|---|---|
| `BusySpin{}` | 100% per waiter | Lowest latency. Needs a free P per waiting goroutine. |
| `Yielding{Spins: 64}` (default) | high | Spins, then `runtime.Gosched`. |
| `Sleeping{Spins, Yields, Sleep}` | low | Adds up to `Sleep` latency after idle periods. No hot-path cost. |
| `NewBlocking(spins, yields)` | none | Parks like a channel. One atomic load per publish while nobody is parked. |

Implement `WaitStrategy` (and optionally `Signaler`, if you park goroutines) for your own.

### Remove a Consumer
```go
consumer, _ := buffer.CreateConsumer()
consumer.Remove() // the consumer must not be used afterwards
```

## Design

Single producer, multi consumer, in the style of the LMAX Disruptor:

- **Per-slot sequence numbers.** Each slot stores a publication marker next to its value,
  so a consumer learns a value is ready from the same cache line it reads the value
  from. In lock-step hand-off that is one cross-core cache transfer per message instead
  of two, and there is no shared head for consumers to contend on.
- **One store per batch.** A marker holds the *last* sequence of the write that started
  at that slot, so `WriteBatch` publishes a whole run with one atomic store. Markers in a
  slot only increase, so a stale marker never looks ready, and a joining consumer finds
  the writer's position by following markers.
- **No false sharing.** The producer's private state and every consumer's position each
  live on their own (padded) cache line.
- **Cached gate.** The producer only rescans consumer positions when it reaches the
  furthest point it already knows is safe, instead of on every write.
- **Lazy release.** A consumer publishes its position every few reads (and always
  before it blocks), rather than on every read. A consumer may therefore hold back up to
  `min(64, size/8) - 1` already-read slots until its next read.
- **64-bit sequences** that never wrap in practice.
- **Zero allocations** on every read and write operation, with every wait strategy.
  Creating a buffer or consumer allocates once.

Values stay in the buffer until overwritten, so a `T` containing pointers keeps up to
`size` old values reachable by the GC.

**Why not C via cgo?** Measured on the same machine: an *empty* cgo call costs ~28ns,
about 4x a whole `Get`, and a C11 SPSC ring called per operation runs at ~112ns per
message vs ~11ns here. Even crossing into C once per 64-value batch only matches
`WriteBatch`/`GetBatch` (2.4ns vs 2.3ns per message).

### Breaking changes from v0.1.x

- `CreateBuffer` returns `*RingBuffer[T]` and `CreateConsumer` returns `*Consumer[T]`
  (they now carry per-goroutine cached state and must not be copied). Code using `:=`
  compiles unchanged.
- Requires Go 1.22.

Fixed in the redesign: indices wrapping after 2^32 messages (consumers then read stale
data), concurrent `CreateConsumer` calls leaving a consumer invisible to the writer, and
a consumer more than one buffer behind being silently overwritten.

## Benchmarks 

`go test -bench .`. ns per message, lower is better, AMD EPYC 7402P, Go 1.27, pinned to
three cores sharing an L3 (`taskset -c 0-2`, `-cpu 3`), 6 runs each, all ring
differences p=0.002. `chan` with N consumers is one channel per consumer (fan-out), the
channel equivalent of a broadcast.

| Benchmark                | v0.1.2 ring | this ring  | chan  | mutex+cond queue |
|--------------------------|------------:|-----------:|------:|-----------------:|
| Sequential (1 goroutine) |        11.9 |    **7.3** |  42.3 |                  |
| SPSC                     |        81.2 |   **11.0** | 135.6 |             63.8 |
| Broadcast, 2 consumers   |       115.0 |   **10.5** | 103.5 |                  |
| Broadcast, 4 consumers   |       132.9 |   **13.0** | 190.9 |                  |
| Broadcast, 8 consumers   |       211.9 |   **23.7** | 422.7 |                  |
| Batch of 64, 1 consumer  |             |    **2.3** |       |                  |
| Batch of 64, 4 consumers |             |    **4.6** |       |                  |

Large (512-byte) values, SPSC, 6 cores (`taskset -c 0-5`): `Write`/`Get` 137ns,
`Claim`/`Peek` **30ns**, channel 304ns.

Wait strategies, 4-consumer broadcast, 6 cores: BusySpin 43ns, Yielding 41ns,
Sleeping 45ns, Blocking 54ns.

Unpinned on all 48 cores, results depend on whether the scheduler places goroutines on
the same L3: SPSC ~32ns and 8-consumer broadcast ~40ns, vs ~120ns and ~2900ns for
channels.

## Testing 

To run current tests: `go test`

To detect race conditions run with `go test -race`. The suite includes stress tests for
consumers joining and leaving while the writer runs, and should also pass with
`-cpu 1,2,4`. 
