package locklessgenericringbuffer

import (
	"runtime"
	"sync"
	"sync/atomic"
	"time"
)

// Condition is what a blocked Write or Get is waiting for.
type Condition interface {
	// Ready reports whether the caller can proceed. It is cheap and may be called often.
	Ready() bool
}

// WaitStrategy decides how a blocked Write or Get waits: spin, yield, sleep or park.
//
// Wait must not return until cond.Ready() has returned true. It is called by the
// producer and by consumers, possibly concurrently, so it must be safe for concurrent use.
// Built in: BusySpin, Yielding (the default), Sleeping and Blocking.
type WaitStrategy interface {
	Wait(cond Condition)
}

// Signaler is implemented by wait strategies that park goroutines and need waking. If
// the strategy implements it, Signal is called after every publish by the producer and
// every position release by a consumer, so it must be cheap when nobody is waiting.
type Signaler interface {
	Signal()
}

const defaultSpins = 64

// BusySpin polls continuously. Lowest latency, but a blocked goroutine burns a full core
// and, with fewer free Ps than spinning goroutines, can starve the goroutine it is
// waiting for until the scheduler preempts it.
type BusySpin struct{}

func (BusySpin) Wait(cond Condition) {
	for !cond.Ready() {
	}
}

// Yielding polls Spins times, then calls runtime.Gosched between polls. The default.
type Yielding struct {
	Spins int
}

func (y Yielding) Wait(cond Condition) {
	for i := 0; !cond.Ready(); i++ {
		if i >= y.Spins {
			runtime.Gosched()
		}
	}
}

// Sleeping polls Spins times, yields Yields times, then sleeps Sleep between polls.
// Low CPU when idle without any signalling cost on the hot path, at the price of up to
// Sleep extra latency after an idle period.
type Sleeping struct {
	Spins, Yields int
	Sleep         time.Duration
}

func (s Sleeping) Wait(cond Condition) {
	for i := 0; !cond.Ready(); i++ {
		switch {
		case i < s.Spins:
		case i < s.Spins+s.Yields:
			runtime.Gosched()
		default:
			time.Sleep(s.Sleep)
		}
	}
}

// Blocking polls spins times, yields yields times, then parks the goroutine until it is
// signalled, like a channel receive. Idle goroutines use no CPU. Signal costs one atomic
// load per publish while nobody is parked; while someone is parked, every publish takes a
// lock to wake them, so the yield phase keeps busy consumers from parking needlessly.
// Use one Blocking per RingBuffer, created with NewBlocking.
type Blocking struct {
	spins   int
	yields  int
	waiters atomic.Int32
	mu      sync.Mutex
	cond    sync.Cond
}

// NewBlocking returns a Blocking strategy that polls spins times and yields yields
// times before parking.
func NewBlocking(spins, yields int) *Blocking {
	b := &Blocking{spins: spins, yields: yields}
	b.cond.L = &b.mu
	return b
}

func (b *Blocking) Wait(cond Condition) {
	for i := 0; i < b.spins+b.yields; i++ {
		if cond.Ready() {
			return
		}
		if i >= b.spins {
			runtime.Gosched()
		}
	}
	b.mu.Lock()
	// Register before the final check. A publisher either published before this
	// increment (and the check below sees it) or loads waiters > 0 after its publish
	// and takes the lock to broadcast, which cannot happen until we are inside
	// cond.Wait. Either way the wakeup is not lost.
	b.waiters.Add(1)
	for !cond.Ready() {
		b.cond.Wait()
	}
	b.waiters.Add(-1)
	b.mu.Unlock()
}

func (b *Blocking) Signal() {
	if b.waiters.Load() == 0 {
		return
	}
	b.mu.Lock()
	b.cond.Broadcast()
	b.mu.Unlock()
}
