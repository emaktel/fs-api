"""Watches the live tables for the harness's accounts on db3: every NOTIFY live_call of one of their roots is answered
with the root's views (calls_private.live_calls) and the pushes pggo-notify-listen reads for it
(live_call_relay.live_call_pushes), one JSON line each, as soon as the commit lands.

Runs on db3 (python3 observer.py <account uuid>...), as the database owner through the local socket. Read only.
"""
import json
import select
import sys
import time

import psycopg2

ACCOUNTS = sys.argv[1:]
READ = """
SELECT json_build_object(
  'root', %(root)s::uuid,
  'at', clock_timestamp(),
  'views', (SELECT coalesce(json_agg(json_build_object('call_id', c.call_id, 'account_id', c.account_id, 'role', c.role,
              'status', c.status, 'direction', c.direction, 'participants', c.participants, 'answered_by', c.answered_by,
              'version', c.version, 'now', c.call -> 'now', 'from', c.call -> 'from', 'to', c.call -> 'to',
              'phone_number_id', c.call -> 'phone_number_id',
              'answered_at', c.answered_at, 'ended_at', c.ended_at, 'facts', c.facts) ORDER BY c.role), '[]')
              FROM calls_private.live_calls c WHERE c.root = %(root)s::uuid),
  'ended', (SELECT coalesce(json_agg(json_build_object('call_id', e.call_id, 'version', e.version, 'user_ids', e.user_ids,
              'status', e.call ->> 'status')), '[]') FROM calls_private.live_call_ended e WHERE e.root = %(root)s::uuid),
  'pushes', (SELECT coalesce(json_agg(json_build_object('account_id', p.account_id, 'user_ids', p.user_ids,
              'status', p.call ->> 'status', 'call_id', p.call ->> 'id', 'version', p.version)), '[]')
              FROM live_call_relay.live_call_pushes(ARRAY[%(root)s::uuid]) p),
  'legs', (SELECT coalesce(json_agg(json_build_object('leg', g.leg_id, 'ended', g.ended, 'relay', g.relay,
              'chan', g.info ->> 'channel_name', 'facts', g.facts) ORDER BY g.created_at), '[]')
              FROM calls_private.live_call_legs g WHERE g.root = %(root)s::uuid),
  'record', EXISTS (SELECT 1 FROM public.call_records r WHERE r.call_uuid = %(root)s::uuid)
)::text,
EXISTS (SELECT 1 FROM calls_private.live_calls c WHERE c.root = %(root)s::uuid AND c.account_id = ANY (%(acc)s::uuid[]))
OR EXISTS (SELECT 1 FROM calls_private.live_call_ended e WHERE e.root = %(root)s::uuid AND e.account_id = ANY (%(acc)s::uuid[]))
"""


def main():
    conn = psycopg2.connect(dbname="fusionpbx-dev", user="fusionpbx")
    conn.set_session(autocommit=True)
    cur = conn.cursor()
    cur.execute("LISTEN live_call")
    print(json.dumps({"ev": "listening", "t": time.time()}), flush=True)
    while True:
        if select.select([conn], [], [], 5) == ([], [], []):
            print(json.dumps({"ev": "tick", "t": time.time()}), flush=True)
            continue
        conn.poll()
        roots = []
        while conn.notifies:
            n = conn.notifies.pop(0)
            if n.payload not in roots:
                roots.append(n.payload)
        for root in roots:
            cur.execute(READ, {"root": root, "acc": ACCOUNTS})
            body, ours = cur.fetchone()
            if ours:
                print(json.dumps({"ev": "notify", "t": time.time(), "state": json.loads(body)}), flush=True)


if __name__ == "__main__":
    main()
