package app

import (
	"container/list"
	"context"
	"sync"
	"time"
)

// Only the head of each queue attempts a reservation. The lock never covers
// I/O or generation. A release during an attempt leaves one pending wakeup.
type imageFIFO struct {
	mu      sync.Mutex
	lines   map[string]*list.List
	waiting int
}

func (q *imageFIFO) count() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.waiting
}

func (q *imageFIFO) notify(key string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if line := q.lines[key]; line != nil {
		select {
		case line.Front().Value.(chan struct{}) <- struct{}{}:
		default:
		}
	}
}

func (q *imageFIFO) acquire(ctx context.Context, key string, try func() (busy bool, err error)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	wake := make(chan struct{}, 1)
	q.mu.Lock()
	if q.lines == nil {
		q.lines = make(map[string]*list.List)
	}
	line := q.lines[key]
	if line == nil {
		line = list.New()
		q.lines[key] = line
	}
	ticket := line.PushBack(wake)
	q.waiting++
	first := line.Front() == ticket
	q.mu.Unlock()
	defer func() {
		q.mu.Lock()
		defer q.mu.Unlock()
		head := line.Front() == ticket
		line.Remove(ticket)
		q.waiting--
		if line.Len() == 0 {
			delete(q.lines, key)
		} else if head {
			line.Front().Value.(chan struct{}) <- struct{}{}
		}
	}()
	if !first {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-wake:
		}
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if busy, err := try(); !busy || err != nil {
			return err
		}
		// Other processes, expired leases and live config changes cannot signal us.
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-wake:
		case <-time.After(500 * time.Millisecond):
		}
	}
}
