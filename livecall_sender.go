package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

const ingestRPCPath = "/rpc/live_call_ingest"

// senderTiming is the sender's pace; a field so tests can shrink it.
type senderTiming struct {
	batchWait   time.Duration // a batch goes this long after its oldest change
	backoffMin  time.Duration
	backoffMax  time.Duration
	alertAfter  time.Duration
	heartbeat   time.Duration
	drainFor    time.Duration
	reqTimeout  time.Duration
	idleRecheck time.Duration
}

var defaultSenderTiming = senderTiming{
	batchWait:   200 * time.Millisecond,
	backoffMin:  200 * time.Millisecond,
	backoffMax:  5 * time.Second,
	alertAfter:  time.Minute,
	heartbeat:   30 * time.Second,
	drainFor:    5 * time.Second,
	reqTimeout:  5 * time.Second,
	idleRecheck: time.Second,
}

// sendOutcome classifies an ingest answer (README: Queue and sender).
type sendOutcome int

const (
	sendAcked   sendOutcome = iota // 2xx: the whole batch is applied
	sendRefused                    // 400 + 22023: our own bug; dropped, alerted
	sendRetry                      // anything else
)

// liveSender ships the queue: one batch in flight, over one kept-alive
// connection to POSTGREST_RW_DB_URL.
type liveSender struct {
	q      *liveQueue
	stats  *liveStats
	url    string
	key    string
	client *http.Client
	timing senderTiming
	now    func() time.Time

	// stream is the newest stream read, for the heartbeat.
	streamMu sync.Mutex
	stream   string
	host     string

	done chan struct{}
}

func newLiveSender(q *liveQueue, stats *liveStats, baseURL, key string, now func() time.Time) *liveSender {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConnsPerHost = 1
	transport.MaxConnsPerHost = 1
	return &liveSender{
		q:      q,
		stats:  stats,
		url:    strings.TrimRight(strings.TrimSpace(baseURL), "/") + ingestRPCPath,
		key:    key,
		client: &http.Client{Transport: transport},
		timing: defaultSenderTiming,
		now:    now,
		done:   make(chan struct{}),
	}
}

func (s *liveSender) noteStream(stream, host string) {
	s.streamMu.Lock()
	s.stream, s.host = stream, host
	s.streamMu.Unlock()
}

func (s *liveSender) currentStream() (string, string) {
	s.streamMu.Lock()
	defer s.streamMu.Unlock()
	return s.stream, s.host
}

// drainClock starts when stop closes, whatever the sender is doing, and
// cancels every request at the end of the drain time.
type drainClock struct {
	started chan struct{}
	by      time.Time
	ctx     context.Context
}

func (s *liveSender) newDrainClock(stop <-chan struct{}) *drainClock {
	ctx, cancel := context.WithCancel(context.Background())
	d := &drainClock{started: make(chan struct{}), ctx: ctx}
	go func() {
		select {
		case <-stop:
		case <-s.done:
			cancel()
			return
		}
		d.by = s.now().Add(s.timing.drainFor)
		time.AfterFunc(s.timing.drainFor, cancel)
		close(d.started)
	}()
	return d
}

func (d *drainClock) draining() bool {
	select {
	case <-d.started:
		return true
	default:
		return false
	}
}

// run sends until stop closes, then drains for at most drainFor: a planned
// restart loses nothing it could send in that time. done closes on return.
func (s *liveSender) run(stop <-chan struct{}) {
	defer close(s.done)
	drain := s.newDrainClock(stop)
	backoff := s.timing.backoffMin
	var failingSince time.Time
	alerted := false
	lastAck := s.now()
	limit := maxBatchChanges
	// inflight is the batch being retried: the same changes go again until
	// they are answered, unless a stale discard took some of them.
	var inflight *pending

	for {
		draining := drain.draining()
		if draining && !s.now().Before(drain.by) {
			if n := s.q.len(); n > 0 {
				logLive("drain: stopped after %s with %d queue items unsent", s.timing.drainFor, n)
			}
			return
		}
		s.q.expire()

		p := inflight
		if p == nil || !s.q.unchangedSince(p.gen) {
			inflight = nil
			p = s.q.peek(limit)
		}
		var wait time.Duration
		switch {
		case p == nil && draining:
			return
		case p == nil || p.waitSlot:
			if p == nil && s.now().Sub(lastAck) >= s.timing.heartbeat {
				stream, host := s.currentStream()
				if stream != "" {
					p = &pending{batch: ingestBatch{V: ingestBatchVersion, Host: host, Stream: stream, Changes: []legChange{}}}
					break
				}
			}
			wait = s.timing.idleRecheck
		case inflight == nil && p.slot == nil && !draining && len(p.batch.Changes) < limit:
			if due := p.oldest.Add(s.timing.batchWait); s.now().Before(due) {
				wait = due.Sub(s.now())
			}
		}
		if wait > 0 {
			s.sleep(wait, drain, draining, true)
			continue
		}

		body, err := encodeBatch(p.batch)
		if errors.Is(err, errTooLarge) && len(p.batch.Changes) > 1 {
			limit = len(p.batch.Changes) / 2
			inflight = nil
			continue
		}
		if err != nil {
			logLive("ALERT: a batch can't be encoded (%v); dropping %d changes of stream %s, seq %s", err, len(p.batch.Changes), p.batch.Stream, seqRange(p))
			s.stats.count("batch_unencodable")
			s.q.ack(p)
			inflight = nil
			continue
		}
		start := s.now()
		outcome, detail := s.post(drain.ctx, body)
		s.stats.batch(outcome, s.now().Sub(start), len(p.batch.Changes), p.batch.Snapshot != nil)
		switch outcome {
		case sendAcked, sendRefused:
			if outcome == sendRefused {
				logLive("ALERT: ingest refused a batch as malformed (%s): stream %s, %d changes, seq %s; dropped",
					detail, p.batch.Stream, len(p.batch.Changes), seqRange(p))
			}
			if p.lastID != 0 || p.slot != nil {
				s.q.ack(p)
			}
			inflight = nil
			lastAck = s.now()
			limit = maxBatchChanges
			backoff = s.timing.backoffMin
			if alerted {
				logLive("ingest answering again after %s", s.now().Sub(failingSince).Round(time.Second))
			}
			failingSince, alerted = time.Time{}, false
		case sendRetry:
			inflight = p
			if failingSince.IsZero() {
				failingSince = s.now()
			}
			if !alerted && s.now().Sub(failingSince) >= s.timing.alertAfter {
				logLive("ALERT: ingest failing for %s (last: %s); queuing and retrying", s.timing.alertAfter, detail)
				alerted = true
			}
			s.sleep(backoff, drain, draining, false)
			backoff *= 2
			if backoff > s.timing.backoffMax {
				backoff = s.timing.backoffMax
			}
		}
	}
}

// sleep waits for d, the end of the drain, a new change (wakeable) or,
// when the caller decided to wait before the drain began, its start.
func (s *liveSender) sleep(d time.Duration, drain *drainClock, draining, wakeable bool) {
	started := drain.started
	if draining {
		started = nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	var wake chan struct{}
	if wakeable {
		wake = s.q.wake
	}
	select {
	case <-t.C:
	case <-started:
	case <-drain.ctx.Done():
	case <-wake:
	}
}

// encode marshals the batch; errTooLarge when it would pass the ingest's
// size limit, so the sender takes fewer changes.
func encodeBatch(b ingestBatch) ([]byte, error) {
	body, err := json.Marshal(map[string]ingestBatch{"p_batch": b})
	if err != nil {
		return nil, err
	}
	if len(body) > maxBatchBytes {
		return nil, fmt.Errorf("%w: %d bytes", errTooLarge, len(body))
	}
	return body, nil
}

var errTooLarge = errors.New("batch over the size limit")

// post sends one batch; detail is a status or error class, never a body.
func (s *liveSender) post(base context.Context, body []byte) (sendOutcome, string) {
	ctx, cancel := context.WithTimeout(base, s.timing.reqTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.url, bytes.NewReader(body))
	if err != nil {
		return sendRetry, "request: " + err.Error()
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+s.key)
	// Cloudflare in front of PostgREST refuses some default client names.
	req.Header.Set("User-Agent", "fs-api/"+Version)
	resp, err := s.client.Do(req)
	if err != nil {
		s.stats.count("send_transport_error")
		s.redial()
		return sendRetry, "transport error"
	}
	defer resp.Body.Close()
	answer, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return classifyIngest(resp.StatusCode, answer)
}

// redial gives the next attempt a new connection. Through Cloudflare the
// sender holds one HTTP/2 connection, which a timed-out request leaves open
// and not idle: every retry would ride the same dead connection until the
// kernel gives up on it, minutes after the path is back.
func (s *liveSender) redial() {
	old := s.client.Transport.(*http.Transport)
	s.client.Transport = old.Clone()
	old.CloseIdleConnections()
}

// classifyIngest: only the ingest's own refusal of a malformed batch is
// final; a PostgREST schema reload (404 PGRST202), an auth error, a 429 or
// a 5xx is retried until it passes.
func classifyIngest(status int, body []byte) (sendOutcome, string) {
	if status >= 200 && status < 300 {
		return sendAcked, ""
	}
	var pgErr struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(body, &pgErr)
	detail := fmt.Sprintf("status %d", status)
	if pgErr.Code != "" {
		detail += " code " + pgErr.Code
	}
	if status == http.StatusBadRequest && pgErr.Code == "22023" {
		return sendRefused, detail
	}
	return sendRetry, detail
}

func seqRange(p *pending) string {
	if len(p.batch.Changes) == 0 {
		if p.batch.Snapshot != nil {
			return fmt.Sprintf("snapshot watermark %d part %d", p.batch.Snapshot.Watermark, p.batch.Snapshot.Part)
		}
		return "none"
	}
	return fmt.Sprintf("%d..%d", p.batch.Changes[0].Seq, p.batch.Changes[len(p.batch.Changes)-1].Seq)
}
