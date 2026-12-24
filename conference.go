package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/mux"
	"github.com/percipia/eslgo"
)

// The room AddToConference makes for a call: how each participant is dialed, who is there, taking one out, passing on the
// last one left, and what keeps a conference of two as good as a plain call.

// conferenceAddedTo is the variable that names, on the leg of a dialed participant, the room it was dialed for.
// mod_conference sets conference_name only once the leg has joined, so this is what tells a room's own ringing leg.
const conferenceAddedTo = "conference_added_to"

// conferenceParticipantOf names the room on the leg of the phone behind a participant's loopback (attendConference).
const conferenceParticipantOf = "conference_participant_of"

// conferenceKnownAs is, on an outside phone, the number that was dialed to reach it (phoneOf).
const conferenceKnownAs = "conference_known_as"

// conferenceProfile is a silent ad-hoc conference profile (FusionPBX DB profile "softphone": no enter/exit tones, no
// "you are the only person" announcement, no MOH, no comfort noise), so a merge is seamless.
const conferenceProfile = "softphone"

const conferenceListTimeout = 10 * time.Second

// maxAskedParticipants bounds the channel dumps one request can make.
const maxAskedParticipants = 20

const (
	participantRinging = "ringing"
	participantJoined  = "joined"
	participantEnded   = "ended"
)

var errConferenceEnded = errors.New("the conference has ended")

// newParticipantUUID chooses the uuid of a dialed participant's leg, so that it is known before the leg exists.
var newParticipantUUID = func() string { return uuid.New().String() }

// ConferenceAddedResponse answers POST /v1/calls/{uuid}/conference.
type ConferenceAddedResponse struct {
	Status  string `json:"status"`
	Message string `json:"message"`
	// ParticipantUUID is the added participant's leg, from its first ring until it leaves.
	ParticipantUUID string `json:"participant_uuid"`
}

type ConferenceParticipant struct {
	UUID  string `json:"uuid"`
	State string `json:"state"`
	// Who has joined: an extension, or an outside number.
	Number string `json:"number,omitempty"`
	Name   string `json:"name,omitempty"`
}

// ConferenceParticipantsResponse answers GET /v1/calls/{uuid}/conference.
type ConferenceParticipantsResponse struct {
	Status       string                  `json:"status"`
	Conference   string                  `json:"conference"`
	Participants []ConferenceParticipant `json:"participants"`
}

// conferenceDial has FreeSWITCH call a participant in the background, and put them in the room once they answer. It is a call
// of its own, not the room's `bgdial`: FreeSWITCH (1.10.12) crashes when a conference ends while that still rings someone.
func conferenceDial(call *CallContextInfo, room, participant, tollAllow, dest string) string {
	return fmt.Sprintf("bgapi originate %s &conference(%s@%s)%s",
		buildConferenceDialString(call, room, participant, tollAllow, dest), room, conferenceProfile, conferenceCallerID(call))
}

// buildConferenceDialString is whom conferenceDial calls, and with what. The loopback enters the call's own
// dialplan context, so an extension, an outside number and its gateways are routed as for any call the extension places.
// For the dialplan to treat it as one, the loopback's dialplan leg gets what it reads from the extension's channel:
//   - toll_allow: the same toll classes gate the dial;
//   - effective_caller_id_number and effective_caller_id_name: the extension itself (addedBy), as who places the call;
//   - outbound_caller_id_number and outbound_caller_id_name: what an outbound route presents outside. Without the number
//     it would present the extension's, which carriers refuse; without the name, the extension's own;
//   - conference_added_to: that the call is a participant's, for a dialplan that treats one apart.
//
// `[vars]` are set on the leg that joins the room, and loopback_export copies the listed ones to the dialplan's. The
// `^^:` delimiter leaves the commas of a toll class list alone. tollAllow is already matched against tollAllowPattern.
//
// ignore_early_media, read from `{}` alone, has the leg join once it is answered. FreeSWITCH takes a ring tone for an
// answer otherwise: whoever still rings would be in the room, and everyone there would hear them ring.
func buildConferenceDialString(call *CallContextInfo, room, participant, tollAllow, dest string) string {
	vars := []string{"origination_uuid=" + participant}
	var exports []string
	export := func(name, value string) {
		if value != "" {
			vars = append(vars, name+"="+value)
			exports = append(exports, name)
		}
	}
	export(conferenceAddedTo, room)
	export("toll_allow", tollAllow)
	by := addedBy(call)
	export("effective_caller_id_number", by.number)
	export("effective_caller_id_name", fsVarValue(by.name, ":"))
	export("outbound_caller_id_number", sanitizeCallerIDNumber(call.OutboundCallerIDNumber))
	export("outbound_caller_id_name", fsVarValue(sanitizeCallerIDName(call.OutboundCallerIDName), ":"))
	vars = append(vars, "loopback_export="+strings.Join(exports, ","))
	return fmt.Sprintf("{ignore_early_media=true}[^^:%s]loopback/%s/%s", strings.Join(vars, ":"), dest, call.AccountCode)
}

// conferenceCallerID is what an added extension sees ringing, as originate's last arguments (its dialplan and context go
// unused): the extension that adds it. A call without one of its own, such as a trunk's leg, leaves FreeSWITCH's: 0000000000.
func conferenceCallerID(call *CallContextInfo) string {
	by := addedBy(call)
	if by.number == "" {
		return ""
	}
	if by.name == "" {
		by.name = by.number
	}
	return " undef undef " + fsEscape(by.name, `\'`, true) + " " + by.number
}

// party is who is at the end of a leg, as the others on the call should see them.
type party struct{ name, number string }

// extension is the one whose phone is at the end of the leg, "" for an outside party: the user who signed in to place the
// call, or the one that was called.
func (leg *CallContextInfo) extension() string {
	if leg.Inbound {
		return leg.UserName
	}
	extension, _, _ := strings.Cut(leg.PresenceID, "@")
	return extension
}

// whoIsOn reads it from what stays with a leg however the call is passed on. FreeSWITCH turns a leg's caller and callee IDs
// around as it goes, and an outbound route puts what the extension presents outside in its effective caller ID.
func whoIsOn(leg *CallContextInfo) party {
	who := party{leg.CallerName, leg.CallerNumber}
	if !leg.Inbound {
		who = party{number: leg.SIPToUser}
		if who.number == "" {
			who.number = leg.DestinationNumber
		}
	}
	switch extension := leg.extension(); {
	case callerIDNumberPattern.MatchString(extension):
		who.number = extension
	case extension != "":
		who.number = leg.EffectiveCallerIDNumber
	}
	if leg.EffectiveCallerIDName != "" && leg.EffectiveCallerIDNumber == who.number {
		who.name = leg.EffectiveCallerIDName
	}
	return who
}

// addedBy is the extension that adds someone to its call; nobody when the call isn't an extension's.
func addedBy(call *CallContextInfo) party {
	if call.extension() == "" {
		return party{}
	}
	who := whoIsOn(call)
	return party{sanitizeCallerIDName(who.name), sanitizeCallerIDNumber(who.number)}
}

// sanitizeCallerIDName keeps the characters a caller ID name may hold (callerIDNamePattern), at most 64 of them.
func sanitizeCallerIDName(raw string) string {
	var kept []rune
	for _, c := range raw {
		if callerIDNamePattern.MatchString(string(c)) {
			kept = append(kept, c)
		}
	}
	if len(kept) > 64 {
		kept = kept[:64]
	}
	return strings.TrimSpace(string(kept))
}

// callConference is the fs-api room the call is in, with its members, or an answered refusal.
func (h *APIHandler) callConference(w http.ResponseWriter, r *http.Request, callUUID string) (string, []conferenceMember, bool) {
	if err := validateUUID(callUUID); err != nil {
		h.respondError(w, r, err.Error(), http.StatusBadRequest)
		return "", nil, false
	}
	call, ok := h.validateCallContext(w, r, callUUID)
	if !ok {
		return "", nil, false
	}
	if !conferenceRoomPattern.MatchString(call.ConferenceName) {
		h.respondError(w, r, "Call is not in a conference started by fs-api", http.StatusConflict)
		return "", nil, false
	}
	members, err := h.membersWith(r.Context(), call)
	if err != nil {
		h.respondError(w, r, fmt.Sprintf("Failed to list the conference: %v", err), h.getErrorStatusCode(err))
		return "", nil, false
	}
	if members == nil {
		h.respondError(w, r, "Call's conference has ended", http.StatusConflict)
		return "", nil, false
	}
	return call.ConferenceName, members, true
}

// membersWith lists the legs of the fs-api room the call is in; nil when it is in none. conference_name alone doesn't tell: a
// leg keeps it when it leaves the room.
func (h *APIHandler) membersWith(ctx context.Context, call *CallContextInfo) ([]conferenceMember, error) {
	if !conferenceRoomPattern.MatchString(call.ConferenceName) {
		return nil, nil
	}
	members, err := h.conferenceMembers(ctx, call.ConferenceName)
	if errors.Is(err, errConferenceEnded) || (err == nil && !isMember(members, call.UUID)) {
		return nil, nil
	}
	return members, err
}

// conferenceMember is a leg in a room; ID is its number there.
type conferenceMember struct {
	ID   int    `json:"id"`
	UUID string `json:"uuid"`
}

func isMember(members []conferenceMember, leg string) bool {
	return slices.ContainsFunc(members, func(member conferenceMember) bool { return member.UUID == leg })
}

// conferenceMembers lists the legs that have joined the room.
func (h *APIHandler) conferenceMembers(ctx context.Context, room string) ([]conferenceMember, error) {
	ctx, cancel := context.WithTimeout(ctx, conferenceListTimeout)
	defer cancel()
	reply, err := h.serial.API(ctx, "conference "+room+" json_list")
	if err != nil {
		if strings.Contains(err.Error(), "not found") {
			return nil, errConferenceEnded
		}
		return nil, err
	}
	var rooms []struct {
		Name    string             `json:"conference_name"`
		Members []conferenceMember `json:"members"`
	}
	if err := json.Unmarshal([]byte(reply), &rooms); err != nil {
		return nil, fmt.Errorf("unreadable conference list: %v", err)
	}
	if len(rooms) != 1 || rooms[0].Name != room {
		return nil, errors.New("FreeSWITCH listed another conference")
	}
	// A recording is listed as a member too, one without a leg.
	return slices.DeleteFunc(rooms[0].Members, func(member conferenceMember) bool { return member.UUID == "" }), nil
}

// ListConferenceParticipants says who is in the call's conference: every leg that has joined, then each `participant`
// asked about that hasn't, still ringing or ended (declined, unanswered, or gone since).
// GET /v1/calls/{uuid}/conference?participant={uuid}
func (h *APIHandler) ListConferenceParticipants(w http.ResponseWriter, r *http.Request) {
	room, members, ok := h.callConference(w, r, mux.Vars(r)["uuid"])
	if !ok {
		return
	}
	asked := r.URL.Query()["participant"]
	if len(asked) > maxAskedParticipants {
		h.respondError(w, r, fmt.Sprintf("at most %d participants can be asked about at once", maxAskedParticipants), http.StatusBadRequest)
		return
	}
	for _, id := range asked {
		if err := validateUUID(id); err != nil {
			h.respondError(w, r, err.Error(), http.StatusBadRequest)
			return
		}
	}

	listed := map[string]bool{}
	participants := []ConferenceParticipant{}
	add := func(id, state string) {
		listed[id] = true
		participants = append(participants, ConferenceParticipant{UUID: id, State: state})
	}
	legOf := func(id string) (*CallContextInfo, bool) {
		leg, err := h.getCallContext(id)
		if err != nil {
			h.respondError(w, r, fmt.Sprintf("Failed to read a participant's state: %v", err), http.StatusBadGateway)
		}
		return leg, err == nil
	}
	for _, member := range members {
		leg, ok := legOf(member.UUID)
		if !ok {
			return
		}
		_, who := h.phoneOf(leg)
		listed[member.UUID] = true
		participants = append(participants, ConferenceParticipant{UUID: member.UUID, State: participantJoined, Number: who.number, Name: sanitizeCallerIDName(who.name)})
	}
	for _, id := range asked {
		if listed[id] {
			continue
		}
		leg, ok := legOf(id)
		if !ok {
			return
		}
		switch {
		case leg.ConferenceName == room:
			add(id, participantJoined)
		case leg.Found && leg.ConferenceAddedTo == room && leg.ConferenceName == "":
			add(id, participantRinging)
		default:
			// Another call's leg is no participant either, and is not told apart.
			add(id, participantEnded)
		}
	}
	h.respondJSON(w, r, ConferenceParticipantsResponse{Status: "success", Conference: room, Participants: participants})
}

// RemoveConferenceParticipant hangs up one leg of the call's conference, whether it has joined or still rings.
// DELETE /v1/calls/{uuid}/conference/{participant}
func (h *APIHandler) RemoveConferenceParticipant(w http.ResponseWriter, r *http.Request) {
	callUUID, participant := mux.Vars(r)["uuid"], mux.Vars(r)["participant"]
	if err := validateUUID(participant); err != nil {
		h.respondError(w, r, err.Error(), http.StatusBadRequest)
		return
	}
	if participant == callUUID {
		h.respondError(w, r, "A call can't be removed from its own conference; hang it up", http.StatusBadRequest)
		return
	}
	room, _, ok := h.callConference(w, r, callUUID)
	if !ok {
		return
	}
	leg, err := h.getCallContext(participant)
	if err != nil {
		h.respondError(w, r, fmt.Sprintf("Failed to read the participant's state: %v", err), http.StatusBadGateway)
		return
	}
	if !leg.Found || (leg.ConferenceName != room && leg.ConferenceAddedTo != room) {
		h.respondError(w, r, fmt.Sprintf("Participant %s is not in this call's conference", participant), http.StatusNotFound)
		return
	}
	if _, err := h.eslClient.SendCommand(fmt.Sprintf("api uuid_kill %s NORMAL_CLEARING", participant)); err != nil {
		h.respondError(w, r, fmt.Sprintf("Failed to remove the participant: %v", err), h.getErrorStatusCode(err))
		return
	}
	h.respondSuccess(w, r, fmt.Sprintf("Removed %s from conference %s", participant, room))
}

// conferenceOf is the room of fs-api that a leg's event says it is or was in, itself or behind its loopback, or was dialed for.
func conferenceOf(event *eslgo.Event) string {
	for _, variable := range []string{"conference_name", conferenceAddedTo, conferenceParticipantOf} {
		if room := eslDecode(event.Headers.Get("variable_" + variable)); conferenceRoomPattern.MatchString(room) {
			return room
		}
	}
	return ""
}

// maxLoopbacks bounds the loopbacks followed from one leg to the phone it leads to.
const maxLoopbacks = 4

// phoneOf is the leg of the phone that a member of a room is, or is behind its loopback, and who is on it, as the others
// should know them. A loopback that leads to no phone, as to an announcement, is its own.
func (h *APIHandler) phoneOf(leg *CallContextInfo) (*CallContextInfo, party) {
	dialed := leg.KnownAs
	for i := 0; i < maxLoopbacks && leg.OtherLoopbackLeg != ""; i++ {
		other, err := h.getCallContext(leg.OtherLoopbackLeg)
		if err != nil {
			break
		}
		next, err := h.getCallContext(other.BridgeUUID)
		if err != nil || !next.Found {
			break
		}
		if leg = next; dialed == "" {
			dialed = other.DestinationNumber
		}
	}
	who := whoIsOn(leg)
	// An extension may be forwarded to an outside phone, by another loopback too. Whom one called is on the call then, and
	// not whose number answers.
	if dialed != "" && !leg.Inbound && leg.extension() == "" {
		who = party{number: dialed}
	}
	return leg, who
}

// display shows an extension's phone who it speaks with. An outside party isn't told the names of this side's extensions.
func (h *APIHandler) display(leg *CallContextInfo, who party) {
	if leg.extension() == "" || !dialTargetPattern.MatchString(who.number) {
		return
	}
	name := sanitizeCallerIDName(who.name)
	if name == "" {
		name = who.number
	}
	// Split on the space, then on the bar: unescaped twice.
	name = fsEscape(fsEscape(name, `\'`, false), `\'`, true)
	h.attend("uuid_display %s %s|%s", leg.UUID, name, who.number)
}

// conferenceDestination is the inline dialplan that puts a leg in the room.
func conferenceDestination(room string) string {
	return "conference:" + room + "@" + conferenceProfile
}

// plainBridge undoes, on a leg that leaves the room, what AddToConference set on it.
const plainBridge = "park_after_bridge=false;park_timeout=;hangup_after_bridge=true;inline_destination="

// conferencePeers are the phones the call shares a conference with, nil when it is in none. The call is a member itself, or
// the phone behind a participant's loopback.
func (h *APIHandler) conferencePeers(ctx context.Context, call *CallContextInfo) (peers []*CallContextInfo, member bool, err error) {
	members, err := h.membersWith(ctx, call)
	member = members != nil
	if room := call.ConferenceParticipantOf; err == nil && !member && conferenceRoomPattern.MatchString(room) {
		if members, err = h.conferenceMembers(ctx, room); errors.Is(err, errConferenceEnded) {
			return nil, false, nil
		}
	}
	if err != nil {
		return nil, false, err
	}
	for _, other := range members {
		leg, err := h.getCallContext(other.UUID)
		if err != nil {
			return nil, false, err
		}
		if end, _ := h.phoneOf(leg); end.UUID != call.UUID {
			peers = append(peers, end)
		}
	}
	if len(peers) == len(members) {
		return nil, false, nil
	}
	return peers, member, nil
}

// passOn is a transfer of a conference of two: as with the other leg of a bridge, the other one is sent to the destination
// and the call itself ends. A participant is sent from their phone's leg, which has what the dialplan needs to know of it.
func (h *APIHandler) passOn(w http.ResponseWriter, r *http.Request, call, leg *CallContextInfo, req TransferRequest) {
	// The half of a loopback that was dialed knows nothing the dialplan needs; the other half has run it.
	if !leg.Found || (leg.OtherLoopbackLeg != "" && !leg.Inbound) {
		h.respondError(w, r, "The other participant can't be transferred", http.StatusConflict)
		return
	}
	target := req.Context
	if target == "" {
		target = call.DomainName
	}
	if target == "" {
		target = call.AccountCode
	}
	if !domainNamePattern.MatchString(target) {
		h.respondError(w, r, "Call has no resolvable domain context", http.StatusBadGateway)
		return
	}
	for _, cmd := range []string{
		// The room ends as they leave it, and would hang them up with it.
		"uuid_setvar_multi " + leg.UUID + " hangup_after_conference=false;" + plainBridge,
		fmt.Sprintf("uuid_transfer %s %s XML %s", leg.UUID, req.Destination, target),
		"uuid_kill " + call.UUID + " NORMAL_CLEARING",
	} {
		reply, err := h.eslClient.SendCommand("api " + cmd)
		if err == nil && strings.HasPrefix(reply, "-ERR") {
			err = fmt.Errorf("ESL error: %s", strings.TrimSpace(reply))
		}
		if err != nil {
			h.respondError(w, r, fmt.Sprintf("Failed to transfer call: %v", err), h.getErrorStatusCode(err))
			return
		}
	}
	h.respondSuccess(w, r, fmt.Sprintf("Call %s passed its conference's other participant on to %s", call.UUID, req.Destination))
}

// conferenceChanged is told of a room when something has happened in it, and of the leg that `joins` it, if any: FreeSWITCH
// announces a member before it lists them.
func (h *APIHandler) conferenceChanged(room, joins string) {
	if joins != "" {
		h.waitForConferenceJoin([]string{joins}, room)
	}
	h.attendConference(room)
}

// attendConference keeps a conference as good as a plain call for whoever is on it. It is called when a leg joins or leaves
// the room, holds or resumes, when a participant's phone is another and when one doesn't come, and goes by what the room is then:
//   - of two people left, each phone shows who the other is, and one hears the hold music of the other;
//   - a participant who holds doesn't have the whole room hear their music (temp_hold_music, which FreeSWITCH forgets when
//     it transfers their phone);
//   - whoever a member talks to before an attended transfer takes that member's place (inline_destination);
//   - nobody stays on the line alone, unless someone may still join them;
//   - nobody is rung for a room that everyone has left.
func (h *APIHandler) attendConference(room string) {
	h.attending.Lock()
	defer h.attending.Unlock()
	delete(h.aloneSince, room)
	members, err := h.conferenceMembers(context.Background(), room)
	if err != nil && !errors.Is(err, errConferenceEnded) {
		log.Printf("[Conference] Failed to read who is in %s: %v", room, err)
		return
	}
	if len(members) < 2 {
		awaited := h.awaited(room)
		switch {
		case len(members) == 0:
			h.phones.Delete(room)
			for _, leg := range awaited {
				if leg.ConferenceAddedTo == room {
					h.attend("uuid_kill %s ORIGINATOR_CANCEL", leg.UUID)
				}
			}
			if len(awaited) == 0 {
				delete(h.expected, room)
			}
		case len(awaited) == 0:
			delay := aloneDelay
			if _, known := h.expected[room]; !known {
				delay = longestRing
			}
			since := time.Now()
			h.aloneSince[room] = since
			time.AfterFunc(delay, func() { h.endAlone(room, since) })
		}
		return
	}
	var ends []*CallContextInfo
	var people []party
	var phones []string
	for _, member := range members {
		leg, err := h.getCallContext(member.UUID)
		if err != nil {
			log.Printf("[Conference] Failed to read who %s is in %s: %v", member.UUID, room, err)
			return
		}
		// It has just ended: the room is about to say so.
		if !leg.Found {
			return
		}
		end, who := h.phoneOf(leg)
		ends, people = append(ends, end), append(people, who)
		if leg.OtherLoopbackLeg == "" && leg.extension() != "" {
			phones = append(phones, leg.extension()+"@"+leg.DomainName)
		}
		switch {
		case leg.OtherLoopbackLeg == "" && leg.InlineDestination == "":
			h.attend("uuid_setvar %s inline_destination %s", leg.UUID, conferenceDestination(room))
		case end.UUID != leg.UUID && end.ConferenceParticipantOf != room:
			h.attend("uuid_setvar_multi %s temp_hold_music=silence;%s=%s", end.UUID, conferenceParticipantOf, room)
		}
	}
	h.phones.Store(room, phones)
	for i, member := range members {
		h.attend("conference %s stop all %d", room, member.ID)
		if len(members) != 2 {
			continue
		}
		if music := h.holdMusic(ends[1-i]); music != "" {
			h.attend("conference %s play %s %d", room, music, member.ID)
		}
		h.display(ends[i], people[1-i])
	}
}

// attendCall is told of each call an extension's phone has placed, as it is answered by `partner`. A member of a room may be
// asking them to take their place there. FreeSWITCH completes that transfer by ending the member's call to them, which would
// hang them up if it did so before it has moved them (inline_destination). Parked, they wait for it, two seconds at most.
func (h *APIHandler) attendCall(phone, partner string) {
	h.phones.Range(func(_, phones any) bool {
		inRoom := slices.Contains(phones.([]string), phone)
		if inRoom {
			h.attend("uuid_setvar_multi %s park_after_bridge=true;park_timeout=2:NORMAL_CLEARING", partner)
		}
		return !inRoom
	})
}

// aloneDelay leaves whoever takes someone's place the time to join: FreeSWITCH ends the leg of the one who transfers them
// before they have. The conference flag mintwo would end the room in between.
const aloneDelay = time.Second

// longestRing is how long FreeSWITCH lets a call it places ring. A room from before fs-api started may await someone that
// long without fs-api knowing.
const longestRing = time.Minute

// endAlone hangs up the one left in the room, unless anyone has joined or left it `since`.
func (h *APIHandler) endAlone(room string, since time.Time) {
	h.attending.Lock()
	defer h.attending.Unlock()
	if !h.aloneSince[room].Equal(since) {
		return
	}
	delete(h.aloneSince, room)
	if members, err := h.conferenceMembers(context.Background(), room); err == nil && len(members) == 1 && len(h.awaited(room)) == 0 {
		h.attend("uuid_kill %s NORMAL_CLEARING", members[0].UUID)
	}
}

// expect tells attendConference of legs that are on their way into the room.
func (h *APIHandler) expect(room string, legs ...string) {
	h.attending.Lock()
	defer h.attending.Unlock()
	h.expected[room] = append(h.expected[room], legs...)
}

// awaited are the legs that may still join the room; those that have are expected no longer. One that isn't there has ended, or
// FreeSWITCH is about to create it: it counts at the next look if so. Once FreeSWITCH doesn't answer for one, that one counts
// and it isn't asked about the others.
func (h *APIHandler) awaited(room string) (legs []*CallContextInfo) {
	expected, known := h.expected[room]
	if !known {
		return nil
	}
	var err error
	h.expected[room] = slices.DeleteFunc(expected, func(id string) bool {
		if err != nil {
			return false
		}
		var leg *CallContextInfo
		if leg, err = h.getCallContext(id); err != nil {
			leg = &CallContextInfo{UUID: id, Found: true}
		}
		hasJoined := leg.ConferenceName == room
		if leg.Found && !hasJoined {
			legs = append(legs, leg)
		}
		return hasJoined
	})
	return legs
}

// attendConferences attends to every room there is, or was to be, for events that weren't heard: fs-api restarted, or lost
// its connection.
func (h *APIHandler) attendConferences() {
	ctx, cancel := context.WithTimeout(context.Background(), conferenceListTimeout)
	defer cancel()
	reply, err := h.serial.API(ctx, "conference json_list")
	if err != nil {
		log.Printf("[Conference] Failed to list the conferences: %v", err)
		return
	}
	var listed []struct {
		Name string `json:"conference_name"`
	}
	// Without any, FreeSWITCH answers in words.
	_ = json.Unmarshal([]byte(reply), &listed)
	h.attending.Lock()
	rooms := slices.Collect(maps.Keys(h.expected))
	h.attending.Unlock()
	for _, room := range listed {
		if conferenceRoomPattern.MatchString(room.Name) && !slices.Contains(rooms, room.Name) {
			rooms = append(rooms, room.Name)
		}
	}
	for _, room := range rooms {
		h.attendConference(room)
	}
}

// holdMusic is what a phone on hold has the other hear, "" for nothing. It is asked for by name: the leg may have none of
// its own, and goes by the switch's then.
func (h *APIHandler) holdMusic(leg *CallContextInfo) string {
	if !leg.Held {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), channelDumpTimeout)
	defer cancel()
	music, err := h.serial.API(ctx, "uuid_getvar "+leg.UUID+" hold_music")
	if err != nil {
		log.Printf("[Conference] The hold music of %s is unknown: %v", leg.UUID, err)
		return ""
	}
	music = strings.TrimSpace(music)
	if music == "silence" || music == "_undef_" || !holdMusicPattern.MatchString(music) {
		return ""
	}
	return music
}

// attend asks FreeSWITCH for something nobody waits to hear the outcome of.
func (h *APIHandler) attend(format string, args ...any) {
	if _, err := h.eslClient.SendCommand("api " + fmt.Sprintf(format, args...)); err != nil {
		log.Printf("[Conference] %v", err)
	}
}
