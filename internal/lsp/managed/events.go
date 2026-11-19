package managed

import "sync"

type jobBroker struct {
	mu   sync.Mutex
	next int
	subs map[int]chan JobInfo
}

var jobEvents = &jobBroker{subs: map[int]chan JobInfo{}}

// Subscribe returns managed install job events. Slow subscribers drop
// events instead of blocking an install.
func Subscribe() (<-chan JobInfo, func()) {
	jobEvents.mu.Lock()
	id := jobEvents.next
	jobEvents.next++
	ch := make(chan JobInfo, 16)
	jobEvents.subs[id] = ch
	jobEvents.mu.Unlock()

	cancel := func() {
		jobEvents.mu.Lock()
		if cur, ok := jobEvents.subs[id]; ok {
			delete(jobEvents.subs, id)
			close(cur)
		}
		jobEvents.mu.Unlock()
	}
	return ch, cancel
}

func publishJob(info JobInfo) {
	jobEvents.mu.Lock()
	defer jobEvents.mu.Unlock()
	for _, ch := range jobEvents.subs {
		select {
		case ch <- info:
		default:
		}
	}
}
