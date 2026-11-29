package main

import (
	"sync"
	"time"
)

const (
	// liveQueueLimit is about 2 minutes of f1's peak (§2: 3,000 changes).
	liveQueueLimit = 3000
	// staleAfter: past a minute a change is history, not news (§2, §4).
	staleAfter = 60 * time.Second
)

// snapshotSlot is a snapshot's place in the queue, reserved when its marker
// is read so changes read before the watermark go before it and later ones
// after. The sender waits at an unfilled slot.
type snapshotSlot struct {
	watermark int64
	stream    string
	host      string
	parts     []snapshotPart
	filled    bool
	sentParts int
}

type queueItem struct {
	id       uint64
	change   *legChange
	slot     *snapshotSlot
	queuedAt time.Time
}

// liveQueue holds the box's unsent changes in stream order. The sender
// peeks a batch and removes it only once acknowledged, so a retry sends
// the same changes (and any appended since), minus those discarded as stale.
type liveQueue struct {
	mu      sync.Mutex
	items   []queueItem
	nextID  uint64
	changes int
	limit   int
	maxAge  time.Duration
	// resnap: changes after the unsent snapshot were discarded, so another
	// snapshot follows once it is sent.
	resnap bool
	// gen counts discards, so a batch being retried knows whether its
	// changes are still all queued.
	gen  uint64
	wake chan struct{}

	requestSnapshot func()
	stats           *liveStats
	now             func() time.Time
}

func newLiveQueue(stats *liveStats, now func() time.Time) *liveQueue {
	return &liveQueue{
		limit:  liveQueueLimit,
		maxAge: staleAfter,
		wake:   make(chan struct{}, 1),
		stats:  stats,
		now:    now,
	}
}

func (q *liveQueue) signal() {
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

func (q *liveQueue) pushLocked(it queueItem) {
	q.nextID++
	it.id = q.nextID
	it.queuedAt = q.now()
	q.items = append(q.items, it)
}

// append never blocks the read loop: at the limit it discards first.
func (q *liveQueue) append(ch *legChange) {
	q.mu.Lock()
	request := false
	if q.changes >= q.limit {
		request = q.discardLocked(true)
	}
	q.pushLocked(queueItem{change: ch})
	q.changes++
	depth := q.changes
	q.mu.Unlock()
	q.stats.depth(depth)
	q.signal()
	if request {
		q.requestSnapshot()
	}
}

// placeSnapshot reserves the snapshot's place at the tail.
func (q *liveQueue) placeSnapshot(watermark int64, stream, host string) *snapshotSlot {
	slot := &snapshotSlot{watermark: watermark, stream: stream, host: host}
	q.mu.Lock()
	q.pushLocked(queueItem{slot: slot})
	q.mu.Unlock()
	return slot
}

func (q *liveQueue) fill(slot *snapshotSlot, parts []snapshotPart) {
	q.mu.Lock()
	slot.parts, slot.filled = parts, true
	q.mu.Unlock()
	q.signal()
}

// dropSlot removes a snapshot that couldn't be read; the caller asks again.
func (q *liveQueue) dropSlot(slot *snapshotSlot) {
	q.mu.Lock()
	for i, it := range q.items {
		if it.slot == slot {
			q.items = append(q.items[:i], q.items[i+1:]...)
			break
		}
	}
	q.mu.Unlock()
	q.signal()
}

// expire discards changes older than staleAfter (§2: the database path
// has been away so long that the oldest change is past a minute).
func (q *liveQueue) expire() {
	q.mu.Lock()
	request := false
	if q.changes > 0 {
		cutoff := q.now().Add(-q.maxAge).UnixMicro()
		for _, it := range q.items {
			if it.change != nil {
				if it.change.At < cutoff {
					request = q.discardLocked(false)
				}
				break
			}
		}
	}
	q.mu.Unlock()
	if request {
		q.requestSnapshot()
	}
}

// discardLocked drops stale changes and, on overflow, the oldest until
// there is room. It reports whether a new snapshot must be asked for: a
// discarded change after the last queued snapshot isn't covered by it.
// While a snapshot is still queued, no second one is asked for; resnap
// asks once it is sent, so an outage costs two snapshots, not one a tick.
func (q *liveQueue) discardLocked(overflow bool) bool {
	cutoff := q.now().Add(-q.maxAge).UnixMicro()
	lastSlot := -1
	for i, it := range q.items {
		if it.slot != nil {
			lastSlot = i
		}
	}
	uncovered := false
	kept := q.items[:0]
	stale, full := 0, 0
	room := q.changes - q.limit + 1
	for i, it := range q.items {
		drop := false
		if it.change != nil {
			switch {
			case it.change.At < cutoff:
				drop = true
				stale++
			case overflow && full+stale < room:
				drop = true
				full++
			}
		}
		if drop {
			if i > lastSlot {
				uncovered = true
			}
			continue
		}
		kept = append(kept, it)
	}
	for i := len(kept); i < len(q.items); i++ {
		q.items[i] = queueItem{}
	}
	q.items = kept
	q.changes -= stale + full
	if stale+full > 0 {
		q.gen++
	}
	q.stats.add("discarded_stale", stale)
	q.stats.add("discarded_overflow", full)
	if !uncovered {
		return false
	}
	if lastSlot >= 0 {
		q.resnap = true
		return false
	}
	return true
}

// pending is what the sender may send next.
type pending struct {
	batch    ingestBatch
	lastID   uint64
	slot     *snapshotSlot
	oldest   time.Time
	waitSlot bool
	gen      uint64
}

// peek returns the head's batch without removing it: a snapshot part, or
// up to max consecutive changes of one stream.
func (q *liveQueue) peek(max int) *pending {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.items) == 0 {
		return nil
	}
	head := q.items[0]
	if head.slot != nil {
		s := head.slot
		if !s.filled {
			return &pending{waitSlot: true}
		}
		part := s.parts[s.sentParts]
		return &pending{
			batch:  ingestBatch{V: ingestBatchVersion, Host: s.host, Stream: s.stream, Changes: []legChange{}, Snapshot: &part},
			slot:   s,
			lastID: head.id,
			oldest: head.queuedAt,
			gen:    q.gen,
		}
	}
	first := head.change
	p := &pending{
		batch:  ingestBatch{V: ingestBatchVersion, Host: first.host, Stream: first.stream},
		oldest: head.queuedAt,
		gen:    q.gen,
	}
	for _, it := range q.items {
		if it.change == nil || it.change.stream != first.stream || len(p.batch.Changes) == max {
			break
		}
		p.batch.Changes = append(p.batch.Changes, *it.change)
		p.lastID = it.id
	}
	return p
}

// ack removes what the sender sent: a snapshot part, or the changes at the
// head up to the last one sent (stale discards may already have taken some).
// It reports whether another snapshot must be asked for.
func (q *liveQueue) ack(p *pending) {
	q.mu.Lock()
	request := false
	if p.slot != nil {
		p.slot.sentParts++
		if p.slot.sentParts == len(p.slot.parts) && len(q.items) > 0 && q.items[0].slot == p.slot {
			q.items[0] = queueItem{}
			q.items = q.items[1:]
			if q.resnap && !q.hasSlotLocked() {
				q.resnap = false
				request = true
			}
		}
	} else {
		n := 0
		for n < len(q.items) && q.items[n].change != nil && q.items[n].id <= p.lastID {
			q.items[n] = queueItem{}
			n++
		}
		q.items = q.items[n:]
		q.changes -= n
	}
	depth := q.changes
	q.mu.Unlock()
	q.stats.depth(depth)
	if request {
		q.requestSnapshot()
	}
}

// unchangedSince: no change was discarded since a peek at gen.
func (q *liveQueue) unchangedSince(gen uint64) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.gen == gen
}

func (q *liveQueue) hasSlotLocked() bool {
	for _, it := range q.items {
		if it.slot != nil {
			return true
		}
	}
	return false
}

func (q *liveQueue) len() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.items)
}
