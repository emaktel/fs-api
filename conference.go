package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/mux"
)

// The participants of the room AddToConference makes for a call: how each is dialed, who is there, and taking one out.

// conferenceAddedTo is the variable that names, on the leg of a dialed participant, the room it was dialed for.
// mod_conference sets conference_name only once the leg has joined, so this is what tells a room's own ringing leg.
const conferenceAddedTo = "conference_added_to"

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
}

// ConferenceParticipantsResponse answers GET /v1/calls/{uuid}/conference.
type ConferenceParticipantsResponse struct {
	Status       string                  `json:"status"`
	Conference   string                  `json:"conference"`
	Participants []ConferenceParticipant `json:"participants"`
}

// buildConferenceDialString is the participant's part of `conference <room> bgdial`. The loopback enters the call's own
// dialplan context, so an extension, an outside number and its gateways are routed as for any call the extension places.
// For the dialplan to treat it as one, the loopback's dialplan leg gets what it reads from the extension's channel:
//   - toll_allow: the same toll classes gate the dial;
//   - effective_caller_id_number and effective_caller_id_name: the extension itself, as who places the call;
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
	export("effective_caller_id_number", sanitizeCallerIDNumber(call.EffectiveCallerIDNumber))
	export("effective_caller_id_name", fsVarValue(sanitizeCallerIDName(call.EffectiveCallerIDName), ":"))
	export("outbound_caller_id_number", sanitizeCallerIDNumber(call.OutboundCallerIDNumber))
	export("outbound_caller_id_name", fsVarValue(sanitizeCallerIDName(call.OutboundCallerIDName), ":"))
	vars = append(vars, "loopback_export="+strings.Join(exports, ","))
	return fmt.Sprintf("{ignore_early_media=true}[^^:%s]loopback/%s/%s", strings.Join(vars, ":"), dest, call.AccountCode)
}

// conferenceCallerID is what an added extension sees ringing, as bgdial's last two arguments: the extension that adds
// it. A call without one of its own, such as a trunk's leg, leaves FreeSWITCH's: "conference", 0000000000.
func conferenceCallerID(call *CallContextInfo) string {
	number := sanitizeCallerIDNumber(call.EffectiveCallerIDNumber)
	if number == "" {
		return ""
	}
	name := sanitizeCallerIDName(call.EffectiveCallerIDName)
	if name == "" {
		name = number
	}
	return " " + number + " " + fsEscape(name, `\'`, true)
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

// callConference is the fs-api room the call is in, or an answered refusal.
func (h *APIHandler) callConference(w http.ResponseWriter, r *http.Request, callUUID string) (string, bool) {
	if err := validateUUID(callUUID); err != nil {
		h.respondError(w, r, err.Error(), http.StatusBadRequest)
		return "", false
	}
	call, ok := h.validateCallContext(w, r, callUUID)
	if !ok {
		return "", false
	}
	if !conferenceRoomPattern.MatchString(call.ConferenceName) {
		h.respondError(w, r, "Call is not in a conference started by fs-api", http.StatusConflict)
		return "", false
	}
	return call.ConferenceName, true
}

// conferenceMembers lists the legs that have joined the room.
func (h *APIHandler) conferenceMembers(ctx context.Context, room string) ([]string, error) {
	reply, err := h.serial.API(ctx, "conference "+room+" json_list")
	if err != nil {
		if strings.Contains(err.Error(), "not found") {
			return nil, errConferenceEnded
		}
		return nil, err
	}
	var rooms []struct {
		Name    string `json:"conference_name"`
		Members []struct {
			UUID string `json:"uuid"`
		} `json:"members"`
	}
	if err := json.Unmarshal([]byte(reply), &rooms); err != nil {
		return nil, fmt.Errorf("unreadable conference list: %v", err)
	}
	if len(rooms) != 1 || rooms[0].Name != room {
		return nil, errors.New("FreeSWITCH listed another conference")
	}
	var members []string
	for _, member := range rooms[0].Members {
		if member.UUID != "" {
			members = append(members, member.UUID)
		}
	}
	return members, nil
}

// ListConferenceParticipants says who is in the call's conference: every leg that has joined, then each `participant`
// asked about that hasn't, still ringing or ended (declined, unanswered, or gone since).
// GET /v1/calls/{uuid}/conference?participant={uuid}
func (h *APIHandler) ListConferenceParticipants(w http.ResponseWriter, r *http.Request) {
	room, ok := h.callConference(w, r, mux.Vars(r)["uuid"])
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

	ctx, cancel := context.WithTimeout(r.Context(), conferenceListTimeout)
	defer cancel()
	members, err := h.conferenceMembers(ctx, room)
	if errors.Is(err, errConferenceEnded) {
		h.respondError(w, r, "Call's conference has ended", http.StatusConflict)
		return
	}
	if err != nil {
		h.respondError(w, r, fmt.Sprintf("Failed to list the conference: %v", err), h.getErrorStatusCode(err))
		return
	}

	listed := map[string]bool{}
	participants := []ConferenceParticipant{}
	add := func(id, state string) {
		listed[id] = true
		participants = append(participants, ConferenceParticipant{UUID: id, State: state})
	}
	for _, id := range members {
		add(id, participantJoined)
	}
	for _, id := range asked {
		if listed[id] {
			continue
		}
		leg, err := h.getCallContext(id)
		if err != nil {
			h.respondError(w, r, fmt.Sprintf("Failed to read a participant's state: %v", err), http.StatusBadGateway)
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
	room, ok := h.callConference(w, r, callUUID)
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
