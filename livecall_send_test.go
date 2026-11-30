package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeClock is a settable clock for the queue's age rules.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func testQueue(limit int) (*liveQueue, *fakeClock, *atomic.Int32) {
	clock := &fakeClock{t: time.Unix(1_800_000_000, 0)}
	q := newLiveQueue(newLiveStats(), clock.now)
	q.limit = limit
	var requests atomic.Int32
	q.requestSnapshot = func() { requests.Add(1) }
	return q, clock, &requests
}

func change(seq int64, at time.Time) *legChange {
	return &legChange{Seq: seq, At: at.UnixMicro(), Event: evAnswer, Leg: lcRoot, Call: lcRoot, stream: lcStream, host: "box"}
}

func queueSeqs(q *liveQueue) string {
	q.mu.Lock()
	defer q.mu.Unlock()
	var s []string
	for _, it := range q.items {
		if it.slot != nil {
			s = append(s, fmt.Sprintf("S%d", it.slot.watermark))
		} else {
			s = append(s, fmt.Sprint(it.change.Seq))
		}
	}
	return strings.Join(s, " ")
}

// Past a minute a change is history: it is discarded and a snapshot asked for.
func TestQueueDiscardsStaleAndAsksForSnapshot(t *testing.T) {
	q, clock, requests := testQueue(100)
	q.append(change(1, clock.now()))
	clock.advance(30 * time.Second)
	q.append(change(2, clock.now()))
	clock.advance(31 * time.Second)
	q.expire()
	if got := queueSeqs(q); got != "2" || requests.Load() != 1 {
		t.Fatalf("queue %q, %d snapshot requests", got, requests.Load())
	}
	q.expire()
	if requests.Load() != 1 {
		t.Fatal("nothing newly stale, yet another snapshot")
	}
}

// At the limit the oldest go first; the read loop never waits.
func TestQueueOverflowDropsOldest(t *testing.T) {
	q, clock, requests := testQueue(3)
	for i := int64(1); i <= 5; i++ {
		q.append(change(i, clock.now()))
	}
	if got := queueSeqs(q); got != "3 4 5" {
		t.Fatalf("queue %q", got)
	}
	if requests.Load() != 2 || q.changes != 3 {
		t.Fatalf("%d requests, %d changes", requests.Load(), q.changes)
	}
	q.stats.mu.Lock()
	defer q.stats.mu.Unlock()
	if q.stats.counters["discarded_overflow"] != 2 {
		t.Fatalf("counters %v", q.stats.counters)
	}
}

// A queued snapshot covers what is discarded before it; what is discarded
// after it asks for one more, once it is sent, never one per tick.
func TestQueueSnapshotCoversEarlierDiscards(t *testing.T) {
	q, clock, requests := testQueue(100)
	q.append(change(1, clock.now()))
	slot := q.placeSnapshot(1, lcStream, "box")
	q.append(change(2, clock.now()))
	clock.advance(61 * time.Second)
	q.expire()
	if got := queueSeqs(q); got != "S1" || requests.Load() != 0 || !q.resnap {
		t.Fatalf("queue %q, %d requests, resnap %v", got, requests.Load(), q.resnap)
	}
	q.fill(slot, splitSnapshot(1, nil))
	p := q.peek(maxBatchChanges)
	if p.slot != slot || p.batch.Snapshot == nil || !p.batch.Snapshot.Final {
		t.Fatalf("peek = %+v", p)
	}
	q.ack(p)
	if q.len() != 0 || requests.Load() != 1 || q.resnap {
		t.Fatalf("after the snapshot: len %d, %d requests, resnap %v", q.len(), requests.Load(), q.resnap)
	}
}

func TestQueueWaitsAtUnfilledSnapshot(t *testing.T) {
	q, clock, _ := testQueue(100)
	q.append(change(1, clock.now()))
	slot := q.placeSnapshot(5, lcStream, "box")
	q.append(change(6, clock.now()))
	p := q.peek(maxBatchChanges)
	if len(p.batch.Changes) != 1 || p.batch.Changes[0].Seq != 1 {
		t.Fatalf("a batch crosses the snapshot: %+v", p.batch.Changes)
	}
	q.ack(p)
	if p := q.peek(maxBatchChanges); !p.waitSlot {
		t.Fatalf("sent past an unfilled snapshot: %+v", p)
	}
	q.fill(slot, splitSnapshot(5, make([]snapshotLeg, 250)))
	for part := 1; part <= 2; part++ {
		p := q.peek(maxBatchChanges)
		if p.batch.Snapshot == nil || p.batch.Snapshot.Part != part || p.batch.Snapshot.Final != (part == 2) || p.batch.Snapshot.Watermark != 5 {
			t.Fatalf("part %d: %+v", part, p.batch.Snapshot)
		}
		q.ack(p)
	}
	if got := queueSeqs(q); got != "6" {
		t.Fatalf("after the snapshot: %q", got)
	}
}

func TestQueueBatchKeepsOneStream(t *testing.T) {
	q, clock, _ := testQueue(100)
	q.append(change(1, clock.now()))
	other := change(1, clock.now())
	other.stream = "new-stream"
	q.append(other)
	if p := q.peek(maxBatchChanges); len(p.batch.Changes) != 1 || p.batch.Stream != lcStream {
		t.Fatalf("batch mixes streams: %+v", p.batch)
	}
}

func TestSplitSnapshot(t *testing.T) {
	legs := make([]snapshotLeg, 450)
	for i := range legs {
		legs[i].Leg = fmt.Sprintf("leg-%d", i)
	}
	parts := splitSnapshot(77, legs)
	if len(parts) != 3 {
		t.Fatalf("%d parts", len(parts))
	}
	total := 0
	for i, p := range parts {
		total += len(p.Legs)
		if p.Watermark != 77 || p.Part != i+1 || p.Final != (i == 2) || len(p.Legs) > maxSnapshotPartLeg {
			t.Fatalf("part %d: watermark %d part %d final %v legs %d", i, p.Watermark, p.Part, p.Final, len(p.Legs))
		}
	}
	if total != 450 || parts[2].Legs[49].Leg != "leg-449" {
		t.Fatalf("legs lost or reordered: %d", total)
	}
	empty := splitSnapshot(78, nil)
	if len(empty) != 1 || !empty[0].Final || empty[0].Legs == nil {
		t.Fatalf("an empty snapshot is one final part with legs []: %+v", empty)
	}
	b, _ := json.Marshal(empty[0])
	if !strings.Contains(string(b), `"legs":[]`) {
		t.Fatalf("empty legs marshal as %s", b)
	}
}

func TestSnapshotLegs(t *testing.T) {
	dump := func(kv ...string) map[string]any {
		m := map[string]any{}
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return m
	}
	legs := snapshotLegs([]map[string]any{
		// A routed call: root in a bridge, its b-leg named only by Other-Leg.
		dump("Unique-ID", lcRoot, "Call-Direction", "inbound", "variable_emak_call_id", lcRoot, "Answer-State", "answered",
			"Channel-Call-State", "ACTIVE", "variable_bridge_to", lcBleg, "variable_user_context", "acme.example.com",
			"variable_current_application", "bridge", "variable_current_application_data", "user/101"),
		dump("Unique-ID", lcBleg, "Call-Direction", "outbound", "Other-Leg-Unique-ID", lcRoot, "Answer-State", "answered", "Channel-Call-State", "HELD"),
		// An unrouted inbound call (a scanner's INVITE in a non-routing app): left out.
		dump("Unique-ID", lcOther, "Call-Direction", "inbound", "Answer-State", "ringing", "Channel-Call-State", "RINGING",
			"variable_current_application", "playback"),
		// A queue's caller hearing its place in line: answered, between the queue's applications. Listed, or the
		// database takes a restart's snapshot as its end (f1, 2026-11-30).
		dump("Unique-ID", lcBleg2, "Call-Direction", "inbound", "Answer-State", "answered", "Channel-Call-State", "ACTIVE",
			"variable_emak_call_id", lcBleg2, "variable_current_application", "playback", "variable_current_application_data", "phrase:queue_position"),
	})
	if len(legs) != 3 || legs[2].Leg != lcBleg2 || !legs[2].Facts.Answered {
		t.Fatalf("legs = %+v", legs)
	}
	if legs[1].Call != lcRoot || !legs[1].Facts.Held || legs[0].Facts.BridgedTo != lcBleg || legs[0].Facts.App != "bridge" {
		t.Fatalf("legs = %+v", legs)
	}
	if legs[0].Info.FirstContext != "acme.example.com" {
		t.Fatalf("first_context from user_context = %q", legs[0].Info.FirstContext)
	}
}

// A restart's snapshot can list a channel that already hung up: show
// channels keeps it while FreeSWITCH tears it down, and its hangup was read
// before the marker. The snapshot must say it ended, or the ingest, taking
// the snapshot as the state at its later watermark, reopens it (f1, call
// a2107326, 2026-11-28).
func TestSnapshotOfAHangingUpChannel(t *testing.T) {
	srv := newIngestServer(t)
	frame := func(name, leg string, seq int64, extra ...string) string {
		body := eventBody(name, leg, seq, extra...)
		return fmt.Sprintf("Content-Length: %d\nContent-Type: text/event-plain\n\n%s", len(body), body)
	}
	fs := newFakeFreeSWITCH(t, "ClueCon-test", func(_ int, cmd string, conn net.Conn) bool {
		switch {
		case cmd == "status":
			io.WriteString(conn, apiResponseFrame("UP\n"))
		case cmd == "global_getvar core_uuid":
			io.WriteString(conn, apiResponseFrame(lcStream))
		case cmd == "show channels as json":
			io.WriteString(conn, apiResponseFrame(`{"row_count":1,"rows":[{"uuid":"`+lcRoot+`"}]}`))
		case cmd == "uuid_dump "+lcRoot+" json":
			io.WriteString(conn, apiResponseFrame(`{"Unique-ID":"`+lcRoot+`","Call-Direction":"inbound","Answer-State":"hangup",`+
				`"Channel-Call-State":"HANGUP","Channel-State":"CS_REPORTING","Caller-Channel-Answered-Time":"1795916511211137",`+
				`"variable_hangup_cause":"NORMAL_CLEARING","variable_bridge_to":"`+lcBleg+`","variable_emak_call_id":"`+lcRoot+`","variable_domain_name":"acme.example.com"}`))
		default:
			t.Errorf("unexpected api %q", cmd)
			return true
		}
		return false
	})
	fs.handleSendEvent = func(_ int, headers []string, conn net.Conn) {
		nonce := ""
		for _, h := range headers {
			if v, ok := strings.CutPrefix(h, watermarkHeader+": "); ok {
				nonce = v
			}
		}
		io.WriteString(conn, "Content-Type: command/reply\nReply-Text: +OK\n\n")
		// The root's hangup is read just before the marker; the dump after the marker still lists it.
		io.WriteString(conn, frame(evHangupDone, lcRoot, 499, "Call-Direction", "inbound", "Hangup-Cause", "NORMAL_CLEARING",
			"variable_domain_name", "acme.example.com", "variable_emak_call_id", lcRoot))
		io.WriteString(conn, frame(watermarkSubclass, "", 500, watermarkHeader, nonce))
	}
	host, port := fs.hostPort()
	live := newLiveCallEmitter(liveCallConfig{ingestBase: srv.URL, key: "k"}, host, port, "ClueCon-test")
	live.sender.timing = fastTiming()
	es := NewEventSubscriber(EventSubscriberConfig{ESLHost: host, ESLPort: port, ESLPassword: "ClueCon-test", Live: live})
	es.eventProbe = probeTiming{interval: 50 * time.Millisecond, timeout: time.Second}
	stopSender := make(chan struct{})
	live.start(stopSender)
	stop := startSubscriber(t, es)
	defer stop()
	waitFor(t, "the hangup and the snapshot", func() bool { return len(srv.got()) >= 2 })
	b := srv.got()
	if len(b[0].Changes) != 1 || b[0].Changes[0].Facts.Ended != "hangup" {
		t.Fatalf("first batch %+v", b[0])
	}
	snap := b[1].Snapshot
	if snap == nil || len(snap.Legs) != 1 {
		t.Fatalf("second batch %+v", b[1])
	}
	if f := snap.Legs[0].Facts; f.Ended != "hangup" || f.HangupCause != "NORMAL_CLEARING" || !f.Answered {
		t.Fatalf("the snapshot lists the hung-up leg as %+v", f)
	}
	close(stopSender)
	live.wait()
}

// Through the event socket: a caller who hangs up before the first routing
// step reaches the ingest when the route named an account (PD-328), and a
// call to a number no destination matches never does.
func TestShortCallsReachTheIngest(t *testing.T) {
	srv := newIngestServer(t)
	frame := func(name, leg string, seq int64, extra ...string) string {
		body := eventBody(name, leg, seq, extra...)
		return fmt.Sprintf("Content-Length: %d\nContent-Type: text/event-plain\n\n%s", len(body), body)
	}
	fs := newFakeFreeSWITCH(t, "ClueCon-test", func(_ int, cmd string, conn net.Conn) bool {
		switch {
		case cmd == "status":
			io.WriteString(conn, apiResponseFrame("UP\n"))
		case cmd == "global_getvar core_uuid":
			io.WriteString(conn, apiResponseFrame(lcStream))
		case cmd == "show channels as json":
			io.WriteString(conn, apiResponseFrame(`{"row_count":0}`))
		default:
			t.Errorf("unexpected api %q", cmd)
			return true
		}
		return false
	})
	fs.handleSendEvent = func(_ int, headers []string, conn net.Conn) {
		nonce := ""
		for _, h := range headers {
			if v, ok := strings.CutPrefix(h, watermarkHeader+": "); ok {
				nonce = v
			}
		}
		io.WriteString(conn, "Content-Type: command/reply\nReply-Text: +OK\n\n")
		io.WriteString(conn, frame(watermarkSubclass, "", 500, watermarkHeader, nonce))
		// A number no destination matches: no domain is ever set.
		io.WriteString(conn, frame(evCreate, lcOther, 501, "Call-Direction", "inbound", "Caller-Context", "public"))
		io.WriteString(conn, frame(evHangupDone, lcOther, 502, "Call-Direction", "inbound", "Caller-Context", "public",
			"Hangup-Cause", "NO_ROUTE_DESTINATION"))
		// A scanner's INVITE refused at the digest challenge: a hang-up and no CREATE.
		io.WriteString(conn, frame(evHangupDone, lcBleg2, 503, "Call-Direction", "inbound", "Hangup-Cause", "CALL_REJECTED"))
		// A caller who gives up as the DID's route runs.
		io.WriteString(conn, frame(evCreate, lcRoot, 504, "Call-Direction", "inbound", "Caller-Context", "public"))
		io.WriteString(conn, frame(evHangupDone, lcRoot, 505, "Call-Direction", "inbound", "Caller-Context", "public",
			"variable_domain_name", "acme.example.com", "variable_emak_call_id", lcRoot, "Hangup-Cause", "ORIGINATOR_CANCEL"))
	}
	host, port := fs.hostPort()
	live := newLiveCallEmitter(liveCallConfig{ingestBase: srv.URL, key: "k"}, host, port, "ClueCon-test")
	live.sender.timing = fastTiming()
	es := NewEventSubscriber(EventSubscriberConfig{ESLHost: host, ESLPort: port, ESLPassword: "ClueCon-test", Live: live})
	es.eventProbe = probeTiming{interval: 50 * time.Millisecond, timeout: time.Second}
	stopSender := make(chan struct{})
	live.start(stopSender)
	stop := startSubscriber(t, es)
	defer stop()
	var changes []legChange
	waitFor(t, "the short call", func() bool {
		changes = nil
		for _, b := range srv.got() {
			changes = append(changes, b.Changes...)
		}
		return len(changes) >= 2
	})
	if events(changes) != "CHANNEL_CREATE:01 CHANNEL_HANGUP_COMPLETE:01" {
		t.Fatalf("sent %s", events(changes))
	}
	if c := changes[0]; c.Call != lcRoot || c.Info.DomainName != "acme.example.com" || c.Info.FirstContext != "public" {
		t.Fatalf("the call's first change %+v", c)
	}
	close(stopSender)
	live.wait()
}

func TestClassifyIngest(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		want   sendOutcome
	}{
		{200, `{"quarantined":0,"stale":0}`, sendAcked},
		{204, ``, sendAcked},
		{400, `{"code":"22023","message":"live_call_ingest: bad"}`, sendRefused},
		{400, `{"code":"22P02"}`, sendRetry},
		{404, `{"code":"PGRST202"}`, sendRetry},
		{401, `{"code":"PGRST301"}`, sendRetry},
		{403, ``, sendRetry},
		{405, ``, sendRetry},
		{429, `<html>`, sendRetry},
		{500, ``, sendRetry},
		{503, ``, sendRetry},
	} {
		if got, _ := classifyIngest(tc.status, []byte(tc.body)); got != tc.want {
			t.Errorf("%d %s: got %v want %v", tc.status, tc.body, got, tc.want)
		}
	}
}

// ingestServer answers each request with the next scripted status (then 200) and keeps the batches.
type ingestServer struct {
	*httptest.Server
	mu      sync.Mutex
	script  []int
	bodies  []string
	batches []ingestBatch
	auth    []string
}

func newIngestServer(t *testing.T, script ...int) *ingestServer {
	s := &ingestServer{script: script}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var wrapped map[string]ingestBatch
		if r.URL.Path != ingestRPCPath || json.Unmarshal(b, &wrapped) != nil {
			t.Errorf("bad request %s %s", r.URL.Path, b)
		}
		s.mu.Lock()
		s.batches = append(s.batches, wrapped["p_batch"])
		s.auth = append(s.auth, r.Header.Get("Authorization"))
		if ua := r.Header.Get("User-Agent"); ua != "fs-api/"+Version {
			t.Errorf("User-Agent %q", ua)
		}
		status := 200
		if len(s.script) > 0 {
			status, s.script = s.script[0], s.script[1:]
		}
		s.mu.Unlock()
		switch status {
		case 200:
			io.WriteString(w, `{"quarantined":0,"stale":0}`)
		case 400:
			w.WriteHeader(400)
			io.WriteString(w, `{"code":"22023","message":"live_call_ingest: malformed"}`)
		case 404:
			w.WriteHeader(404)
			io.WriteString(w, `{"code":"PGRST202"}`)
		default:
			w.WriteHeader(status)
		}
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *ingestServer) got() []ingestBatch {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]ingestBatch(nil), s.batches...)
}

func fastTiming() senderTiming {
	return senderTiming{
		batchWait: 20 * time.Millisecond, backoffMin: 5 * time.Millisecond, backoffMax: 20 * time.Millisecond,
		alertAfter: 50 * time.Millisecond, heartbeat: time.Hour, drainFor: 500 * time.Millisecond,
		reqTimeout: time.Second, idleRecheck: 10 * time.Millisecond,
	}
}

func runSender(t *testing.T, s *liveSender) (stop func()) {
	t.Helper()
	ch := make(chan struct{})
	go s.run(ch)
	var once sync.Once
	stop = func() {
		once.Do(func() { close(ch) })
		select {
		case <-s.done:
		case <-time.After(3 * time.Second):
			t.Fatal("sender did not return")
		}
	}
	t.Cleanup(stop)
	return stop
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// Everything but the ingest's 22023 retries the same changes until they
// are acknowledged; a 22023 batch is dropped and the next one goes.
func TestSenderRetryClasses(t *testing.T) {
	logs := captureLog(t)
	srv := newIngestServer(t, 503, 404, 401, 429, 200, 400)
	stats := newLiveStats()
	q := newLiveQueue(stats, time.Now)
	q.requestSnapshot = func() {}
	s := newLiveSender(q, stats, srv.URL+"/", "the-key", time.Now)
	s.timing = fastTiming()
	q.append(change(1, time.Now()))
	q.append(change(2, time.Now()))
	runSender(t, s)

	waitFor(t, "five attempts", func() bool { return len(srv.got()) >= 5 })
	waitFor(t, "the queue to empty", func() bool { return q.len() == 0 })
	q.append(change(3, time.Now()))
	waitFor(t, "the refused batch", func() bool { return len(srv.got()) >= 6 })
	q.append(change(4, time.Now()))
	waitFor(t, "the batch after it", func() bool { return len(srv.got()) >= 7 })

	b := srv.got()
	for i := 0; i < 5; i++ {
		if len(b[i].Changes) != 2 || b[i].Changes[0].Seq != 1 || b[i].Changes[1].Seq != 2 {
			t.Fatalf("attempt %d sent %+v", i, b[i].Changes)
		}
	}
	if len(b[5].Changes) != 1 || b[5].Changes[0].Seq != 3 || len(b[6].Changes) != 1 || b[6].Changes[0].Seq != 4 {
		t.Fatalf("after the refusal: %+v / %+v", b[5].Changes, b[6].Changes)
	}
	if b[0].V != 1 || b[0].Stream != lcStream || b[0].Host != "box" || b[0].Snapshot != nil {
		t.Fatalf("envelope %+v", b[0])
	}
	if srv.auth[0] != "Bearer the-key" {
		t.Fatalf("auth %q", srv.auth[0])
	}
	waitFor(t, "the alert", func() bool { return strings.Contains(logs.String(), "ALERT: ingest refused a batch as malformed") })
	if strings.Contains(logs.String(), "the-key") {
		t.Fatal("the key reached the log")
	}
}

// A retry sends the very batch that failed, even with changes queued since;
// only a stale discard makes it rebuild.
func TestSenderRetriesTheSameBatch(t *testing.T) {
	srv := newIngestServer(t, 503, 503)
	stats := newLiveStats()
	q := newLiveQueue(stats, time.Now)
	q.requestSnapshot = func() {}
	s := newLiveSender(q, stats, srv.URL, "k", time.Now)
	s.timing = fastTiming()
	s.timing.backoffMin = 40 * time.Millisecond
	q.append(change(1, time.Now()))
	runSender(t, s)
	waitFor(t, "the first attempt", func() bool { return len(srv.got()) >= 1 })
	q.append(change(2, time.Now()))
	waitFor(t, "three attempts", func() bool { return len(srv.got()) >= 3 })
	waitFor(t, "the second batch", func() bool { return len(srv.got()) >= 4 })
	b := srv.got()
	for i := 0; i < 3; i++ {
		if len(b[i].Changes) != 1 || b[i].Changes[0].Seq != 1 {
			t.Fatalf("attempt %d sent %+v", i, b[i].Changes)
		}
	}
	if len(b[3].Changes) != 1 || b[3].Changes[0].Seq != 2 {
		t.Fatalf("then %+v", b[3].Changes)
	}
}

// The drain time starts at SIGTERM and bounds the request in flight.
func TestSenderDrainCancelsHungRequest(t *testing.T) {
	release := make(chan struct{})
	hung := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() { close(release); hung.Close() })
	stats := newLiveStats()
	q := newLiveQueue(stats, time.Now)
	q.requestSnapshot = func() {}
	s := newLiveSender(q, stats, hung.URL, "k", time.Now)
	s.timing = fastTiming()
	s.timing.reqTimeout = 10 * time.Second
	q.append(change(1, time.Now()))
	stop := runSender(t, s)
	time.Sleep(100 * time.Millisecond)
	start := time.Now()
	stop()
	if took := time.Since(start); took > s.timing.drainFor+300*time.Millisecond {
		t.Fatalf("shutdown took %s with a %s drain time", took, s.timing.drainFor)
	}
}

// A drain waits for a snapshot still being read, then sends it and what follows.
func TestSenderDrainWaitsForSnapshot(t *testing.T) {
	srv := newIngestServer(t)
	stats := newLiveStats()
	q := newLiveQueue(stats, time.Now)
	q.requestSnapshot = func() {}
	s := newLiveSender(q, stats, srv.URL, "k", time.Now)
	s.timing = fastTiming()
	slot := q.placeSnapshot(9, lcStream, "box")
	q.append(change(10, time.Now()))
	stop := runSender(t, s)
	go func() {
		time.Sleep(100 * time.Millisecond)
		q.fill(slot, splitSnapshot(9, nil))
	}()
	stop()
	if b := srv.got(); len(b) != 2 || b[0].Snapshot == nil || len(b[1].Changes) != 1 {
		t.Fatalf("drain sent %+v", b)
	}
}

// A request that times out on an HTTP/2 connection (Cloudflare's) leaves
// the connection open; the retry must dial a new one, or an outage that
// dropped packets lasts until the kernel notices the dead connection.
func TestSenderRedialsAfterTransportError(t *testing.T) {
	var conns atomic.Int32
	var requests atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			<-r.Context().Done()
			return
		}
		io.WriteString(w, `{"quarantined":0,"stale":0}`)
	}))
	srv.EnableHTTP2 = true
	srv.Config.ConnState = func(_ net.Conn, st http.ConnState) {
		if st == http.StateNew {
			conns.Add(1)
		}
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	stats := newLiveStats()
	q := newLiveQueue(stats, time.Now)
	q.requestSnapshot = func() {}
	s := newLiveSender(q, stats, srv.URL, "k", time.Now)
	s.client = srv.Client()
	s.timing = fastTiming()
	s.timing.reqTimeout = 200 * time.Millisecond
	q.append(change(1, time.Now()))
	runSender(t, s)
	waitFor(t, "the retry to land", func() bool { return q.len() == 0 })
	if got := conns.Load(); got != 2 {
		t.Fatalf("%d connections; the retry must not reuse the timed-out one", got)
	}
}

func TestSenderAlertsAfterOutage(t *testing.T) {
	logs := captureLog(t)
	srv := newIngestServer(t, 503, 503, 503, 503, 503, 503, 503, 503, 503, 503, 503, 503)
	stats := newLiveStats()
	q := newLiveQueue(stats, time.Now)
	q.requestSnapshot = func() {}
	s := newLiveSender(q, stats, srv.URL, "k", time.Now)
	s.timing = fastTiming()
	q.append(change(1, time.Now()))
	runSender(t, s)
	waitFor(t, "the outage alert", func() bool { return strings.Contains(logs.String(), "ALERT: ingest failing") })
	waitFor(t, "recovery", func() bool { return strings.Contains(logs.String(), "ingest answering again") })
}

// A batch goes at 200 changes without waiting for its time.
func TestSenderFullBatchGoesAtOnce(t *testing.T) {
	srv := newIngestServer(t)
	stats := newLiveStats()
	q := newLiveQueue(stats, time.Now)
	q.requestSnapshot = func() {}
	s := newLiveSender(q, stats, srv.URL, "k", time.Now)
	s.timing = fastTiming()
	s.timing.batchWait = time.Hour
	for i := int64(1); i <= maxBatchChanges+5; i++ {
		q.append(change(i, time.Now()))
	}
	runSender(t, s)
	waitFor(t, "the full batch", func() bool { return len(srv.got()) == 1 })
	if n := len(srv.got()[0].Changes); n != maxBatchChanges {
		t.Fatalf("batch of %d", n)
	}
	time.Sleep(50 * time.Millisecond)
	if len(srv.got()) != 1 {
		t.Fatal("a partial batch went before its time")
	}
}

func TestSenderHeartbeat(t *testing.T) {
	srv := newIngestServer(t)
	stats := newLiveStats()
	q := newLiveQueue(stats, time.Now)
	q.requestSnapshot = func() {}
	s := newLiveSender(q, stats, srv.URL, "k", time.Now)
	s.timing = fastTiming()
	s.timing.heartbeat = 30 * time.Millisecond
	runSender(t, s)
	time.Sleep(60 * time.Millisecond)
	if len(srv.got()) != 0 {
		t.Fatal("a heartbeat before any stream is known")
	}
	s.noteStream(lcStream, "box")
	waitFor(t, "a heartbeat", func() bool { return len(srv.got()) >= 1 })
	if b := srv.got()[0]; b.Stream != lcStream || b.Changes == nil || len(b.Changes) != 0 || b.Snapshot != nil {
		t.Fatalf("heartbeat %+v", b)
	}
}

// On SIGTERM the queue goes at once, without waiting for batch time, and
// the sender returns within its drain time even when the ingest is down.
func TestSenderDrain(t *testing.T) {
	t.Run("sends what is queued", func(t *testing.T) {
		srv := newIngestServer(t)
		stats := newLiveStats()
		q := newLiveQueue(stats, time.Now)
		q.requestSnapshot = func() {}
		s := newLiveSender(q, stats, srv.URL, "k", time.Now)
		s.timing = fastTiming()
		s.timing.batchWait = time.Hour
		s.timing.drainFor = 3 * time.Second
		q.append(change(1, time.Now()))
		q.append(change(2, time.Now()))
		stop := runSender(t, s)
		start := time.Now()
		stop()
		if q.len() != 0 || len(srv.got()) != 1 || time.Since(start) > 2*time.Second {
			t.Fatalf("drain left %d items, sent %d batches, took %s", q.len(), len(srv.got()), time.Since(start))
		}
	})
	t.Run("gives up at the drain time", func(t *testing.T) {
		logs := captureLog(t)
		srv := newIngestServer(t, 503, 503, 503, 503, 503, 503, 503, 503, 503, 503, 503, 503, 503, 503, 503, 503, 503, 503, 503, 503, 503, 503, 503, 503, 503, 503, 503, 503, 503, 503, 503, 503, 503, 503, 503, 503, 503, 503)
		stats := newLiveStats()
		q := newLiveQueue(stats, time.Now)
		q.requestSnapshot = func() {}
		s := newLiveSender(q, stats, srv.URL, "k", time.Now)
		s.timing = fastTiming()
		q.append(change(1, time.Now()))
		stop := runSender(t, s)
		start := time.Now()
		stop()
		took := time.Since(start)
		if took < 400*time.Millisecond || took > time.Second {
			t.Fatalf("drain took %s for a %s drain time", took, s.timing.drainFor)
		}
		if !strings.Contains(logs.String(), "drain: stopped after") {
			t.Fatalf("no drain log: %s", logs.String())
		}
	})
}

// The whole path on a fake FreeSWITCH: the connect asks for a snapshot,
// the marker's Event-Sequence is its watermark, changes read before the
// marker go before it and later ones after, in read order.
func TestEmitterEndToEnd(t *testing.T) {
	srv := newIngestServer(t)
	frame := func(name, leg string, seq int64, extra ...string) string {
		body := eventBody(name, leg, seq, extra...)
		return fmt.Sprintf("Content-Length: %d\nContent-Type: text/event-plain\n\n%s", len(body), body)
	}
	created := func(seq int64, leg string) string {
		return frame(evCreate, leg, seq, "Call-Direction", "outbound", "variable_emak_call_id", leg)
	}
	var markers atomic.Int32
	fs := newFakeFreeSWITCH(t, "ClueCon-test", func(_ int, cmd string, conn net.Conn) bool {
		switch {
		case cmd == "status":
			io.WriteString(conn, apiResponseFrame("UP\n"))
		case cmd == "global_getvar core_uuid":
			io.WriteString(conn, apiResponseFrame(lcStream))
		case cmd == "show channels as json":
			io.WriteString(conn, apiResponseFrame(`{"row_count":1,"rows":[{"uuid":"`+lcRoot+`"}]}`))
		case cmd == "uuid_dump "+lcRoot+" json":
			io.WriteString(conn, apiResponseFrame(`{"Unique-ID":"`+lcRoot+`","Call-Direction":"outbound","Answer-State":"answered","variable_emak_call_id":"`+lcRoot+`"}`))
		default:
			t.Errorf("unexpected api %q", cmd)
			return true
		}
		return false
	})
	fs.handleSendEvent = func(_ int, headers []string, conn net.Conn) {
		markers.Add(1)
		nonce := ""
		for _, h := range headers {
			if v, ok := strings.CutPrefix(h, watermarkHeader+": "); ok {
				nonce = v
			}
		}
		if !strings.Contains(strings.Join(headers, "\n"), "Event-Subclass: "+watermarkSubclass) {
			t.Errorf("marker headers %v", headers)
		}
		io.WriteString(conn, "Content-Type: command/reply\nReply-Text: +OK 1964f20a-18f4-4791-a3b6-561fea2209cd\n\n")
		io.WriteString(conn, created(498, lcRoot))
		io.WriteString(conn, frame(evExecute, lcRoot, 499, "Application", "set", "Application-Data", "a%3Db"))
		io.WriteString(conn, frame(watermarkSubclass, "", 500, watermarkHeader, nonce))
		io.WriteString(conn, frame(evAnswer, lcRoot, 501))
		io.WriteString(conn, created(502, lcBleg))
	}
	host, port := fs.hostPort()
	live := newLiveCallEmitter(liveCallConfig{ingestBase: srv.URL, key: "k"}, host, port, "ClueCon-test")
	live.sender.timing = fastTiming()
	es := NewEventSubscriber(EventSubscriberConfig{ESLHost: host, ESLPort: port, ESLPassword: "ClueCon-test", Live: live})
	es.eventProbe = probeTiming{interval: 50 * time.Millisecond, timeout: time.Second}
	stopSender := make(chan struct{})
	live.start(stopSender)
	stop := startSubscriber(t, es)
	defer stop()
	waitSubscribed(t, fs, 1)
	if got := fs.commands()[1]; got != "1:"+liveCallSubscription {
		t.Fatalf("subscription %q", got)
	}
	filters := liveCallFilters()
	waitFor(t, "the filters", func() bool { return len(fs.commands()) >= 2+len(filters) })
	cmds := fs.commands()
	for i, f := range filters {
		if cmds[2+i] != "1:"+f {
			t.Fatalf("command %d = %q, want %q", 2+i, cmds[2+i], f)
		}
	}
	for _, want := range []string{"filter Event-Name CHANNEL_HANGUP_COMPLETE", "filter Event-Subclass " + watermarkSubclass, "filter Application bridge", "filter Application lua"} {
		if !strings.Contains(strings.Join(filters, "|"), want) {
			t.Fatalf("filters lack %q: %v", want, filters)
		}
	}
	if strings.Contains(strings.Join(filters, "|"), "sofia::transfer") {
		t.Fatalf("sofia's transfer events never fire without fire-transfer-events: %v", filters)
	}
	if strings.Contains(strings.Join(filters, "|"), "CHANNEL_EXECUTE") {
		t.Fatalf("CHANNEL_EXECUTE filtered by name lets every application through: %v", filters)
	}

	waitFor(t, "three batches", func() bool { return len(srv.got()) >= 3 })
	b := srv.got()
	if len(b[0].Changes) != 1 || b[0].Changes[0].Seq != 498 || b[0].Snapshot != nil {
		t.Fatalf("first batch %+v", b[0])
	}
	snap := b[1].Snapshot
	if snap == nil || snap.Watermark != 500 || !snap.Final || snap.Part != 1 || len(snap.Legs) != 1 || snap.Legs[0].Leg != lcRoot || !snap.Legs[0].Facts.Answered {
		t.Fatalf("snapshot batch %+v", b[1])
	}
	if len(b[1].Changes) != 0 || b[1].Stream != lcStream {
		t.Fatalf("snapshot envelope %+v", b[1])
	}
	var after []int64
	for _, bb := range b[2:] {
		for _, c := range bb.Changes {
			after = append(after, c.Seq)
		}
	}
	if fmt.Sprint(after) != "[501 502]" {
		t.Fatalf("after the snapshot: %v", after)
	}
	if markers.Load() != 1 {
		t.Fatalf("%d markers for one connect", markers.Load())
	}
	close(stopSender)
	live.wait()
}

// The emitter's wider subscription leaves the broadcasts as they were:
// an originated call's call_event is forwarded for the five legacy events only.
func TestLiveSubscriptionKeepsLegacyBroadcasts(t *testing.T) {
	worker := newCaptureServer(t)
	srv := newIngestServer(t)
	frame := func(name string, extra ...string) string {
		body := eventBody(name, fxCallA, 10, extra...)
		return fmt.Sprintf("Content-Length: %d\nContent-Type: text/event-plain\n\n%s", len(body), body)
	}
	var once sync.Once
	fs := newFakeFreeSWITCH(t, "ClueCon-test", func(_ int, cmd string, conn net.Conn) bool {
		io.WriteString(conn, apiResponseFrame("UP\n"))
		once.Do(func() {
			io.WriteString(conn, frame(evProgress))
			io.WriteString(conn, frame(evExecute, "Application", "bridge"))
			io.WriteString(conn, frame(evAnswer))
		})
		return false
	})
	fs.handleSendEvent = func(int, []string, net.Conn) {}
	host, port := fs.hostPort()
	live := newLiveCallEmitter(liveCallConfig{ingestBase: srv.URL, key: "k"}, host, port, "ClueCon-test")
	es := NewEventSubscriber(EventSubscriberConfig{ESLHost: host, ESLPort: port, ESLPassword: "ClueCon-test", BroadcastURL: worker.URL, Live: live})
	es.eventProbe = probeTiming{interval: 20 * time.Millisecond, timeout: time.Second}
	es.RegisterCall(&CallRegistration{CallUUID: fxCallA, UserUUID: fxUser1, DomainUUID: fxDomainA, CreatedAt: time.Now()})
	stop := startSubscriber(t, es)
	defer stop()
	waitSubscribed(t, fs, 1)
	got := decodeWire(t, worker.next(t))
	if data, _ := got["data"].(map[string]any); data["event"] != evAnswer {
		t.Fatalf("first call_event %v", got)
	}
}
