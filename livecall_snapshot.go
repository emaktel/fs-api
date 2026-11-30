package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
)

// markerState asks for a snapshot by firing the watermark marker on the
// event connection, one marker outstanding at a time. The marker comes back
// as an event; onMarker then reserves the snapshot's slot. request never
// blocks (the read loop calls it on overflow): serve does the write.
type markerState struct {
	wanted      chan struct{}
	mu          sync.Mutex
	outstanding string
	sentAt      time.Time
	next        uint64
	// lostAfter: a marker not back by then (its connection died) may be asked again.
	lostAfter time.Duration
	now       func() time.Time
}

func newMarkerState(now func() time.Time) *markerState {
	return &markerState{wanted: make(chan struct{}, 1), lostAfter: 10 * time.Second, now: now}
}

func markerCommand(nonce string) string {
	return "sendevent CUSTOM\nEvent-Subclass: " + watermarkSubclass + "\n" + watermarkHeader + ": " + nonce
}

// request asks for a snapshot; requests made while one is pending coalesce.
func (m *markerState) request() {
	select {
	case m.wanted <- struct{}{}:
	default:
	}
}

// serve fires the requested markers on one event connection until ctx ends.
// A request made between connections waits for the next one.
func (m *markerState) serve(ctx context.Context, write func(string) error) {
	m.mu.Lock()
	m.outstanding = ""
	m.mu.Unlock()
	for {
		select {
		case <-ctx.Done():
			return
		case <-m.wanted:
		}
		m.mu.Lock()
		if m.outstanding != "" && m.now().Sub(m.sentAt) < m.lostAfter {
			m.mu.Unlock()
			continue
		}
		m.next++
		nonce := strconv.FormatUint(m.next, 10)
		m.outstanding, m.sentAt = nonce, m.now()
		m.mu.Unlock()
		if err := write(markerCommand(nonce)); err != nil {
			logLive("snapshot marker not sent: %v; the connection is redialed and asks again", err)
			m.mu.Lock()
			m.outstanding = ""
			m.mu.Unlock()
			return
		}
	}
}

// matches consumes the outstanding marker.
func (m *markerState) matches(nonce string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if nonce == "" || nonce != m.outstanding {
		return false
	}
	m.outstanding = ""
	return true
}

// snapshotter lists the live channels on its own ESL connection.
type snapshotter struct {
	addr       string
	password   string
	q          *liveQueue
	stats      *liveStats
	cmdTimeout time.Duration
	total      time.Duration
	retryAfter time.Duration
	request    func()
	now        func() time.Time
}

// snapshotMaxBody: `show channels as json` is about 1 KB a channel.
const snapshotMaxBody = 64 << 20

func (s *snapshotter) fill(slot *snapshotSlot) {
	start := s.now()
	legs, err := s.read(slot.stream)
	if err != nil {
		s.stats.count("snapshot_failed")
		logLive("snapshot at watermark %d failed: %v; asking again in %s", slot.watermark, err, s.retryAfter)
		s.q.dropSlot(slot)
		time.AfterFunc(s.retryAfter, s.request)
		return
	}
	parts := splitSnapshot(slot.watermark, legs)
	s.q.fill(slot, parts)
	s.stats.count("snapshots")
	s.stats.add("snapshot_legs", len(legs))
	logLive("snapshot at watermark %d: %d legs in %d parts, read in %s", slot.watermark, len(legs), len(parts), s.now().Sub(start).Round(time.Millisecond))
}

// read lists the channels of stream; a FreeSWITCH that restarted since the
// marker is another stream, whose own connect asks for its own snapshot.
func (s *snapshotter) read(stream string) ([]snapshotLeg, error) {
	ctx, cancel := context.WithTimeout(context.Background(), s.total)
	defer cancel()
	deadline, _ := ctx.Deadline()
	conn, err := dialESL(ctx, s.addr, s.password, deadline)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	conn.maxBody = snapshotMaxBody

	run := func(cmd string) ([]byte, error) {
		cctx, ccancel := context.WithTimeout(ctx, s.cmdTimeout)
		defer ccancel()
		return sendAPI(cctx, conn, cmd)
	}
	core, err := run("global_getvar core_uuid")
	if err != nil {
		return nil, err
	}
	if got := strings.TrimSpace(string(core)); got != stream {
		return nil, fmt.Errorf("FreeSWITCH is now stream %s, not the marker's %s", got, stream)
	}
	body, err := run("show channels as json")
	if err != nil {
		return nil, err
	}
	var list struct {
		Rows []struct {
			UUID string `json:"uuid"`
		} `json:"rows"`
	}
	if err := json.Unmarshal(body, &list); err != nil {
		return nil, fmt.Errorf("show channels: unreadable reply: %w", err)
	}
	dumps := make([]map[string]any, 0, len(list.Rows))
	for _, row := range list.Rows {
		if !canonicalUUID.MatchString(row.UUID) {
			continue
		}
		reply, err := run("uuid_dump " + row.UUID + " json")
		if err != nil {
			return nil, err
		}
		dump, err := parseChannelDump(reply, row.UUID)
		if errors.Is(err, errChannelGone) {
			continue
		}
		if err != nil {
			return nil, err
		}
		dumps = append(dumps, dump)
	}
	return snapshotLegs(dumps), nil
}

// snapshotLegs builds the snapshot from channel dumps. A single-leg call
// that is neither routed nor answered is left out: the gate would still be
// holding it (§2), and it is sent at its end if it reached an account.
func snapshotLegs(dumps []map[string]any) []snapshotLeg {
	type entry struct {
		leg   snapshotLeg
		other string
		dir   string
	}
	entries := make([]entry, 0, len(dumps))
	calls := make(map[string]string, len(dumps))
	for _, d := range dumps {
		get := dumpFields(d)
		info := infoFrom(get)
		info.FirstContext = optString(truncUTF8(get("variable_user_context"), maxInfoBytes))
		e := entry{
			leg:   snapshotLeg{Leg: get("Unique-ID"), Facts: factsFrom(get), Info: info},
			other: get("Other-Leg-Unique-ID"),
			dir:   get("Call-Direction"),
		}
		if id := get("variable_emak_call_id"); canonicalUUID.MatchString(id) {
			e.leg.Call = id
			calls[e.leg.Leg] = id
		}
		entries = append(entries, e)
	}
	for i := range entries {
		e := &entries[i]
		if e.leg.Call != "" {
			continue
		}
		if c, ok := calls[e.other]; ok {
			e.leg.Call = c
		} else {
			e.leg.Call = e.leg.Leg
		}
	}

	members := make(map[string]int)
	routed := make(map[string]bool)
	for _, e := range entries {
		members[e.leg.Call]++
		f := e.leg.Facts
		_, routingApp := keptApp(string(f.App), string(f.AppData))
		originated := e.leg.Leg == e.leg.Call && e.dir == "outbound"
		// An answered call can be between applications (a queue's caller
		// hearing its place in line runs playback).
		if routingApp || f.BridgedTo != "" || f.Answered || originated {
			routed[e.leg.Call] = true
		}
	}
	legs := make([]snapshotLeg, 0, len(entries))
	for _, e := range entries {
		if routed[e.leg.Call] || members[e.leg.Call] > 1 {
			legs = append(legs, e.leg)
		}
	}
	return legs
}

// splitSnapshot cuts the legs into parts of a batch's size, the last marked
// final. No legs is one empty final part: every leg of the stream is gone.
func splitSnapshot(watermark int64, legs []snapshotLeg) []snapshotPart {
	var parts []snapshotPart
	cur := snapshotPart{Watermark: watermark, Part: 1, Legs: []snapshotLeg{}}
	size := 0
	for _, l := range legs {
		b, _ := json.Marshal(l)
		if len(cur.Legs) == maxSnapshotPartLeg || (len(cur.Legs) > 0 && size+len(b) > maxBatchBytes/2) {
			parts = append(parts, cur)
			cur = snapshotPart{Watermark: watermark, Part: cur.Part + 1, Legs: []snapshotLeg{}}
			size = 0
		}
		cur.Legs = append(cur.Legs, l)
		size += len(b)
	}
	cur.Final = true
	return append(parts, cur)
}
