package server

import (
	"sync"

	"github.com/gstark/agent-cli-proxy/internal/lease"
)

const (
	defaultEventBufferSize = 500
	subscriberQueueSize    = 64
)

// eventLog is a concurrency-safe ring buffer with non-blocking live fan-out
// for streaming recent and incoming broker request events.
type eventLog struct {
	mu      sync.Mutex
	cap     int
	nextID  uint64
	events  []lease.RequestEvent
	subs    map[uint64]chan lease.RequestEvent
	nextSub uint64
}

func newEventLog(capacity int) *eventLog {
	if capacity <= 0 {
		capacity = defaultEventBufferSize
	}
	return &eventLog{
		cap:    capacity,
		events: make([]lease.RequestEvent, 0, capacity),
		subs:   make(map[uint64]chan lease.RequestEvent),
	}
}

func (l *eventLog) Record(ev lease.RequestEvent) lease.RequestEvent {
	l.mu.Lock()
	l.nextID++
	ev.ID = l.nextID
	if len(l.events) >= l.cap {
		copy(l.events, l.events[1:])
		l.events[len(l.events)-1] = ev
	} else {
		l.events = append(l.events, ev)
	}
	for _, ch := range l.subs {
		select {
		case ch <- ev:
		default:
			// Drop for slow subscribers so tailing never stalls lease issuance.
		}
	}
	l.mu.Unlock()
	return ev
}

func (l *eventLog) Recent(limit int, providerFilter string) []lease.RequestEvent {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.recentLocked(limit, providerFilter)
}

func (l *eventLog) Subscribe(limit int, providerFilter string) ([]lease.RequestEvent, <-chan lease.RequestEvent, func()) {
	l.mu.Lock()
	recent := l.recentLocked(limit, providerFilter)
	l.nextSub++
	subID := l.nextSub
	ch := make(chan lease.RequestEvent, subscriberQueueSize)
	l.subs[subID] = ch
	l.mu.Unlock()

	var once sync.Once
	cancel := func() {
		once.Do(func() {
			l.mu.Lock()
			if c, ok := l.subs[subID]; ok {
				delete(l.subs, subID)
				close(c)
			}
			l.mu.Unlock()
		})
	}
	return recent, ch, cancel
}

func (l *eventLog) recentLocked(limit int, providerFilter string) []lease.RequestEvent {
	if limit <= 0 {
		return nil
	}
	filtered := make([]lease.RequestEvent, 0, len(l.events))
	for _, ev := range l.events {
		if providerFilter != "" && ev.Provider != providerFilter {
			continue
		}
		filtered = append(filtered, ev)
	}
	if len(filtered) > limit {
		filtered = filtered[len(filtered)-limit:]
	}
	out := make([]lease.RequestEvent, len(filtered))
	copy(out, filtered)
	return out
}
