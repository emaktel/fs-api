"""The orchestrator's plumbing: the SIP agent on f1-dev and the observer on db3 as long-lived SSH sessions speaking
JSON lines, plus the database reads every case's assertions use."""
import json
import queue
import subprocess
import threading
import time
from pathlib import Path

import topology as T
from remote import sql

HERE = Path(__file__).parent


class Session:
    """One remote process; every JSON line it prints is kept with the local time it arrived."""

    def __init__(self, host, command, name):
        self.name = name
        self.p = subprocess.Popen(["ssh", "-o", "BatchMode=yes", "-o", "ServerAliveInterval=15", host, command],
                                  stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL,
                                  text=True, encoding="utf-8", bufsize=1)
        self.lines = []
        self.cv = threading.Condition()
        threading.Thread(target=self._read, daemon=True).start()

    def _read(self):
        for line in self.p.stdout:
            line = line.strip()
            if not line.startswith("{"):
                continue
            m = json.loads(line)
            m["_at"] = time.time()
            with self.cv:
                self.lines.append(m)
                self.cv.notify_all()
        with self.cv:
            self.lines.append({"ev": "eof", "_at": time.time()})
            self.cv.notify_all()

    def send(self, **m):
        self.p.stdin.write(json.dumps(m) + "\n")
        self.p.stdin.flush()

    def wait(self, pred, timeout, since=0):
        """The first line at index >= since matching pred, or None after timeout."""
        end = time.time() + timeout
        with self.cv:
            while True:
                for i in range(since, len(self.lines)):
                    if pred(self.lines[i]):
                        return self.lines[i]
                left = end - time.time()
                if left <= 0:
                    return None
                self.cv.wait(left)

    def mark(self):
        with self.cv:
            return len(self.lines)

    def since(self, i):
        with self.cv:
            return list(self.lines[i:])

    def close(self):
        try:
            self.p.stdin.close()
        except OSError:
            pass
        try:
            self.p.wait(10)
        except subprocess.TimeoutExpired:
            self.p.kill()


class Lab:
    """The running harness: phones by name (a101 … b202, carrier), the observer, and helpers for the cases."""

    def __init__(self):
        state = json.loads((HERE / ".state.json").read_text())
        self.passwords = state["passwords"]
        self.users = {}  # phone name -> user uuid
        phones = []
        for i, (d, ext) in enumerate(T.PHONES):
            name = d["name"][4] + ext  # a101, b201
            self.users[name] = T.uid(f"user:{d['name']}:{ext}")
            phones.append({"name": name, "user": ext, "domain": d["name"], "password": self.passwords[f"{d['name']}:{ext}"],
                           "port": T.AGENT_BASE_PORT + i})
        self.user_name = {v: k for k, v in self.users.items()}
        self.observer = Session(T.DB_LEADER, "python3 -u /tmp/lct-observer.py " + " ".join(d["uuid"] for d in T.DOMAINS), "observer")
        if not self.observer.wait(lambda m: m.get("ev") == "listening", 20):
            raise SystemExit("observer did not start")
        self.agent = Session(T.FS_HOST, "cd ~/lct/py && python3 -u agent.py", "agent")
        if not self.agent.wait(lambda m: m.get("ev") == "ready", 20):
            raise SystemExit("agent did not start")
        mark = self.agent.mark()
        self.agent.send(op="start", phones=phones, carrier={"ip": T.CARRIER_IP, "port": T.CARRIER_PORT, "user": T.EXTERNAL_CALLER}, fs=T.FS_IP, fs_port=T.FS_INTERNAL_PORT,
                        fs_ext_port=T.FS_EXTERNAL_PORT)
        names = {p["name"] for p in phones}
        end = time.time() + 60
        ok = set()
        while ok != names and time.time() < end:
            m = self.agent.wait(lambda m: m.get("ev") == "registered" and m["name"] not in ok, 5, mark)
            if m and m["code"] == 200:
                ok.add(m["name"])
            elif m:
                raise SystemExit(f"registration of {m['name']} failed: {m['code']} {m['reason']}")
        if ok != names:
            raise SystemExit(f"not registered: {sorted(names - ok)}")
        self.n = 0

    # ── SIP actions ──
    def mode(self, name, mode, delay=0.0):
        self.agent.send(op="mode", name=name, mode=mode, delay=delay)

    def call(self, name, to):
        self.n += 1
        cid = f"out:{name}:{self.n}"
        self.agent.send(op="call", name=name, to=to, id=cid)
        return cid

    def op(self, op, **kw):
        self.agent.send(op=op, **kw)

    def incoming(self, name, timeout=30, since=None):
        m = self.agent.wait(lambda m: m.get("ev") == "incoming" and m["name"] == name, timeout,
                            since if since is not None else self.case_mark)
        if m is None:
            raise AssertionError(f"{name} never rang")
        return m["call"]

    def state(self, call, state, timeout=30):
        m = self.agent.wait(lambda m: m.get("ev") == "state" and m["call"] == call and m["state"] == state, timeout, self.case_mark)
        if m is None:
            raise AssertionError(f"{call} never reached {state}")
        return m

    def rung_names(self):
        """The phones that received an INVITE since the case began: the people rung."""
        return {m["name"] for m in self.agent.since(self.case_mark) if m.get("ev") == "incoming" and m["name"] in self.users}

    @staticmethod
    def reconnect(old):
        """A fresh agent and observer (after FreeSWITCH restarted and dropped every registration)."""
        old.agent.send(op="quit")
        old.agent.close()
        old.observer.close()
        lab = Lab()
        lab.extra = old.extra
        return lab


def db_events(call_ids):
    if not call_ids:
        return []
    ids = ",".join(f"'{c}'" for c in call_ids)
    out = sql(f"""SELECT coalesce(json_agg(json_build_object('id', id, 'type', type, 'resource_id', resource_id, 'account_id', account_id,
        'sequence', sequence, 'occurrence', occurrence, 'created_at', created_at, 'status', data ->> 'status',
        'user_ids', facts -> 'user_ids') ORDER BY sequence), '[]') FROM events_private.api_events WHERE resource_id IN ({ids})""")
    return json.loads(out)


def db_record(call_id):
    out = sql(f"""SELECT json_build_object('call_uuid', r.call_uuid, 'domain_uuid', r.domain_uuid, 'status', r.status, 'direction', r.direction,
        'leg_count', r.leg_count, 'leg_uuids', r.leg_uuids, 'reconciled_at', extract(epoch FROM r.reconciled_at), 'end_stamp', extract(epoch FROM r.end_stamp),
        'participants', (SELECT coalesce(json_agg(json_build_object('extension', p.extension, 'role', p.role, 'answered', p.answered)), '[]')
                           FROM call_record_participants(r) p),
        'participant_users', (SELECT coalesce(json_agg(DISTINCT eu.user_uuid), '[]') FROM call_record_participants(r) p
                                JOIN v_extensions e ON e.domain_uuid = r.domain_uuid AND e.extension = p.extension
                                JOIN v_extension_users eu ON eu.extension_uuid = e.extension_uuid))
        FROM call_records r WHERE r.call_uuid = '{call_id}'""")
    return json.loads(out) if out else None


def db_live_left(roots):
    if not roots:
        return {}
    ids = ",".join(f"'{r}'" for r in roots)
    out = sql(f"""SELECT json_build_object('roots', (SELECT count(*) FROM calls_private.live_call_roots WHERE root IN ({ids})),
        'views', (SELECT count(*) FROM calls_private.live_calls WHERE root IN ({ids})),
        'legs', (SELECT count(*) FROM calls_private.live_call_legs WHERE root IN ({ids})))""")
    return json.loads(out)


def db_quarantine_since(epoch):
    return int(sql(f"SELECT count(*) FROM events_private.api_ingest_quarantine WHERE received_at > to_timestamp({epoch})"))


def db_losses(accounts):
    ids = ",".join(f"'{a}'" for a in accounts)
    return int(sql(f"SELECT count(*) FROM events_private.api_event_losses WHERE account_id IN ({ids})"))


def db_legs_with_cdr(legs):
    """The legs FreeSWITCH wrote a CDR for (f1-dev's xml_cdr has log-b-leg=false: a bridge's b-legs get none)."""
    if not legs:
        return set()
    ids = ",".join(f"'{g}'" for g in legs)
    out = sql(f"SELECT xml_cdr_uuid FROM v_xml_cdr_json WHERE xml_cdr_uuid IN ({ids})")
    return set(out.split()) if out else set()
