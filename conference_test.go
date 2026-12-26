package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	cfLeg   = "a1b2c3d4-0000-4000-8000-0000000000c1" // the leg a participant is dialed on
	cfLeg2  = "a1b2c3d4-0000-4000-8000-0000000000c2"
	cfRoom  = "sp-" + alCall
	cfRoute = "/v1/calls/" + alCall + "/conference"
)

// withRoom has the next conference take place in that room.
func withRoom(t *testing.T, room string) {
	t.Helper()
	was := newConferenceRoom
	newConferenceRoom = func() string { return room }
	t.Cleanup(func() { newConferenceRoom = was })
}

func withParticipantUUID(t *testing.T, id string) {
	t.Helper()
	was := newParticipantUUID
	newParticipantUUID = func() string { return id }
	t.Cleanup(func() { newParticipantUUID = was })
}

// listed is what FreeSWITCH answers for a room, its members numbered from 1: the legs that say they are in it, unless
// `members` names them.
func (d *fakeDumps) listed(room string, members ...string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if members == nil {
		for id, vars := range d.calls {
			if vars["variable_conference_name"] == room {
				members = append(members, id)
			}
		}
	}
	if len(members) == 0 {
		return "-ERR Conference " + room + " not found\n"
	}
	legs := []map[string]any{{"type": "recording_node", "id": 99}}
	for i, id := range members {
		legs = append(legs, map[string]any{"type": "caller", "id": i + 1, "uuid": id})
	}
	list, _ := json.Marshal([]map[string]any{{"conference_name": room, "members": legs}})
	return string(list)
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
		"the extension that places it": {CallContextInfo{Inbound: true, UserName: "201", EffectiveCallerIDNumber: "201", EffectiveCallerIDName: "Zoé Roy", OutboundCallerIDNumber: "15145550199"}, "", "200",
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
	for name, tc := range map[string]struct {
		call CallContextInfo
		want string
	}{
		"the extension that adds": {CallContextInfo{UserName: "201", EffectiveCallerIDName: "Zoé O'Brien"}, ` undef undef Zoé\sO\'Brien 201`},
		"without a name":          {CallContextInfo{UserName: "201"}, " undef undef 201 201"},
		"no words of a command":   {CallContextInfo{UserName: "201", EffectiveCallerIDName: "a|b=c;{d}\n$1"}, " undef undef abcd1 201"},
		"not an extension's leg":  {CallContextInfo{CallerNumber: "+15145550142", CallerName: "Someone"}, ""},
	} {
		tc.call.Inbound, tc.call.EffectiveCallerIDNumber = true, tc.call.UserName
		if got := conferenceCallerID(&tc.call); got != tc.want {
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
	esl.reply = func(cmd string) (string, error) {
		switch {
		case cmd == "api conference "+cfRoom+" json_list":
			return dumps.listed(cfRoom, members...), nil
		case strings.HasSuffix(cmd, " hold_music"):
			return "local_stream://default", nil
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
	dumps.add(cfLeg, conferenceAddedTo, cfRoom)
	dumps.add(cfLeg2, conferenceAddedTo, cfRoom)
	rec := serve(h, "GET", ask, alDomain, nil)
	if got := participants(t, rec.Body.Bytes()); rec.Code != http.StatusOK || got != "01 joined, 02 joined, c1 joined, c2 ringing" {
		t.Fatalf("%d %s", rec.Code, got)
	}

	// Joined between the list and the reading of its leg; then left: it keeps the room's name.
	dumps.set(cfLeg2, "variable_conference_name", cfRoom)
	for last, want := range map[string]string{cfLeg2: "c2 joined", alCall2: "c2 ended"} {
		lists := 0
		esl.reply = func(string) (string, error) {
			if lists++; lists > 1 {
				return dumps.listed(cfRoom, alCall, last), nil
			}
			return dumps.listed(cfRoom, alCall, alCall2, cfLeg), nil
		}
		if got := participants(t, serve(h, "GET", ask, alDomain, nil).Body.Bytes()); got != "01 joined, 02 joined, c1 joined, "+want {
			t.Fatal(got)
		}
	}
	lists := 0
	esl.reply = func(string) (string, error) {
		if lists++; lists > 1 {
			return "", errors.New("i/o timeout")
		}
		return dumps.listed(cfRoom, alCall, alCall2, cfLeg), nil
	}
	if rec := serve(h, "GET", ask, alDomain, nil); rec.Code < 500 {
		t.Fatalf("though it isn't known: %d %s", rec.Code, rec.Body)
	}
	inConference(esl, dumps, alCall, alCall2, cfLeg)

	// Gone, and a leg of another room: neither is a participant, and they aren't told apart.
	dumps.remove(cfLeg2)
	if got := participants(t, serve(h, "GET", cfRoute+"?participant="+cfLeg2+"&participant="+alCallB, alDomain, nil).Body.Bytes()); got != "01 joined, 02 joined, c1 joined, c2 ended, 0b ended" {
		t.Fatal(got)
	}
}

// Whoever is on it can ask, a participant from the phone behind their loopback too.
func TestConferenceParticipantsAreNamed(t *testing.T) {
	h, _, dumps := roomOf(cfAna, cfLeo, cfMiaA, cfOut, cfFwd, cfFwdA, cfFarA)
	dumps.set(cfMia, "variable_conference_participant_of", cfRoom)
	for call, want := range map[string]string{
		cfAna: "*201 Ana Roy, 202 Leo O'Neil, 203 Mia, +15145550142 SMITH J, 205 , 206 , 207 ",
		cfMia: "201 Ana Roy, 202 Leo O'Neil, *203 Mia, +15145550142 SMITH J, 205 , 206 , 207 ",
	} {
		var got ConferenceParticipantsResponse
		if err := json.Unmarshal(serve(h, "GET", "/v1/calls/"+call+"/conference", alDomain, nil).Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		var who []string
		for _, p := range got.Participants {
			self := ""
			if p.UUID == call {
				self = "*"
			}
			who = append(who, self+p.Number+" "+p.Name)
		}
		if strings.Join(who, ", ") != want {
			t.Errorf("%q", who)
		}
	}
}

// Someone is added to a call that is on hold: whoever is held is parked, and nobody is moved before both are.
func TestAddingToAHeldCallKeepsWhoeverIsHeld(t *testing.T) {
	withRoom(t, cfRoom)
	for name, tc := range map[string]struct{ holder, parked string }{
		"the call holds":       {alCall, cfOut},
		"the other side holds": {cfOut, alCall},
		"nobody holds":         {},
	} {
		t.Run(name, func(t *testing.T) {
			h, esl, dumps := newAllowlistHandlerWithDumps()
			for leg, partner := range map[string]string{alCall: cfOut, cfOut: alCall} {
				dumps.add(leg, "accountcode", alDomain)
				dumps.set(leg, "variable_bridge_uuid", partner)
			}
			if tc.holder != "" {
				dumps.set(tc.holder, "Channel-Call-State", "HELD")
			}
			parked, join := "", esl.reply
			esl.reply = func(cmd string) (string, error) {
				if leg, ok := strings.CutPrefix(cmd, "api uuid_park "); ok {
					parked += leg
					dumps.parkAfter(alCall, 2)
					dumps.parkAfter(cfOut, 2)
				}
				if strings.HasPrefix(cmd, "api uuid_transfer "+alCall+" ") {
					if tc.holder == "" {
						dumps.parkAfter(cfOut, 2)
					} else if dumps.get(alCall, "Channel-State") != "CS_PARK" || dumps.get(cfOut, "Channel-State") != "CS_PARK" {
						t.Error("moved while the bridge was still ending")
					}
				}
				return join(cmd)
			}
			if rec := serve(h, "POST", cfRoute, alDomain, map[string]any{"destination": "203"}); rec.Code != http.StatusOK {
				t.Fatalf("status %d: %s", rec.Code, rec.Body)
			}
			if parked != tc.parked {
				t.Fatalf("parked %q in\n%s", parked, asked(esl))
			}
		})
	}
}

// Someone who was added adds someone else: they join the same room, and nobody is moved. Nor can they take themselves out.
func TestAParticipantAddsToTheSameConference(t *testing.T) {
	h, esl, dumps := roomOf(cfAna, cfMiaA)
	dumps.set(cfMia, "variable_conference_participant_of", cfRoom)
	dumps.set(cfMia, "variable_bridge_uuid", cfMiaB)
	dumps.set(cfMia, "variable_accountcode", alDomain)
	if rec := serve(h, "POST", "/v1/calls/"+cfMia+"/conference", alDomain, map[string]any{"destination": "204"}); rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if got := asked(esl); strings.Contains(got, "uuid_transfer") || !strings.Contains(got, "&conference("+cfRoom+"@softphone) undef undef Mia 203") {
		t.Fatalf("commands %s", got)
	}
	if rec := serve(h, "DELETE", "/v1/calls/"+cfMia+"/conference/"+cfMiaA, alDomain, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}

// unreadable is a FreeSWITCH that doesn't answer for one leg.
type unreadable struct {
	channelDumper
	leg string
}

func (d unreadable) ChannelDump(ctx context.Context, callUUID string) (map[string]any, error) {
	if callUUID == d.leg {
		return nil, errors.New("i/o timeout")
	}
	return d.channelDumper.ChannelDump(ctx, callUUID)
}

// A participant whose phone can't be read isn't taken for someone in no conference, who would be moved to a new one.
func TestNobodyIsAddedToAConferenceThatCantBeRead(t *testing.T) {
	h, esl, dumps := roomOf(cfAna, cfMiaA)
	dumps.set(cfMia, "variable_conference_participant_of", cfRoom)
	dumps.set(cfMia, "variable_accountcode", alDomain)
	h.channelDumps = unreadable{h.channelDumps, cfMiaB}
	rec := serve(h, "POST", "/v1/calls/"+cfMia+"/conference", alDomain, map[string]any{"destination": "204"})
	if got := asked(esl); rec.Code < 500 || got != "" {
		t.Fatalf("%d, commands %s", rec.Code, got)
	}
}

func TestConferenceParticipantsRefused(t *testing.T) {
	h, esl, dumps := newAllowlistHandlerWithDumps()
	if rec := serve(h, "GET", cfRoute, alDomain, nil); rec.Code != http.StatusConflict {
		t.Fatalf("a call in no conference: %d", rec.Code)
	}
	inConference(esl, dumps, alCall2, cfLeg)
	if rec := serve(h, "GET", cfRoute, alDomain, nil); rec.Code != http.StatusConflict {
		t.Fatalf("a call that has left its conference to the others: %d", rec.Code)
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
		"one who has left":           {"variable_conference_name", cfRoom, cfLeg2, http.StatusNotFound},
		"one who still rings":        {"variable_" + conferenceAddedTo, cfRoom, cfLeg, http.StatusOK},
		"a leg of another room":      {"variable_conference_name", "sp-" + alCallB, cfLeg, http.StatusNotFound},
		"a call in no conference":    {"variable_x", "", cfLeg, http.StatusNotFound},
		"one who is gone":            {"variable_x", "", cfLeg2, http.StatusNotFound},
		"the call itself":            {"variable_x", "", alCall, http.StatusBadRequest},
		"something that isn't a leg": {"variable_x", "", "all", http.StatusBadRequest},
	} {
		t.Run(name, func(t *testing.T) {
			h, esl, dumps := newAllowlistHandlerWithDumps()
			members := []string{alCall}
			if name == "one who has joined" {
				members = append(members, cfLeg)
			}
			inConference(esl, dumps, members...)
			dumps.add(cfLeg, strings.TrimPrefix(tc.variable, "variable_"), tc.value)
			if name == "one who has left" {
				dumps.add(cfLeg2, strings.TrimPrefix(tc.variable, "variable_"), tc.value)
			}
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

// Who is at the end of a leg, from the variables FreeSWITCH 1.10 and a FusionPBX dialplan leave on it.
func TestWhoIsOn(t *testing.T) {
	for name, tc := range map[string]struct {
		leg  CallContextInfo
		want party
	}{
		"an extension that called": {CallContextInfo{Inbound: true, UserName: "201", CallerName: "Front desk", CallerNumber: "201",
			EffectiveCallerIDName: "Ana Roy", EffectiveCallerIDNumber: "201"}, party{"Ana Roy", "201"}},
		"an extension that called out": {CallContextInfo{Inbound: true, UserName: "201", CallerName: "Ana Roy", CallerNumber: "201",
			EffectiveCallerIDName: "Acme", EffectiveCallerIDNumber: "15145550199"}, party{"Ana Roy", "201"}},
		"an extension that was called": {CallContextInfo{PresenceID: "202@" + alDomain, SIPToUser: "k3jd9s", DestinationNumber: "202",
			EffectiveCallerIDName: "Leo Park", EffectiveCallerIDNumber: "202"}, party{"Leo Park", "202"}},
		"one named in letters": {CallContextInfo{PresenceID: "leo@" + alDomain, SIPToUser: "leo",
			EffectiveCallerIDName: "Leo Park", EffectiveCallerIDNumber: "202"}, party{"Leo Park", "202"}},
		"an outside caller": {CallContextInfo{Inbound: true, CallerName: "SMITH J", CallerNumber: "+15145550142"}, party{"SMITH J", "+15145550142"}},
		"an outside number that was called, then transferred": {CallContextInfo{SIPToUser: "15145550142", DestinationNumber: "203"}, party{"", "15145550142"}},
		"a loopback to an announcement":                       {CallContextInfo{DestinationNumber: "*732", EffectiveCallerIDName: "Ana Roy", EffectiveCallerIDNumber: "201"}, party{"", "*732"}},
	} {
		if got := whoIsOn(&tc.leg); got != tc.want {
			t.Errorf("%s: %+v, want %+v", name, got, tc.want)
		}
	}
}

const (
	cfAna  = alCall                                 // 201, who called
	cfLeo  = alCall2                                // 202, whom she called
	cfOut  = "a1b2c3d4-0000-4000-8000-0000000000d0" // an outside caller
	cfMiaA = cfLeg                                  // the loopback 203 was dialed on
	cfMiaB = "a1b2c3d4-0000-4000-8000-0000000000db"
	cfMia  = "a1b2c3d4-0000-4000-8000-0000000000d3" // her phone
	cfBot  = "a1b2c3d4-0000-4000-8000-0000000000e0" // a loopback to an announcement
	cfVia  = "a1b2c3d4-0000-4000-8000-0000000000e1" // the half of a loopback that ran the dialplan
	cfFwd  = "a1b2c3d4-0000-4000-8000-0000000000f0" // the outside phone 205 is forwarded to
	cfFwdA = "a1b2c3d4-0000-4000-8000-0000000000fa" // and that of 206, behind the loopback they were added on
	cfFwdB = "a1b2c3d4-0000-4000-8000-0000000000fb"
	cfFwdP = "a1b2c3d4-0000-4000-8000-0000000000fc"
	cfFarA = "a1b2c3d4-0000-4000-8000-0000000000ca" // and that of 207, a loopback further
	cfFarB = "a1b2c3d4-0000-4000-8000-0000000000cb"
	cfPlan = " conference:" + cfRoom + "@softphone"
)

// roomOf puts `members` in the call's room, numbered from 1.
func roomOf(members ...string) (*APIHandler, *recordingESL, *fakeDumps) {
	h, esl, dumps := newAllowlistHandlerWithDumps()
	for id, vars := range map[string]map[string]string{
		cfAna: {"Call-Direction": "inbound", "variable_user_name": "201", "Caller-Orig-Caller-ID-Number": "201", "variable_effective_caller_id_number": "201",
			"variable_effective_caller_id_name": "Ana Roy", "variable_accountcode": alDomain, "variable_bridge_uuid": cfLeo},
		cfLeo:  {"variable_presence_id": "202@" + alDomain, "variable_effective_caller_id_number": "202", "variable_effective_caller_id_name": "Leo O'Neil"},
		cfOut:  {"Call-Direction": "inbound", "Caller-Orig-Caller-ID-Number": "+15145550142", "Caller-Orig-Caller-ID-Name": "SMITH J"},
		cfMiaA: {"Caller-Destination-Number": "203", "variable_conference_added_to": cfRoom, "variable_other_loopback_leg_uuid": cfMiaB},
		cfMiaB: {"Call-Direction": "inbound", "variable_other_loopback_leg_uuid": cfMiaA, "variable_bridge_uuid": cfMia},
		cfMia:  {"variable_presence_id": "203@" + alDomain, "variable_effective_caller_id_number": "203", "variable_effective_caller_id_name": "Mia"},
		cfBot:  {"Caller-Destination-Number": "*732", "variable_other_loopback_leg_uuid": cfLeg2},
		cfFwd:  {"variable_sip_to_user": "15145550188", "variable_conference_known_as": "205"},
		cfFwdA: {"Caller-Destination-Number": "206", "variable_other_loopback_leg_uuid": cfFwdB},
		cfFwdB: {"Call-Direction": "inbound", "Caller-Destination-Number": "206", "variable_other_loopback_leg_uuid": cfFwdA, "variable_bridge_uuid": cfFwdP},
		cfFwdP: {"variable_sip_to_user": "15145550189"},
		cfFarA: {"Caller-Destination-Number": "207", "variable_other_loopback_leg_uuid": cfFarB},
		cfFarB: {"Call-Direction": "inbound", "Caller-Destination-Number": "207", "variable_other_loopback_leg_uuid": cfFarA, "variable_bridge_uuid": cfFwdA},
		cfVia:  {"Call-Direction": "inbound", "Caller-Orig-Caller-ID-Number": "+15145550142", "variable_other_loopback_leg_uuid": cfLeg2},
	} {
		dumps.add(id, "domain_name", alDomain)
		for key, value := range vars {
			dumps.set(id, key, value)
		}
	}
	for _, id := range members {
		dumps.set(id, "variable_conference_name", cfRoom)
	}
	inConference(esl, dumps, members...)
	return h, esl, dumps
}

// asked is what was asked of FreeSWITCH, but for what was only read.
func asked(esl *recordingESL) string {
	return strings.ReplaceAll(strings.Join(esl.writes(), "\n"), "api ", "")
}

func TestConferenceIsAttendedTo(t *testing.T) {
	const (
		ana  = "uuid_setvar " + cfAna + " inline_destination" + cfPlan
		leo  = "uuid_setvar " + cfLeo + " inline_destination" + cfPlan
		mia  = "uuid_setvar_multi " + cfMia + " temp_hold_music=silence;conference_participant_of=" + cfRoom
		stop = "conference " + cfRoom + " stop all "
		play = "conference " + cfRoom + " play local_stream://default "
	)
	for name, tc := range map[string]struct {
		members []string
		change  func(*recordingESL, *fakeDumps)
		want    []string
	}{
		"two are left": {[]string{cfAna, cfLeo}, nil, []string{ana, leo,
			stop + "1", "uuid_display " + cfAna + ` Leo\sO\\\'Neil|202`, stop + "2", "uuid_display " + cfLeo + ` Ana\sRoy|201`}},
		"one was added": {[]string{cfLeo, cfMiaA}, nil, []string{leo, mia,
			stop + "1", "uuid_display " + cfLeo + " Mia|203", stop + "2", "uuid_display " + cfMia + ` Leo\sO\\\'Neil|202`}},
		"the other is an outside caller, who is told nothing": {[]string{cfOut, cfMiaA}, nil, []string{
			"uuid_setvar " + cfOut + " inline_destination" + cfPlan, mia, stop + "1", stop + "2", "uuid_display " + cfMia + ` SMITH\sJ|+15145550142`}},
		"their phones are outside, where their extensions are forwarded": {[]string{cfFwd, cfFwdA}, func(_ *recordingESL, dumps *fakeDumps) {
			dumps.set(cfFwd, "variable_presence_id", "205@"+alDomain)
			dumps.set(cfFwd, "variable_inline_destination", "conference:"+cfRoom)
			dumps.set(cfFwdP, "variable_conference_participant_of", cfRoom)
		}, []string{stop + "1", "uuid_display " + cfFwd + " 206|206", stop + "2"}},
		"what was set stays": {[]string{cfAna, cfMiaA}, func(_ *recordingESL, dumps *fakeDumps) {
			dumps.set(cfAna, "variable_inline_destination", "conference:"+cfRoom)
			dumps.set(cfMia, "variable_conference_participant_of", cfRoom)
		}, []string{stop + "1", "uuid_display " + cfAna + " Mia|203", stop + "2", "uuid_display " + cfMia + ` Ana\sRoy|201`}},
		"one of two holds": {[]string{cfAna, cfLeo}, func(_ *recordingESL, dumps *fakeDumps) { dumps.set(cfAna, "Channel-Call-State", "HELD") }, []string{ana, leo,
			stop + "1", "uuid_display " + cfAna + ` Leo\sO\\\'Neil|202`, stop + "2", play + "2", "uuid_display " + cfLeo + ` Ana\sRoy|201`}},
		"one of two holds, on the phone behind a loopback": {[]string{cfLeo, cfMiaA}, func(_ *recordingESL, dumps *fakeDumps) { dumps.set(cfMia, "Channel-Call-State", "HELD") }, []string{leo, mia,
			stop + "1", play + "1", "uuid_display " + cfLeo + " Mia|203", stop + "2", "uuid_display " + cfMia + ` Leo\sO\\\'Neil|202`}},
		"one of three holds": {[]string{cfMiaA, cfLeo, cfAna}, func(_ *recordingESL, dumps *fakeDumps) { dumps.set(cfMia, "Channel-Call-State", "HELD") },
			[]string{mia, leo, ana, stop + "1", "uuid_display " + cfMia + ` Ana\sRoy\s+1|201`, stop + "2", "uuid_display " + cfLeo + ` Ana\sRoy\s+1|201`,
				stop + "3", "uuid_display " + cfAna + ` Leo\sO\\\'Neil\s+1|202`}},
		"one is left, for now": {[]string{cfAna}, nil, nil},
		"one leaves meanwhile": {[]string{cfAna, cfLeo}, func(_ *recordingESL, dumps *fakeDumps) { dumps.remove(cfAna) }, nil},
		"it has ended": {nil, func(esl *recordingESL, _ *fakeDumps) {
			esl.reply = func(string) (string, error) { return "-ERR Conference " + cfRoom + " not found\n", nil }
		}, nil},
		"FreeSWITCH doesn't answer": {[]string{cfAna, cfLeo}, func(esl *recordingESL, _ *fakeDumps) {
			esl.reply = func(string) (string, error) { return "", http.ErrHandlerTimeout }
		}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			h, esl, dumps := roomOf(tc.members...)
			if tc.change != nil {
				tc.change(esl, dumps)
			}
			h.attendConference(cfRoom)
			if got := asked(esl); got != strings.Join(tc.want, "\n") {
				t.Fatalf("commands\n%s\nwant\n%s", got, strings.Join(tc.want, "\n"))
			}
		})
	}
}

// Alone in the room, one is hung up a second later, unless someone has joined them since, if only to leave again.
func TestNobodyStaysInAConferenceAlone(t *testing.T) {
	for name, tc := range map[string]struct {
		joins, leaves bool
		// A room from before fs-api started: it doesn't know who else was to come.
		older bool
		at    time.Duration
		ended bool
	}{
		"alone":                          {at: aloneDelay + 150*time.Millisecond, ended: true},
		"joined":                         {joins: true, at: aloneDelay + 150*time.Millisecond},
		"alone again, for a moment":      {joins: true, leaves: true, at: aloneDelay + 150*time.Millisecond},
		"alone again, for a second more": {joins: true, leaves: true, at: 2 * aloneDelay, ended: true},
		"alone, perhaps":                 {older: true, at: 2 * aloneDelay},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h, esl, dumps := roomOf(cfAna)
			attend := func(members ...string) {
				h.attending.Lock()
				inConference(esl, dumps, members...)
				h.attending.Unlock()
				h.attendConference(cfRoom)
			}
			if !tc.older {
				h.expect(cfRoom, cfAna)
			}
			start := time.Now()
			attend(cfAna)
			time.Sleep(aloneDelay / 2)
			if tc.joins {
				attend(cfAna, cfLeo)
			}
			if tc.leaves {
				attend(cfAna)
			}
			time.Sleep(time.Until(start.Add(tc.at)))
			h.attending.Lock()
			defer h.attending.Unlock()
			if ended := strings.Contains(asked(esl), "uuid_kill "+cfAna); ended != tc.ended {
				t.Fatalf("hung up: %v, want %v", ended, tc.ended)
			}
		})
	}
}

// Someone who was added still rings, as the one they were to join is left alone.
func TestSomeoneAloneIsLeftToWhoeverRings(t *testing.T) {
	for name, comes := range map[string]bool{"and they come": true, "and they don't": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h, esl, dumps := roomOf(cfAna)
			// FreeSWITCH has said that it will ring them, and hasn't begun.
			ringing := dumps.take(cfMiaA)
			ended := func() bool {
				h.attending.Lock()
				defer h.attending.Unlock()
				return strings.Contains(asked(esl), "uuid_kill")
			}
			h.expect(cfRoom, cfAna, cfMiaA)
			h.attendConference(cfRoom)
			dumps.put(cfMiaA, ringing)
			time.Sleep(aloneDelay + 150*time.Millisecond)
			if ended() {
				t.Fatal("hung up while someone rang")
			}
			if comes {
				dumps.set(cfMiaA, "variable_conference_name", cfRoom)
				h.attending.Lock()
				inConference(esl, dumps, cfAna, cfMiaA)
				h.attending.Unlock()
			} else {
				dumps.remove(cfMiaA)
			}
			h.attendConference(cfRoom)
			time.Sleep(aloneDelay + 150*time.Millisecond)
			if ended() == comes {
				t.Fatalf("hung up: %v", ended())
			}
		})
	}
}

func TestNobodyIsRungForARoomThatEveryoneHasLeft(t *testing.T) {
	h, esl, dumps := roomOf([]string{}...)
	h.expect(cfRoom, cfAna, cfLeo, cfMiaA)
	dumps.set(cfAna, "variable_conference_name", cfRoom)
	reply := esl.reply
	esl.reply = func(string) (string, error) { return "", errors.New("i/o timeout") }
	h.attendConference(cfRoom)
	if got := asked(esl); strings.Contains(got, "uuid_kill") {
		t.Fatalf("though it couldn't be read who is there: %s", got)
	}
	esl.reply = reply
	dumper := h.channelDumps
	h.channelDumps = &fakeDumper{err: errors.New("i/o timeout")}
	if got := h.awaited(cfRoom); len(got) != 1 || len(h.expected[cfRoom]) != 3 {
		t.Fatalf("though it couldn't be read who has ended: %d awaited of %v", len(got), h.expected[cfRoom])
	}
	h.channelDumps = dumper
	h.attendConference(cfRoom)
	if got := asked(esl); !strings.HasSuffix(got, "uuid_kill "+cfMiaA+" ORIGINATOR_CANCEL") || strings.Count(got, "uuid_kill") != 1 {
		t.Fatalf("commands %s", got)
	}
	dumps.remove(cfMiaA)
	dumps.remove(cfLeo)
	h.attendConference(cfRoom)
	if len(h.expected) != 0 {
		t.Fatalf("still expected: %v", h.expected)
	}
}

// Whoever a member talks to first may take their place, and isn't hung up before they have.
func TestWhoeverAMemberCallsIsKeptForThem(t *testing.T) {
	h, esl, dumps := roomOf(cfAna, cfOut)
	kept := func(phone string) bool {
		before := len(esl.writes())
		h.attendCall(phone, cfLeg)
		return strings.Contains(strings.Join(esl.writes()[before:], "\n"), "uuid_setvar_multi "+cfLeg+" park_after_bridge=true;park_timeout=2:NORMAL_CLEARING")
	}
	if kept("201@" + alDomain) {
		t.Error("before the room was known")
	}
	h.attendConference(cfRoom)
	for phone, want := range map[string]bool{"201@" + alDomain: true, "202@" + alDomain: false, "201@" + alOther: false, "@" + alDomain: false} {
		if got := kept(phone); got != want {
			t.Errorf("%s: %v", phone, got)
		}
	}
	inConference(esl, dumps, cfAna)
	h.attendConference(cfRoom)
	if !kept("201@" + alDomain) {
		t.Error("not once they were alone in it")
	}
	inConference(esl, dumps, []string{}...)
	h.attendConference(cfRoom)
	if kept("201@" + alDomain) {
		t.Error("after it had ended")
	}
}

func TestAPhonesOwnCallIsToldOf(t *testing.T) {
	told := make(chan string, 1)
	es := newHandlerSubscriber(t, EventSubscriberConfig{PhoneBridged: func(phone, partner string) { told <- phone + " " + partner }})
	bridge := map[string]string{"Event-Name": "CHANNEL_BRIDGE", "Unique-ID": cfAna, "variable_user_name": "201", "variable_domain_name": alDomain, "Bridge-B-Unique-ID": cfLeo}
	es.handleEvent(eslEvent(bridge))
	select {
	case got := <-told:
		if want := "201@" + alDomain + " " + cfLeo; got != want {
			t.Errorf("%q", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("not told")
	}
	delete(bridge, "variable_user_name")
	es.handleEvent(eslEvent(bridge))
	select {
	case got := <-told:
		t.Errorf("of a caller from outside: %q", got)
	case <-time.After(100 * time.Millisecond):
	}
}

// FreeSWITCH announces who joins a moment before it lists them: on a busy machine the room looked as if nobody had.
func TestWhoeverJoinsIsWaitedFor(t *testing.T) {
	h, esl, dumps := roomOf(cfAna)
	listed := 0
	reply := esl.reply
	esl.reply = func(cmd string) (string, error) {
		if cmd == "api conference "+cfRoom+" json_list" {
			if listed++; listed > 2 {
				return dumps.listed(cfRoom, cfAna, cfLeo), nil
			}
		}
		return reply(cmd)
	}
	h.conferenceChanged(cfRoom, cfLeo)
	if got := asked(esl); !strings.Contains(got, "uuid_display "+cfLeo) {
		t.Fatalf("commands %s", got)
	}
}

func TestEveryConferenceIsAttendedTo(t *testing.T) {
	h, esl, _ := roomOf(cfAna, cfLeo)
	room := esl.reply
	rooms := `[{"conference_name":"3500-acme.example.com"},{"conference_name":"` + cfRoom + `"}]`
	esl.reply = func(cmd string) (string, error) {
		if cmd == "api conference json_list" {
			return rooms, nil
		}
		return room(cmd)
	}
	h.attendConferences()
	if got := asked(esl); !strings.Contains(got, "uuid_display "+cfLeo) || strings.Contains(got, "3500") {
		t.Fatalf("commands %s", got)
	}
	rooms = "+OK No active conferences.\n"
	before := len(esl.writes())
	h.attendConferences()
	if got := esl.writes()[before:]; len(got) != 0 {
		t.Fatalf("without any: %q", got)
	}
}

// Its end wasn't heard: whoever still rings for it stops all the same.
func TestAConferenceThatIsGoneIsAttendedToOnceMore(t *testing.T) {
	h, esl, dumps := roomOf([]string{}...)
	h.expect(cfRoom, cfMiaA)
	h.attendConferences()
	if got := asked(esl); !strings.Contains(got, "uuid_kill "+cfMiaA+" ORIGINATOR_CANCEL") {
		t.Fatalf("commands %s", got)
	}
	dumps.remove(cfMiaA)
	h.attendConferences()
	if len(h.expected) != 0 {
		t.Fatalf("still expected: %v", h.expected)
	}
}

func TestTransferFromAConference(t *testing.T) {
	const reset = " hangup_after_conference=false;park_after_bridge=false;park_timeout=;hangup_after_bridge=true;inline_destination="
	for name, tc := range map[string]struct {
		call    string
		members []string
		status  int
		want    []string
	}{
		"the other member goes, and the call ends": {cfAna, []string{cfLeo, cfAna}, http.StatusOK, []string{
			"uuid_setvar_multi " + cfLeo + reset, "uuid_transfer " + cfLeo + " 204 XML " + alDomain, "uuid_kill " + cfAna + " NORMAL_CLEARING"}},
		"a participant goes from their phone": {cfAna, []string{cfAna, cfMiaA}, http.StatusOK, []string{
			"uuid_setvar_multi " + cfMia + reset, "uuid_transfer " + cfMia + " 204 XML " + alDomain, "uuid_kill " + cfAna + " NORMAL_CLEARING"}},
		"a participant has the other go, not their loopback": {cfMia, []string{cfOut, cfMiaA}, http.StatusOK, []string{
			"uuid_setvar_multi " + cfOut + reset, "uuid_transfer " + cfOut + " 204 XML " + alDomain, "uuid_kill " + cfMia + " NORMAL_CLEARING"}},
		"nobody goes of three":                           {cfAna, []string{cfAna, cfLeo, cfMiaA}, http.StatusConflict, nil},
		"a participant among three gives up their place": {cfMia, []string{cfAna, cfLeo, cfMiaA}, http.StatusOK, []string{"uuid_transfer " + cfMia + " -bleg 204"}},
		"a caller who came in through a loopback goes": {cfAna, []string{cfAna, cfVia}, http.StatusOK, []string{
			"uuid_setvar_multi " + cfVia + reset, "uuid_transfer " + cfVia + " 204 XML " + alDomain, "uuid_kill " + cfAna + " NORMAL_CLEARING"}},
		"an announcement can't":  {cfAna, []string{cfAna, cfBot}, http.StatusConflict, nil},
		"the conference is over": {cfAna, []string{cfLeo, cfMiaA}, http.StatusOK, []string{"uuid_transfer " + cfAna + " -bleg 204"}},
	} {
		t.Run(name, func(t *testing.T) {
			h, esl, dumps := roomOf(tc.members...)
			dumps.set(cfMia, "variable_conference_participant_of", cfRoom)
			dumps.set(cfMia, "variable_bridge_uuid", cfMiaB)
			rec := serve(h, "POST", "/v1/calls/"+tc.call+"/transfer", alDomain, map[string]any{"destination": "204", "leg": "other"})
			if got := asked(esl); rec.Code != tc.status || got != strings.Join(tc.want, "\n") {
				t.Fatalf("status %d, commands\n%s\nwant %d\n%s", rec.Code, got, tc.status, strings.Join(tc.want, "\n"))
			}
		})
	}
}

// Refused by FreeSWITCH, the transfer leaves the two on the line.
func TestTransferFromAConferenceRefused(t *testing.T) {
	h, esl, _ := roomOf(cfAna, cfLeo)
	room := esl.reply
	esl.reply = func(cmd string) (string, error) {
		if strings.HasPrefix(cmd, "api uuid_transfer ") {
			return "-ERR No such channel!\n", nil
		}
		return room(cmd)
	}
	rec := serve(h, "POST", "/v1/calls/"+cfAna+"/transfer", alDomain, map[string]any{"destination": "204", "leg": "other"})
	if got := asked(esl); rec.Code != http.StatusBadGateway || strings.Contains(got, "uuid_kill") {
		t.Fatalf("status %d, commands %s", rec.Code, got)
	}
}

// A leg keeps the name of a room it has left: whoever is added next joins a room of its own.
func TestConferenceIsNewOnceTheOldOneIsLeft(t *testing.T) {
	h, esl, dumps := roomOf(cfAna, cfMiaA)
	dumps.set(cfLeo, "variable_conference_name", cfRoom)
	const leosRoom = "sp-" + cfLeo
	withRoom(t, leosRoom)
	room := esl.reply
	esl.reply = func(cmd string) (string, error) {
		if cmd == "api conference "+leosRoom+" json_list" {
			return dumps.listed(leosRoom, cfLeo), nil
		}
		return room(cmd)
	}
	if rec := serve(h, "POST", "/v1/calls/"+cfLeo+"/conference", alDomain, map[string]any{"destination": "204"}); rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if got := asked(esl); !strings.Contains(got, "uuid_transfer "+cfLeo+" conference:"+leosRoom+"@") || !strings.Contains(got, "&conference("+leosRoom+"@") {
		t.Fatalf("commands %s", got)
	}
}

// Nor is a room named after a call: the next one of a call that has left its first must not be that one, where the others are.
func TestEveryConferenceIsARoomOfItsOwn(t *testing.T) {
	first, second := newConferenceRoom(), newConferenceRoom()
	if first == second || !conferenceRoomPattern.MatchString(first) {
		t.Fatalf("%s, %s", first, second)
	}
}

// They are for conferences alone: whoever placed a call through fs-api is sent the events they always were.
func TestHoldEventsAreNotForwarded(t *testing.T) {
	worker := newCaptureServer(t)
	es := newHandlerSubscriber(t, EventSubscriberConfig{BroadcastURL: worker.URL})
	es.RegisterCall(&CallRegistration{CallUUID: fxCallA, UserUUID: fxUser1, DomainUUID: fxDomainA})
	es.handleEvent(originatedCallEvent("CHANNEL_HOLD"))
	es.handleEvent(originatedCallEvent("CHANNEL_UNHOLD"))
	worker.none(t, 100*time.Millisecond)
}

func TestConferenceEvents(t *testing.T) {
	for name, tc := range map[string]struct {
		event string
		told  bool
	}{
		"someone joins":                    {"CUSTOM\nEvent-Subclass: conference%3A%3Amaintenance\nAction: add-member\nConference-Name: " + cfRoom, true},
		"someone leaves":                   {"CUSTOM\nEvent-Subclass: conference%3A%3Amaintenance\nAction: del-member\nConference-Name: " + cfRoom, true},
		"someone speaks":                   {"CUSTOM\nEvent-Subclass: conference%3A%3Amaintenance\nAction: start-talking\nConference-Name: " + cfRoom, false},
		"a room fs-api didn't start":       {"CUSTOM\nEvent-Subclass: conference%3A%3Amaintenance\nAction: add-member\nConference-Name: 3500-acme.example.com", false},
		"a participant's phone is another": {"CHANNEL_BRIDGE\nvariable_conference_added_to: " + cfRoom, true},
		"a member holds":                   {"CHANNEL_HOLD\nvariable_conference_name: " + cfRoom, true},
		"a participant's phone is back":    {"CHANNEL_UNHOLD\nvariable_conference_participant_of: " + cfRoom, true},
		"someone added doesn't come":       {"CHANNEL_DESTROY\nvariable_conference_added_to: " + cfRoom, true},
		"a member's leg ends":              {"CHANNEL_DESTROY\nvariable_conference_added_to: " + cfRoom + "\nvariable_conference_name: " + cfRoom, false},
		"a call in no room":                {"CHANNEL_HOLD\nvariable_bridge_uuid: " + cfLeo, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			body := "Event-Name: " + tc.event + "\nUnique-ID: " + cfAna + "\n\n"
			frame := fmt.Sprintf("Content-Length: %d\nContent-Type: text/event-plain\n\n%s", len(body), body)
			var once sync.Once
			fs := newFakeFreeSWITCH(t, "ClueCon-test", func(_ int, _ string, conn net.Conn) bool {
				io.WriteString(conn, apiResponseFrame("UP\n"))
				once.Do(func() { io.WriteString(conn, frame) })
				return false
			})
			host, port := fs.hostPort()
			told := make(chan string, 1)
			es := NewEventSubscriber(EventSubscriberConfig{ESLHost: host, ESLPort: port, ESLPassword: "ClueCon-test", ConferenceChanged: func(room, joins string) { told <- strings.TrimSpace(room + " " + joins) }})
			es.eventProbe = probeTiming{interval: 20 * time.Millisecond, timeout: 3 * time.Second}
			defer startSubscriber(t, es)()
			wait := 5 * time.Second
			if !tc.told {
				wait = displayDelay + 300*time.Millisecond
			}
			select {
			case room := <-told:
				want := cfRoom
				if strings.Contains(tc.event, "add-member") {
					want += " " + cfAna
				}
				if !tc.told || room != want {
					t.Fatalf("told of %s", room)
				}
			case <-time.After(wait):
				if tc.told {
					t.Fatal("not told")
				}
			}
		})
	}
}
