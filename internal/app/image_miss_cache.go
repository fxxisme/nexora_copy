package app

import (
	"sync"
	"time"
)

type imageMissKey struct {
	codex, upload bool
	plan          string
}

type imageMissEntry struct {
	until time.Time
	err   error
}

// A miss with exclusions is specific to one request. Busy slots and SQL
// failures are never cached. A concurrent writer fences late negative reads.
type imageMissCache struct {
	mu      sync.Mutex
	version uint64
	entries map[imageMissKey]imageMissEntry
}

func (m *imageMissCache) invalidate() {
	m.mu.Lock()
	m.version++
	clear(m.entries)
	m.mu.Unlock()
}

func (m *imageMissCache) lookup(key imageMissKey) (uint64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if entry := m.entries[key]; time.Now().Before(entry.until) {
		return m.version, entry.err
	}
	delete(m.entries, key)
	return m.version, nil
}

func (m *imageMissCache) remember(key imageMissKey, version uint64, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if version != m.version {
		return
	}
	if m.entries == nil || len(m.entries) >= 32 {
		m.entries = make(map[imageMissKey]imageMissEntry)
	}
	m.entries[key] = imageMissEntry{time.Now().Add(time.Second), err}
}
