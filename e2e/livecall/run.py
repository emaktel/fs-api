"""Call-flow permutations against item 5's live call state on f1-dev / fusionpbx-dev (fusion-svelte
docs/live-call-state.md). Each case drives the harness's own SIP endpoints, then checks what the database made of it:

  timeline  the view's statuses in order, as the observer saw each commit (ringing, answered, held, ended)
  events    events_private.api_events for the view: one per transition, none for an internal call, no duplicates
  pushes    what pggo reads for each commit (live_call_relay.live_call_pushes): the view's participants, never empty,
            ending with the ended push to everyone rung (live_call_ended)
  people    participants = every phone of the account that rang (from the endpoints' own INVITEs) and the caller's
            phone; answered_by the first person who answered
  handoff   the record arrives with the view's id, within the window, and the view's live rows go
  record    the record's legs include the live legs, its participants are the live ones, its outcome as expected

    python run.py                 # every case
    python run.py c01 c17         # some
    python run.py --list
Writes runs/<time>/report.json and prints a matrix.
"""
import json
import sys
import time
from pathlib import Path

import harness as H
import topology as T
from remote import fs_cli, sql, ssh

A, B = T.A["uuid"], T.B["uuid"]
RECORD_WINDOW_SEC = 10.0  # design §3: typically 2 to 5 s after the hang-up; flagged above this
CASES = []


def case(cid, title, internal=False):
    def deco(fn):
        CASES.append((cid, title, fn, internal))
        return fn
    return deco


class Expect:
    """What one view should show. statuses/events None = not asserted; events [] = none at all.
    absent: the picked call is noise (design §12: a call another call's bridge joined): no view, no record.
    record_extra: endpoints the record lists beyond the live participants (its CDRs name them).
    record_may: endpoints the record may also list: the extension dialed when its phone never rang (§12's kept differences).
    unsent: the number dialed by a call that reached no account (PD-328): fs-api never sends it.
    ring_group: a ring group's extension the call rang (build plan §16): live, now.destination names it while its members
      ring, and the view's facts carry it in ring_group_ids.
    live_to: an inbound call's live to and phone_number_id are the record's (the number dialed, caller_destination)."""

    def __init__(self, account=A, role="receiving", statuses=None, events=None, answered_by="any", outcome=None,
                 pick=None, caller=None, rung=None, note="", absent=False, record_extra=(), unsent=None, record_may=(),
                 ring_group=None, live_to=False):
        self.account, self.role, self.statuses, self.events = account, role, statuses, events
        self.answered_by, self.outcome, self.pick, self.caller, self.rung, self.note = answered_by, outcome, pick, caller, rung, note
        self.absent, self.record_extra, self.unsent = absent, set(record_extra), unsent
        self.record_may = set(record_may)
        self.ring_group, self.live_to = ring_group, live_to


# ── the cases ─────────────────────────────────────────────────────────────────────────────────────────────────────

def ring(lab, *names):
    for n in names:
        lab.mode(n, "ring")


def ans(lab, name, delay=2.0):
    lab.mode(name, "answer", delay)


def carrier(lab, did):
    return lab.call("carrier", did)


@case("c01", "extension direct, answered (inbound)")
def c01(lab):
    ans(lab, "a101")
    c = carrier(lab, "15550100901")
    lab.state(c, "CONFIRMED", 20)
    time.sleep(3)
    lab.op("hangup", call=c)
    return [Expect(statuses=["ringing", "answered", "ended"], events=["call.ringing", "call.answered"], answered_by="101",
                   outcome="answered", live_to=True)]


@case("c02", "extension direct, answered (internal: no events)", internal=True)
def c02(lab):
    ans(lab, "a102")
    c = lab.call("a101", "102")
    lab.state(c, "CONFIRMED", 20)
    time.sleep(3)
    lab.op("hangup", call=c)
    return [Expect(statuses=["ringing", "answered", "ended"], events=[], answered_by="102", outcome="answered", caller="a101")]


@case("c03", "extension direct, no answer -> voicemail")
def c03(lab):
    ring(lab, "a103")
    c = carrier(lab, "15550100909")
    lab.state(c, "CONFIRMED", 45)
    time.sleep(4)
    lab.op("hangup", call=c)
    return [Expect(statuses=["ringing", "answered", "ended"], events=["call.ringing", "call.answered"], answered_by=None,
                   outcome="voicemail")]


@case("c04", "extension direct, busy")
def c04(lab):
    lab.mode("a105", "busy")
    c = carrier(lab, "15550100912")
    lab.incoming("a105", 20)
    m = lab.agent.wait(lambda m: m.get("ev") == "state" and m["call"] == c and m["state"] in ("DISCONNECTED", "CONFIRMED"), 30, lab.case_mark)
    if m and m["state"] == "CONFIRMED":
        time.sleep(4)
        lab.op("hangup", call=c)
    return [Expect(statuses=None, events=None, answered_by=None, outcome=None, note="busy: observed, see timeline")]


@case("c05", "extension direct, caller hangs up while ringing")
def c05(lab):
    ring(lab, "a101")
    c = carrier(lab, "15550100901")
    lab.incoming("a101", 20)
    time.sleep(3)
    lab.op("hangup", call=c)
    return [Expect(statuses=["ringing", "ended"], events=["call.ringing"], answered_by=None, outcome=None)]


@case("c06", "ring group simultaneous, a member answers")
def c06(lab):
    ring(lab, "a102")
    ans(lab, "a103")
    c = carrier(lab, "15550100903")
    lab.state(c, "CONFIRMED", 25)
    time.sleep(3)
    lab.op("hangup", call=c)
    return [Expect(statuses=["ringing", "answered", "ended"], events=["call.ringing", "call.answered"], answered_by="103",
                   outcome="answered", ring_group="200", live_to=True)]


@case("c07", "ring group sequential, second member answers")
def c07(lab):
    ring(lab, "a102")
    ans(lab, "a103")
    c = carrier(lab, "15550100904")
    lab.state(c, "CONFIRMED", 30)
    time.sleep(2)
    lab.op("hangup", call=c)
    return [Expect(statuses=["ringing", "answered", "ended"], events=["call.ringing", "call.answered"], answered_by="103",
                   outcome="answered")]


@case("c08", "ring group, nobody answers -> voicemail")
def c08(lab):
    ring(lab, "a102", "a103")
    c = carrier(lab, "15550100903")
    lab.state(c, "CONFIRMED", 50)
    time.sleep(4)
    lab.op("hangup", call=c)
    return [Expect(statuses=["ringing", "answered", "ended"], events=["call.ringing", "call.answered"], answered_by=None,
                   outcome="voicemail")]


@case("c09", "ring group with follow-me on a member (106 -> 107)")
def c09(lab):
    ring(lab, "a104", "a106")
    ans(lab, "a107", 3)
    c = carrier(lab, "15550100908")
    lab.state(c, "CONFIRMED", 30)
    time.sleep(2)
    lab.op("hangup", call=c)
    return [Expect(statuses=["ringing", "answered", "ended"], events=["call.ringing", "call.answered"], answered_by="107",
                   outcome="answered")]


@case("c10", "extension with follow-me, direct (internal)", internal=True)
def c10(lab):
    ring(lab, "a106")
    ans(lab, "a107", 3)
    c = lab.call("a101", "106")
    lab.state(c, "CONFIRMED", 30)
    time.sleep(2)
    lab.op("hangup", call=c)
    return [Expect(statuses=["ringing", "answered", "ended"], events=[], answered_by="107", outcome="answered", caller="a101",
                   record_extra={"a106"}, note="the record also lists the forwarding extension, from its CDRs")]


@case("c11", "IVR menu -> queue -> agent answers")
def c11(lab):
    ans(lab, "a104")
    c = carrier(lab, "15550100902")
    lab.state(c, "CONFIRMED", 15)
    time.sleep(2)
    lab.op("dtmf", call=c, digits="1")
    i = lab.incoming("a104", 20)
    lab.state(i, "CONFIRMED", 15)
    time.sleep(3)
    lab.op("hangup", call=c)
    return [Expect(statuses=["ringing", "answered", "ended"], events=["call.ringing", "call.answered"], answered_by="104",
                   outcome="answered")]


@case("c12", "queue: first agent doesn't answer, the next does")
def c12(lab):
    ring(lab, "a104")
    ans(lab, "a105")
    c = carrier(lab, "15550100902")
    lab.state(c, "CONFIRMED", 15)
    time.sleep(2)
    lab.op("dtmf", call=c, digits="1")
    i = lab.incoming("a105", 40)
    lab.state(i, "CONFIRMED", 15)
    time.sleep(2)
    lab.op("hangup", call=c)
    return [Expect(statuses=["ringing", "answered", "ended"], events=["call.ringing", "call.answered"], answered_by="105",
                   outcome="answered")]


def nested(lab, disrupt=None):
    ring(lab, "a104", "a103")
    c = carrier(lab, "15550100902")
    lab.state(c, "CONFIRMED", 15)
    time.sleep(2)
    lab.op("dtmf", call=c, digits="2")
    lab.incoming("a104", 20)
    if disrupt:
        time.sleep(3)
        disrupt()
    lab.incoming("a103", 40)
    # 103 rings 10 s, then its voicemail answers; leave a few seconds of message.
    time.sleep(16)
    lab.op("hangup", call=c)
    return c


@case("c13", "nested: IVR -> queue timeout -> ring group -> voicemail")
def c13(lab):
    nested(lab)
    return [Expect(statuses=["ringing", "answered", "ended"], events=["call.ringing", "call.answered"], answered_by=None,
                   outcome="voicemail")]


@case("c14", "time condition, matching branch (-> 102)")
def c14(lab):
    ans(lab, "a102")
    c = carrier(lab, "15550100905")
    lab.state(c, "CONFIRMED", 20)
    time.sleep(2)
    lab.op("hangup", call=c)
    return [Expect(statuses=["ringing", "answered", "ended"], events=["call.ringing", "call.answered"], answered_by="102",
                   outcome="answered")]


@case("c15", "time condition, other branch (-> 103)")
def c15(lab):
    ans(lab, "a103")
    c = carrier(lab, "15550100906")
    lab.state(c, "CONFIRMED", 20)
    time.sleep(2)
    lab.op("hangup", call=c)
    return [Expect(statuses=["ringing", "answered", "ended"], events=["call.ringing", "call.answered"], answered_by="103",
                   outcome="answered")]


def toggle_call_flow(lab):
    t = lab.call("a101", T.CALL_FLOW["code"])
    lab.state(t, "CONFIRMED", 15)
    time.sleep(3)
    lab.op("hangup", call=t)
    time.sleep(2)


@case("c16", "call flow (day/night) both ways, toggled by its feature code")
def c16(lab):
    ans(lab, "a102")
    ans(lab, "a103")
    c = carrier(lab, "15550100907")
    i = lab.incoming("a102", 20)
    lab.state(i, "CONFIRMED", 10)
    time.sleep(2)
    lab.op("hangup", call=c)
    time.sleep(2)
    toggle_call_flow(lab)
    mark = lab.agent.mark()
    c2 = carrier(lab, "15550100907")
    m = lab.agent.wait(lambda m: m.get("ev") == "incoming" and m["name"] in ("a102", "a103"), 20, mark)
    lab.extra["c16_second_rang"] = m and m["name"]
    lab.state(c2, "CONFIRMED", 15)
    time.sleep(2)
    lab.op("hangup", call=c2)
    time.sleep(2)
    toggle_call_flow(lab)
    return [Expect(statuses=["ringing", "answered", "ended"], events=["call.ringing", "call.answered"], answered_by="102", outcome="answered",
                   pick=lambda roots: roots[0] if roots else None, rung={"a102"}),
            Expect(statuses=["ringing", "answered", "ended"], events=["call.ringing", "call.answered"], answered_by="103", outcome="answered",
                   pick=lambda roots: inbound_roots(roots)[1] if len(inbound_roots(roots)) > 1 else None, rung={"a103"})]


def hold_case(lab, holder):
    ans(lab, "a101")
    c = carrier(lab, "15550100901")
    lab.state(c, "CONFIRMED", 20)
    i = lab.incoming("a101")
    time.sleep(2)
    target = i if holder == "callee" else c
    lab.op("hold", call=target)
    time.sleep(3)
    lab.op("unhold", call=target)
    time.sleep(3)
    lab.op("hangup", call=c)


@case("c17", "hold and resume by the answering phone")
def c17(lab):
    hold_case(lab, "callee")
    return [Expect(statuses=["ringing", "answered", "held", "answered", "ended"],
                   events=["call.ringing", "call.answered", "call.held", "call.resumed"], answered_by="101", outcome="answered")]


@case("c18", "hold and resume by the outside caller")
def c18(lab):
    hold_case(lab, "caller")
    return [Expect(statuses=["ringing", "answered", "held", "answered", "ended"],
                   events=["call.ringing", "call.answered", "call.held", "call.resumed"], answered_by="101", outcome="answered")]


@case("c19", "hold and resume from each side of an internal call", internal=True)
def c19(lab):
    ans(lab, "a102")
    c = lab.call("a101", "102")
    lab.state(c, "CONFIRMED", 20)
    i = lab.incoming("a102")
    time.sleep(2)
    for target in (c, i):
        lab.op("hold", call=target)
        time.sleep(3)
        lab.op("unhold", call=target)
        time.sleep(3)
    lab.op("hangup", call=c)
    return [Expect(statuses=["ringing", "answered", "held", "answered", "held", "answered", "ended"], events=[], answered_by="102",
                   outcome="answered", caller="a101")]


@case("c20", "blind transfer by the answering phone (101 -> 102)")
def c20(lab):
    ans(lab, "a101")
    ans(lab, "a102")
    c = carrier(lab, "15550100901")
    lab.state(c, "CONFIRMED", 20)
    i = lab.incoming("a101")
    time.sleep(2)
    lab.op("xfer", call=i, to="102")
    j = lab.incoming("a102", 20)
    lab.state(j, "CONFIRMED", 15)
    time.sleep(3)
    lab.op("hangup", call=c)
    return [Expect(statuses=["ringing", "answered", "ringing", "answered", "ended"],
                   events=["call.ringing", "call.answered", "call.transferred", "call.ringing", "call.answered"], answered_by="101",
                   outcome="answered")]


def attended(lab, complete, target="102"):
    ans(lab, "a101")
    ans(lab, "a102")
    ans(lab, "carrier", 2)
    c = carrier(lab, "15550100901")
    lab.state(c, "CONFIRMED", 20)
    i = lab.incoming("a101")
    time.sleep(2)
    lab.op("hold", call=i)
    time.sleep(2)
    k = lab.call("a101", target)
    lab.state(k, "CONFIRMED", 15)
    time.sleep(2)
    if complete:
        lab.op("xfer_replaces", call=i, dest=k)
        time.sleep(4)
        lab.op("hangup", call=i)
        lab.op("hangup", call=k)
        time.sleep(3)
    else:
        lab.op("hangup", call=k)
        time.sleep(2)
        lab.op("unhold", call=i)
        time.sleep(3)
    lab.op("hangup", call=c)


@case("c21", "attended transfer: consult 102, then complete")
def c21(lab):
    attended(lab, True)
    return [Expect(statuses=["ringing", "answered", "held", "answered", "ended"],
                   events=["call.ringing", "call.answered", "call.held", "call.unheld", "call.transferred"], answered_by="101",
                   outcome="answered", pick=lambda roots: first_inbound(roots), rung={"a101", "a102"},
                   note="the outside call continues with 102 after the transfer: it keeps caller, transferring phone and target"),
            Expect(pick=lambda roots: first_internal(roots), absent=True,
                   note="the consultation call is joined into the original call: noise, no view, no record")]


@case("c40", "attended transfer: consult an outside number (emulated carrier), then complete")
def c40(lab):
    attended(lab, True, T.OUT_PREFIX + "0888")
    return [Expect(statuses=["ringing", "answered", "held", "answered", "ended"],
                   events=["call.ringing", "call.answered", "call.held", "call.unheld", "call.transferred"], answered_by="101",
                   outcome="answered", pick=lambda roots: first_inbound(roots), rung={"a101"},
                   note="PD-329: the outside caller's call goes on, handed to the outside party; it keeps its own legs"),
            Expect(statuses=["ringing", "answered", "ended"], events=["call.ringing", "call.answered"], answered_by="any",
                   outcome="answered", caller="a101", rung=set(), pick=lambda roots: first_outbound(roots),
                   note="PD-329: the consultation had an outside party: it keeps its own view, record and call.ended, never noise")]


@case("c22", "attended transfer: consult 102, then cancel and resume")
def c22(lab):
    attended(lab, False)
    return [Expect(statuses=["ringing", "answered", "held", "answered", "ended"],
                   events=["call.ringing", "call.answered", "call.held", "call.resumed"], answered_by="101", outcome="answered",
                   pick=lambda roots: first_inbound(roots), rung={"a101"}),
            Expect(statuses=["ringing", "answered", "ended"], events=[], answered_by="102", outcome="answered", caller="a101",
                   pick=lambda roots: first_internal(roots), rung={"a102"})]


@case("c23", "blind transfer to a ring group (101 -> 200)")
def c23(lab):
    ans(lab, "a101")
    ring(lab, "a102")
    ans(lab, "a103", 3)
    c = carrier(lab, "15550100901")
    lab.state(c, "CONFIRMED", 20)
    i = lab.incoming("a101")
    time.sleep(2)
    lab.op("xfer", call=i, to="200")
    j = lab.incoming("a103", 20)
    lab.state(j, "CONFIRMED", 15)
    time.sleep(3)
    lab.op("hangup", call=c)
    return [Expect(statuses=["ringing", "answered", "ringing", "answered", "ended"],
                   events=["call.ringing", "call.answered", "call.transferred", "call.ringing", "call.answered"], answered_by="101",
                   outcome="answered")]


@case("c24", "blind transfer to an outside number (emulated carrier)")
def c24(lab):
    ans(lab, "a101")
    ans(lab, "carrier", 2)
    c = carrier(lab, "15550100901")
    lab.state(c, "CONFIRMED", 20)
    i = lab.incoming("a101")
    time.sleep(2)
    lab.op("xfer", call=i, to=T.OUT_PREFIX + "0777")
    j = lab.incoming("carrier", 20)
    lab.state(j, "CONFIRMED", 15)
    time.sleep(3)
    lab.op("hangup", call=c)
    return [Expect(statuses=["ringing", "answered", "ringing", "answered", "ended"],
                   events=["call.ringing", "call.answered", "call.transferred", "call.ringing", "call.answered"], answered_by="101",
                   outcome="answered")]


@case("c25", "call between two accounts (*612, emulating *611): placing and receiving views")
def c25(lab):
    ans(lab, "b201")
    c = lab.call("a101", T.CROSS_ACCOUNT_CODE)
    lab.state(c, "CONFIRMED", 20)
    time.sleep(3)
    lab.op("hangup", call=c)
    return [Expect(account=A, role="placing", statuses=["ringing", "answered", "ended"], events=["call.ringing", "call.answered"],
                   answered_by=None, outcome="answered", caller="a101", rung=set()),
            Expect(account=B, role="receiving", statuses=["ringing", "answered", "ended"], events=["call.ringing", "call.answered"],
                   answered_by="201", outcome="answered", rung={"b201"})]


@case("c26", "outbound to an outside number (emulated carrier)")
def c26(lab):
    ans(lab, "carrier", 2)
    c = lab.call("a101", T.OUT_PREFIX + "0555")
    lab.state(c, "CONFIRMED", 20)
    time.sleep(3)
    lab.op("hangup", call=c)
    return [Expect(statuses=["ringing", "answered", "ended"], events=["call.ringing", "call.answered"], answered_by="any",
                   outcome="answered", caller="a101", rung=set())]


def fs_api_originate(body):
    """POST /v1/calls/originate on f1-dev's fs-api with its own bearer token (read on the box, never printed)."""
    payload = json.dumps(body).replace("'", "'\\''")
    cmd = ("T=$(sudo systemctl show fs-api -p Environment | grep -o 'FSAPI_AUTH_TOKENS=[^ ]*' | cut -d= -f2 | cut -d, -f1); "
           f"curl -s -X POST http://127.0.0.1:37274/v1/calls/originate -H \"Authorization: Bearer $T\" "
           f"-H 'Content-Type: application/json' -H 'X-Allowed-Contexts: {T.A['name']}' -d '{payload}'")
    return ssh(T.FS_HOST, cmd)


@case("c27", "click to call through fs-api (aleg phone, bleg outside number in the XML dialplan)")
def c27(lab):
    ans(lab, "a101", 1)
    ans(lab, "carrier", 2)
    lab.extra["c27_originate"] = fs_api_originate({"aleg": f"user/101@{T.A['name']}", "bleg": T.OUT_PREFIX + "0556", "dialplan": "XML",
                                                   "context": T.A["name"], "caller_id_name": "LCT", "caller_id_number": "15550100000",
                                                   "timeout_sec": 30})[:200]
    j = lab.incoming("carrier", 30)
    lab.state(j, "CONFIRMED", 15)
    time.sleep(3)
    lab.op("hangup", call=j)
    return [Expect(statuses=["ringing", "answered", "ended"], events=["call.ringing", "call.answered"], answered_by="any",
                   outcome="answered", caller="a101", rung={"a101"})]


def fs_api_bridge(uuid_a, uuid_b):
    """POST /v1/calls/bridge on f1-dev's fs-api: uuid_bridge of two of the harness's own channels."""
    payload = json.dumps({"uuid_a": uuid_a, "uuid_b": uuid_b})
    cmd = ("T=$(sudo systemctl show fs-api -p Environment | grep -o 'FSAPI_AUTH_TOKENS=[^ ]*' | cut -d= -f2 | cut -d, -f1); "
           f"curl -s -X POST http://127.0.0.1:37274/v1/calls/bridge -H \"Authorization: Bearer $T\" "
           f"-H 'Content-Type: application/json' -H 'X-Allowed-Contexts: {T.A['name']}' -d '{payload}'")
    return ssh(T.FS_HOST, cmd)


@case("c41", "server-side attended transfer through fs-api: originate a consultation 101 -> 102, then bridge the caller to 102")
def c41(lab):
    ans(lab, "a101", 1)
    ans(lab, "a102", 1)
    c = carrier(lab, "15550100901")
    lab.state(c, "CONFIRMED", 20)
    lab.incoming("a101")
    time.sleep(2)
    started = time.time()
    lab.extra["c41_originate"] = fs_api_originate({"aleg": f"user/101@{T.A['name']}", "bleg": "102", "dialplan": "XML",
                                                   "context": T.A["name"], "caller_id_name": "LCT", "caller_id_number": "101",
                                                   "timeout_sec": 30})[:200]
    lab.incoming("a102", 30)
    time.sleep(3)
    caller = sql(f"SELECT g.leg_id FROM calls_private.live_call_legs g WHERE g.leg_id = g.root AND g.info ->> 'first_context' = 'public' "
                 f"AND g.info ->> 'domain_name' = '{T.A['name']}' ORDER BY g.created_at DESC LIMIT 1")
    target = sql(f"SELECT g.leg_id FROM calls_private.live_call_legs g WHERE g.info ->> 'dialed_user' = '102' "
                 f"AND g.info ->> 'domain_name' = '{T.A['name']}' AND g.created_at >= to_timestamp({started - 2}) "
                 f"ORDER BY g.created_at DESC LIMIT 1")
    lab.extra["c41_legs"] = {"caller": caller, "target": target}
    lab.extra["c41_bridge"] = fs_api_bridge(caller, target)[:200] if caller and target else "no legs found"
    time.sleep(4)
    lab.op("hangup", call=c)
    return [Expect(statuses=None, events=None, answered_by="any", outcome="answered", pick=lambda roots: first_inbound(roots), rung=None,
                   note="the outside call goes on with 102 after the bridge")]


@case("c28", "click to call with &bridge (ESL originate, as FusionPBX's click-to-call)")
def c28(lab):
    ans(lab, "a101", 1)
    ans(lab, "carrier", 2)
    lab.extra["c28_originate"] = fs_cli(
        f"bgapi originate {{origination_caller_id_name=LCT,origination_caller_id_number=101,domain_name={T.A['name']},"
        f"domain_uuid={A},call_direction=outbound,ignore_early_media=true}}user/101@{T.A['name']} "
        f"&bridge({{origination_caller_id_number=15550100000}}sofia/gateway/{T.GATEWAY}/{T.OUT_PREFIX}0557)")[:120]
    j = lab.incoming("carrier", 30)
    lab.state(j, "CONFIRMED", 15)
    time.sleep(3)
    lab.op("hangup", call=j)
    return [Expect(statuses=["ringing", "answered", "ended"], events=["call.ringing", "call.answered"], answered_by="any",
                   outcome="answered", caller="a101", rung={"a101"})]


@case("c29", "park (blind transfer to *5901) and pickup by another phone")
def c29(lab):
    ans(lab, "a101")
    c = carrier(lab, "15550100901")
    lab.state(c, "CONFIRMED", 20)
    i = lab.incoming("a101")
    time.sleep(2)
    lab.op("xfer", call=i, to="*5901")
    time.sleep(4)
    p = lab.call("a102", "*5901")
    lab.state(p, "CONFIRMED", 15)
    time.sleep(3)
    lab.op("hangup", call=c)
    return [Expect(statuses=["ringing", "answered", "ended"], events=["call.ringing", "call.answered", "call.transferred"], answered_by="101",
                   outcome="answered", pick=lambda roots: first_inbound(roots), rung={"a101"},
                   note="101 parks it with a blind transfer (REFER, so call.transferred); 102's pickup is its own root "
                        "(a feature code), bridged to the parked caller")]


@case("c30", "intercept a ringing extension (**102 from 101)")
def c30(lab):
    ring(lab, "a102")
    c = carrier(lab, "15550100905")
    lab.incoming("a102", 20)
    time.sleep(2)
    p = lab.call("a101", "**102")
    lab.state(p, "CONFIRMED", 15)
    time.sleep(3)
    lab.op("hangup", call=c)
    return [Expect(statuses=["ringing", "answered", "ended"], events=["call.ringing", "call.answered"],
                   outcome="answered", pick=lambda roots: first_inbound(roots), rung={"a102", "a101"}, answered_by="101",
                   note="101 answers it through intercept: the picker is a participant")]


@case("c31", "group pickup (*8 from 103 while 102 rings)")
def c31(lab):
    ring(lab, "a102")
    c = carrier(lab, "15550100905")
    lab.incoming("a102", 20)
    time.sleep(2)
    p = lab.call("a103", "*8")
    lab.state(p, "CONFIRMED", 15)
    time.sleep(3)
    lab.op("hangup", call=c)
    return [Expect(statuses=["ringing", "answered", "ended"], events=["call.ringing", "call.answered"],
                   outcome="answered", pick=lambda roots: first_inbound(roots), rung={"a102", "a103"}, answered_by="103",
                   note="103 answers it through group pickup: the picker is a participant")]


@case("c32", "eavesdrop (*33101 from 103) on an answered call")
def c32(lab):
    ans(lab, "a101")
    c = carrier(lab, "15550100901")
    lab.state(c, "CONFIRMED", 20)
    time.sleep(2)
    e = lab.call("a103", "*33101")
    lab.state(e, "CONFIRMED", 15)
    time.sleep(2)
    lab.op("dtmf", call=e, digits=T.EAVESDROP_PIN + "#")
    time.sleep(4)
    lab.op("hangup", call=e)
    time.sleep(2)
    lab.op("hangup", call=c)
    return [Expect(statuses=["ringing", "answered", "ended"], events=["call.ringing", "call.answered"], answered_by="101",
                   outcome="answered", pick=lambda roots: first_inbound(roots), rung={"a101"})]


@case("c33", "conference: an outside caller and two phones, one leaves")
def c33(lab):
    c = carrier(lab, "15550100911")
    lab.state(c, "CONFIRMED", 15)
    time.sleep(1)
    p1 = lab.call("a101", T.CONFERENCE)
    lab.state(p1, "CONFIRMED", 15)
    p2 = lab.call("a102", T.CONFERENCE)
    lab.state(p2, "CONFIRMED", 15)
    time.sleep(3)
    lab.op("hangup", call=p2)
    time.sleep(3)
    lab.op("hangup", call=p1)
    lab.op("hangup", call=c)
    return [Expect(statuses=None, events=None, answered_by="any", outcome=None, pick=lambda roots: first_inbound(roots), rung=set(),
                   note="the outside caller's view of the conference")]


@case("c34", "call recording on (107 records all)")
def c34(lab):
    ans(lab, "a107")
    c = carrier(lab, "15550100910")
    lab.state(c, "CONFIRMED", 20)
    time.sleep(5)
    lab.op("hangup", call=c)
    return [Expect(statuses=["ringing", "answered", "ended"], events=["call.ringing", "call.answered"], answered_by="107",
                   outcome="answered")]


@case("c35", "nested case with fs-api restarted mid-flow")
def c35(lab):
    nested(lab, disrupt=lambda: ssh(T.FS_HOST, "sudo systemctl restart fs-api"))
    return [Expect(statuses=["ringing", "answered", "ended"], events=["call.ringing", "call.answered"], answered_by=None,
                   outcome="voicemail", note="fs-api restarted while the queue offered 104")]


@case("c36", "ring group sequential with FreeSWITCH restarted mid-flow")
def c36(lab):
    ring(lab, "a102", "a103")
    c = carrier(lab, "15550100904")
    lab.incoming("a102", 20)
    time.sleep(3)
    lab.extra["c36_restart"] = ssh(T.FS_HOST, "sudo systemctl restart freeswitch; sleep 20; sudo fs_cli -x status | head -2", timeout=180)
    # FreeSWITCH's restart drops every call and every registration: the endpoints re-register on their timer, so wait for them.
    time.sleep(5)
    return [Expect(statuses=["ringing", "ended"], events=["call.ringing"], answered_by=None, outcome=None,
                   note="FreeSWITCH restarted while 102 rang: its legs end for good with the new Core-UUID")]


UNASSIGNED_DID = "15550100999"  # in the harness's 555-010x range, matched by no destination: the public not-found route


@case("c37", "caller hangs up at once (inbound, before the first routing step)")
def c37(lab):
    ring(lab, "a101")
    c = carrier(lab, "15550100901")
    lab.op("hangup", call=c)  # pjsua sends the CANCEL with FreeSWITCH's first provisional answer
    return [Expect(statuses=["ringing", "ended"], events=["call.ringing"], answered_by=None, outcome=None, rung=None, record_may={"a101"},
                   note="PD-328: every call that reaches an account is one of its calls, however short")]


@case("c38", "internal call cancelled at once (no events)", internal=True)
def c38(lab):
    ring(lab, "a102")
    c = lab.call("a101", "102")
    time.sleep(0.4)  # past the phone's digest challenge: hung up before it, the INVITE never makes a channel
    lab.op("hangup", call=c)
    return [Expect(statuses=["ringing", "ended"], events=[], answered_by=None, outcome=None, caller="a101",
                   note="PD-328: an internal call is in live state and raises no event; the phone's digest challenge leaves no pre-routing window, so it is usually released by its bridge (the hang-up path is TestGateSendsACancelledInternalCall)")]


@case("c39", "call to a number no destination matches (never sent)")
def c39(lab):
    c = carrier(lab, UNASSIGNED_DID)
    lab.agent.wait(lambda m: m.get("ev") == "state" and m["call"] == c and m["state"] == "DISCONNECTED", 20, lab.case_mark)
    return [Expect(unsent=UNASSIGNED_DID, note="PD-328: a call that reached no account is nobody's call")]


def check_unsent(lab, cid, exp, started, findings):
    """The call reached no account: FreeSWITCH wrote its CDR, and the live tables never heard of it."""
    res = {"checks": {}}

    def chk(name, ok, detail=""):
        res["checks"][name] = {"ok": bool(ok), "detail": detail}
        if not ok:
            findings.append(f"{cid}: {name}: {detail}")

    root = ""
    end_t = time.time() + 30
    while time.time() < end_t and not root:
        root = sql(f"SELECT xml_cdr_uuid FROM v_xml_cdr WHERE destination_number = '{exp.unsent}' "
                   f"AND start_stamp >= to_timestamp({started - 5}) ORDER BY start_stamp DESC LIMIT 1")
        if not root:
            time.sleep(2)
    res["root"] = root
    chk("FreeSWITCH took the call (its CDR)", bool(root), "no CDR for the call")
    if not root:
        return res
    left = sql(f"SELECT (SELECT count(*) FROM calls_private.live_call_legs WHERE leg_id = '{root}' OR root = '{root}') + "
               f"(SELECT count(*) FROM calls_private.live_call_roots WHERE root = '{root}') + "
               f"(SELECT count(*) FROM calls_private.live_call_shadow WHERE root = '{root}')")
    chk("never sent", left == "0", f"{left} live rows for the call")
    chk("no events", H.db_events([root]) == [], "events for the call")
    return res


def views_of(state, account=None, role=None):
    return [v for v in state["views"] if (account is None or v["account_id"] == account) and (role is None or v["role"] == role)]


def inbound_roots(roots):
    return [r for r in roots if r["first"]["direction"] == "inbound"]


def first_inbound(roots):
    rs = inbound_roots(roots)
    return rs[0] if rs else None


def first_outbound(roots):
    rs = [r for r in roots if r["first"]["direction"] == "outbound"]
    return rs[0] if rs else None


def first_internal(roots):
    rs = [r for r in roots if r["first"]["direction"] == "internal"]
    return rs[0] if rs else None


# ── checking ─────────────────────────────────────────────────────────────────────────────────────────────────────

def roots_seen(lab, mark):
    """The roots the observer reported since mark, in order of their first notify, with every snapshot."""
    roots = {}
    for m in lab.observer.since(mark):
        if m.get("ev") != "notify":
            continue
        s = m["state"]
        r = roots.setdefault(s["root"], {"root": s["root"], "snaps": [], "first": None})
        r["snaps"].append(s)
        if r["first"] is None and s["views"]:
            r["first"] = s["views"][0]
    return [r for r in roots.values() if r["first"] is not None]


def view_timeline(root, call_id):
    out, last = [], None
    for s in root["snaps"]:
        v = next((v for v in s["views"] if v["call_id"] == call_id), None)
        if v is None:
            continue
        if v["status"] != last:
            out.append(v["status"])
            last = v["status"]
    return out


def check_view(lab, cid, exp, root, started, findings):
    res = {"root": root["root"], "checks": {}}

    def chk(name, ok, detail=""):
        res["checks"][name] = {"ok": bool(ok), "detail": detail}
        if not ok:
            findings.append(f"{cid} {exp.role}@{'A' if exp.account == A else 'B'}: {name}: {detail}")

    if exp.absent:
        time.sleep(15)  # the record would be due within the window
        # Read the database: a noise call's views go with no push for the observer to see.
        state = sql(f"select (select count(*) from calls_private.live_calls where root = '{root['root']}') || '|' || "
                    f"coalesce((select string_agg(how, ',') from calls_private.live_call_shadow where root = '{root['root']}'), '')")
        views, kept = state.split("|")
        chk("no live view (noise)", views == "0", f"{views} live views")
        chk("kept as noise", kept == "noise", f"live_call_shadow: {kept or 'nothing'}")
        chk("no record (noise)", not H.db_record(root["root"]), "a call_records row exists for the noise call")
        return res

    views = [v for s in root["snaps"] for v in s["views"] if v["account_id"] == exp.account and v["role"] == exp.role]
    if not views:
        chk("view exists", False, f"no {exp.role} view for the account")
        return res
    call_id = views[0]["call_id"]
    res["call_id"] = call_id
    rec = None
    end_t = time.time() + 40
    while time.time() < end_t:
        rec = H.db_record(call_id)
        if rec:
            break
        time.sleep(2)
    time.sleep(2)  # the hand-off's NOTIFY and the observer's read of it
    root = dict(root, snaps=lab_root_snaps(lab, root["root"]))
    views = [v for s in root["snaps"] for v in s["views"] if v["call_id"] == call_id]
    last = views[-1]
    tl = view_timeline(root, call_id)
    res["timeline"] = tl
    if exp.statuses is not None:
        # The observer sees commits: a call whose whole life came in one batch (PD-328's short calls) commits once,
        # so its statuses are read from the timeline the database kept (live_call_shadow).
        kept = sql(f"SELECT coalesce((SELECT json_agg(t ->> 'status') FROM calls_private.live_call_shadow s, "
                   f"jsonb_array_elements(s.timeline) t WHERE s.call_id = '{call_id}'), '[]')")
        kept = json.loads(kept) if kept else []
        res["kept_timeline"] = kept
        chk("timeline", exp.statuses in (tl, kept), f"saw {tl}, kept {kept}, want {exp.statuses}")
    else:
        chk("timeline ends ended", tl[-1:] == ["ended"], f"saw {tl}")
    res["direction"] = last["direction"]
    # People: who rang (from the endpoints' own INVITEs), plus the caller's phone.
    acct_prefix = "a" if exp.account == A else "b"
    rung_names = exp.rung if exp.rung is not None else {n for n in lab.rung_names() if n.startswith(acct_prefix)}
    want = {lab.users[n] for n in rung_names}
    if exp.caller and exp.caller.startswith(acct_prefix):
        want.add(lab.users[exp.caller])
    got = set(last["participants"])
    res["participants"] = sorted(lab.user_name.get(u, u) for u in got)
    chk("participants = everyone rung", got == want,
        f"live {sorted(lab.user_name.get(u, u) for u in got)}, rung {sorted(lab.user_name.get(u, u) for u in want)}")
    ab = last.get("answered_by")
    res["answered_by"] = ab and ab.get("extension_number")
    if exp.answered_by != "any":
        chk("answered_by", (ab and ab.get("extension_number")) == exp.answered_by, f"saw {ab and ab.get('extension_number')}, want {exp.answered_by}")
    # Pushes: every commit's push for this view carries its participants; the ended push reaches everyone.
    # A view with no participant yet (the caller in a menu, a queue or a conference) has an empty push, which pggo
    # never sends (design §12): never account-wide.
    pushes, bad = [], []
    for s in root["snaps"]:
        v = next((v for v in s["views"] if v["call_id"] == call_id), None)
        for p in s["pushes"]:
            if p["call_id"] == call_id and v is not None:
                pushes.append(p)
                if set(p["user_ids"]) != set(v["participants"]):
                    bad.append(p)
    res["pushes"] = len(pushes)
    res["unaddressed_pushes"] = sum(1 for p in pushes if not p["user_ids"])
    # A call that ended before it rang anyone (PD-328's short calls) has nobody to push to.
    chk("each push addressed to the view's participants", (pushes or not got) and not bad,
        f"{len(pushes)} pushes, {len(bad)} not to the participants")
    ended = [e for s in root["snaps"] for e in s["ended"] if e["call_id"] == call_id]
    if not got:
        chk("no push to anyone", not any(e["user_ids"] for e in ended), f"ended pushes {ended}")
    elif ended:
        chk("ended push to everyone", ended[-1]["status"] == "ended" and set(ended[-1]["user_ids"]) == got,
            f"ended push to {sorted(lab.user_name.get(u, u) for u in ended[-1]['user_ids'])}")
    else:
        chk("ended push to everyone", False, "no live_call_ended row seen (record not written while observed?)")
    # Events.
    evs = H.db_events([call_id])
    types = [e["type"] for e in evs]
    res["events"] = types
    occ = [e["occurrence"] for e in evs]
    chk("no duplicate events", len(occ) == len(set(occ)) and not any(a == b and a != "call.updated" for a, b in zip(types, types[1:])), f"{types}")
    if exp.events is not None:
        live_types = [t for t in types if t not in ("call.updated", "call.ended")]
        if exp.events == []:
            chk("no events (internal)", types == [], f"{types}")
        else:
            chk("events", live_types == exp.events, f"saw {types}, want {exp.events} (+ call.updated, call.ended)")
            chk("call.ended once", types.count("call.ended") == 1, f"{types.count('call.ended')} call.ended")
    # Record and hand-off.
    if not rec:
        chk("record arrives", False, "no call_records row for the view's id within 40 s")
        return res
    lag = (rec["reconciled_at"] - rec["end_stamp"]) if rec.get("end_stamp") else None
    res["record"] = {"status": rec["status"], "lag_sec": round(lag, 1) if lag is not None else None, "legs": rec["leg_count"],
                     "participants": rec["participants"]}
    chk("record same id, same account", rec["call_uuid"] == call_id and rec["domain_uuid"] == exp.account, f"{rec['domain_uuid']}")
    if exp.ring_group:
        rg = T.uid(f"rg:{exp.ring_group}")
        dests = [v["now"]["destination"] for v in views if isinstance(v.get("now"), dict) and isinstance(v["now"].get("destination"), dict)]
        chk("live: now.destination is the ring group while it rings",
            any(d.get("type") == "ring_group" and d.get("id") == rg for d in dests), f"destinations seen {dests}, want ring_group {rg}")
        chk("live: ring_group_ids names it", rg in (last.get("facts") or {}).get("ring_group_ids", []),
            f"facts {(last.get('facts') or {}).get('ring_group_ids')}")
    if exp.live_to:
        shaped = json.loads(sql(f"SELECT s.call::text FROM calls_private.call_record_shape('{exp.account}', ARRAY['{call_id}'::uuid], NULL, true) s") or "null")
        # Every snapshot, routed or not: before routing destination_number is still the number dialed, after it only
        # caller_destination is.
        live_tos = [(v.get("to") or {}).get("phone_number") for v in views]
        rec_to = ((shaped or {}).get("to") or {}).get("phone_number")
        chk("live to is the record's (the number dialed), throughout", rec_to is not None and set(live_tos) == {rec_to},
            f"live {live_tos}, record {rec_to}")
        live_pn = [v.get("phone_number_id") for v in views]
        chk("live phone_number_id is the record's, throughout", (shaped or {}).get("phone_number_id") is not None
            and set(live_pn) == {(shaped or {}).get("phone_number_id")}, f"live {live_pn}, record {(shaped or {}).get('phone_number_id')}")
    chk("record within window", lag is not None and lag <= RECORD_WINDOW_SEC, f"{lag and round(lag, 1)} s after the hang-up")
    if exp.outcome:
        chk("outcome", rec["status"] == exp.outcome, f"record {rec['status']}, want {exp.outcome}")
    rec_users = set(rec["participant_users"])
    rec_want = got | {lab.users[n] for n in exp.record_extra}
    rec_may = {lab.users[n] for n in exp.record_may}
    chk("record participants = live", rec_want <= rec_users <= rec_want | rec_may,
        f"record {sorted(lab.user_name.get(u, u) for u in rec_users)}, want {sorted(lab.user_name.get(u, u) for u in rec_want)}")
    if exp.role == "placing":
        # A caller-side record has no legs, by design (§12, PD-84): its legs are compared with nothing.
        chk("caller-side record has no legs", not rec["leg_uuids"] and rec["leg_count"] == 0, f"{rec['leg_count']} legs")
        return res
    live_legs = {g["leg"] for s in root["snaps"] for g in s["legs"] if not (g["chan"] or "").startswith("loopback/") and not g["relay"]}
    with_cdr = H.db_legs_with_cdr(live_legs)
    res["record"]["live_legs"] = len(live_legs)
    res["record"]["live_legs_with_cdr"] = len(with_cdr)
    chk("record legs include the live legs that have a CDR", with_cdr <= set(rec["leg_uuids"] or []),
        f"{len(with_cdr - set(rec['leg_uuids'] or []))} of {len(with_cdr)} missing from the record")
    gone = any(not any(v["call_id"] == call_id for v in s["views"]) and any(e["call_id"] == call_id for e in s["ended"])
               for s in root["snaps"])
    chk("live view removed at hand-off", gone, "the observer never saw the view replaced by its ended push")
    return res


def lab_root_snaps(lab, root):
    return [m["state"] for m in lab.observer.since(0) if m.get("ev") == "notify" and m["state"]["root"] == root]


def run_case(lab, cid, title, fn, internal):
    print(f"\n=== {cid} {title}")
    lab.agent.send(op="hangup_all")
    for n in list(lab.users) + ["carrier"]:
        lab.mode(n, "answer" if n == "carrier" else "ring")
    time.sleep(1.5)
    lab.case_mark = lab.agent.mark()
    om = lab.observer.mark()
    started = time.time()
    findings = []
    result = {"id": cid, "title": title, "views": [], "findings": findings}
    try:
        expects = fn(lab)
    except AssertionError as e:
        findings.append(f"{cid}: driving the call failed: {e}")
        expects = []
    lab.agent.send(op="hangup_all")
    time.sleep(6)
    roots = roots_seen(lab, om)
    result["roots"] = [{"root": r["root"], "direction": r["first"]["direction"], "from": r["first"]["from"], "to": r["first"]["to"]} for r in roots]
    for exp in expects:
        if exp.unsent:
            v = check_unsent(lab, cid, exp, started, findings)
            v["note"] = exp.note
            result["views"].append(v)
            continue
        root = exp.pick(roots) if exp.pick else (roots[0] if roots else None)
        if root is None:
            if not exp.absent:  # a noise call may never have had a view
                findings.append(f"{cid}: no live call seen for {exp.role}@{'A' if exp.account == A else 'B'}")
            continue
        v = check_view(lab, cid, exp, root, started, findings)
        v["note"] = exp.note
        result["views"].append(v)
    for f in findings:
        print("  FAIL", f)
    if not findings:
        print("  PASS")
    return result


def main():
    args = sys.argv[1:]
    if args == ["--list"]:
        for cid, title, *_ in CASES:
            print(cid, title)
        return
    pick = [c for c in CASES if not args or c[0] in args]
    out = Path(__file__).with_name("runs") / time.strftime("%Y%m%dT%H%M%S")
    out.mkdir(parents=True, exist_ok=True)
    lab = H.Lab()
    lab.extra = {}
    t0 = time.time()
    results = []
    try:
        for cid, title, fn, internal in pick:
            results.append(run_case(lab, cid, title, fn, internal))
            if cid == "c36":
                lab = H.Lab.reconnect(lab)
            (out / "report.json").write_text(json.dumps({"results": results, "extra": lab.extra}, indent=1, default=str))
    finally:
        lab.agent.send(op="quit")
        lab.agent.close()
        lab.observer.close()
    (out / "observer.jsonl").write_text("\n".join(json.dumps(m) for m in lab.observer.lines))
    (out / "agent.jsonl").write_text("\n".join(json.dumps(m) for m in lab.agent.lines))
    report = {"results": results, "extra": lab.extra, "window": [t0, time.time()],
              "quarantined": H.db_quarantine_since(t0), "event_losses": H.db_losses([A, B])}
    (out / "report.json").write_text(json.dumps(report, indent=1, default=str))
    print("\n" + "\n".join(f"{r['id']}  {'PASS' if not r['findings'] else 'FAIL'}  {r['title']}" for r in results))
    print(f"quarantined {report['quarantined']}, event losses {report['event_losses']}; report: {out / 'report.json'}")


if __name__ == "__main__":
    main()
