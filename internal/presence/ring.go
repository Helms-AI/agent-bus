package presence

import "sync"

// eventRing is a bounded, non-blocking, drop-oldest ring buffer for PresenceEvent
// fan-out so slow subscribers never backpressure publishers or NATS callbacks.
type eventRing struct {
	mu     sync.Mutex
	buf    []PresenceEvent
	head   int
	count  int
	notify chan struct{}
}

func newEventRing(capacity int) *eventRing {
	if capacity <= 0 {
		capacity = DefaultRingCap
	}
	return &eventRing{
		buf:    make([]PresenceEvent, capacity),
		notify: make(chan struct{}, 1),
	}
}

// Push appends ev to the ring, dropping the oldest buffered event if full.
// Returns true if an older event was dropped.
func (r *eventRing) Push(ev PresenceEvent) bool {
	r.mu.Lock()
	dropped := false
	capN := len(r.buf)
	if r.count == capN {
		r.buf[r.head] = ev
		r.head = (r.head + 1) % capN
		dropped = true
	} else {
		tail := (r.head + r.count) % capN
		r.buf[tail] = ev
		r.count++
	}
	r.mu.Unlock()

	select {
	case r.notify <- struct{}{}:
	default:
	}
	return dropped
}

// Pop removes and returns the oldest buffered event, or (zero, false) if empty.
func (r *eventRing) Pop() (PresenceEvent, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.count == 0 {
		return PresenceEvent{}, false
	}
	ev := r.buf[r.head]
	r.buf[r.head] = PresenceEvent{}
	r.head = (r.head + 1) % len(r.buf)
	r.count--
	return ev, true
}

// Notify returns the signal channel notified whenever a new event is pushed.
func (r *eventRing) Notify() <-chan struct{} {
	return r.notify
}
