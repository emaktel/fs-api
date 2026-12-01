package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/textproto"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const (
	lcStream = "f66afc65-ce75-4378-b91f-5c08983d8f6f"
	lcRoot   = "11111111-2222-4333-8444-555555555501"
	lcBleg   = "11111111-2222-4333-8444-555555555502"
	lcBleg2  = "11111111-2222-4333-8444-555555555503"
	lcOther  = "11111111-2222-4333-8444-555555555599"
)

// testEmitter is an emitter whose snapshot requests are counted, not sent.
func testEmitter(t *testing.T) (*liveCallEmitter, *atomic.Int32) {
	t.Helper()
	e := newLiveCallEmitter(liveCallConfig{ingestBase: "http://127.0.0.1:1", key: "k"}, "127.0.0.1", "1", "x")
	var requests atomic.Int32
	e.q.requestSnapshot = func() { requests.Add(1) }
	return e, &requests
}

// eventBody is a text/event-plain body, values URL-encoded as FreeSWITCH sends them.
func eventBody(name, leg string, seq int64, extra ...string) []byte {
	var b strings.Builder
	if strings.Contains(name, "::") {
		fmt.Fprintf(&b, "Event-Name: CUSTOM\nEvent-Subclass: %s\n", strings.ReplaceAll(name, ":", "%3A"))
	} else {
		fmt.Fprintf(&b, "Event-Name: %s\n", name)
	}
	fmt.Fprintf(&b, "Core-UUID: %s\nFreeSWITCH-Hostname: f1-dev.example.com\nEvent-Sequence: %d\nEvent-Date-Timestamp: %d\n",
		lcStream, seq, time.Now().UnixMicro())
	if leg != "" {
		fmt.Fprintf(&b, "Unique-ID: %s\n", leg)
	}
	for i := 0; i+1 < len(extra); i += 2 {
		fmt.Fprintf(&b, "%s: %s\n", extra[i], extra[i+1])
	}
	b.WriteString("\n")
	return []byte(b.String())
}

func eventHeaders(t *testing.T, body []byte) textproto.MIMEHeader {
	t.Helper()
	ev, err := parsePlainEvent(body)
	if err != nil {
		t.Fatal(err)
	}
	return ev.Headers
}

// feed runs an event through the read loop's path: the fast skip, then
// the broadcasts' full parse or the emitter's own scan, each read through
// a getter that fails on a header the scan doesn't keep.
func feed(t *testing.T, e *liveCallEmitter, name, leg string, seq int64, extra ...string) {
	t.Helper()
	body := eventBody(name, leg, seq, extra...)
	if e.skipRaw(body, time.Now()) {
		return
	}
	get := scanFields(body)
	if legacyEvents[name] {
		get = eventFields(eventHeaders(t, body))
	}
	e.observe(strictFields(t, get), time.Now())
}

func strictFields(t *testing.T, get fieldGetter) fieldGetter {
	return func(name string) string {
		if _, ok := scannedFields[name]; !ok {
			t.Errorf("the emitter reads %q, which scanFields doesn't keep", name)
		}
		return get(name)
	}
}

// The scan reads what the full parse reads, decoded the same way.
func TestScanFieldsMatchesParse(t *testing.T) {
	body := eventBody(evHangupDone, lcRoot, 7, "Caller-Caller-ID-Name", "Front%20Desk%3A%20Main", "variable_presence_id", "101%40acme.example.com",
		"variable_sip_h_X-Unrelated", "a: b", "Hangup-Cause", "NORMAL_CLEARING", "Not-A-Header-Line", "")
	scanned, parsed := scanFields(body), eventFields(eventHeaders(t, body))
	for name := range scannedFields {
		if scanned(name) != parsed(name) {
			t.Errorf("%s: scan %q, parse %q", name, scanned(name), parsed(name))
		}
	}
	if scanned("Caller-Caller-ID-Name") != "Front Desk: Main" || scanned("variable_sip_h_X-Unrelated") != "" {
		t.Fatalf("scan read %q / %q", scanned("Caller-Caller-ID-Name"), scanned("variable_sip_h_X-Unrelated"))
	}
}

func queued(e *liveCallEmitter) []legChange {
	e.q.mu.Lock()
	defer e.q.mu.Unlock()
	var out []legChange
	for _, it := range e.q.items {
		if it.change != nil {
			out = append(out, *it.change)
		}
	}
	return out
}

func events(chs []legChange) string {
	var s []string
	for _, c := range chs {
		s = append(s, fmt.Sprintf("%s:%s", c.Event, c.Leg[len(c.Leg)-2:]))
	}
	return strings.Join(s, " ")
}

// An originated root (no gate) shows the filter alone.
func originated(t *testing.T, e *liveCallEmitter, seq int64) {
	feed(t, e, evCreate, lcRoot, seq, "Call-Direction", "outbound", "Caller-Context", "acme.example.com", "Answer-State", "ringing", "Channel-Call-State", "DOWN")
}

func TestFilterKeepsOneChangePerFactChange(t *testing.T) {
	e, _ := testEmitter(t)
	originated(t, e, 10)
	feed(t, e, evProgress, lcRoot, 11, "Channel-Call-State", "RINGING")
	feed(t, e, evProgress, lcRoot, 12, "Channel-Call-State", "RINGING")                  // repeated: nothing
	feed(t, e, evExecute, lcRoot, 13, "Application", "set", "Application-Data", "x%3D1") // no fact
	feed(t, e, evExecute, lcRoot, 14, "Application", "export", "Application-Data", "y%3D1")
	feed(t, e, evProgressMedia, lcRoot, 15)
	feed(t, e, evAnswer, lcRoot, 16)
	feed(t, e, evAnswer, lcRoot, 17) // repeated
	feed(t, e, evExecute, lcRoot, 18, "Application", "bridge", "Application-Data", "user%2F101%40acme.example.com")
	feed(t, e, evExecute, lcRoot, 19, "Application", "bridge", "Application-Data", "user%2F101%40acme.example.com") // same app and data
	feed(t, e, evBridge, lcRoot, 20, "Bridge-A-Unique-ID", lcRoot, "Bridge-B-Unique-ID", lcBleg)
	feed(t, e, evHold, lcRoot, 21)
	feed(t, e, evHold, lcRoot, 22)
	feed(t, e, evUnhold, lcRoot, 23)
	feed(t, e, evUnbridge, lcRoot, 25, "variable_transfer_disposition", "recv_replace")
	feed(t, e, evExecute, lcRoot, 26, "Application", "lua", "Application-Data", "app.lua%20voicemail%20default",
		"variable_transfer_disposition", "recv_replace")
	feed(t, e, evExecute, lcRoot, 27, "Application", "lua", "Application-Data", "page.lua")
	feed(t, e, evHangupDone, lcRoot, 28, "Hangup-Cause", "NORMAL_CLEARING", "variable_transfer_disposition", "recv_replace")

	got := queued(e)
	want := "CHANNEL_CREATE:01 CHANNEL_PROGRESS:01 CHANNEL_PROGRESS_MEDIA:01 CHANNEL_ANSWER:01 CHANNEL_EXECUTE:01 CHANNEL_BRIDGE:01 " +
		"CHANNEL_HOLD:01 CHANNEL_UNHOLD:01 CHANNEL_UNBRIDGE:01 CHANNEL_EXECUTE:01 CHANNEL_HANGUP_COMPLETE:01"
	if events(got) != want {
		t.Fatalf("changes:\n got %s\nwant %s", events(got), want)
	}
	byEvent := func(i int) legFacts { return got[i].Facts }
	if f := byEvent(1); f.Progress != "ringing" || f.Answered {
		t.Fatalf("progress change facts = %+v", f)
	}
	if f := byEvent(3); !f.Answered || f.Progress != "" {
		t.Fatalf("answer facts = %+v (progress means nothing once answered)", f)
	}
	if f := byEvent(5); f.BridgedTo != lcBleg || f.App != "bridge" || f.AppData != "user/101@acme.example.com" {
		t.Fatalf("bridge facts = %+v", f)
	}
	if f := byEvent(6); !f.Held || f.BridgedTo != lcBleg || !f.Answered {
		t.Fatalf("hold facts are the leg's whole state: %+v", f)
	}
	if byEvent(8).Transfer != "transferor" || byEvent(9).Transfer != "" || byEvent(10).Transfer != "" {
		t.Fatalf("transfer is carried by its own change only: %+v, %+v, %+v", byEvent(8), byEvent(9), byEvent(10))
	}
	if f := byEvent(9); f.App != "lua" || f.AppData != "app.lua voicemail default" || f.BridgedTo != "" {
		t.Fatalf("voicemail facts = %+v", f)
	}
	if f := byEvent(10); f.Ended != "hangup" || f.HangupCause != "NORMAL_CLEARING" {
		t.Fatalf("hangup facts = %+v", f)
	}
	if len(e.legs) != 0 {
		t.Fatalf("an ended leg is forgotten: %d legs left", len(e.legs))
	}
	for i, c := range got {
		if c.Call != lcRoot || c.stream != lcStream || c.host != "f1-dev.example.com" || c.At == 0 {
			t.Fatalf("change %d: call %q stream %q host %q at %d", i, c.Call, c.stream, c.host, c.At)
		}
	}
	e.stats.mu.Lock()
	defer e.stats.mu.Unlock()
	if e.stats.readBy[evExecute] != 6 || e.stats.keptBy[evExecute] != 2 {
		t.Fatalf("execute read/kept = %d/%d", e.stats.readBy[evExecute], e.stats.keptBy[evExecute])
	}
}

// A leg first seen mid-call (fs-api restarted) starts from what its event
// carries, so its first change never claims it unanswered or unheld.
func TestFilterSeedsUnknownLegFromItsEvent(t *testing.T) {
	e, _ := testEmitter(t)
	feed(t, e, evHold, lcBleg, 50, "Answer-State", "answered", "Channel-Call-State", "ACTIVE",
		"variable_bridge_to", lcRoot, "variable_emak_call_id", lcRoot,
		"variable_current_application", "bridge", "variable_current_application_data", "user%2F101")
	got := queued(e)
	if len(got) != 1 {
		t.Fatalf("%d changes", len(got))
	}
	f := got[0].Facts
	if !f.Answered || !f.Held || f.BridgedTo != lcRoot || f.App != "bridge" || got[0].Call != lcRoot {
		t.Fatalf("seeded facts = %+v call %s", f, got[0].Call)
	}
	if got[0].Info.FirstContext != "" {
		t.Fatalf("first_context without the CREATE = %q", got[0].Info.FirstContext)
	}
}

// The number dialed and the ring group a leg rang for go out with the leg
// (build plan §16): a change to either alone is sent, as a fact's is.
func TestCallerDestinationAndRingGroup(t *testing.T) {
	e, _ := testEmitter(t)
	const group = "6f1c2a3b-4d5e-4f60-8a1b-2c3d4e5f6071"
	feed(t, e, evCreate, lcRoot, 10, "Call-Direction", "inbound", "Caller-Context", "public", "Caller-Destination-Number", "15145550199",
		"variable_domain_name", "acme.example.com", "variable_caller_destination", "15145550199", "variable_emak_call_id", lcRoot)
	feed(t, e, evExecute, lcRoot, 11, "Caller-Destination-Number", "200", "variable_domain_name", "acme.example.com",
		"variable_caller_destination", "15145550199", "variable_emak_call_id", lcRoot,
		"Application", "lua", "Application-Data", "app.lua%20ring_groups")
	// The same step again, now carrying the ring group the app set: only the info changed.
	feed(t, e, evExecute, lcRoot, 12, "Caller-Destination-Number", "200", "variable_domain_name", "acme.example.com",
		"variable_caller_destination", "15145550199", "variable_emak_call_id", lcRoot, "variable_ring_group_uuid", group,
		"Application", "lua", "Application-Data", "app.lua%20ring_groups")
	// Nothing changed at all: nothing sent.
	feed(t, e, evExecute, lcRoot, 13, "Caller-Destination-Number", "200", "variable_domain_name", "acme.example.com",
		"variable_caller_destination", "15145550199", "variable_emak_call_id", lcRoot, "variable_ring_group_uuid", group,
		"Application", "lua", "Application-Data", "app.lua%20ring_groups")
	// A member the group dials carries it on its own leg.
	feed(t, e, evCreate, lcBleg, 14, "Call-Direction", "outbound", "variable_dialed_user", "101", "variable_dialed_domain", "acme.example.com",
		"variable_emak_call_id", lcRoot, "variable_ring_group_uuid", group, "variable_caller_destination", "15145550199")
	got := queued(e)
	var seqs []int64
	for _, c := range got {
		seqs = append(seqs, c.Seq)
	}
	if fmt.Sprint(seqs) != "[10 11 12 14]" {
		t.Fatalf("sent seqs %v, want [10 11 12 14] (12 for its ring group alone, 13 changing nothing)", seqs)
	}
	// The account gate holds the root until its routing step and sends what it held with the leg's latest info: the
	// number dialed survives the routing that rewrote destination_number.
	if got[0].Info.CallerDestination != "15145550199" || got[0].Info.DestinationNumber != "200" || got[0].Info.RingGroupID != "" {
		t.Fatalf("create info = %+v", got[0].Info)
	}
	if got[1].Info.DestinationNumber != "200" || got[1].Info.CallerDestination != "15145550199" || got[1].Info.RingGroupID != "" {
		t.Fatalf("routed info = %+v", got[1].Info)
	}
	if got[2].Info.RingGroupID != group || got[3].Info.RingGroupID != group || got[3].Leg != lcBleg {
		t.Fatalf("ring group: root %q, member %q on %s", got[2].Info.RingGroupID, got[3].Info.RingGroupID, got[3].Leg)
	}
	b, _ := json.Marshal(got[3].Info)
	for _, want := range []string{`"caller_destination":"15145550199"`, `"ring_group_uuid":"` + group + `"`} {
		if !strings.Contains(string(b), want) {
			t.Fatalf("info %s lacks %s", b, want)
		}
	}
	created, _ := json.Marshal(got[0].Info)
	if !strings.Contains(string(created), `"ring_group_uuid":null`) {
		t.Fatalf("an absent ring group must be null: %s", created)
	}
}

func TestChangeJSONShape(t *testing.T) {
	e, _ := testEmitter(t)
	feed(t, e, evCreate, lcRoot, 10, "Call-Direction", "outbound", "Caller-Context", "acme.example.com",
		"Caller-Caller-ID-Number", "%2B15145550199", "Caller-Caller-ID-Name", "Front%20Desk", "Caller-Destination-Number", "101",
		"variable_domain_name", "acme.example.com", "variable_presence_id", "101%40acme.example.com", "Channel-Name", "loopback%2F101-a",
		"variable_other_loopback_leg_uuid", lcOther, "variable_cc_side", "agent", "Caller-Channel-Created-Time", "1795916511211137",
		"Caller-Channel-Answered-Time", "0")
	feed(t, e, evAnswer, lcRoot, 11, "Caller-Context", "other.example.com")
	got := queued(e)
	b, err := json.Marshal(got[1])
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	info := m["info"].(map[string]any)
	facts := m["facts"].(map[string]any)
	if m["seq"].(float64) != 11 || m["event"] != evAnswer || m["leg"] != lcRoot || m["call"] != lcRoot {
		t.Fatalf("envelope = %v", m)
	}
	if info["context"] != "other.example.com" || info["first_context"] != "acme.example.com" {
		t.Fatalf("contexts: %v / %v", info["context"], info["first_context"])
	}
	if info["created_at"] != nil || info["relay"] != false || info["callee_id_name"] != nil {
		t.Fatalf("absent and zero values must be null, relay false: %v", info)
	}
	created, _ := json.Marshal(got[0].Info)
	for _, want := range []string{`"caller_id_number":"+15145550199"`, `"caller_id_name":"Front Desk"`, `"presence_id":"101@acme.example.com"`,
		`"loopback_peer":"` + lcOther + `"`, `"cc_side":"agent"`, `"created_at":1795916511211137`, `"answered_at":null`, `"channel_name":"loopback/101-a"`} {
		if !strings.Contains(string(created), want) {
			t.Fatalf("info %s lacks %s", created, want)
		}
	}
	for _, k := range []string{"answered", "progress", "bridged_to", "held", "app", "app_data", "ended", "hangup_cause", "transfer"} {
		if _, ok := facts[k]; !ok {
			t.Fatalf("facts lack %q: %v", k, facts)
		}
	}
}

// An inbound root's changes, and its other legs', wait for its first
// routing step and then go out in their order (§2, the account gate).
func TestGateHoldsRootUntilRoutingStep(t *testing.T) {
	e, _ := testEmitter(t)
	feed(t, e, evCreate, lcRoot, 1, "Call-Direction", "inbound", "Caller-Context", "public")
	feed(t, e, evProgress, lcRoot, 2)
	feed(t, e, evExecute, lcRoot, 3, "Application", "transfer", "Application-Data", "101%20XML%20acme.example.com")
	if n := len(queued(e)); n != 0 {
		t.Fatalf("%d changes left the gate before routing", n)
	}
	feed(t, e, evExecute, lcRoot, 4, "Application", "ivr", "Application-Data", "015e35e6-1d21-4118-8a18-818f8696b6ff", "variable_emak_call_id", lcRoot)
	feed(t, e, evCreate, lcBleg, 5, "Call-Direction", "outbound", "variable_emak_call_id", lcRoot)
	got := queued(e)
	if events(got) != "CHANNEL_CREATE:01 CHANNEL_PROGRESS:01 CHANNEL_EXECUTE:01 CHANNEL_EXECUTE:01 CHANNEL_CREATE:02" {
		t.Fatalf("released order = %s", events(got))
	}
	for i := 1; i < len(got); i++ {
		if got[i].Seq <= got[i-1].Seq {
			t.Fatalf("out of order at %d: %s", i, events(got))
		}
	}
}

// Released changes carry the accounts the routing step settled, not the
// public context the call came in with.
func TestGateReleasesWithSettledIdentity(t *testing.T) {
	e, _ := testEmitter(t)
	feed(t, e, evCreate, lcRoot, 1, "Call-Direction", "inbound", "Caller-Context", "public")
	feed(t, e, evProgress, lcRoot, 2, "Caller-Context", "public")
	feed(t, e, evExecute, lcRoot, 3, "Application", "bridge", "Application-Data", "user%2F101",
		"Caller-Context", "acme.example.com", "variable_domain_name", "acme.example.com")
	got := queued(e)
	if len(got) != 3 {
		t.Fatalf("%d changes", len(got))
	}
	for _, c := range got {
		if c.Info.Context != "acme.example.com" || c.Info.DomainName != "acme.example.com" || c.Info.FirstContext != "public" {
			t.Fatalf("%s: context %q domain %q first %q", c.Event, c.Info.Context, c.Info.DomainName, c.Info.FirstContext)
		}
	}
}

// After a reconnect the box first meets a call mid-call, here after its
// bridge has ended: nothing in its state shows the routing step it took, and
// its legs' ends must still reach the database (on f1, a call live at the
// deploy stayed answered when they were held).
func TestReconnectNeverHoldsACall(t *testing.T) {
	e, _ := testEmitter(t)
	feed(t, e, evUnbridge, lcRoot, 1, "Call-Direction", "inbound", "Answer-State", "answered", "variable_current_application", "hangup")
	feed(t, e, evHangupDone, lcBleg, 2, "Call-Direction", "outbound", "variable_emak_call_id", lcRoot)
	feed(t, e, evHangupDone, lcRoot, 3, "Call-Direction", "inbound")
	if got := events(queued(e)); got != "CHANNEL_UNBRIDGE:01 CHANNEL_HANGUP_COMPLETE:02 CHANNEL_HANGUP_COMPLETE:01" {
		t.Fatalf("got %s", got)
	}
	if len(e.gates) != 0 {
		t.Fatalf("%d gates", len(e.gates))
	}
}

// A leg whose call becomes known later (emak_call_id appears) makes a
// change even when its facts didn't change.
func TestCallChangeIsAChange(t *testing.T) {
	e, _ := testEmitter(t)
	feed(t, e, evCreate, lcBleg, 1, "Call-Direction", "outbound")
	feed(t, e, evExecute, lcBleg, 2, "Application", "transfer", "Application-Data", "101")
	feed(t, e, evExecute, lcBleg, 3, "Application", "transfer", "Application-Data", "101", "variable_emak_call_id", lcOther)
	got := queued(e)
	if len(got) != 3 || got[2].Call != lcOther {
		t.Fatalf("changes %s", events(got))
	}
}

// An answered call is sent even when no routing step comes: a fax received
// (answer, then rxfax) or a feature code, which the record lists too.
func TestGateReleasesOnAnswer(t *testing.T) {
	e, _ := testEmitter(t)
	feed(t, e, evCreate, lcRoot, 1, "Call-Direction", "inbound", "Caller-Context", "public")
	feed(t, e, evExecute, lcRoot, 2, "Application", "transfer", "Application-Data", "667%20XML%20acme.example.com")
	if n := len(queued(e)); n != 0 {
		t.Fatalf("%d changes before the answer", n)
	}
	feed(t, e, evAnswer, lcRoot, 3, "Caller-Context", "acme.example.com", "variable_domain_name", "acme.example.com")
	feed(t, e, evHangupDone, lcRoot, 4)
	got := queued(e)
	if events(got) != "CHANNEL_CREATE:01 CHANNEL_EXECUTE:01 CHANNEL_ANSWER:01 CHANNEL_HANGUP_COMPLETE:01" {
		t.Fatalf("changes %s", events(got))
	}
	if got[0].Info.DomainName != "acme.example.com" {
		t.Fatalf("released with domain %q", got[0].Info.DomainName)
	}
	if e.stats.counters["gate_no_account"] != 0 || e.stats.counters["gate_ended_unrouted"] != 0 {
		t.Fatalf("counters %v", e.stats.counters)
	}
}

// A call that reached no account (a number no destination matches, so the
// route never named a domain) is nobody's call and is never sent.
func TestGateDropsRootThatReachedNoAccount(t *testing.T) {
	e, _ := testEmitter(t)
	feed(t, e, evCreate, lcRoot, 1, "Call-Direction", "inbound", "Caller-Context", "public")
	feed(t, e, evCreate, lcBleg, 2, "Call-Direction", "outbound", "variable_emak_call_id", lcRoot)
	feed(t, e, evHangupDone, lcBleg, 3)
	feed(t, e, evHangupDone, lcRoot, 4)
	if n := len(queued(e)); n != 0 {
		t.Fatalf("an unrouted call sent %d changes", n)
	}
	if len(e.gates) != 0 || e.stats.counters["gate_no_account"] != 1 || e.stats.counters["gate_ended_unrouted"] != 0 {
		t.Fatalf("gates=%d counters=%v", len(e.gates), e.stats.counters)
	}
	// A later call on a leg the box never saw created passes: its snapshot covers it.
	feed(t, e, evAnswer, lcOther, 5, "variable_emak_call_id", lcOther)
	if n := len(queued(e)); n != 1 {
		t.Fatalf("an unknown call's change was held: %d", n)
	}
}

// A caller who hangs up before the first routing step still made a call to
// the account its DID routes to (PD-328): every change goes out in order at
// the hang-up, each with the account the route set, as at a routing step.
func TestGateSendsAnUnroutedCallThatReachedAnAccount(t *testing.T) {
	e, _ := testEmitter(t)
	feed(t, e, evCreate, lcRoot, 1, "Call-Direction", "inbound", "Caller-Context", "public")
	feed(t, e, evExecute, lcRoot, 2, "Application", "transfer", "Application-Data", "101%20XML%20acme.example.com",
		"Caller-Context", "public", "variable_domain_name", "acme.example.com", "variable_emak_call_id", lcRoot)
	feed(t, e, evProgress, lcRoot, 3, "Caller-Context", "acme.example.com", "variable_domain_name", "acme.example.com")
	if n := len(queued(e)); n != 0 {
		t.Fatalf("%d changes left the gate before the hang-up", n)
	}
	feed(t, e, evHangupDone, lcRoot, 4, "Caller-Context", "acme.example.com", "variable_domain_name", "acme.example.com",
		"Hangup-Cause", "ORIGINATOR_CANCEL")
	got := queued(e)
	if events(got) != "CHANNEL_CREATE:01 CHANNEL_EXECUTE:01 CHANNEL_PROGRESS:01 CHANNEL_HANGUP_COMPLETE:01" {
		t.Fatalf("changes %s", events(got))
	}
	for _, c := range got {
		if c.Info.DomainName != "acme.example.com" || c.Info.FirstContext != "public" {
			t.Fatalf("%s: domain %q first %q", c.Event, c.Info.DomainName, c.Info.FirstContext)
		}
	}
	if f := got[3].Facts; f.Ended != "hangup" || f.HangupCause != "ORIGINATOR_CANCEL" {
		t.Fatalf("the hang-up's facts %+v", f)
	}
	if len(e.gates) != 0 || e.stats.counters["gate_ended_unrouted"] != 1 || e.stats.counters["gate_no_account"] != 0 {
		t.Fatalf("gates=%d counters=%v", len(e.gates), e.stats.counters)
	}
	// The call is over: a late change of it isn't held again.
	feed(t, e, evHangupDone, lcBleg, 5, "Call-Direction", "outbound", "variable_emak_call_id", lcRoot)
	if n := len(queued(e)); n != 5 || len(e.gates) != 0 {
		t.Fatalf("%d changes, %d gates", n, len(e.gates))
	}
}

// A phone's call cancelled before it rang anyone (an internal call given up
// in the first second) belongs to the phone's account, which its directory
// entry names from the start.
func TestGateSendsACancelledInternalCall(t *testing.T) {
	e, _ := testEmitter(t)
	phone := []string{"Caller-Context", "acme.example.com", "variable_domain_name", "acme.example.com",
		"variable_presence_id", "100%40acme.example.com"}
	feed(t, e, evCreate, lcRoot, 1, append([]string{"Call-Direction", "inbound"}, phone...)...)
	feed(t, e, evHangupDone, lcRoot, 2, append([]string{"Hangup-Cause", "ORIGINATOR_CANCEL"}, phone...)...)
	got := queued(e)
	if events(got) != "CHANNEL_CREATE:01 CHANNEL_HANGUP_COMPLETE:01" || got[0].Info.FirstContext != "acme.example.com" {
		t.Fatalf("changes %s", events(got))
	}
}

// FreeSWITCH raises no CREATE for an INVITE refused at its digest
// challenge (a scanner's), only the hang-up: it reached no account and is
// never sent (on f1, about 110 a minute).
func TestRefusedCallIsNeverSent(t *testing.T) {
	e, _ := testEmitter(t)
	feed(t, e, evHangupDone, lcRoot, 1, "Call-Direction", "inbound", "Hangup-Cause", "CALL_REJECTED",
		"Channel-Name", "sofia%2Finternal%2F1004%40198.51.100.7%3A5060")
	if n := len(queued(e)); n != 0 || e.stats.counters["gate_no_account"] != 1 {
		t.Fatalf("%d changes, counters %v", n, e.stats.counters)
	}
	// A call the box first meets at its hang-up after a reconnect, routed to an account, still ends.
	feed(t, e, evHangupDone, lcBleg, 2, "Call-Direction", "inbound", "variable_domain_name", "acme.example.com")
	if n := len(queued(e)); n != 1 {
		t.Fatalf("a routed call's hang-up was dropped: %d", n)
	}
}

func TestGateReleasesOnBridgeOfAnyLeg(t *testing.T) {
	e, _ := testEmitter(t)
	feed(t, e, evCreate, lcRoot, 1, "Call-Direction", "inbound")
	feed(t, e, evCreate, lcBleg, 2, "Call-Direction", "outbound", "variable_emak_call_id", lcRoot)
	feed(t, e, evBridge, lcBleg, 3, "Bridge-A-Unique-ID", lcBleg, "Bridge-B-Unique-ID", lcBleg2, "variable_emak_call_id", lcRoot)
	if got := events(queued(e)); got != "CHANNEL_CREATE:01 CHANNEL_CREATE:02 CHANNEL_BRIDGE:02" {
		t.Fatalf("got %s", got)
	}
}

// CHANNEL_BRIDGE and UNBRIDGE come on the bridge's a-leg only; the b-leg's
// next change carries the bridge, and no change is made for it.
func TestBridgeReachesPeerLeg(t *testing.T) {
	e, _ := testEmitter(t)
	originated(t, e, 1)
	feed(t, e, evCreate, lcBleg, 2, "Call-Direction", "outbound", "variable_emak_call_id", lcRoot)
	feed(t, e, evBridge, lcRoot, 3, "Bridge-A-Unique-ID", lcRoot, "Bridge-B-Unique-ID", lcBleg)
	feed(t, e, evHold, lcBleg, 4)
	feed(t, e, evUnbridge, lcRoot, 5, "Bridge-A-Unique-ID", lcRoot, "Bridge-B-Unique-ID", lcBleg)
	feed(t, e, evUnhold, lcBleg, 6)
	got := queued(e)
	if events(got) != "CHANNEL_CREATE:01 CHANNEL_CREATE:02 CHANNEL_BRIDGE:01 CHANNEL_HOLD:02 CHANNEL_UNBRIDGE:01 CHANNEL_UNHOLD:02" {
		t.Fatalf("changes %s", events(got))
	}
	if got[3].Facts.BridgedTo != lcRoot || got[5].Facts.BridgedTo != "" {
		t.Fatalf("b-leg bridged_to: %q then %q", got[3].Facts.BridgedTo, got[5].Facts.BridgedTo)
	}
}

// A phone's transfer as FreeSWITCH 1.10.12 reports it on f1-dev (no sofia
// transfer events): the leg the REFER came in on gets
// transfer_disposition=recv_replace, once per transfer; the other legs'
// dispositions (replaced, bridge) and a dialplan transfer (bl_xfer in
// transfer_source) mark nothing, nor does a leg first met already carrying it.
func TestTransferFromREFER(t *testing.T) {
	e, _ := testEmitter(t)
	feed(t, e, evCreate, lcRoot, 1, "Call-Direction", "inbound", "Caller-Context", "public")
	feed(t, e, evExecute, lcRoot, 2, "Application", "transfer", "Application-Data", "101%20XML%20acme",
		"variable_transfer_source", "1795932521%3Aa17c%3Abl_xfer%3A101%2Facme%2FXML")
	feed(t, e, evExecute, lcRoot, 3, "Application", "bridge", "Application-Data", "user%2F101%40acme", "variable_emak_call_id", lcRoot)
	feed(t, e, evCreate, lcBleg, 4, "Call-Direction", "outbound", "variable_emak_call_id", lcRoot, "variable_originator", lcRoot)
	feed(t, e, evBridge, lcRoot, 5, "Bridge-A-Unique-ID", lcRoot, "Bridge-B-Unique-ID", lcBleg)
	// Blind: the caller's leg is moved (sip_refer_to), the phone's leg received the REFER.
	feed(t, e, evUnbridge, lcRoot, 6, "Bridge-A-Unique-ID", lcRoot, "Bridge-B-Unique-ID", lcBleg, "variable_sip_refer_to", "sip%3A102%40acme")
	feed(t, e, evHangupDone, lcBleg, 7, "variable_emak_call_id", lcRoot, "variable_transfer_disposition", "recv_replace")
	// Attended, seen from the consultation and the target: no marker.
	feed(t, e, evCreate, lcBleg2, 8, "Call-Direction", "outbound", "variable_emak_call_id", lcRoot)
	feed(t, e, evUnbridge, lcBleg2, 9, "variable_emak_call_id", lcRoot, "variable_transfer_disposition", "replaced")
	feed(t, e, evHangupDone, lcBleg2, 10, "variable_emak_call_id", lcRoot, "variable_transfer_disposition", "bridge")
	var marks []string
	for _, c := range queued(e) {
		if c.Facts.Transfer != "" {
			marks = append(marks, fmt.Sprintf("%s:%s:%s", c.Event, c.Leg[len(c.Leg)-2:], c.Facts.Transfer))
		}
	}
	if fmt.Sprint(marks) != "[CHANNEL_HANGUP_COMPLETE:02:transferor]" {
		t.Fatalf("transfer marks %v", marks)
	}
	for _, c := range queued(e) {
		if c.Leg == lcBleg && c.Event == evCreate && c.Info.Originator != lcRoot {
			t.Fatalf("originator %q", c.Info.Originator)
		}
		if c.Leg == lcRoot && c.Info.Originator != "" {
			t.Fatalf("an a-leg has originator %q", c.Info.Originator)
		}
	}
	// Attended, the REFER's own leg as it's taken off hold; a later change of that leg carries no marker.
	e2, _ := testEmitter(t)
	feed(t, e2, evCreate, lcOther, 20, "Call-Direction", "outbound")
	feed(t, e2, evHold, lcOther, 21)
	feed(t, e2, evUnhold, lcOther, 22, "variable_transfer_disposition", "recv_replace")
	feed(t, e2, evHangupDone, lcOther, 23, "variable_transfer_disposition", "recv_replace")
	got := queued(e2)
	if len(got) != 4 || got[2].Facts.Transfer != "transferor" || got[3].Facts.Transfer != "" {
		t.Fatalf("attended: %+v", got)
	}
	e3, _ := testEmitter(t)
	feed(t, e3, evHold, lcOther, 9, "variable_transfer_disposition", "recv_replace", "Answer-State", "answered", "variable_bridge_to", lcBleg)
	if got := queued(e3); len(got) != 1 || got[0].Facts.Transfer != "" {
		t.Fatalf("a leg first met mid-call was marked: %+v", got)
	}
}

// A leg without emak_call_id takes the call of the leg it was created for.
func TestCallOfFollowsOtherLeg(t *testing.T) {
	e, _ := testEmitter(t)
	originated(t, e, 1)
	feed(t, e, evCreate, lcBleg, 2, "Call-Direction", "outbound", "Other-Leg-Unique-ID", lcRoot)
	feed(t, e, evAnswer, lcBleg, 3)
	for _, c := range queued(e) {
		if c.Call != lcRoot {
			t.Fatalf("%s on %s has call %s", c.Event, c.Leg, c.Call)
		}
	}
}

func TestSequenceNotIncreasingIsCounted(t *testing.T) {
	e, _ := testEmitter(t)
	originated(t, e, 100)
	feed(t, e, evAnswer, lcRoot, 99)
	feed(t, e, evExecute, lcRoot, 98, "Application", "set")
	e.stats.mu.Lock()
	defer e.stats.mu.Unlock()
	if e.stats.counters["seq_not_increasing"] != 2 || e.stats.counters["leg_seq_not_increasing"] != 1 {
		t.Fatalf("counters = %v", e.stats.counters)
	}
}

func TestKeptApp(t *testing.T) {
	for _, tc := range []struct {
		app, data     string
		kept, routing bool
	}{
		{"bridge", "user/101", true, true},
		{"ivr", "uuid", true, true},
		{"callcenter", "sales@acme", true, true},
		{"conference", "3000@acme", true, true},
		{"voicemail", "default acme 101", true, true},
		{"socket", "127.0.0.1:8084 async full", true, true},
		{"rxfax", "/var/lib/freeswitch/storage/fax/acme/inbox/x.tif", true, true},
		{"transfer", "101 XML acme", true, false},
		{"lua", "app.lua voicemail default", true, true},
		{"lua", "app.lua ring_groups", true, true},
		{"lua", "survey.lua uuid map 1", true, true},
		{"lua", "/usr/share/freeswitch/scripts/survey.lua", true, true},
		{"lua", "app.lua provision", false, false},
		{"lua", "page.lua", false, false},
		{"lua", "", false, false},
		{"set", "a=b", false, false},
		{"park", "", false, false},
	} {
		kept, routing := keptApp(tc.app, tc.data)
		if kept != tc.kept || routing != tc.routing {
			t.Errorf("keptApp(%q, %q) = %v, %v", tc.app, tc.data, kept, routing)
		}
	}
}

func TestRawHeader(t *testing.T) {
	body := []byte("Event-Name: CHANNEL_EXECUTE\nApplication: set\nApplication-Data: a%3Db\n\n")
	if rawHeader(body, "Event-Name") != "CHANNEL_EXECUTE" || rawHeader(body, "Application") != "set" ||
		rawHeader(body, "Application-Data") != "a%3Db" || rawHeader(body, "Missing") != "" {
		t.Fatal("rawHeader misread")
	}
	if rawHeader([]byte("X-Application: bridge\nApplication: set\n"), "Application") != "set" {
		t.Fatal("rawHeader matched inside another header's name")
	}
}

func TestLiveCallConfig(t *testing.T) {
	full := map[string]string{"POSTGREST_RW_DB_URL": "https://db.example.com/rw", "POSTGREST_KEY": "k"}
	with := func(v string) map[string]string {
		m := map[string]string{"LIVE_CALL_EMITTER": v}
		for k, x := range full {
			m[k] = x
		}
		return m
	}
	if _, on, err := liveCallConfigFrom(envOf(full)); on || err != nil {
		t.Fatalf("unset: on=%v err=%v", on, err)
	}
	if _, on, err := liveCallConfigFrom(envOf(with("off"))); on || err != nil {
		t.Fatalf("off: on=%v err=%v", on, err)
	}
	cfg, on, err := liveCallConfigFrom(envOf(with("on")))
	if !on || err != nil || cfg.ingestBase != "https://db.example.com/rw" || cfg.key != "k" {
		t.Fatalf("on: %+v %v %v", cfg, on, err)
	}
	if _, on, err := liveCallConfigFrom(envOf(with("yes"))); on || err == nil {
		t.Fatal("an unknown value must be an error and leave the emitter off")
	}
	if _, on, err := liveCallConfigFrom(envOf(map[string]string{"LIVE_CALL_EMITTER": "on"})); on || err == nil {
		t.Fatal("on without the PostgREST values must be an error")
	}
}

// A failed write on the event connection closes it, so the read loop
// redials and asks for its own snapshot rather than living on without a
// marker writer.
func TestEventConnWriterClosesOnFailure(t *testing.T) {
	ours, theirs := net.Pipe()
	theirs.Close()
	w := &eventConnWriter{conn: ours, timeout: time.Second}
	if err := w.send("sendevent CUSTOM"); err == nil {
		t.Fatal("a write to a closed peer succeeded")
	}
	if _, err := ours.Read(make([]byte, 1)); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("our side is still open: %v", err)
	}
}

// A queue's agents as mod_callcenter reports them on f1-dev: it originates
// each agent with no session (no originator variable), and joins the one who
// answers to the caller by uuid_bridge, which gives that leg the caller as
// its originator caller profile (Other-Type: originator), so mod_xml_cdr
// writes it no CDR. An agent who never answered keeps none, and writes one.
func TestOriginatorFromCallerProfile(t *testing.T) {
	e, _ := testEmitter(t)
	feed(t, e, evCreate, lcRoot, 1, "Call-Direction", "inbound", "Caller-Context", "public", "variable_cc_side", "member")
	feed(t, e, evCreate, lcBleg, 2, "Call-Direction", "outbound", "variable_emak_call_id", lcRoot, "variable_cc_side", "agent")
	feed(t, e, evHangupDone, lcBleg, 3, "variable_emak_call_id", lcRoot, "variable_cc_side", "agent", "Hangup-Cause", "NO_ANSWER")
	feed(t, e, evCreate, lcBleg2, 4, "Call-Direction", "outbound", "variable_cc_side", "agent")
	feed(t, e, evAnswer, lcBleg2, 5, "variable_cc_side", "agent")
	feed(t, e, evBridge, lcRoot, 6, "Bridge-A-Unique-ID", lcRoot, "Bridge-B-Unique-ID", lcBleg2,
		"Other-Type", "originatee", "Other-Leg-Unique-ID", lcBleg2)
	feed(t, e, evHangupDone, lcBleg2, 7, "variable_cc_side", "agent", "Hangup-Cause", "NORMAL_CLEARING",
		"Other-Type", "originator", "Other-Leg-Unique-ID", lcRoot)
	last := map[string]legChange{}
	for _, c := range queued(e) {
		last[c.Leg] = c
	}
	if got := last[lcBleg2].Info.Originator; got != lcRoot {
		t.Fatalf("the answering agent's originator %q, want the caller's leg", got)
	}
	if got := last[lcBleg].Info.Originator; got != "" {
		t.Fatalf("an agent who never answered has originator %q", got)
	}
	if got := last[lcRoot].Info.Originator; got != "" {
		t.Fatalf("the caller's leg (originatee) has originator %q", got)
	}
}
