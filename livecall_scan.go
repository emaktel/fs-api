package main

import "bytes"

// scannedFields are the headers the emitter reads from an event; the
// fields test fails when the filter or the snapshot reads one more.
var scannedFields = map[string]struct{}{}

func init() {
	for _, name := range []string{
		"Event-Name", "Event-Subclass", "Core-UUID", "FreeSWITCH-Hostname", "Event-Sequence", "Event-Date-Timestamp",
		"Unique-ID", "Other-Leg-Unique-ID", "Other-Type", "Bridge-A-Unique-ID", "Bridge-B-Unique-ID", "Call-Direction",
		"Answer-State", "Channel-Call-State", "Channel-Name", "Application", "Application-Data", "Hangup-Cause",
		"Caller-Context", "Caller-Caller-ID-Number", "Caller-Caller-ID-Name", "Caller-Destination-Number",
		"Caller-Callee-ID-Number", "Caller-Callee-ID-Name", "Caller-Channel-Created-Time", "Caller-Channel-Answered-Time",
		"variable_emak_call_id", "variable_call_direction", "variable_domain_name", "variable_presence_id",
		"variable_dialed_user", "variable_dialed_domain", "variable_transfer_source", "variable_cc_queue",
		"variable_cc_side", "variable_other_loopback_leg_uuid", bridgeVariable, "variable_current_application",
		"variable_current_application_data", "variable_transfer_disposition", "variable_hangup_cause",
		"variable_originator", "variable_caller_destination", "variable_ring_group_uuid", watermarkHeader,
	} {
		scannedFields[name] = struct{}{}
	}
}

// scanFields reads only scannedFields from a text/event-plain body. An
// event the broadcasts don't take needs nothing more, and the full parse
// of a body (about 150 headers, every channel variable) costs ten times
// as much (§9, the box's budget).
func scanFields(body []byte) fieldGetter {
	found := make(map[string]string, 32)
	for len(body) > 0 {
		line := body
		if i := bytes.IndexByte(body, '\n'); i >= 0 {
			line, body = body[:i], body[i+1:]
		} else {
			body = nil
		}
		colon := bytes.IndexByte(line, ':')
		if colon <= 0 || colon+1 >= len(line) || line[colon+1] != ' ' {
			continue
		}
		if _, ok := scannedFields[string(line[:colon])]; ok {
			found[string(line[:colon])] = string(line[colon+2:])
		}
	}
	return func(name string) string { return eslDecode(found[name]) }
}
