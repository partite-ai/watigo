package rt

import (
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// nativeWord is a uint32 outside Go's heap, as the blob's lock words are.
func nativeWord(t *testing.T) (*uint32, uintptr) {
	mem, err := mapMem(pageSize)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { unmapMem(mem) })
	addr := addrOf(mem)
	return (*uint32)(NativePtr(addr)), addr
}

// The blob's Mutex (blob/src/platform.rs), in Go, on park and unpark.
type parkingLock struct {
	state *uint32
	word  uintptr
}

func (l parkingLock) lock(t *Thread) {
	if atomic.CompareAndSwapUint32(l.state, 0, 1) {
		return
	}
	for range 10 {
		if atomic.LoadUint32(l.state) == 0 && atomic.CompareAndSwapUint32(l.state, 0, 1) {
			return
		}
		runtime.Gosched()
	}
	for atomic.SwapUint32(l.state, 2) != 0 {
		t.park(l.word, 2)
	}
}

func (l parkingLock) unlock() {
	if atomic.SwapUint32(l.state, 0) == 2 {
		unpark(l.word)
	}
}

func parkingThread() *Thread { return &Thread{wake: make(chan struct{}, 1)} }

func TestParkValueChanged(t *testing.T) {
	word, addr := nativeWord(t)
	*word = 1
	done := make(chan struct{})
	go func() {
		parkingThread().park(addr, 2)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("park blocked although the word no longer held the value")
	}
}

func TestParkUnpark(t *testing.T) {
	word, addr := nativeWord(t)
	*word = 2
	done := make(chan struct{})
	go func() {
		parkingThread().park(addr, 2)
		close(done)
	}()
	// Unpark only once it's queued: an unpark with nobody waiting is lost.
	for {
		parked.mu.Lock()
		n := len(parked.waiting[addr])
		parked.mu.Unlock()
		if n == 1 {
			break
		}
		runtime.Gosched()
	}
	select {
	case <-done:
		t.Fatal("park returned before unpark")
	case <-time.After(10 * time.Millisecond):
	}
	atomic.StoreUint32(word, 0)
	unpark(addr)
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("unpark didn't wake the parked thread")
	}
	parked.mu.Lock()
	defer parked.mu.Unlock()
	if len(parked.waiting) != 0 {
		t.Fatalf("waiters left: %v", parked.waiting)
	}
}

// Many threads through a lock that parks soon: every increment counts, and
// nobody is left blocked (which a lost wakeup would do, hanging the test).
// The count is outside Go's heap too: the race detector doesn't see the
// ordering that atomics there give.
func TestParkingLock(t *testing.T) {
	const threads, iters = 16, 20000
	state, word := nativeWord(t)
	l := parkingLock{state, word}
	count, _ := nativeWord(t)
	var wg sync.WaitGroup
	for range threads {
		wg.Add(1)
		go func() {
			defer wg.Done()
			th := parkingThread()
			for range iters {
				l.lock(th)
				*count++
				l.unlock()
			}
		}()
	}
	wg.Wait()
	if *count != threads*iters {
		t.Fatalf("count %d, want %d", *count, threads*iters)
	}
}
