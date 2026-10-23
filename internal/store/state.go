// Package store persists tokenctl's runtime state to an embedded BoltDB file:
// the per-group consumed counters and an append-only audit log of admit /
// deny / throttle / preempt / release events.
//
// The store implements the budget.State contract; budget.NewTree probes for it
// via a type assertion so passing nil (or any value that does not implement
// the contract) degrades gracefully to in-memory mode (used by tests and
// dry-runs).
//
// Layout of the BoltDB file:
//
//	counters bucket   key=group_path           value=json{consumed,window_start}
//	audit    bucket   key=monotonic_id (8B BE) value=json(AuditEvent)
//
// Counter writes are best-effort: the proxy hot path never blocks on disk —
// SaveCounter buffers into an in-memory map and a background flusher commits
// every flushInterval (or on Close). Audit appends are written synchronously
// inside a short bbolt transaction because losing one is a compliance hole.
package store

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	bolt "go.etcd.io/bbolt"

	"github.com/SuperMarioYL/tokenctl/internal/budget"
)

const (
	bucketCounters = "counters"
	bucketAudit    = "audit"

	flushInterval = 2 * time.Second
	openTimeout   = 3 * time.Second
)

// Store is the BoltDB-backed persister.
type Store struct {
	db   *bolt.DB
	path string

	mu      sync.Mutex
	dirty   map[string]counterRecord
	auditID uint64

	stop    chan struct{}
	stopped chan struct{}

	log *slog.Logger
}

// counterRecord is the JSON shape held in the counters bucket.
type counterRecord struct {
	Consumed    int64     `json:"consumed"`
	WindowStart time.Time `json:"window_start"`
}

// ErrLocked reports that the BoltDB file is already held by another process.
// bbolt locks the file exclusively for a read-write open, so a live
// `tokenctl up` makes a second process's open fail (after openTimeout) with a
// bare "timeout"; wrapping it in this sentinel lets the caller say what
// actually happened and what to do about it
// (fix-export-cannot-read-live-store). bbolt's ReadOnly mode does not help —
// it takes LOCK_SH, which an exclusive holder blocks just the same.
var ErrLocked = errors.New("store: database is locked by another process")

// Open creates (or opens) the BoltDB file at path and starts the flusher.
//
// The directory containing path is created if missing. Returns an error when
// the file is held open by another process (bbolt acquires an exclusive flock
// and times out after openTimeout); that case is wrapped in ErrLocked so the
// caller can produce an actionable message.
func Open(path string) (*Store, error) {
	if path == "" {
		return nil, errors.New("store: empty path")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("store: mkdir: %w", err)
	}
	db, err := bolt.Open(path, 0o600, &bolt.Options{Timeout: openTimeout})
	if err != nil {
		if errors.Is(err, bolt.ErrTimeout) {
			return nil, fmt.Errorf("%w: %s is held exclusively by another process (a running `tokenctl up` holds the store open)", ErrLocked, path)
		}
		return nil, fmt.Errorf("store: open %s: %w", path, err)
	}
	if err := db.Update(func(tx *bolt.Tx) error {
		for _, name := range []string{bucketCounters, bucketAudit} {
			if _, berr := tx.CreateBucketIfNotExists([]byte(name)); berr != nil {
				return berr
			}
		}
		return nil
	}); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("store: init buckets: %w", err)
	}

	s := &Store{
		db:      db,
		path:    path,
		dirty:   map[string]counterRecord{},
		stop:    make(chan struct{}),
		stopped: make(chan struct{}),
		log:     slog.Default().With("subsystem", "store"),
	}
	if err := s.loadAuditCursor(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("store: load audit cursor: %w", err)
	}
	go s.flushLoop()
	return s, nil
}

// Path returns the BoltDB file path.
func (s *Store) Path() string { return s.path }

// Close stops the flusher, flushes pending counters, and releases the file.
func (s *Store) Close() error {
	close(s.stop)
	<-s.stopped
	if err := s.flush(); err != nil {
		s.log.Warn("final flush failed", "err", err)
	}
	return s.db.Close()
}

// LoadCounter implements budget.State.
func (s *Store) LoadCounter(group string) (int64, time.Time, error) {
	var rec counterRecord
	var found bool
	err := s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte(bucketCounters))
		if b == nil {
			return nil
		}
		raw := b.Get([]byte(group))
		if raw == nil {
			return nil
		}
		found = true
		return json.Unmarshal(raw, &rec)
	})
	if err != nil {
		return 0, time.Time{}, err
	}
	if !found {
		return 0, time.Time{}, nil
	}
	return rec.Consumed, rec.WindowStart, nil
}

// SaveCounter implements budget.State. Buffers the write into the dirty set;
// the flusher commits to disk on the next tick.
func (s *Store) SaveCounter(group string, consumed int64, windowStart time.Time) error {
	s.mu.Lock()
	s.dirty[group] = counterRecord{Consumed: consumed, WindowStart: windowStart}
	s.mu.Unlock()
	return nil
}

// AppendAudit implements budget.State. Synchronous — audit log integrity beats
// hot-path latency.
func (s *Store) AppendAudit(e budget.AuditEvent) error {
	payload, err := json.Marshal(e)
	if err != nil {
		return fmt.Errorf("store: marshal audit event: %w", err)
	}
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte(bucketAudit))
		if b == nil {
			return errors.New("store: audit bucket missing")
		}
		s.mu.Lock()
		s.auditID++
		id := s.auditID
		s.mu.Unlock()
		key := make([]byte, 8)
		binary.BigEndian.PutUint64(key, id)
		return b.Put(key, payload)
	})
}

// ScanAudit iterates the append-only audit log in insertion order (ascending
// monotonic id) and calls fn for each event. fn returning false stops the scan.
// Used by `tokenctl export` to reconstruct a window's spend from release
// events (feat_cost_export_reconcile). The scan itself takes no lock and does
// not write, but reaching it still requires Open, which bbolt locks exclusively
// — so a separate `tokenctl export` process cannot read the log while a live
// proxy holds the file (fix-export-cannot-read-live-store).
func (s *Store) ScanAudit(fn func(budget.AuditEvent) bool) error {
	if fn == nil {
		return nil
	}
	return s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte(bucketAudit))
		if b == nil {
			return nil
		}
		c := b.Cursor()
		for k, v := c.First(); k != nil; k, v = c.Next() {
			var e budget.AuditEvent
			if err := json.Unmarshal(v, &e); err != nil {
				// Skip unparseable rows rather than aborting the whole export —
				// a corrupt row shouldn't blank a finance reconciliation.
				continue
			}
			if !fn(e) {
				return nil
			}
		}
		return nil
	})
}

// ScanCounters iterates the persisted per-group windowed counters and calls fn
// for each. fn returning false stops the scan. Used by `tokenctl export` to
// reconcile the audit-derived token sums against the windowed snapshot
// (feat_cost_export_reconcile). Like ScanAudit the scan takes no lock, but Open
// still needs the file (see ScanAudit).
func (s *Store) ScanCounters(fn func(group string, consumed int64, windowStart time.Time) bool) error {
	if fn == nil {
		return nil
	}
	return s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte(bucketCounters))
		if b == nil {
			return nil
		}
		c := b.Cursor()
		for k, v := c.First(); k != nil; k, v = c.Next() {
			var rec counterRecord
			if err := json.Unmarshal(v, &rec); err != nil {
				continue
			}
			if !fn(string(k), rec.Consumed, rec.WindowStart) {
				return nil
			}
		}
		return nil
	})
}

// flushLoop drains the dirty counter set into BoltDB on a ticker.
func (s *Store) flushLoop() {
	defer close(s.stopped)
	t := time.NewTicker(flushInterval)
	defer t.Stop()
	for {
		select {
		case <-s.stop:
			return
		case <-t.C:
			if err := s.flush(); err != nil {
				s.log.Warn("flush failed", "err", err)
			}
		}
	}
}

func (s *Store) flush() error {
	s.mu.Lock()
	if len(s.dirty) == 0 {
		s.mu.Unlock()
		return nil
	}
	pending := s.dirty
	s.dirty = map[string]counterRecord{}
	s.mu.Unlock()

	err := s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte(bucketCounters))
		if b == nil {
			return errors.New("store: counters bucket missing")
		}
		for group, rec := range pending {
			payload, merr := json.Marshal(rec)
			if merr != nil {
				return fmt.Errorf("store: marshal %s: %w", group, merr)
			}
			if perr := b.Put([]byte(group), payload); perr != nil {
				return perr
			}
		}
		return nil
	})
	if err != nil {
		// The transaction failed (disk full, transient bbolt error, …) and the
		// pending records were already swapped out of s.dirty above, so without
		// this they would be lost forever — that window's per-node consumed
		// counters AND the org __wallet__ counter would silently reload toward 0
		// on the next restore, resetting the hard cap. Merge the unwritten
		// records back into s.dirty so the next flush tick retries them. A newer
		// SaveCounter for the same key that landed while the tx was running wins
		// (it is the fresher truth), so we only re-queue keys not already
		// re-dirtied.
		s.mu.Lock()
		for group, rec := range pending {
			if _, fresher := s.dirty[group]; !fresher {
				s.dirty[group] = rec
			}
		}
		s.mu.Unlock()
	}
	return err
}

// loadAuditCursor reads the highest audit key so AppendAudit issues a
// monotonic id after a restart.
func (s *Store) loadAuditCursor() error {
	return s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte(bucketAudit))
		if b == nil {
			return nil
		}
		c := b.Cursor()
		k, _ := c.Last()
		if k == nil || len(k) != 8 {
			return nil
		}
		s.auditID = binary.BigEndian.Uint64(k)
		return nil
	})
}
