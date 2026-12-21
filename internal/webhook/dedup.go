package webhook

import (
	"crypto/sha256"
	"sync"
	"time"

	"webhook-bot/internal/config"
)

type dedupKey struct {
	source string
	id     [32]byte
}

type record struct {
	fingerprint [32]byte
	delivered   map[config.Destination]bool
	busy        bool
	expires     time.Time
}

type dedupCache struct {
	mu        sync.Mutex
	entries   map[dedupKey]*record
	ttl       time.Duration
	max       int
	nextSweep time.Time
}

func newDedup(cfg config.Dedup) *dedupCache {
	return &dedupCache{entries: make(map[dedupKey]*record), ttl: cfg.TTL, max: cfg.MaxEntries}
}

type acquireResult int

const (
	acquired acquireResult = iota
	conflict
	busy
	full
)

func (c *dedupCache) acquire(source, id string, fingerprint [32]byte) (dedupKey, *record, acquireResult) {
	key := dedupKey{source, sha256.Sum256([]byte(id))}
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if rec, ok := c.entries[key]; ok {
		if !rec.busy && !now.Before(rec.expires) {
			delete(c.entries, key)
		} else {
			if rec.fingerprint != fingerprint {
				return key, nil, conflict
			}
			if rec.busy {
				return key, nil, busy
			}
			rec.busy = true
			return key, rec, acquired
		}
	}
	if now.After(c.nextSweep) || len(c.entries) >= c.max {
		for k, rec := range c.entries {
			if !rec.busy && !now.Before(rec.expires) {
				delete(c.entries, k)
			}
		}
		c.nextSweep = now.Add(time.Minute)
	}
	if len(c.entries) >= c.max {
		return key, nil, full
	}
	rec := &record{fingerprint: fingerprint, delivered: make(map[config.Destination]bool), busy: true}
	c.entries[key] = rec
	return key, rec, acquired
}

// The request holding a busy record has exclusive access to its deliveries.
// Other requests can inspect its immutable fingerprint but cannot mutate it.
func (c *dedupCache) release(key dedupKey) {
	c.mu.Lock()
	defer c.mu.Unlock()
	rec := c.entries[key]
	rec.expires = time.Now().Add(c.ttl)
	rec.busy = false
}
