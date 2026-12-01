package main

import (
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"time"
)

// liveCallConfig is read once at start: turning the emitter off on a box
// is LIVE_CALL_EMITTER=off in the service's environment and a restart.
type liveCallConfig struct {
	ingestBase string
	key        string
}

// liveCallConfigFrom: the emitter runs only with LIVE_CALL_EMITTER=on and
// the PostgREST read-write URL and key (POSTGREST_RW_DB_URL, POSTGREST_KEY).
func liveCallConfigFrom(get func(string) string) (cfg liveCallConfig, on bool, err error) {
	switch v := strings.TrimSpace(get("LIVE_CALL_EMITTER")); v {
	case "", "off":
		return liveCallConfig{}, false, nil
	case "on":
	default:
		return liveCallConfig{}, false, fmt.Errorf("LIVE_CALL_EMITTER=%q is neither on nor off", v)
	}
	cfg = liveCallConfig{ingestBase: strings.TrimSpace(get("POSTGREST_RW_DB_URL")), key: strings.TrimSpace(get("POSTGREST_KEY"))}
	if cfg.ingestBase == "" || cfg.key == "" {
		return liveCallConfig{}, false, fmt.Errorf("LIVE_CALL_EMITTER=on needs POSTGREST_RW_DB_URL and POSTGREST_KEY")
	}
	return cfg, true, nil
}

func newLiveCallEmitter(cfg liveCallConfig, eslHost, eslPort, eslPassword string) *liveCallEmitter {
	now := time.Now
	stats := newLiveStats()
	q := newLiveQueue(stats, now)
	markers := newMarkerState(now)
	q.requestSnapshot = markers.request
	e := &liveCallEmitter{
		q:      q,
		stats:  stats,
		sender: newLiveSender(q, stats, cfg.ingestBase, cfg.key, now),
		snapper: &snapshotter{
			addr:       net.JoinHostPort(eslHost, eslPort),
			password:   eslPassword,
			q:          q,
			stats:      stats,
			cmdTimeout: 5 * time.Second,
			total:      2 * time.Minute,
			retryAfter: 5 * time.Second,
			request:    markers.request,
			now:        now,
		},
		markers:    markers,
		now:        now,
		legMaxIdle: 12 * time.Hour,
		gateMaxAge: time.Hour,
	}
	e.connected()
	return e
}

// start runs the sender and the per-minute report until stop closes.
func (e *liveCallEmitter) start(stop <-chan struct{}) {
	go e.sender.run(stop)
	go func() {
		var usage procUsage
		usage.sample(e.now())
		t := time.NewTicker(time.Minute)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				logLive("%s", e.stats.report(usage.sample(e.now())))
			}
		}
	}()
}

// wait returns once the sender has drained (at most its drain time).
func (e *liveCallEmitter) wait() { <-e.sender.done }

// eventConnWriter serializes the writes on the event connection: the
// liveness probe and the snapshot marker. A failed write closes the
// connection, so the read loop ends and Start redials; the new connection
// asks for its own snapshot.
type eventConnWriter struct {
	mu      sync.Mutex
	conn    net.Conn
	timeout time.Duration
}

func (w *eventConnWriter) send(cmd string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	err := w.conn.SetWriteDeadline(time.Now().Add(w.timeout))
	if err == nil {
		_, err = io.WriteString(w.conn, cmd+"\n\n")
	}
	if err != nil {
		w.conn.Close()
	}
	return err
}
