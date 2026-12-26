package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/mux"
)

// Context keys
type contextKey string

const requestIDKey contextKey = "requestID"

func getRequestID(r *http.Request) string {
	if reqID, ok := r.Context().Value(requestIDKey).(string); ok {
		return reqID
	}
	return "unknown"
}

// API Handlers
type APIHandler struct {
	eslClient ESLClient
	// channelDumps runs uuid_dump, and serial the call-center commands that
	// decide agent ownership, on the serialized connection (see eslSerialClient).
	channelDumps channelDumper
	serial       serialAPI
	// agentClaims: which tenant added each agent still waiting for its contact.
	agentClaims agentClaims
	// originateESL runs each originate on its own connection (see eslOneShot);
	// originateSlots holds one token per in-flight originate.
	originateESL    eslOneShot
	originateSlots  chan struct{}
	eventSubscriber *EventSubscriber
	// attending has one conference attended to at a time (attendConference). By room: since when a single leg is left, and
	// the legs this fs-api has moved or dialed into it.
	attending  sync.Mutex
	aloneSince map[string]time.Time
	expected   map[string][]string
	// phones are the extensions ([]string, 201@example.com) whose phones are members of a room, by its name.
	phones sync.Map
}

func NewAPIHandler(eslHost, eslPort, eslPassword string, serial *eslSerialClient) *APIHandler {
	return &APIHandler{
		eslClient:      newESLCommands(eslHost, eslPort, eslPassword),
		aloneSince:     map[string]time.Time{},
		expected:       map[string][]string{},
		channelDumps:   serial,
		serial:         serial,
		originateESL:   newESLOneShot(eslHost, eslPort, eslPassword),
		originateSlots: make(chan struct{}, maxConcurrentOriginates),
	}
}

func (h *APIHandler) respondSuccess(w http.ResponseWriter, r *http.Request, message string) {
	requestID := getRequestID(r)
	logInfo(requestID, message)

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Request-ID", requestID)
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(SuccessResponse{
		Status:  "success",
		Message: message,
	})
}

func (h *APIHandler) respondError(w http.ResponseWriter, r *http.Request, message string, statusCode int) {
	requestID := getRequestID(r)

	if statusCode >= 500 {
		logError(requestID, message, nil)
	} else {
		logWarn(requestID, message)
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Request-ID", requestID)
	w.WriteHeader(statusCode)
	json.NewEncoder(w).Encode(ErrorResponse{
		Status:  "error",
		Message: message,
	})
}

// command runs an api command that FreeSWITCH may refuse: its "-ERR ..." reply is an error.
func (h *APIHandler) command(cmd string) (string, error) {
	reply, err := h.eslClient.SendCommand("api " + cmd)
	if refusal := strings.TrimSpace(reply); err == nil && strings.HasPrefix(refusal, "-ERR") {
		err = fmt.Errorf("ESL error: %s", refusal)
	}
	return reply, err
}

// Helper to determine appropriate HTTP status code based on error
func (h *APIHandler) getErrorStatusCode(err error) int {
	if err == nil {
		return http.StatusOK
	}

	errMsg := err.Error()

	// ESL connection errors -> Service Unavailable
	if strings.Contains(errMsg, "ESL connection failed") {
		return http.StatusServiceUnavailable
	}

	// ESL command errors -> Bad Gateway (upstream service error)
	if strings.Contains(errMsg, "ESL error") || strings.Contains(errMsg, "-ERR") {
		return http.StatusBadGateway
	}

	// Default to Internal Server Error for unknown errors
	return http.StatusInternalServerError
}

// POST /v1/calls/{uuid}/hangup
func (h *APIHandler) HangupCall(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	callUUID := vars["uuid"]

	// Validate UUID
	if err := validateUUID(callUUID); err != nil {
		h.respondError(w, r, err.Error(), http.StatusBadRequest)
		return
	}

	// Validate call context
	if _, ok := h.validateCallContext(w, r, callUUID); !ok {
		return
	}

	var req HangupRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		// Use default cause if no body provided
		req.Cause = "NORMAL_CLEARING"
	}

	if req.Cause == "" {
		req.Cause = "NORMAL_CLEARING"
	}
	if !hangupCausePattern.MatchString(req.Cause) {
		h.respondError(w, r, "cause must be a hangup cause name such as NORMAL_CLEARING, or a Q.850 code", http.StatusBadRequest)
		return
	}

	cmd := fmt.Sprintf("api uuid_kill %s %s", callUUID, req.Cause)
	_, err := h.eslClient.SendCommand(cmd)
	if err != nil {
		statusCode := h.getErrorStatusCode(err)
		h.respondError(w, r, fmt.Sprintf("Failed to hangup call: %v", err), statusCode)
		return
	}

	h.respondSuccess(w, r, fmt.Sprintf("Call %s hung up with cause %s", callUUID, req.Cause))
}

// POST /v1/calls/{uuid}/transfer
func (h *APIHandler) TransferCall(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	callUUID := vars["uuid"]

	// Validate UUID
	if err := validateUUID(callUUID); err != nil {
		h.respondError(w, r, err.Error(), http.StatusBadRequest)
		return
	}

	// Validate call context
	callInfo, ok := h.validateCallContext(w, r, callUUID)
	if !ok {
		return
	}

	var req TransferRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		h.respondError(w, r, "Invalid request body", http.StatusBadRequest)
		return
	}

	if !dialTargetPattern.MatchString(req.Destination) {
		h.respondError(w, r, "destination must be an extension, a number or a feature code", http.StatusBadRequest)
		return
	}
	if req.Dialplan != "" && req.Dialplan != "XML" {
		h.respondError(w, r, "dialplan must be XML", http.StatusBadRequest)
		return
	}
	if req.Dialplan != "" && req.Context == "" {
		h.respondError(w, r, "dialplan needs a context", http.StatusBadRequest)
		return
	}
	if req.Context != "" {
		if !domainNamePattern.MatchString(req.Context) {
			h.respondError(w, r, "context must be a domain name", http.StatusBadRequest)
			return
		}
		if !contextAllowed(r, req.Context) {
			h.respondError(w, r, fmt.Sprintf("Cannot transfer into context '%s': not in your allowed contexts", req.Context), http.StatusForbidden)
			return
		}
	}

	// Default to "aleg" if not specified
	if req.Leg == "" {
		req.Leg = "aleg"
	}

	// Validate leg parameter
	leg := strings.ToLower(req.Leg)
	// "other" is "bleg" by a name that releases without conferencePeers refuse: they transfer the call itself instead.
	if leg == "other" {
		leg = "bleg"
	}
	if leg != "aleg" && leg != "bleg" && leg != "both" {
		h.respondError(w, r, "leg must be 'aleg', 'bleg', 'other', or 'both'", http.StatusBadRequest)
		return
	}

	if leg == "bleg" {
		peers, member, err := h.conferencePeers(r.Context(), callInfo)
		switch {
		case err != nil:
			h.respondError(w, r, fmt.Sprintf("Failed to read the call's conference: %v", err), h.getErrorStatusCode(err))
			return
		case len(peers) == 1:
			h.passOn(w, r, callInfo, peers[0].phone, req)
			return
		case len(peers) > 1 && member:
			h.respondError(w, r, "Several people are in the call's conference: only the last one left with it can be transferred", http.StatusConflict)
			return
		}
		// A participant is bridged to their loopback: with several others, the destination takes their place among them.
	}

	// Build the command: uuid_transfer <uuid> [-bleg|-both] <dest-exten> [<dialplan>] [<context>]
	var cmd strings.Builder
	cmd.WriteString("api uuid_transfer ")
	cmd.WriteString(callUUID)
	cmd.WriteString(" ")

	// Add optional flag (-bleg or -both)
	var legType string
	if leg == "bleg" {
		cmd.WriteString("-bleg ")
		legType = "B-leg"
	} else if leg == "both" {
		cmd.WriteString("-both ")
		legType = "both legs"
	} else {
		legType = "A-leg"
	}

	// Add destination (required)
	cmd.WriteString(req.Destination)

	// Add dialplan and context as a pair (both or neither)
	// If context is provided, dialplan defaults to "XML"
	if req.Context != "" {
		dialplan := req.Dialplan
		if dialplan == "" {
			dialplan = "XML"
		}
		cmd.WriteString(" ")
		cmd.WriteString(dialplan)
		cmd.WriteString(" ")
		cmd.WriteString(req.Context)
	}

	_, err := h.eslClient.SendCommand(cmd.String())
	if err != nil {
		statusCode := h.getErrorStatusCode(err)
		h.respondError(w, r, fmt.Sprintf("Failed to transfer call: %v", err), statusCode)
		return
	}

	// Build success message
	var message strings.Builder
	message.WriteString(fmt.Sprintf("Call %s (%s) transferred to %s", callUUID, legType, req.Destination))
	if req.Dialplan != "" {
		message.WriteString(fmt.Sprintf(" dialplan %s", req.Dialplan))
	}
	if req.Context != "" {
		message.WriteString(fmt.Sprintf(" context %s", req.Context))
	}

	h.respondSuccess(w, r, message.String())
}

// POST /v1/calls/bridge
func (h *APIHandler) BridgeCalls(w http.ResponseWriter, r *http.Request) {
	var req BridgeRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		h.respondError(w, r, "Invalid request body", http.StatusBadRequest)
		return
	}

	if req.UUIDA == "" || req.UUIDB == "" {
		h.respondError(w, r, "uuid_a and uuid_b are required", http.StatusBadRequest)
		return
	}

	// Validate both UUIDs
	if err := validateUUID(req.UUIDA); err != nil {
		h.respondError(w, r, fmt.Sprintf("uuid_a: %v", err), http.StatusBadRequest)
		return
	}
	if err := validateUUID(req.UUIDB); err != nil {
		h.respondError(w, r, fmt.Sprintf("uuid_b: %v", err), http.StatusBadRequest)
		return
	}

	// Validate both call contexts
	if _, ok := h.validateCallContext(w, r, req.UUIDA); !ok {
		return
	}
	if _, ok := h.validateCallContext(w, r, req.UUIDB); !ok {
		return
	}

	cmd := fmt.Sprintf("api uuid_bridge %s %s", req.UUIDA, req.UUIDB)
	_, err := h.eslClient.SendCommand(cmd)
	if err != nil {
		statusCode := h.getErrorStatusCode(err)
		h.respondError(w, r, fmt.Sprintf("Failed to bridge calls: %v", err), statusCode)
		return
	}

	h.respondSuccess(w, r, fmt.Sprintf("Calls %s and %s bridged", req.UUIDA, req.UUIDB))
}

// POST /v1/calls/{uuid}/answer
func (h *APIHandler) AnswerCall(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	callUUID := vars["uuid"]

	// Validate UUID
	if err := validateUUID(callUUID); err != nil {
		h.respondError(w, r, err.Error(), http.StatusBadRequest)
		return
	}

	// Validate call context
	if _, ok := h.validateCallContext(w, r, callUUID); !ok {
		return
	}

	cmd := fmt.Sprintf("api uuid_answer %s", callUUID)
	_, err := h.eslClient.SendCommand(cmd)
	if err != nil {
		statusCode := h.getErrorStatusCode(err)
		h.respondError(w, r, fmt.Sprintf("Failed to answer call: %v", err), statusCode)
		return
	}

	h.respondSuccess(w, r, fmt.Sprintf("Call %s answered", callUUID))
}

// POST /v1/calls/{uuid}/hold
func (h *APIHandler) ControlHold(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	callUUID := vars["uuid"]

	// Validate UUID
	if err := validateUUID(callUUID); err != nil {
		h.respondError(w, r, err.Error(), http.StatusBadRequest)
		return
	}

	// Validate call context
	if _, ok := h.validateCallContext(w, r, callUUID); !ok {
		return
	}

	var req HoldRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		h.respondError(w, r, "Invalid request body", http.StatusBadRequest)
		return
	}

	if req.Action != "hold" && req.Action != "unhold" {
		h.respondError(w, r, "action must be 'hold' or 'unhold'", http.StatusBadRequest)
		return
	}

	var cmd string
	if req.Action == "hold" {
		cmd = fmt.Sprintf("api uuid_hold %s", callUUID)
	} else {
		cmd = fmt.Sprintf("api uuid_hold off %s", callUUID)
	}

	_, err := h.eslClient.SendCommand(cmd)
	if err != nil {
		statusCode := h.getErrorStatusCode(err)
		h.respondError(w, r, fmt.Sprintf("Failed to %s call: %v", req.Action, err), statusCode)
		return
	}

	h.respondSuccess(w, r, fmt.Sprintf("Call %s %s", callUUID, req.Action))
}

// POST /v1/calls/{uuid}/record
func (h *APIHandler) ControlRecording(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	callUUID := vars["uuid"]

	// Validate UUID
	if err := validateUUID(callUUID); err != nil {
		h.respondError(w, r, err.Error(), http.StatusBadRequest)
		return
	}

	// Validate call context
	callInfo, ok := h.validateCallContext(w, r, callUUID)
	if !ok {
		return
	}

	var req RecordRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		h.respondError(w, r, "Invalid request body", http.StatusBadRequest)
		return
	}

	if req.Action != "start" && req.Action != "stop" {
		h.respondError(w, r, "action must be 'start' or 'stop'", http.StatusBadRequest)
		return
	}

	var cmd string
	if req.Action == "start" {
		// Only an audio file in the call's own tenant folder: uuid_record
		// writes as the FreeSWITCH user, wherever it is told to.
		folder := recordingsRoot + callInfo.AccountCode + "/"
		name, inFolder := strings.CutPrefix(req.Filename, folder)
		if !domainNamePattern.MatchString(callInfo.AccountCode) || !inFolder || !recordingPathPattern.MatchString(name) {
			h.respondError(w, r, fmt.Sprintf("filename must be a .wav or .mp3 file under %s", folder), http.StatusBadRequest)
			return
		}
		cmd = fmt.Sprintf("api uuid_record %s start %s", callUUID, req.Filename)
	} else {
		cmd = fmt.Sprintf("api uuid_record %s stop all", callUUID)
	}

	_, err := h.eslClient.SendCommand(cmd)
	if err != nil {
		statusCode := h.getErrorStatusCode(err)
		h.respondError(w, r, fmt.Sprintf("Failed to %s recording: %v", req.Action, err), statusCode)
		return
	}

	h.respondSuccess(w, r, fmt.Sprintf("Recording %s for call %s", req.Action, callUUID))
}

// POST /v1/calls/{uuid}/dtmf
func (h *APIHandler) SendDTMF(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	callUUID := vars["uuid"]

	// Validate UUID
	if err := validateUUID(callUUID); err != nil {
		h.respondError(w, r, err.Error(), http.StatusBadRequest)
		return
	}

	// Validate call context
	if _, ok := h.validateCallContext(w, r, callUUID); !ok {
		return
	}

	var req DTMFRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		h.respondError(w, r, "Invalid request body", http.StatusBadRequest)
		return
	}

	if !dtmfPattern.MatchString(req.Digits) {
		h.respondError(w, r, "digits must be DTMF digits (0-9, A-D, * and #)", http.StatusBadRequest)
		return
	}

	duration := req.Duration
	if duration == 0 {
		duration = 100
	}
	if duration < minDTMFDurationMs || duration > maxDTMFDurationMs {
		h.respondError(w, r, fmt.Sprintf("duration must be %d to %d milliseconds", minDTMFDurationMs, maxDTMFDurationMs), http.StatusBadRequest)
		return
	}

	cmd := fmt.Sprintf("api uuid_send_dtmf %s %s@%d", callUUID, req.Digits, duration)
	_, err := h.eslClient.SendCommand(cmd)
	if err != nil {
		statusCode := h.getErrorStatusCode(err)
		h.respondError(w, r, fmt.Sprintf("Failed to send DTMF: %v", err), statusCode)
		return
	}

	h.respondSuccess(w, r, fmt.Sprintf("DTMF %s sent to call %s", req.Digits, callUUID))
}

// POST /v1/calls/{uuid}/park
func (h *APIHandler) ParkCall(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	callUUID := vars["uuid"]

	// Validate UUID
	if err := validateUUID(callUUID); err != nil {
		h.respondError(w, r, err.Error(), http.StatusBadRequest)
		return
	}

	// Validate call context
	if _, ok := h.validateCallContext(w, r, callUUID); !ok {
		return
	}

	cmd := fmt.Sprintf("api uuid_park %s", callUUID)
	_, err := h.eslClient.SendCommand(cmd)
	if err != nil {
		statusCode := h.getErrorStatusCode(err)
		h.respondError(w, r, fmt.Sprintf("Failed to park call: %v", err), statusCode)
		return
	}

	h.respondSuccess(w, r, fmt.Sprintf("Call %s parked", callUUID))
}

// Originate runs on its own ESL connection, held for the whole ring time.
// defaultOriginateTimeoutSec is FreeSWITCH's own originate default, sent
// explicitly when the request has no timeout_sec; originateReplyMargin covers
// dialing and the reply on top of the ring time. maxOriginateTimeoutSec keeps
// the deadline (timeout + margin) under serverWriteTimeout, so the reply
// always reaches the caller.
const (
	defaultOriginateTimeoutSec = 60
	originateReplyMargin       = 30 * time.Second
	maxOriginateTimeoutSec     = 85
)

// originateTimeoutSec is the ring timeout written into the originate command.
func originateTimeoutSec(requested int) int {
	if requested > 0 {
		return requested
	}
	return defaultOriginateTimeoutSec
}

// originateDeadline bounds the whole originate exchange: always longer than
// the ring timeout FreeSWITCH was given.
func originateDeadline(ringTimeoutSec int) time.Duration {
	return time.Duration(ringTimeoutSec)*time.Second + originateReplyMargin
}

// orUndef is an originate positional argument: the value, or "undef" for an
// absent slot.
func orUndef(v string) string {
	if v == "" {
		return "undef"
	}
	return v
}

// maxConcurrentOriginates caps in-flight originates per box: each holds a TCP
// connection, a FreeSWITCH listener thread and a goroutine for up to the whole
// ring time. When full, originate answers 503 at once with Retry-After.
const (
	maxConcurrentOriginates = 20
	originateRetryAfter     = "5"
)

// POST /v1/calls/originate
func (h *APIHandler) OriginateCall(w http.ResponseWriter, r *http.Request) {
	requestID := getRequestID(r)

	var req OriginateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		h.respondError(w, r, "Invalid request body", http.StatusBadRequest)
		return
	}

	// The ring time is bounded by timeout_sec alone, so the originate always
	// finishes (and its reply reaches the caller) inside the deadline.
	if req.TimeoutSec > maxOriginateTimeoutSec {
		h.respondError(w, r, fmt.Sprintf("timeout_sec must be at most %d", maxOriginateTimeoutSec), http.StatusBadRequest)
		return
	}

	// If bleg is not provided, default to park
	if req.BLeg == "" {
		req.BLeg = parkBLeg
	}

	// Every field in its one accepted shape (originate_input.go), and the
	// A-leg and context in the caller's own tenants.
	alegDomain, vars, err := validateOriginateInput(&req)
	if err != nil {
		h.respondError(w, r, err.Error(), http.StatusBadRequest)
		return
	}
	for _, domain := range []string{alegDomain, req.Context} {
		if domain != "" && !h.validateRequestContext(w, r, domain) {
			return
		}
	}

	// Add caller ID as channel variables (these take precedence)
	if req.CallerIDNumber != "" {
		vars = append(vars, fmt.Sprintf("origination_caller_id_number=%s", req.CallerIDNumber))
	}
	if req.CallerIDName != "" {
		// Escaped so spaces, apostrophes and commas reach FreeSWITCH as written
		vars = append(vars, "origination_caller_id_name="+fsVarValueArg(req.CallerIDName))
	}

	// The ring timeout also goes in as originate_timeout, first in the {..}
	// list (callers can't set it: originate_input.go). FreeSWITCH's user/,
	// group/ and verto endpoints ring through an inner originate of their own,
	// before the outer one starts timing, with their own 60 s default unless
	// originate_timeout is in the variables they inherit (switch_ivr_originate.c
	// reads it over its timelimit argument). Without it, a user/ A-leg rang
	// 60 s whatever timeout_sec said.
	ringTimeoutSec := originateTimeoutSec(req.TimeoutSec)
	vars = append([]string{fmt.Sprintf("originate_timeout=%d", ringTimeoutSec)}, vars...)
	channelVars := fmt.Sprintf("{%s}", strings.Join(vars, ","))

	// Build the originate command. FreeSWITCH reads originate's optional
	// arguments by position (mod_commands.c originate_function:
	// <url> <exten> [<dialplan>] [<context>] [<cid_name>] [<cid_num>] [<timeout_sec>])
	// and treats "undef" as an absent slot (dialplan XML, context default,
	// no caller ID). Every slot is written, so the ring timeout is always the
	// seventh argument and FreeSWITCH gives up exactly when this handler's
	// deadline expects. Caller ID is sent as origination_caller_id_* channel
	// variables (above), so its two slots are always undef.
	var cmd strings.Builder
	fmt.Fprintf(&cmd, "originate %s%s %s %s %s undef undef %d",
		channelVars, req.ALeg, req.BLeg, orUndef(req.Dialplan), orUndef(req.Context), ringTimeoutSec)

	// Send the originate on its own ESL connection. The shared connection does
	// not match replies to requests, so a uuid read from its reply could be
	// another command's call, which would then be registered (for call_event)
	// under this caller's user and tenant. On a dedicated connection the reply
	// can only be this command's: the uuid of the A-leg that answered, which
	// for a forked user/<ext>@<domain> A-leg may be any of its legs.
	select {
	case h.originateSlots <- struct{}{}:
		defer func() { <-h.originateSlots }()
	default:
		logWarn(requestID, fmt.Sprintf("originate refused: %d originates already in flight", cap(h.originateSlots)))
		w.Header().Set("Retry-After", originateRetryAfter)
		h.respondError(w, r, "Too many calls being originated; retry shortly", http.StatusServiceUnavailable)
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), originateDeadline(ringTimeoutSec))
	defer cancel()
	logInfo(requestID, "ESL Command: api "+cmd.String())
	reply, err := h.originateESL.API(ctx, cmd.String())
	if err != nil {
		h.respondError(w, r, fmt.Sprintf("Failed to originate call: %v", err), http.StatusBadGateway)
		return
	}

	// Parse call UUID from response (format: "+OK <uuid>")
	response := strings.TrimSpace(string(reply))
	if strings.HasPrefix(response, "-ERR") {
		// FreeSWITCH could not place the call: a call outcome (USER_BUSY,
		// NO_ANSWER, CALL_REJECTED, ...) that conflicts with the request, not a
		// gateway fault. 409 with the cause.
		h.respondError(w, r, fmt.Sprintf("Call not placed: %s", strings.TrimSpace(strings.TrimPrefix(response, "-ERR"))), http.StatusConflict)
		return
	}
	if strings.HasPrefix(response, "-USAGE") {
		// FreeSWITCH rejected the originate arguments: a client error.
		h.respondError(w, r, fmt.Sprintf("Invalid originate arguments: %s", response), http.StatusBadRequest)
		return
	}
	if !strings.HasPrefix(response, "+OK") {
		h.respondError(w, r, fmt.Sprintf("Failed to originate call: unexpected reply %q", response), http.StatusBadGateway)
		return
	}
	response = strings.TrimSpace(strings.TrimPrefix(response, "+OK"))
	parsedCallUUID := response

	logInfo(requestID, "Call originated successfully")

	// Register call for event tracking
	if !canonicalUUID.MatchString(parsedCallUUID) {
		logWarn(requestID, fmt.Sprintf("originate reply names %q, not a canonical uuid; call not tracked for events", parsedCallUUID))
	} else if h.eventSubscriber != nil {
		userUUID := r.Header.Get("X-User-UUID")
		domainUUID := r.Header.Get("X-Domain-UUID")
		h.eventSubscriber.RegisterCall(&CallRegistration{
			CallUUID:   parsedCallUUID,
			UserUUID:   userUUID,
			DomainUUID: domainUUID,
			DomainName: alegDomain,
			CreatedAt:  time.Now(),
		})
	}

	// Return the response (usually contains job UUID or call UUID)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Request-ID", requestID)
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status": "success",
		"data": map[string]interface{}{
			"response": strings.TrimSpace(response),
		},
	})
}

// channelOnlyFields are fields returned by `show channels` that are not present
// in `show calls`. Used to enrich /v1/calls responses without overwriting any
// key that `show calls` already provides.
var channelOnlyFields = []string{
	"application", "application_data",
	"dialplan", "context",
	"read_codec", "read_rate", "read_bit_rate",
	"write_codec", "write_rate", "write_bit_rate",
	"secure",
	"initial_cid_name", "initial_cid_num", "initial_ip_addr",
	"initial_dest", "initial_dialplan", "initial_context",
}

// enrichCallWithChannel copies channel-only fields from ch into call. When bLeg
// is true, field names are prefixed with "b_" to match the show-calls convention.
func enrichCallWithChannel(call, ch map[string]interface{}, bLeg bool) {
	prefix := ""
	if bLeg {
		prefix = "b_"
	}
	for _, f := range channelOnlyFields {
		if v, ok := ch[f]; ok {
			call[prefix+f] = v
		}
	}
}

// GET /v1/calls[?sip_call_id={Call-ID}]
func (h *APIHandler) ListCalls(w http.ResponseWriter, r *http.Request) {
	requestID := getRequestID(r)

	// Check if X-Allowed-Contexts header is present
	allowedContextsHeader := r.Header.Get("X-Allowed-Contexts")
	if allowedContextsHeader == "" {
		h.respondError(w, r, "X-Allowed-Contexts header is required for this endpoint", http.StatusBadRequest)
		return
	}

	// Get allowed contexts from the middleware
	allowedContexts := getAllowedContexts(r)
	unrestricted := isUnrestrictedAccess(r)

	// Step 1: Get all calls from FreeSWITCH
	callsResponse, err := h.eslClient.SendCommand("api show calls as json")
	if err != nil {
		statusCode := h.getErrorStatusCode(err)
		h.respondError(w, r, fmt.Sprintf("Failed to retrieve calls: %v", err), statusCode)
		return
	}

	// Step 2: Parse JSON response
	var callsData struct {
		RowCount int                      `json:"row_count"`
		Rows     []map[string]interface{} `json:"rows"`
	}

	if err := json.Unmarshal([]byte(callsResponse), &callsData); err != nil {
		h.respondError(w, r, fmt.Sprintf("Failed to parse calls data: %v", err), http.StatusInternalServerError)
		return
	}

	// Step 3: Fetch channels for context fallback (restricted path) and field
	// enrichment. Non-fatal on error: calls are still returned, just without
	// channel-only fields merged in.
	channelsByUUID := map[string]map[string]interface{}{}
	if len(callsData.Rows) > 0 {
		channelsResponse, chErr := h.eslClient.SendCommand("api show channels as json")
		if chErr == nil {
			var channelsData struct {
				Rows []map[string]interface{} `json:"rows"`
			}
			if json.Unmarshal([]byte(channelsResponse), &channelsData) == nil {
				for _, ch := range channelsData.Rows {
					if uuid, _ := ch["uuid"].(string); uuid != "" {
						channelsByUUID[uuid] = ch
					}
				}
			}
		}
	}

	// Step 4: Filter calls based on allowed contexts
	var filteredCalls []map[string]interface{}

	if unrestricted {
		// Wildcard or no restrictions - return all calls
		filteredCalls = callsData.Rows
		logInfo(requestID, fmt.Sprintf("Retrieved all calls (unrestricted access): %d calls", len(filteredCalls)))
	} else {
		for _, call := range callsData.Rows {
			// Prefer accountcode, fall back to channel context
			callContext, _ := call["accountcode"].(string)
			if callContext == "" {
				if uuid, _ := call["uuid"].(string); uuid != "" {
					if ch, ok := channelsByUUID[uuid]; ok {
						callContext, _ = ch["context"].(string)
					}
				}
			}
			if callContext == "" {
				continue
			}

			// Check if this call's context is in the allowed list
			for _, allowed := range allowedContexts {
				if callContext == allowed {
					filteredCalls = append(filteredCalls, call)
					break
				}
			}
		}
		logInfo(requestID, fmt.Sprintf("Retrieved filtered calls for contexts %v: %d calls", allowedContexts, len(filteredCalls)))
	}

	// Step 5: Keep only the call asked for by its SIP Call-ID
	if sipCallID := r.URL.Query().Get("sip_call_id"); sipCallID != "" {
		filteredCalls, err = h.callWithSIPCallID(filteredCalls, sipCallID)
		if err != nil {
			h.respondError(w, r, fmt.Sprintf("Failed to read the calls' SIP Call-IDs: %v", err), http.StatusBadGateway)
			return
		}
	}

	// Step 6: Enrich each surviving call with channel-only fields for the A-leg
	// (uuid) and, when present, the B-leg (b_uuid). Missing channels are
	// tolerated — enrichment is skipped for that leg.
	for _, call := range filteredCalls {
		if uuid, _ := call["uuid"].(string); uuid != "" {
			if ch, ok := channelsByUUID[uuid]; ok {
				enrichCallWithChannel(call, ch, false)
			}
		}
		if bUUID, _ := call["b_uuid"].(string); bUUID != "" {
			if ch, ok := channelsByUUID[bUUID]; ok {
				enrichCallWithChannel(call, ch, true)
			}
		}
	}

	// Step 7: Return the filtered calls
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Request-ID", requestID)
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":    "success",
		"row_count": len(filteredCalls),
		"rows":      filteredCalls,
	})
}

// callWithSIPCallID finds the call one of whose legs is the SIP dialog `sipCallID`, and says which leg it is: the row
// then carries it as `sip_call_id` or `b_sip_call_id`. FreeSWITCH lists no Call-ID, so each SIP leg is asked for its own.
func (h *APIHandler) callWithSIPCallID(calls []map[string]interface{}, sipCallID string) ([]map[string]interface{}, error) {
	for _, call := range calls {
		for _, prefix := range []string{"", "b_"} {
			leg, _ := call[prefix+"uuid"].(string)
			if name, _ := call[prefix+"name"].(string); !strings.HasPrefix(name, "sofia/") {
				continue
			}
			info, err := h.getCallContext(leg)
			if err != nil {
				return nil, err
			}
			if info.SIPCallID == sipCallID {
				call[prefix+"sip_call_id"] = sipCallID
				return []map[string]interface{}{call}, nil
			}
		}
	}
	return []map[string]interface{}{}, nil
}

// GET /v1/calls/{uuid}
func (h *APIHandler) GetCallDetails(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	callUUID := vars["uuid"]
	requestID := getRequestID(r)

	// Validate UUID
	if err := validateUUID(callUUID); err != nil {
		h.respondError(w, r, err.Error(), http.StatusBadRequest)
		return
	}

	// Validate call context (this also checks if call exists)
	requested, ok := h.validateCallContext(w, r, callUUID)
	if !ok {
		return
	}

	// Step 1: Get call information to extract both A-leg and B-leg UUIDs
	// Note: FreeSWITCH "show calls" doesn't support WHERE clause, so we get all calls and filter
	showCallsCmd := "api show calls as json"
	callsResponse, err := h.eslClient.SendCommand(showCallsCmd)
	if err != nil {
		statusCode := h.getErrorStatusCode(err)
		h.respondError(w, r, fmt.Sprintf("Failed to retrieve call information: %v", err), statusCode)
		return
	}

	// Step 2: Parse JSON response to extract UUIDs
	var callsData struct {
		RowCount int `json:"row_count"`
		Rows     []struct {
			UUID  string `json:"uuid"`
			BUUID string `json:"b_uuid"`
		} `json:"rows"`
	}

	if err := json.Unmarshal([]byte(callsResponse), &callsData); err != nil {
		h.respondError(w, r, fmt.Sprintf("Failed to parse call information: %v", err), http.StatusInternalServerError)
		return
	}

	// Find the specific call by UUID (check both A-leg and B-leg UUIDs)
	var aLegUUID, bLegUUID string
	var callFound bool
	matched := -1 // the row of this call, in show calls order
	for i, row := range callsData.Rows {
		if row.UUID == callUUID || row.BUUID == callUUID {
			// The input UUID is this call's A-leg or B-leg
			aLegUUID = row.UUID
			bLegUUID = row.BUUID
			callFound = true
			matched = i
			break
		}
	}

	// Check if call was found
	if !callFound {
		h.respondError(w, r, fmt.Sprintf("Call %s not found", callUUID), http.StatusNotFound)
		return
	}

	// Step 3: Dump A-leg details on the serialized connection, so the details
	// returned are always this call's.
	dumpCtx, dumpCancel := context.WithTimeout(r.Context(), channelDumpTimeout)
	defer dumpCancel()
	aLegDetails, err := h.channelDumps.ChannelDump(dumpCtx, aLegUUID)
	if errors.Is(err, errChannelGone) {
		h.respondError(w, r, fmt.Sprintf("Call %s not found", callUUID), http.StatusNotFound)
		return
	}
	if err != nil {
		logWarn(requestID, fmt.Sprintf("Failed to retrieve A-leg details: %v", err))
		h.respondError(w, r, fmt.Sprintf("Failed to retrieve A-leg details: %v", err), http.StatusInternalServerError)
		return
	}

	// Step 4: Dump B-leg details (if B-leg exists)
	var bLegDetails map[string]interface{}
	if bLegUUID != "" {
		bLegDetails, err = h.channelDumps.ChannelDump(dumpCtx, bLegUUID)
		if err != nil {
			// B-leg might not exist anymore, this is not fatal
			logWarn(requestID, fmt.Sprintf("Failed to retrieve B-leg details: %v", err))
			bLegDetails = nil
		}
	}

	// A call bridged across tenants on one box: the other tenant's leg is
	// named but its channel details are not returned. The requested leg's
	// tenant is the one validateCallContext authorized, never inferred from
	// the other leg.
	if !isUnrestrictedAccess(r) {
		if !sameTenant(requested, contextFromDump(aLegUUID, aLegDetails)) {
			aLegDetails = nil
		}
		if bLegDetails != nil && !sameTenant(requested, contextFromDump(bLegUUID, bLegDetails)) {
			bLegDetails = nil
		}
	}

	// Parse call_info JSON and take this call's row (the same index as above:
	// both parse one reply). Never another row: they are other tenants' calls.
	var callInfoWrapper struct {
		RowCount int                      `json:"row_count"`
		Rows     []map[string]interface{} `json:"rows"`
	}
	if err := json.Unmarshal([]byte(callsResponse), &callInfoWrapper); err != nil {
		logWarn(requestID, fmt.Sprintf("Failed to parse call info: %v", err))
		h.respondError(w, r, fmt.Sprintf("Failed to parse call info: %v", err), http.StatusInternalServerError)
		return
	}

	if matched >= len(callInfoWrapper.Rows) {
		h.respondError(w, r, "Call data not found in response", http.StatusInternalServerError)
		return
	}
	callInfoRow := callInfoWrapper.Rows[matched]

	// Enrich call_info with channel-only fields so it matches the /v1/calls
	// list response shape. Non-fatal on error: the rest of the response still
	// includes full A-leg/B-leg uuid_dump data.
	if channelsResponse, chErr := h.eslClient.SendCommand("api show channels as json"); chErr == nil {
		var channelsData struct {
			Rows []map[string]interface{} `json:"rows"`
		}
		if json.Unmarshal([]byte(channelsResponse), &channelsData) == nil {
			channelsByUUID := map[string]map[string]interface{}{}
			for _, ch := range channelsData.Rows {
				if uuid, _ := ch["uuid"].(string); uuid != "" {
					channelsByUUID[uuid] = ch
				}
			}
			if ch, ok := channelsByUUID[aLegUUID]; ok {
				enrichCallWithChannel(callInfoRow, ch, false)
			}
			if bLegUUID != "" {
				if ch, ok := channelsByUUID[bLegUUID]; ok {
					enrichCallWithChannel(callInfoRow, ch, true)
				}
			}
		}
	}

	logInfo(requestID, fmt.Sprintf("Call details retrieved for %s", callUUID))

	// Return the complete call information with clean structure
	// Note: We build the response manually to control field ordering in JSON output
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Request-ID", requestID)
	w.WriteHeader(http.StatusOK)

	// Build response with ordered keys: status, call_info, aleg (uuid then details), bleg (uuid then details)
	var responseJSON strings.Builder
	responseJSON.WriteString(`{"status":"success","call_info":`)

	// Just use call_info as-is from FreeSWITCH (preserves their ordering)
	callInfoJSON, _ := json.Marshal(callInfoRow)
	responseJSON.Write(callInfoJSON)

	responseJSON.WriteString(`,"aleg":{"uuid":"`)
	responseJSON.WriteString(aLegUUID)
	responseJSON.WriteString(`","details":`)
	aLegJSON, _ := json.Marshal(aLegDetails)
	responseJSON.Write(aLegJSON)
	responseJSON.WriteString(`}`)

	if bLegUUID != "" {
		responseJSON.WriteString(`,"bleg":{"uuid":"`)
		responseJSON.WriteString(bLegUUID)
		responseJSON.WriteString(`","details":`)
		bLegJSON, _ := json.Marshal(bLegDetails)
		responseJSON.Write(bLegJSON)
		responseJSON.WriteString(`}`)
	}

	responseJSON.WriteString(`}`)

	w.Write([]byte(responseJSON.String()))
}

// GET /v1/status
func (h *APIHandler) GetStatus(w http.ResponseWriter, r *http.Request) {
	requestID := getRequestID(r)

	// Send status command to FreeSWITCH using JSON format
	response, err := h.eslClient.SendCommand(`api json {"command":"status","data":""}`)
	if err != nil {
		statusCode := h.getErrorStatusCode(err)
		h.respondError(w, r, fmt.Sprintf("Failed to get FreeSWITCH status: %v", err), statusCode)
		return
	}

	logInfo(requestID, "FreeSWITCH status retrieved successfully")

	// Parse the JSON response from FreeSWITCH
	var fsResponse map[string]interface{}
	if err := json.Unmarshal([]byte(response), &fsResponse); err != nil {
		// If response is not JSON, return error
		h.respondError(w, r, fmt.Sprintf("Failed to parse FreeSWITCH JSON response: %v", err), http.StatusInternalServerError)
		return
	}

	// Extract just the "response" field from FreeSWITCH's JSON response
	responseData, ok := fsResponse["response"]
	if !ok {
		h.respondError(w, r, "FreeSWITCH response missing 'response' field", http.StatusInternalServerError)
		return
	}

	// Return clean response structure
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Request-ID", requestID)
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status": "success",
		"data":   responseData,
	})
}

// GET /v1/registrations
func (h *APIHandler) ListRegistrations(w http.ResponseWriter, r *http.Request) {
	requestID := getRequestID(r)

	// X-Allowed-Contexts header is required
	if r.Header.Get("X-Allowed-Contexts") == "" {
		h.respondError(w, r, "X-Allowed-Contexts header is required for this endpoint", http.StatusBadRequest)
		return
	}

	allowedContexts := getAllowedContexts(r)
	unrestricted := isUnrestrictedAccess(r)

	response, err := h.eslClient.SendCommand("api show registrations as json")
	if err != nil {
		statusCode := h.getErrorStatusCode(err)
		h.respondError(w, r, fmt.Sprintf("Failed to retrieve registrations: %v", err), statusCode)
		return
	}

	var regsData struct {
		RowCount int                      `json:"row_count"`
		Rows     []map[string]interface{} `json:"rows"`
	}
	if err := json.Unmarshal([]byte(response), &regsData); err != nil {
		h.respondError(w, r, fmt.Sprintf("Failed to parse registrations data: %v", err), http.StatusInternalServerError)
		return
	}

	var filtered []map[string]interface{}
	if unrestricted {
		filtered = regsData.Rows
		logInfo(requestID, fmt.Sprintf("Retrieved all registrations (unrestricted): %d", len(filtered)))
	} else {
		for _, reg := range regsData.Rows {
			realm, _ := reg["realm"].(string)
			for _, allowed := range allowedContexts {
				if realm == allowed {
					filtered = append(filtered, reg)
					break
				}
			}
		}
		logInfo(requestID, fmt.Sprintf("Retrieved filtered registrations for contexts %v: %d", allowedContexts, len(filtered)))
	}

	if filtered == nil {
		filtered = []map[string]interface{}{}
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Request-ID", requestID)
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":    "success",
		"row_count": len(filtered),
		"rows":      filtered,
	})
}

// GET /v1/registrations/count
func (h *APIHandler) CountRegistrations(w http.ResponseWriter, r *http.Request) {
	requestID := getRequestID(r)

	// X-Allowed-Contexts header is required
	if r.Header.Get("X-Allowed-Contexts") == "" {
		h.respondError(w, r, "X-Allowed-Contexts header is required for this endpoint", http.StatusBadRequest)
		return
	}

	allowedContexts := getAllowedContexts(r)
	unrestricted := isUnrestrictedAccess(r)

	response, err := h.eslClient.SendCommand("api show registrations as json")
	if err != nil {
		statusCode := h.getErrorStatusCode(err)
		h.respondError(w, r, fmt.Sprintf("Failed to retrieve registrations: %v", err), statusCode)
		return
	}

	var regsData struct {
		RowCount int `json:"row_count"`
		Rows     []struct {
			Realm string `json:"realm"`
		} `json:"rows"`
	}
	if err := json.Unmarshal([]byte(response), &regsData); err != nil {
		h.respondError(w, r, fmt.Sprintf("Failed to parse registrations data: %v", err), http.StatusInternalServerError)
		return
	}

	count := 0
	if unrestricted {
		count = regsData.RowCount
	} else {
		for _, reg := range regsData.Rows {
			for _, allowed := range allowedContexts {
				if reg.Realm == allowed {
					count++
					break
				}
			}
		}
	}

	logInfo(requestID, fmt.Sprintf("Registration count for contexts %v: %d", allowedContexts, count))

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Request-ID", requestID)
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status": "success",
		"count":  count,
	})
}

// GET /health
func (h *APIHandler) HealthCheck(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	// Try to send a simple command to test ESL connection
	_, err := h.eslClient.SendCommand("api status")
	if err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		json.NewEncoder(w).Encode(map[string]string{
			"status":  "unhealthy",
			"error":   "ESL connection unavailable",
			"version": Version,
		})
		return
	}

	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(map[string]string{
		"status":  "healthy",
		"version": Version,
	})
}

// waitForConferenceJoin polls until the room lists every leg: the join is async, so a single
// immediate read races it. It gives up after ~150ms × 30 ≈ 4.5s: the join never completes when the
// profile is missing or disabled, or a leg dropped.
func (h *APIHandler) waitForConferenceJoin(legs []string, room string) bool {
	const attempts = 30
	const interval = 150 * time.Millisecond
	for i := 0; i < attempts; i++ {
		if i > 0 {
			time.Sleep(interval)
		}
		members, err := h.conferenceMembers(context.Background(), room)
		if err == nil && !slices.ContainsFunc(legs, func(leg string) bool { return !isMember(members, leg) }) {
			return true
		}
	}
	return false
}

// waitForPark polls until a leg whose partner was just moved away is parked (park_after_bridge),
// for a second at most. A transfer sent while its bridge is still ending is replaced by that park:
// the leg would stay parked, alone, and never join.
func (h *APIHandler) waitForPark(leg string) {
	const attempts = 20
	const interval = 50 * time.Millisecond
	for i := 0; i < attempts; i++ {
		info, err := h.getCallContext(leg)
		if err != nil || !info.Found || info.ChannelState == "CS_PARK" {
			return
		}
		time.Sleep(interval)
	}
}

// partHeld parks two bridged legs, set to park as their bridge ends, when one of them holds. FreeSWITCH hangs up whoever is held
// as the one that holds leaves the bridge (hold_hangup_xfer_exten), unless they are parked by then: they go first.
func (h *APIHandler) partHeld(a, b *CallContextInfo) {
	held, holder := a, b
	if a.Held {
		held, holder = b, a
	}
	if !holder.Held {
		return
	}
	h.attend("uuid_park %s", held.UUID)
	h.waitForPark(held.UUID)
	h.waitForPark(holder.UUID)
}

// sanitizeCallerIDNumber keeps only valid caller-ID-number characters (digits and a leading
// +). This both prevents argument injection and avoids spaces, which would break the dial
// string's parsing.
func sanitizeCallerIDNumber(raw string) string {
	var b strings.Builder
	for _, c := range raw {
		if (c >= '0' && c <= '9') || c == '+' {
			b.WriteRune(c)
		}
	}
	return b.String()
}

// AddToConference turns the controlled call into (or extends) a server-mixed conference and
// dials `destination` into it ("add people"). A bridge is strictly 2-party, so escalating a
// 1:1 to 3+ needs a mixer — mod_conference. On the first add it moves the call AND its bridged
// partner into a per-call ad-hoc room on the silent `softphone` conference profile; subsequent
// adds reuse the room, which is attended to for as long as it lasts (attendConference). The new
// participant is dialed as if the extension called them (buildConferenceDialString,
// conferenceCallerID), on a leg whose uuid the answer gives.
//
// Merge correctness (verified against FreeSWITCH source):
//   - We do NOT use `uuid_transfer -both`: it resolves the partner from the SWITCH_BRIDGE_VARIABLE
//     channel var and silently degrades to moving only one leg when that var is empty/stale,
//     leaving the partner's bridge to end → hangup_after_bridge (default true) drops it. Instead
//     we resolve the partner explicitly, pre-arm park_after_bridge=true on both legs (park is
//     evaluated before hangup, so a torn-down leg is HELD not dropped), and transfer each leg,
//     the partner once it is parked. When one of them has the other on hold, partHeld first.
//   - uuid_transfer is ASYNC, so we POLL the room's members until both legs have joined rather than
//     reading once (which races the join → false failure).
//   - Joining via the `conference:` named-bridge form sets CFLAG_BRIDGE_TO, which (together with
//     the silent profile) suppresses the "you are the only person" announcement / enter tones.
func (h *APIHandler) AddToConference(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	callUUID := vars["uuid"]

	if err := validateUUID(callUUID); err != nil {
		h.respondError(w, r, err.Error(), http.StatusBadRequest)
		return
	}

	callInfo, ok := h.validateCallContext(w, r, callUUID)
	if !ok {
		return
	}

	var req ConferenceRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		h.respondError(w, r, "Invalid request body", http.StatusBadRequest)
		return
	}

	dest := req.Destination
	if !conferenceTargetPattern.MatchString(dest) {
		h.respondError(w, r, "destination must be an extension or number (digits, +, * and #)", http.StatusBadRequest)
		return
	}
	// U61: the toll classes come from the server (the softphone reads them from the
	// caller's own extension); a value outside the class-list shape is refused, not trimmed.
	tollAllow := normalizeTollAllow(req.TollAllow)
	if tollAllow != "" && !tollAllowPattern.MatchString(tollAllow) {
		h.respondError(w, r, "tollAllow must be a comma-separated list of toll class names", http.StatusBadRequest)
		return
	}

	// SP-L13: the loopback dial routes in the call's domain context (AccountCode). An empty
	// or malformed context would dial in the wrong/no context — refuse rather than dial blindly.
	if !domainNamePattern.MatchString(callInfo.AccountCode) {
		h.respondError(w, r, "Call has no resolvable domain context", http.StatusBadGateway)
		return
	}

	// If the call is already in a conference, reuse that room; otherwise move the live bridge
	// into a new room. An error here is NOT "not conferenced" — fail fast (SP-L12).
	// Only fs-api's own ad-hoc rooms (sp-<uuid>) are reused: another
	// conference the call joined may be another tenant's room.
	if callInfo.ConferenceName != "" && !conferenceRoomPattern.MatchString(callInfo.ConferenceName) {
		h.respondError(w, r, "Call is in a conference fs-api didn't start; participants can't be added to it here", http.StatusConflict)
		return
	}
	room, _, err := h.roomWith(r.Context(), callInfo)
	if err != nil {
		h.respondError(w, r, fmt.Sprintf("Failed to read the call's conference: %v", err), h.getErrorStatusCode(err))
		return
	}
	if room == "" {
		room = newConferenceRoom()
		// Resolve the bridge partner explicitly (see the -both caveat in the doc comment). An
		// empty partner is valid — a single, unbridged leg — not an error.
		partner := callInfo.BridgeUUID
		var partnerInfo *CallContextInfo
		legs := []string{callUUID}
		if partner != "" {
			if !canonicalUUID.MatchString(partner) {
				h.respondError(w, r, "Call's bridged leg has an unexpected id", http.StatusBadGateway)
				return
			}
			// The partner is moved into this caller's room: it must be a leg of the same tenant.
			if partnerInfo, err = h.getCallContext(partner); err != nil {
				h.respondError(w, r, fmt.Sprintf("Failed to read call state: %v", err), http.StatusBadGateway)
				return
			}
			if !partnerInfo.Found {
				h.respondError(w, r, "Call's bridged leg has ended", http.StatusConflict)
				return
			}
			if !sameTenant(callInfo, partnerInfo) {
				h.respondError(w, r, "Call's bridged leg is not in this call's context", http.StatusForbidden)
				return
			}
			legs = append(legs, partner)
			// Whom the call dialed is what its partner is known by, unless someone has put another in their place since.
			dialed := callInfo.DestinationNumber
			if callInfo.Inbound && !strings.Contains(callInfo.TransferSource, ":uuid_br:") && conferenceTargetPattern.MatchString(dialed) {
				h.attend("uuid_setvar %s %s %s", partner, conferenceKnownAs, dialed)
			}
		}

		// Pre-arm hangup guards on every leg BEFORE transferring, so a leg whose bridge tears
		// down mid-merge is parked (held) instead of hung up (park is evaluated before hangup).
		for _, leg := range legs {
			h.eslClient.SendCommand(fmt.Sprintf("api uuid_setvar %s park_after_bridge true", leg))
			h.eslClient.SendCommand(fmt.Sprintf("api uuid_setvar %s hangup_after_bridge false", leg))
		}

		h.expect(room, legs...)

		if partnerInfo != nil {
			h.partHeld(callInfo, partnerInfo)
		}

		// Move each leg into the room explicitly via the `conference:` named-bridge form.
		for i, leg := range legs {
			if i > 0 {
				h.waitForPark(leg)
			}
			if _, err := h.eslClient.SendCommand(fmt.Sprintf("api uuid_transfer %s %s inline", leg, conferenceDestination(room))); err != nil {
				h.respondError(w, r, fmt.Sprintf("Failed to start conference: %v", err), h.getErrorStatusCode(err))
				return
			}
		}

		// uuid_transfer is async (+OK = queued, not joined), so POLL until the room has every
		// original leg. 503 only if the join never completes (e.g. the profile is
		// missing/disabled) — never from reading too early (SP-H7, race-free).
		if !h.waitForConferenceJoin(legs, room) {
			h.respondError(w, r,
				fmt.Sprintf("Conference join did not complete — the %q conference profile may be missing or disabled on this server", conferenceProfile),
				http.StatusServiceUnavailable)
			return
		}
	}

	participant := newParticipantUUID()
	if _, err := h.eslClient.SendCommand("api " + conferenceDial(callInfo, room, participant, tollAllow, dest)); err != nil {
		h.respondError(w, r, fmt.Sprintf("Failed to add participant: %v", err), h.getErrorStatusCode(err))
		return
	}
	h.expect(room, participant)

	// FreeSWITCH answers before it dials, so this says "queued": ListConferenceParticipants tells
	// whether the participant rings, has joined or is gone.
	h.respondJSON(w, r, ConferenceAddedResponse{Status: "success", Message: fmt.Sprintf("Queued %s into conference %s", dest, room), ParticipantUUID: participant})
}
