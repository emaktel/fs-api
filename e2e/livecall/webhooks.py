"""Dev-only webhooks on the harness's accounts for the call.* types, which the catalogue doesn't publish yet.

    python webhooks.py up <https receiver url>   # an API key and a webhook per account, then its types set to call.*
    python webhooks.py down                       # deletes the webhooks, revokes the keys, clears their events and deliveries

A webhook can't name call.* through /api/v2/webhooks until item 6 adds them to the catalogue, so the harness creates
it through the API with a published type (its secret sealed by the app, as for any webhook), then sets its
event_types to the call types in fusionpbx-dev directly: delivery fans out by event_types alone
(events_private.api_events_publish). Nothing in the catalogue, the docs or prod changes. The keys and secrets stay in
.state.json, which git ignores.
"""
import json
import sys
import urllib.request
import uuid
from pathlib import Path

import topology as T
from remote import sql

HERE = Path(__file__).parent
STATE = HERE / ".state.json"
DEV_VARS = Path("D:/repos/fusion-svelte/.dev.vars")
API = "https://alpha.emaktech.com"
CALL_TYPES = ["call.ringing", "call.answered", "call.held", "call.resumed", "call.updated", "call.transferred", "call.ended"]


def dev_vars():
    out = {}
    for line in DEV_VARS.read_text(encoding="utf-8").splitlines():
        if "=" in line and line[:1].isalpha():
            k, v = line.split("=", 1)
            out[k.strip()] = v.strip().strip('"')
    if "dev-" not in out.get("POSTGREST_RW_DB_URL", ""):
        raise SystemExit("not the dev database")
    return out


def http(method, url, body=None, headers=None):
    req = urllib.request.Request(url, method=method, data=None if body is None else json.dumps(body).encode(),
                                 headers={"Content-Type": "application/json", "User-Agent": "lct-harness/1", **(headers or {})})
    try:
        with urllib.request.urlopen(req, timeout=30) as r:
            text = r.read().decode()
            return r.status, json.loads(text) if text else None
    except urllib.error.HTTPError as e:
        text = e.read().decode()
        return e.code, json.loads(text) if text.startswith("{") else text


def up(receiver):
    v = dev_vars()
    pg = {"Authorization": f"Bearer {v['POSTGREST_KEY']}"}
    state = json.loads(STATE.read_text())
    hooks = []
    for d in T.DOMAINS:
        key_id, secret = str(uuid.uuid4()), "sk_" + str(uuid.uuid4())
        creator = T.uid(f"user:{d['name']}:{'101' if d is T.A else '201'}")
        s, r = http("POST", f"{v['POSTGREST_RW_DB_URL']}/rpc/insert_api_key", {
            "p_id": key_id, "p_tenant_id": d["uuid"], "p_name": "live call e2e (temporary)", "p_secret_key": secret,
            "p_created_by": creator, "p_permissions": "all", "p_hmac_secret": v["HMAC_SECRET"], "p_hidden_key": False,
            "p_expires_at": "2026-12-06T00:00:00Z"}, pg)
        if s >= 300:
            raise SystemExit(f"key for {d['name']}: HTTP {s}")
        s, r = http("POST", f"{API}/api/v2/webhooks", {"url": f"{receiver}/hook/{d['name'][:5]}", "name": "Live call e2e (temporary)",
                    "event_types": ["voicemail.created"], "scopes": ["voicemail:read"]}, {"Authorization": f"Bearer {secret}"})
        if s != 201:
            raise SystemExit(f"webhook for {d['name']}: HTTP {s} {r}")
        hooks.append({"account": d["uuid"], "key_id": key_id, "key": secret, "webhook": r["data"]["id"], "secret": r["data"]["secret"]})
    types = "ARRAY[" + ",".join(f"'{t}'" for t in CALL_TYPES) + "]::text[]"
    ids = ",".join(f"'{h['webhook']}'" for h in hooks)
    sql(f"UPDATE events_private.api_webhooks SET event_types = {types} WHERE id IN ({ids}) AND account_id IN ({','.join(repr(d['uuid']) for d in T.DOMAINS)});")
    state["webhooks"] = hooks
    STATE.write_text(json.dumps(state))
    print("webhooks:", ", ".join(h["webhook"] for h in hooks))


def down():
    v = dev_vars()
    state = json.loads(STATE.read_text()) if STATE.exists() else {}
    for h in state.get("webhooks", []):
        s, _ = http("DELETE", f"{API}/api/v2/webhooks/{h['webhook']}", headers={"Authorization": f"Bearer {h['key']}"})
        print(f"webhook {h['webhook']} deleted: {s}")
        s, _ = http("PATCH", f"{v['POSTGREST_RW_DB_URL']}/api_keys?id=eq.{h['key_id']}", {"revoked": True},
                    {"Authorization": f"Bearer {v['POSTGREST_KEY']}", "Prefer": "return=minimal"})
        print(f"key {h['key_id']} revoked: {s}")
    ids = ",".join(f"'{d['uuid']}'" for d in T.DOMAINS)
    print(sql(f"""BEGIN;
DELETE FROM events_private.api_webhook_deliveries WHERE account_id IN ({ids});
DELETE FROM events_private.api_events WHERE account_id IN ({ids});
DELETE FROM events_private.api_webhooks WHERE account_id IN ({ids});
COMMIT;
SELECT (SELECT count(*) FROM events_private.api_webhooks WHERE account_id IN ({ids})) || ' webhooks, ' ||
       (SELECT count(*) FROM events_private.api_events WHERE account_id IN ({ids})) || ' events left';"""))
    state.pop("webhooks", None)
    if STATE.exists():
        STATE.write_text(json.dumps(state))


if __name__ == "__main__":
    if sys.argv[1:2] == ["up"]:
        up(sys.argv[2].rstrip("/"))
    elif sys.argv[1:2] == ["down"]:
        down()
    else:
        print(__doc__)
        sys.exit(2)
