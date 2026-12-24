package main

// The live call state emitter (README: Live call state emitter).
// The read loop turns each ESL event into at most one leg change (filter),
// holds a root's changes until its first routing step or its end (gate) and
// appends them in read order to a bounded queue; the sender ships the queue in batches to
// the database's live_call_ingest. The box derives no call status.

import (
	"bytes"
	"encoding/json"
	"log"
	"net/textproto"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	// liveCallSubscription adds what leg facts need to the legacy
	// broadcasts' five events, which stay subscribed until the app switch.
	liveCallSubscription = "event plain CHANNEL_CREATE CHANNEL_PROGRESS CHANNEL_PROGRESS_MEDIA CHANNEL_ANSWER " +
		"CHANNEL_BRIDGE CHANNEL_UNBRIDGE CHANNEL_HOLD CHANNEL_UNHOLD CHANNEL_EXECUTE CHANNEL_HANGUP " +
		"CHANNEL_HANGUP_COMPLETE CHANNEL_DESTROY CUSTOM " + watermarkSubclass + " " + conferenceSubclass

	// watermarkSubclass is the marker event the box fires into FreeSWITCH
	// before a snapshot: its Event-Sequence is the snapshot's watermark, and
	// its place in the stream is the snapshot's place in the queue.
	watermarkSubclass = "emak::live_call_watermark"
	watermarkHeader   = "Emak-Marker"

	ingestBatchVersion = 1
	maxBatchChanges    = 200
	maxSnapshotPartLeg = 200
	// maxBatchBytes stays under the ingest's 512 KB refusal with room for the envelope.
	maxBatchBytes   = 480 << 10
	maxAppDataBytes = 1024
	maxInfoBytes    = 256
	// gateHoldCap bounds what one unrouted root holds; a root makes a handful
	// of changes before its first routing step.
	gateHoldCap = 32
)

// optString marshals "" as null: the ingest reads absent facts as null.
type optString string

func (s optString) MarshalJSON() ([]byte, error) {
	if s == "" {
		return []byte("null"), nil
	}
	return json.Marshal(string(s))
}

// optMicros marshals 0 as null (FreeSWITCH's "never" for its channel times).
type optMicros int64

func (m optMicros) MarshalJSON() ([]byte, error) {
	if m == 0 {
		return []byte("null"), nil
	}
	return []byte(strconv.FormatInt(int64(m), 10)), nil
}

// legFacts is a leg's complete state; a change carries it whole, so the
// ingest sets it when the change is newer than the leg's last one.
type legFacts struct {
	Answered    bool      `json:"answered"`
	Progress    optString `json:"progress"`
	BridgedTo   optString `json:"bridged_to"`
	Held        bool      `json:"held"`
	App         optString `json:"app"`
	AppData     optString `json:"app_data"`
	Ended       optString `json:"ended"`
	HangupCause optString `json:"hangup_cause"`
	// Transfer is a moment, not a state: only the change where FreeSWITCH
	// reports a phone's transfer (REFER) on this leg carries it.
	Transfer optString `json:"transfer"`
}

// normalize keeps one representation per state: progress means nothing
// once a leg is answered.
func (f legFacts) normalize() legFacts {
	if f.Answered {
		f.Progress = ""
	}
	return f
}

// legInfo identifies a leg. Accounts are derived from domain_name, context
// and presence_id by the database; the box never sends an account id.
type legInfo struct {
	Direction     optString `json:"direction"`
	CallDirection optString `json:"call_direction"`
	Context       optString `json:"context"`
	// FirstContext is Caller-Context as the leg's CHANNEL_CREATE carried it:
	// by the routing step a call dialed to another account (*611) has moved
	// to that account's context, and reconcile tells the placing account
	// from the first one. Null when the box never saw the CREATE.
	FirstContext      optString `json:"first_context"`
	ChannelName       optString `json:"channel_name"`
	CallerIDNumber    optString `json:"caller_id_number"`
	CallerIDName      optString `json:"caller_id_name"`
	DestinationNumber optString `json:"destination_number"`
	// CallerDestination is the number the caller dialed, as FusionPBX keeps
	// it once routing has rewritten destination_number: the record's "to"
	// and phone_number_id read it, so the live view does too.
	CallerDestination optString `json:"caller_destination"`
	CalleeIDNumber    optString `json:"callee_id_number"`
	CalleeIDName      optString `json:"callee_id_name"`
	DomainName        optString `json:"domain_name"`
	PresenceID        optString `json:"presence_id"`
	DialedUser        optString `json:"dialed_user"`
	DialedDomain      optString `json:"dialed_domain"`
	OtherLeg          optString `json:"other_leg"`
	TransferSource    optString `json:"transfer_source"`
	CCQueue           optString `json:"cc_queue"`
	CCSide            optString `json:"cc_side"`
	// RingGroupID is the FusionPBX ring group a leg rang for (the
	// ring_groups app sets it on the legs it dials): the live call's
	// ring_group_ids and its destination.
	RingGroupID  optString `json:"ring_group_uuid"`
	LoopbackPeer optString `json:"loopback_peer"`
	// Originator is the channel FreeSWITCH holds as this leg's originator
	// (a bridge's b-leg: originated from another channel, or joined to one
	// by uuid_bridge, as mod_callcenter joins the agent who answers); null
	// for a leg that came in. With log-b-leg off, mod_xml_cdr writes no CDR
	// for such a leg, which the record's due rule must not wait for.
	Originator optString `json:"originator"`
	CreatedAt  optMicros `json:"created_at"`
	AnsweredAt optMicros `json:"answered_at"`
	// Relay marks a leg that came from another call server of the same
	// installation (X-EMAK-Call-Id); nothing sets that header yet, so no leg
	// is one.
	Relay bool `json:"relay"`
}

type legChange struct {
	Seq   int64    `json:"seq"`
	At    int64    `json:"at"`
	Event string   `json:"event"`
	Leg   string   `json:"leg"`
	Call  string   `json:"call"`
	Facts legFacts `json:"facts"`
	Info  legInfo  `json:"info"`

	stream string
	host   string
	// first: the box had seen nothing of the leg before this change.
	first bool
}

type snapshotLeg struct {
	Leg   string   `json:"leg"`
	Call  string   `json:"call"`
	Facts legFacts `json:"facts"`
	Info  legInfo  `json:"info"`
}

type snapshotPart struct {
	Watermark int64         `json:"watermark"`
	Part      int           `json:"part"`
	Final     bool          `json:"final"`
	Legs      []snapshotLeg `json:"legs"`
}

type ingestBatch struct {
	V        int           `json:"v"`
	Host     string        `json:"host"`
	Stream   string        `json:"stream"`
	Changes  []legChange   `json:"changes"`
	Snapshot *snapshotPart `json:"snapshot"`
}

// fieldGetter reads one decoded header (an event) or field (a uuid_dump).
type fieldGetter func(name string) string

func eventFields(h textproto.MIMEHeader) fieldGetter {
	return func(name string) string { return eslDecode(h.Get(name)) }
}

func dumpFields(dump map[string]any) fieldGetter {
	return func(name string) string {
		s, _ := dump[name].(string)
		return s
	}
}

// truncUTF8 cuts s to at most n bytes without splitting a character.
func truncUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	s = s[:n]
	for len(s) > 0 && !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}

func micros(s string) optMicros {
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n < 0 {
		return 0
	}
	return optMicros(n)
}

func infoFrom(get fieldGetter) legInfo {
	str := func(name string) optString { return optString(truncUTF8(get(name), maxInfoBytes)) }
	return legInfo{
		Direction:         str("Call-Direction"),
		CallDirection:     str("variable_call_direction"),
		Context:           str("Caller-Context"),
		ChannelName:       str("Channel-Name"),
		CallerIDNumber:    str("Caller-Caller-ID-Number"),
		CallerIDName:      str("Caller-Caller-ID-Name"),
		DestinationNumber: str("Caller-Destination-Number"),
		CallerDestination: str("variable_caller_destination"),
		CalleeIDNumber:    str("Caller-Callee-ID-Number"),
		CalleeIDName:      str("Caller-Callee-ID-Name"),
		DomainName:        str("variable_domain_name"),
		PresenceID:        str("variable_presence_id"),
		DialedUser:        str("variable_dialed_user"),
		DialedDomain:      str("variable_dialed_domain"),
		OtherLeg:          str("Other-Leg-Unique-ID"),
		TransferSource:    str("variable_transfer_source"),
		CCQueue:           str("variable_cc_queue"),
		CCSide:            str("variable_cc_side"),
		RingGroupID:       str("variable_ring_group_uuid"),
		LoopbackPeer:      str("variable_other_loopback_leg_uuid"),
		Originator:        optString(truncUTF8(originatorOf(get), maxInfoBytes)),
		CreatedAt:         micros(get("Caller-Channel-Created-Time")),
		AnsweredAt:        micros(get("Caller-Channel-Answered-Time")),
	}
}

// originatorOf is the leg's originator as mod_xml_cdr tests it (the
// channel's originator caller profile, reported as Other-Type: originator),
// else the originator variable an originate sets: uuid_bridge sets the
// profile on the leg it joins, and no variable.
func originatorOf(get fieldGetter) string {
	if get("Other-Type") == "originator" {
		if other := get("Other-Leg-Unique-ID"); other != "" {
			return other
		}
	}
	return get("variable_originator")
}

// bridgeVariable names the leg a channel is bridged to while it is, and is
// cleared at unbridge (switch_ivr_bridge.c, SWITCH_BRIDGE_VARIABLE).
const bridgeVariable = "variable_bridge_to"

// factsFrom reads a leg's state from the channel fields every event and
// uuid_dump carry. It seeds a leg the box hasn't seen since it connected,
// and is the whole state of a snapshot leg.
func factsFrom(get fieldGetter) legFacts {
	f := legFacts{
		Answered:  get("Answer-State") == "answered" || micros(get("Caller-Channel-Answered-Time")) > 0,
		Held:      get("Channel-Call-State") == "HELD",
		BridgedTo: optString(get(bridgeVariable)),
	}
	// show channels still lists a channel FreeSWITCH is tearing down. A
	// snapshot taken then is the state at its watermark, after the hangup
	// that went out before it: listing the leg open would reopen it.
	if get("Answer-State") == "hangup" || get("Channel-Call-State") == "HANGUP" {
		f.Ended, f.HangupCause = "hangup", optString(get("variable_hangup_cause"))
	}
	switch {
	case get("Answer-State") == "early" || get("Channel-Call-State") == "EARLY":
		f.Progress = "early_media"
	case get("Channel-Call-State") == "RINGING":
		f.Progress = "ringing"
	}
	if app, data := get("variable_current_application"), get("variable_current_application_data"); app != "" {
		if kept, _ := keptApp(app, data); kept {
			f.App, f.AppData = optString(app), optString(truncUTF8(data, maxAppDataBytes))
		}
	}
	return f.normalize()
}

// keptApp: whether an application changes a leg fact, and whether it
// is a routing step, the moment a root's accounts are settled (the
// account gate). FusionPBX runs voicemail, ring groups and surveys as Lua.
func keptApp(app, data string) (kept, routing bool) {
	if r, ok := keptApplications[app]; ok {
		return true, r
	}
	switch app {
	case "lua":
		f := strings.Fields(data)
		if len(f) == 0 {
			return false, false
		}
		switch path.Base(f[0]) {
		case "app.lua":
			if len(f) > 1 && (f[1] == "voicemail" || f[1] == "ring_groups") {
				return true, true
			}
		case "survey.lua":
			return true, true
		}
	}
	return false, false
}

// keptApplications: each application that changes a fact, and whether it
// is a routing step. Lua is decided by its script (keptApp).
var keptApplications = map[string]bool{
	"bridge": true, "ivr": true, "callcenter": true, "conference": true, "voicemail": true, "socket": true,
	"rxfax": true, "transfer": false,
}

// liveCallFilters are the ESL filter lines that keep, inside FreeSWITCH,
// the CHANNEL_EXECUTE of other applications from ever reaching fs-api:
// they are most of the stream, and FreeSWITCH serializes each event it
// sends. Filters are OR'd per header, so every subscribed event name is
// one too.
func liveCallFilters() []string {
	var lines []string
	for _, name := range strings.Fields(strings.TrimPrefix(liveCallSubscription, "event plain ")) {
		switch {
		case name == "CUSTOM" || name == evExecute:
		case name == conferenceSubclass:
			// Not who speaks, which a conference tells at every word.
			for _, action := range conferenceActions {
				lines = append(lines, "filter Action "+action)
			}
		case strings.Contains(name, "::"):
			lines = append(lines, "filter Event-Subclass "+name)
		default:
			lines = append(lines, "filter Event-Name "+name)
		}
	}
	apps := []string{"lua"}
	for app := range keptApplications {
		apps = append(apps, app)
	}
	sort.Strings(apps)
	for _, app := range apps {
		lines = append(lines, "filter Application "+app)
	}
	return lines
}

// legState is what the filter knows of a leg: its call and its facts as last sent.
type legState struct {
	call         string
	firstContext optString
	facts        legFacts
	// disposition is the leg's transfer_disposition as last seen, so a
	// transfer is marked once, on the change where it first appears.
	disposition string
	// info is the leg's identity as its latest event carried it, which a
	// change held by the gate takes on release.
	info     legInfo
	lastSeq  int64
	lastSeen time.Time
}

// callGate holds an unrouted root's changes (and its other legs') until
// its first routing step or its answer, whichever comes first. An answered
// call is being handled (a fax received, a feature code's prompts) and the
// record will list it; by then the DID route has set its account. A root
// that ends first is sent too when it reached an account.
type callGate struct {
	released bool
	held     []*legChange
	created  time.Time
}

// liveCallEmitter's maps and counters are owned by the read loop; the
// queue, stats and snapshot request are its shared parts.
type liveCallEmitter struct {
	q       *liveQueue
	stats   *liveStats
	sender  *liveSender
	snapper *snapshotter

	legs  map[string]*legState
	gates map[string]*callGate

	stream     string
	lastSeq    int64
	markers    *markerState
	now        func() time.Time
	lastSweep  time.Time
	legMaxIdle time.Duration
	gateMaxAge time.Duration
}

const (
	evCreate        = "CHANNEL_CREATE"
	evProgress      = "CHANNEL_PROGRESS"
	evProgressMedia = "CHANNEL_PROGRESS_MEDIA"
	evAnswer        = "CHANNEL_ANSWER"
	evBridge        = "CHANNEL_BRIDGE"
	evUnbridge      = "CHANNEL_UNBRIDGE"
	evHold          = "CHANNEL_HOLD"
	evUnhold        = "CHANNEL_UNHOLD"
	evExecute       = "CHANNEL_EXECUTE"
	evHangupDone    = "CHANNEL_HANGUP_COMPLETE"
)

// eventName is Event-Name, or the subclass of a CUSTOM event.
func eventName(get func(string) string) string {
	name := get("Event-Name")
	if name == "CUSTOM" {
		return get("Event-Subclass")
	}
	return name
}

// skipRaw drops, before the full parse, a CHANNEL_EXECUTE whose application
// changes no fact: it is most of the stream (every set and export a
// dialplan runs) and nothing else reads it. It counts and times it as read.
func (e *liveCallEmitter) skipRaw(body []byte, readAt time.Time) bool {
	if rawHeader(body, "Event-Name") != evExecute {
		return false
	}
	if kept, _ := keptApp(eslDecode(rawHeader(body, "Application")), eslDecode(rawHeader(body, "Application-Data"))); kept {
		return false
	}
	e.stats.read(evExecute)
	e.noteSeq(rawHeader(body, "Core-UUID"), parseInt(rawHeader(body, "Event-Sequence")))
	e.stats.lag(parseInt(rawHeader(body, "Event-Date-Timestamp")), readAt)
	return true
}

// rawHeader finds one header's raw value in a text/event-plain body.
func rawHeader(body []byte, name string) string {
	key := []byte(name + ": ")
	i := 0
	if !bytes.HasPrefix(body, key) {
		j := bytes.Index(body, append([]byte{'\n'}, key...))
		if j < 0 {
			return ""
		}
		i = j + 1
	}
	v := body[i+len(key):]
	if end := bytes.IndexByte(v, '\n'); end >= 0 {
		v = v[:end]
	}
	return string(v)
}

func parseInt(s string) int64 {
	n, _ := strconv.ParseInt(s, 10, 64)
	return n
}

// noteSeq counts an Event-Sequence not higher than the one read before it
// in the same stream (README: Order).
func (e *liveCallEmitter) noteSeq(stream string, seq int64) {
	if stream != e.stream {
		e.stream, e.lastSeq = stream, seq
		return
	}
	if seq <= e.lastSeq {
		e.stats.count("seq_not_increasing")
		return
	}
	e.lastSeq = seq
}

// connected resets what the box knows of legs: events may have been missed
// while it was away, and a stale fact would hide a real change. The
// snapshot the caller requests puts the database right.
func (e *liveCallEmitter) connected() {
	e.legs = make(map[string]*legState)
	e.gates = make(map[string]*callGate)
	e.stream, e.lastSeq = "", 0
}

// observe runs in the read loop, for every parsed event, before any goroutine.
func (e *liveCallEmitter) observe(get fieldGetter, readAt time.Time) {
	name := eventName(get)
	stream, host := get("Core-UUID"), get("FreeSWITCH-Hostname")
	seq, at := parseInt(get("Event-Sequence")), parseInt(get("Event-Date-Timestamp"))
	e.stats.read(name)
	if stream != "" && stream != e.stream {
		e.sender.noteStream(stream, host)
	}
	e.noteSeq(stream, seq)
	defer e.stats.lag(at, readAt)

	if name == watermarkSubclass {
		e.onMarker(get(watermarkHeader), stream, host, seq)
		return
	}
	ch, routing := e.filter(name, get, seq, at)
	if ch == nil {
		return
	}
	ch.stream, ch.host = stream, host
	e.stats.kept(name)
	e.admit(ch, routing, get("Call-Direction"))
}

// filter turns one event into the leg's change, or nil when no fact changed.
func (e *liveCallEmitter) filter(name string, get fieldGetter, seq, at int64) (*legChange, bool) {
	leg := get("Unique-ID")
	if leg == "" {
		return nil, false
	}
	routing := false
	st, known := e.legs[leg]
	var next legFacts
	if known {
		next = st.facts
	} else {
		st = &legState{}
		next = factsFrom(get)
	}
	switch name {
	case evCreate:
		st.firstContext = optString(truncUTF8(get("Caller-Context"), maxInfoBytes))
	case evProgress:
		if next.Progress == "" {
			next.Progress = "ringing"
		}
	case evProgressMedia:
		next.Progress = "early_media"
	case evAnswer:
		next.Answered = true
	case evBridge:
		next.BridgedTo = optString(bridgePeer(get, leg))
		e.setPeerBridge(string(next.BridgedTo), leg, optString(leg))
		routing = true
	case evUnbridge:
		e.setPeerBridge(string(next.BridgedTo), leg, "")
		next.BridgedTo = ""
	case evHold:
		next.Held = true
	case evUnhold:
		next.Held = false
	case evExecute:
		app, data := get("Application"), get("Application-Data")
		kept, r := keptApp(app, data)
		if !kept {
			return nil, false
		}
		next.App, next.AppData = optString(app), optString(truncUTF8(data, maxAppDataBytes))
		routing = r
	case evHangupDone:
		next.Ended, next.HangupCause = "hangup", optString(get("Hangup-Cause"))
	default:
		return nil, false
	}
	next.Transfer = transferMarker(get, st, known)
	next = next.normalize()

	prevCall := st.call
	st.call = e.callOf(get, leg, st)
	st.lastSeen = e.now()
	if known && seq <= st.lastSeq {
		e.stats.count("leg_seq_not_increasing")
	}
	info := infoFrom(get)
	// The number dialed and the ring group are what the live view reports
	// (to, phone_number_id, ring_group_ids): a change to either alone is
	// sent, as a fact's is.
	changed := !known || next != st.facts || st.call != prevCall || name == evHangupDone ||
		info.CallerDestination != st.info.CallerDestination || info.RingGroupID != st.info.RingGroupID
	if seq > st.lastSeq {
		st.lastSeq = seq
	}
	ch := &legChange{Seq: seq, At: at, Event: name, Leg: leg, Call: st.call, Facts: next, Info: info, first: !known}
	ch.Info.FirstContext = st.firstContext
	st.info = ch.Info
	next.Transfer = ""
	st.facts = next
	if name == evHangupDone {
		delete(e.legs, leg)
	} else {
		e.legs[leg] = st
	}
	if !changed {
		return nil, false
	}
	return ch, routing
}

// transferMarker reads a transfer a phone asked for (REFER) from what
// FreeSWITCH writes on the legs it moved: it raises no event of its own
// (sofia's transfer events need fire-transfer-events, which no profile sets).
// Exactly one leg per transfer, the one the REFER came in on, gets
// transfer_disposition=recv_replace: blind (at its hangup, before the target
// rings) and attended (as it's taken off hold). The others it writes are the
// same transfer seen from elsewhere: replaced on the consultation leg, bridge
// on the target's (as FreeSWITCH 1.10.12 reports it). A dialplan transfer writes
// none. A leg first met mid-call keeps what it carries unmarked: that
// transfer was before the box saw it.
func transferMarker(get fieldGetter, st *legState, known bool) optString {
	disposition := get("variable_transfer_disposition")
	marker := optString("")
	if known && disposition == "recv_replace" && st.disposition != disposition {
		marker = "transferor"
	}
	if disposition != "" {
		st.disposition = disposition
	}
	return marker
}

// setPeerBridge records the bridge on its other leg too, which gets no
// event of its own: its next change carries it.
func (e *liveCallEmitter) setPeerBridge(peer, leg string, to optString) {
	st, ok := e.legs[peer]
	if !ok || peer == leg {
		return
	}
	if to != "" || st.facts.BridgedTo == optString(leg) {
		st.facts.BridgedTo = to
	}
}

// bridgePeer is the other side of a CHANNEL_BRIDGE, which FreeSWITCH
// raises on the bridge's a-leg only.
func bridgePeer(get fieldGetter, leg string) string {
	if b := get("Bridge-B-Unique-ID"); b != "" && b != leg {
		return b
	}
	if a := get("Bridge-A-Unique-ID"); a != "" && a != leg {
		return a
	}
	return get("Other-Leg-Unique-ID")
}

// callOf is the leg's call: emak_call_id (the dialplan exports it to every
// leg), else what the box already knew, else the call of the leg it was
// created for, else the leg itself (a root before the dialplan has set it,
// or a leg originated through the API).
func (e *liveCallEmitter) callOf(get fieldGetter, leg string, st *legState) string {
	if id := get("variable_emak_call_id"); canonicalUUID.MatchString(id) {
		return id
	}
	if st.call != "" {
		return st.call
	}
	if other, ok := e.legs[get("Other-Leg-Unique-ID")]; ok && other.call != "" {
		return other.call
	}
	return leg
}

// admit applies the account gate and appends to the queue.
func (e *liveCallEmitter) admit(ch *legChange, routing bool, direction string) {
	g := e.gates[ch.Call]
	isRoot := ch.Leg == ch.Call
	// A root created by an inbound call waits for its routing step. One the
	// box first meets mid-call (it reconnected) doesn't: the connect's
	// snapshot already sent it if it had routed, and its state can no longer
	// show a routing step it took before (a bridge since ended), so holding
	// it would drop its hangup. One originated through the API carries its
	// account from the start.
	if g == nil && isRoot && ch.Event == evCreate && direction == "inbound" {
		g = &callGate{created: e.now()}
		e.gates[ch.Call] = g
	}
	rootEnded := isRoot && ch.Event == evHangupDone
	switch {
	case g == nil && rootEnded && ch.first && direction == "inbound" && ch.Info.DomainName == "":
		// A call refused before it began (a scanner's INVITE failing its
		// digest challenge) raises its hang-up and no CREATE: it reached no
		// account.
		e.stats.count("gate_no_account")
	case g == nil:
		e.q.append(ch)
	case g.released:
		e.q.append(ch)
		if rootEnded {
			delete(e.gates, ch.Call)
		}
	case routing || ch.Facts.Answered:
		e.release(g, ch)
		e.stats.count("gate_released")
		if rootEnded {
			delete(e.gates, ch.Call)
		}
	case rootEnded:
		// Every call that reached an account is one of its calls, however
		// short: FusionPBX names the account in domain_name, set by
		// the DID's route (inline, while the call routes) or, for a phone's
		// call, by its directory entry. One that reached none (a number no
		// destination matches) is nobody's call.
		delete(e.gates, ch.Call)
		if ch.Info.DomainName == "" {
			e.stats.count("gate_no_account")
			return
		}
		e.release(g, ch)
		e.stats.count("gate_ended_unrouted")
	case len(g.held) < gateHoldCap:
		g.held = append(g.held, ch)
	default:
		e.stats.count("gate_hold_full")
	}
}

// release sends what the gate held and the change that opened it, in
// order, each with its leg's identity as of that change: what the gate
// waited for (the call's accounts) is in it only now.
func (e *liveCallEmitter) release(g *callGate, last *legChange) {
	g.released = true
	held := append(g.held, last)
	g.held = nil
	latest := make(map[string]legInfo, len(held))
	for _, ch := range held {
		latest[ch.Leg] = ch.Info
	}
	for leg := range latest {
		if st, ok := e.legs[leg]; ok {
			latest[leg] = st.info
		}
	}
	for _, ch := range held {
		ch.Info = latest[ch.Leg]
		e.q.append(ch)
	}
}

// sweep drops what a lost hangup left behind: legs silent for a long time
// and roots that never routed.
func (e *liveCallEmitter) sweep() {
	now := e.now()
	if now.Sub(e.lastSweep) < time.Minute {
		return
	}
	e.lastSweep = now
	for id, st := range e.legs {
		if now.Sub(st.lastSeen) > e.legMaxIdle {
			delete(e.legs, id)
		}
	}
	for id, g := range e.gates {
		if !g.released && now.Sub(g.created) > e.gateMaxAge {
			delete(e.gates, id)
			e.stats.count("gate_expired")
		}
	}
}

// onMarker places the requested snapshot at the marker's place in the
// stream and starts reading the channels.
func (e *liveCallEmitter) onMarker(nonce, stream, host string, seq int64) {
	if !e.markers.matches(nonce) {
		return
	}
	slot := e.q.placeSnapshot(seq, stream, host)
	go e.snapper.fill(slot)
}

func logLive(format string, args ...any) {
	log.Printf("[LiveCall] "+format, args...)
}
