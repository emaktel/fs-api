"""Checks the call events' webhook deliveries and replay for the harness's accounts (dev only):

  - every event recorded for a subscribed account reached the receiver, each request signed per Standard Webhooks
    with the webhook's secret (webhook-id, webhook-timestamp, webhook-signature v1);
  - the body is the event (id, type, resource, sequence, data);
  - per call, deliveries carry increasing sequences and arrive in that order;
  - GET /api/v2/events lists the same events, newest first, and ?after=<the first one> replays the rest oldest first.

    python deliveries.py [since epoch]
"""
import base64
import hashlib
import hmac
import json
import sys
from pathlib import Path

import topology as T
from remote import sql, ssh
from webhooks import API, http

STATE = Path(__file__).with_name(".state.json")


def verify(headers, body, secret):
    key = base64.b64decode(secret.split("_", 1)[1])
    signed = f"{headers['webhook-id']}.{headers['webhook-timestamp']}.{body}".encode()
    want = base64.b64encode(hmac.new(key, signed, hashlib.sha256).digest()).decode()
    return any(p == "v1," + want for p in headers.get("webhook-signature", "").split())


def main(since):
    state = json.loads(STATE.read_text())
    hooks = {h["account"]: h for h in state["webhooks"]}
    lines = [json.loads(x) for x in ssh(T.FS_HOST, "cat ~/lct/receiver.jsonl 2>/dev/null").splitlines() if x.strip()]
    got = [x for x in lines if x["at"] >= since and x["path"].startswith("/hook/lct-")]
    results, findings = {}, []
    for acct, h in hooks.items():
        name = "lct-a" if acct == T.A["uuid"] else "lct-b"
        mine = [x for x in got if x["path"] == f"/hook/{name}"]
        evs = json.loads(sql(f"""SELECT coalesce(json_agg(json_build_object('id', e.id, 'type', e.type, 'resource_id', e.resource_id,
            'sequence', e.sequence, 'created_at', extract(epoch FROM e.created_at)) ORDER BY e.sequence), '[]')
            FROM events_private.api_events e WHERE e.account_id = '{acct}' AND e.created_at >= to_timestamp({since})"""))
        dl = json.loads(sql(f"""SELECT coalesce(json_agg(json_build_object('event_id', d.event_id, 'status', d.status)), '[]')
            FROM events_private.api_webhook_deliveries d WHERE d.account_id = '{acct}' AND d.created_at >= to_timestamp({since})"""))
        bad_sig = [x for x in mine if not verify(x["headers"], x["body"], h["secret"])]
        bodies = []
        for x in mine:
            try:
                bodies.append((x, json.loads(x["body"])))
            except ValueError:
                findings.append(f"{name}: a delivery's body isn't JSON")
        delivered_ids = {b.get("id") for _, b in bodies}
        missing = [e for e in evs if e["id"] not in delivered_ids]
        dup = len(bodies) - len(delivered_ids)
        # Order per call: sequence increases with arrival.
        disorder = 0
        per = {}
        for x, b in sorted(bodies, key=lambda t: t[0]["at"]):
            rid = (b.get("resource") or {}).get("id") if isinstance(b.get("resource"), dict) else b.get("resource_id")
            seq = b.get("sequence")
            if rid in per and seq is not None and per[rid] is not None and seq <= per[rid]:
                disorder += 1
            per[rid] = seq
        shape = [b for _, b in bodies if not {"id", "type", "sequence", "data"} <= set(b)]
        latency = sorted(x["at"] - next(e["created_at"] for e in evs if e["id"] == b.get("id")) for x, b in bodies
                         if any(e["id"] == b.get("id") for e in evs))
        # Replay.
        s, page = http("GET", f"{API}/api/v2/events?limit=100", headers={"Authorization": f"Bearer {h['key']}"})
        listed = [e["id"] for e in (page or {}).get("data", [])] if s == 200 else []
        recorded = [e["id"] for e in evs]
        replay = []
        if evs:
            s2, p2 = http("GET", f"{API}/api/v2/events?after={evs[0]['id']}&limit=100", headers={"Authorization": f"Bearer {h['key']}"})
            replay = [e["id"] for e in (p2 or {}).get("data", [])] if s2 == 200 else [f"HTTP {s2}"]
        r = {"recorded": len(evs), "deliveries_rows": len(dl), "delivery_status": sorted({d["status"] for d in dl}),
             "received": len(mine), "bad_signatures": len(bad_sig), "missing": len(missing), "duplicates": dup,
             "out_of_order": disorder, "bad_shape": len(shape),
             "latency_p50": latency[len(latency) // 2] if latency else None, "latency_max": latency[-1] if latency else None,
             "list_status": s, "listed_newest_first": listed[:len(recorded)] == list(reversed(recorded))[:len(listed)] if listed else False,
             "replay_after_first": replay == recorded[1:], "replay_count": len(replay)}
        results[name] = r
        for k, ok in (("missing", r["missing"] == 0), ("bad_signatures", r["bad_signatures"] == 0), ("duplicates", r["duplicates"] == 0),
                      ("out_of_order", r["out_of_order"] == 0), ("bad_shape", r["bad_shape"] == 0), ("list", s == 200),
                      ("replay_after_first", r["replay_after_first"])):
            if not ok and evs:
                findings.append(f"{name}: {k}: {r[k] if k in r else s}")
        if mine:
            results[name]["sample"] = {"headers": {k: v for k, v in mine[0]["headers"].items() if k.startswith("webhook-") and k != "webhook-signature"},
                                       "body": json.loads(mine[0]["body"])}
    print(json.dumps(results, indent=1, default=str))
    for f in findings:
        print("FAIL", f)
    return findings


if __name__ == "__main__":
    main(float(sys.argv[1]) if len(sys.argv) > 1 else 0)
