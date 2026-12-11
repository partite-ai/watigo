package rt

import (
	"sync"
	"sync/atomic"
)

// Parking for the blob's lock (Mutex in blob/src/platform.rs). A native
// thread that finds the lock held for a while exits to Go (exitWait) and
// blocks here, keyed by the address of the lock's state word, until the
// holder's release exits too (exitWake) and wakes one. As with a futex, park
// blocks only if the word still holds the value the thread saw. It looks
// under parked.mu, which unpark takes after the release has changed the
// word, so a release between the thread's look and its park isn't missed:
// either park sees the new value, or unpark finds the thread queued.
var parked struct {
	mu      sync.Mutex
	waiting map[uintptr][]*Thread
}

// park blocks t until unpark(word), unless the uint32 at word is no longer
// val.
func (t *Thread) park(word uintptr, val uint32) {
	parked.mu.Lock()
	if atomic.LoadUint32((*uint32)(NativePtr(word))) != val {
		parked.mu.Unlock()
		return
	}
	if parked.waiting == nil {
		parked.waiting = make(map[uintptr][]*Thread)
	}
	parked.waiting[word] = append(parked.waiting[word], t)
	parked.mu.Unlock()
	<-t.wake
}

// unpark wakes the thread that has waited longest in park(word), if any.
func unpark(word uintptr) {
	parked.mu.Lock()
	q := parked.waiting[word]
	if len(q) == 0 {
		parked.mu.Unlock()
		return
	}
	t := q[0]
	if len(q) == 1 {
		delete(parked.waiting, word)
	} else {
		parked.waiting[word] = q[1:]
	}
	parked.mu.Unlock()
	t.wake <- struct{}{}
}
