package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

const (
	cfLeg   = "a1b2c3d4-0000-4000-8000-0000000000c1" // the leg a participant is dialed on
	cfLeg2  = "a1b2c3d4-0000-4000-8000-0000000000c2"
	cfRoom  = "sp-" + alCall
	cfRoute = "/v1/calls/" + alCall + "/conference"
)

func withParticipantUUID(t *testing.T, id string) {
	t.Helper()
	was := newParticipantUUID
	newParticipantUUID = func() string { return id }
	t.Cleanup(func() { newParticipantUUID = was })
}

// What FreeSWITCH reads back from these strings was checked against 1.10: the names whole, apostrophe and all.
func TestBuildConferenceDialString(t *testing.T) {
	leg := "origination_uuid=" + cfLeg + ":conference_added_to=" + cfRoom
	for name, tc := range map[string]struct {
		call       CallContextInfo
		toll, dest string
		want       string
	}{
		"nothing to pass on": {CallContextInfo{}, "", "200", "{ignore_early_media=true}[^^:" + leg + ":loopback_export=conference_added_to]loopback/200/pbx.example.com"},
		"the extension's outside identity": {CallContextInfo{OutboundCallerIDNumber: "15145550199", OutboundCallerIDName: "Smith & O'Brien, Inc"}, "", "200",
			"{ignore_early_media=true}[^^:" + leg + `:outbound_caller_id_number=15145550199:outbound_caller_id_name=Smith\s\sO\\\\\\\'Brien,\sInc:loopback_export=conference_added_to,outbound_caller_id_number,outbound_caller_id_name]loopback/200/pbx.example.com`},
		"the extension that places it": {CallContextInfo{EffectiveCallerIDNumber: "201", EffectiveCallerIDName: "Zoé Roy", OutboundCallerIDNumber: "15145550199"}, "", "200",
			"{ignore_early_media=true}[^^:" + leg + `:effective_caller_id_number=201:effective_caller_id_name=Zoé\sRoy:outbound_caller_id_number=15145550199:loopback_export=conference_added_to,effective_caller_id_number,effective_caller_id_name,outbound_caller_id_number]loopback/200/pbx.example.com`},
		"its toll classes, commas and all": {CallContextInfo{OutboundCallerIDNumber: "+15145550199"}, "domestic,international", "15551234567",
			"{ignore_early_media=true}[^^:" + leg + ":toll_allow=domestic,international:outbound_caller_id_number=+15145550199:loopback_export=conference_added_to,toll_allow,outbound_caller_id_number]loopback/15551234567/pbx.example.com"},
		"a number reduced to digits and +": {CallContextInfo{OutboundCallerIDNumber: "1 555-1234 x"}, "", "200",
			"{ignore_early_media=true}[^^:" + leg + ":outbound_caller_id_number=15551234:loopback_export=conference_added_to,outbound_caller_id_number]loopback/200/pbx.example.com"},
	} {
		t.Run(name, func(t *testing.T) {
			tc.call.AccountCode = "pbx.example.com"
			if got := buildConferenceDialString(&tc.call, cfRoom, cfLeg, tc.toll, tc.dest); got != tc.want {
				t.Errorf("got  %q\nwant %q", got, tc.want)
			}
		})
	}
}

func TestConferenceCallerID(t *testing.T) {
	for name, tc := range map[string]struct{ number, called, want string }{
		"the extension that adds": {"201", "Zoé O'Brien", ` 201 Zoé\sO\'Brien`},
		"without a name":          {"201", "", " 201 201"},
		"no words of a command":   {"201", "a|b=c;{d}\n$1", " 201 abcd1"},
		"not an extension's leg":  {"", "Someone", ""},
	} {
		if got := conferenceCallerID(&CallContextInfo{EffectiveCallerIDNumber: tc.number, EffectiveCallerIDName: tc.called}); got != tc.want {
			t.Errorf("%s: got %q, want %q", name, got, tc.want)
		}
	}
	if got := sanitizeCallerIDName(strings.Repeat("é", 80)); got != strings.Repeat("é", 64) {
		t.Errorf("a long name is cut to %d characters", len([]rune(got)))
	}
}

// inConference puts the call in its room with the legs FreeSWITCH lists as members.
func inConference(esl *recordingESL, dumps *fakeDumps, members ...string) {
	dumps.set(alCall, "variable_conference_name", cfRoom)
	var listed []map[string]string
	for _, id := range members {
		listed = append(listed, map[string]string{"type": "caller", "uuid": id})
	}
	list, _ := json.Marshal([]map[string]any{{"conference_name": cfRoom, "members": listed}})
	esl.reply = func(cmd string) (string, error) {
		if cmd == "api conference "+cfRoom+" json_list" {
			return string(list), nil
		}
		return "+OK", nil
	}
}

func participants(t *testing.T, body []byte) string {
	t.Helper()
	var got ConferenceParticipantsResponse
	if err := json.Unmarshal(body, &got); err != nil || got.Conference != cfRoom {
		t.Fatalf("%s (%v)", body, err)
	}
	var out []string
	for _, p := range got.Participants {
		out = append(out, p.UUID[len(p.UUID)-2:]+" "+p.State)
	}
	return strings.Join(out, ", ")
}

func TestConferenceParticipants(t *testing.T) {
	const ask = cfRoute + "?participant=" + cfLeg + "&participant=" + cfLeg2
	h, esl, dumps := newAllowlistHandlerWithDumps()
	inConference(esl, dumps, alCall, alCall2, cfLeg)
	dumps.add(cfLeg2, conferenceAddedTo, cfRoom)
	rec := serve(h, "GET", ask, alDomain, nil)
	if got := participants(t, rec.Body.Bytes()); rec.Code != http.StatusOK || got != "01 joined, 02 joined, c1 joined, c2 ringing" {
		t.Fatalf("%d %s", rec.Code, got)
	}

	// Joined between the list and the reading of its leg.
	dumps.set(cfLeg2, "variable_conference_name", cfRoom)
	if got := participants(t, serve(h, "GET", ask, alDomain, nil).Body.Bytes()); got != "01 joined, 02 joined, c1 joined, c2 joined" {
		t.Fatal(got)
	}

	// Gone, and a leg of another room: neither is a participant, and they aren't told apart.
	dumps.remove(cfLeg2)
	if got := participants(t, serve(h, "GET", cfRoute+"?participant="+cfLeg2+"&participant="+alCallB, alDomain, nil).Body.Bytes()); got != "01 joined, 02 joined, c1 joined, c2 ended, 0b ended" {
		t.Fatal(got)
	}
}

func TestConferenceParticipantsRefused(t *testing.T) {
	h, esl, dumps := newAllowlistHandlerWithDumps()
	if rec := serve(h, "GET", cfRoute, alDomain, nil); rec.Code != http.StatusConflict {
		t.Fatalf("a call in no conference: %d", rec.Code)
	}
	inConference(esl, dumps, alCall)
	if rec := serve(h, "GET", cfRoute, alOther, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("another tenant's call: %d", rec.Code)
	}
	if rec := serve(h, "GET", cfRoute+"?participant=x%20y", alDomain, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("a malformed participant: %d", rec.Code)
	}
	if rec := serve(h, "GET", cfRoute+"?"+strings.Repeat("participant="+cfLeg+"&", maxAskedParticipants+1), alDomain, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("too many participants: %d", rec.Code)
	}
	esl.reply = func(string) (string, error) { return "-ERR Conference " + cfRoom + " not found", nil }
	if rec := serve(h, "GET", cfRoute, alDomain, nil); rec.Code != http.StatusConflict {
		t.Fatalf("a conference that has ended: %d", rec.Code)
	}
	esl.reply = func(string) (string, error) { return `[{"conference_name":"sp-other","members":[]}]`, nil }
	if rec := serve(h, "GET", cfRoute, alDomain, nil); rec.Code < 500 {
		t.Fatalf("another conference's list: %d", rec.Code)
	}
}

func TestRemoveConferenceParticipant(t *testing.T) {
	for name, tc := range map[string]struct {
		variable, value, participant string
		status                       int
	}{
		"one who has joined":         {"variable_conference_name", cfRoom, cfLeg, http.StatusOK},
		"one who still rings":        {"variable_" + conferenceAddedTo, cfRoom, cfLeg, http.StatusOK},
		"a leg of another room":      {"variable_conference_name", "sp-" + alCallB, cfLeg, http.StatusNotFound},
		"a call in no conference":    {"variable_x", "", cfLeg, http.StatusNotFound},
		"one who is gone":            {"variable_x", "", cfLeg2, http.StatusNotFound},
		"the call itself":            {"variable_x", "", alCall, http.StatusBadRequest},
		"something that isn't a leg": {"variable_x", "", "all", http.StatusBadRequest},
	} {
		t.Run(name, func(t *testing.T) {
			h, esl, dumps := newAllowlistHandlerWithDumps()
			inConference(esl, dumps, alCall, cfLeg)
			dumps.add(cfLeg, strings.TrimPrefix(tc.variable, "variable_"), tc.value)
			rec := serve(h, "DELETE", cfRoute+"/"+tc.participant, alDomain, nil)
			var want []string
			if tc.status == http.StatusOK {
				want = []string{"api uuid_kill " + tc.participant + " NORMAL_CLEARING"}
			}
			if got := esl.writes(); rec.Code != tc.status || strings.Join(got, "\n") != strings.Join(want, "\n") {
				t.Fatalf("status %d (want %d), commands %q", rec.Code, tc.status, got)
			}
		})
	}
}
