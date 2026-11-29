"""The harness's SIP endpoints on f1-dev: pjsua2 accounts driven by JSON lines on stdin, reporting JSON lines on stdout.

Runs on the call server itself (python3 agent.py, with the pjsua2 module built from pjproject; see README). Every
endpoint binds 127.0.0.1 and registers to f1-dev's internal profile as one of the harness's extensions; the
"carrier" endpoint binds 127.0.0.2:7999, registers nowhere, answers what the harness's gateway sends it and places
calls to the harness's own inbound numbers on the external profile. A call from anywhere else is refused (403).

Commands (one JSON object per line; every one may carry "tag", echoed in its answer):
  start      {"phones": [{"name", "user", "domain", "password", "port"}], "carrier": {"ip", "port", "user"}, "fs": "ip", "fs_port", "fs_ext_port"}
  mode       {"name", "mode": "answer"|"ring"|"busy"|"decline", "delay": seconds}   how the endpoint treats incoming calls
  call       {"name", "to": "sip URI or digits", "id"}                              place a call
  answer / hangup / hold / unhold   {"call"}
  dtmf       {"call", "digits"}
  xfer       {"call", "to"}                       blind transfer (REFER)
  xfer_replaces {"call", "dest"}                  attended transfer: REFER call's peer to dest's dialog (Replaces)
  hangup_all {}
  quit       {}
Events: {"ev": "ready"|"registered"|"incoming"|"state"|"xfer"|"error"|"ok", ...}
"""
import json
import queue
import sys
import threading
import time

import os

# pjlib writes its own log lines to fd 1 before any config applies: the JSON stream gets a descriptor of its own.
OUT = os.fdopen(os.dup(1), "w")
os.dup2(2, 1)

import pjsua2 as pj  # noqa: E402
LOCK = threading.Lock()


def emit(**kw):
    kw["t"] = round(time.time(), 3)
    with LOCK:
        OUT.write(json.dumps(kw) + "\n")
        OUT.flush()


class Call(pj.Call):
    def __init__(self, agent, acc, cid, call_id=pj.PJSUA_INVALID_ID):
        super().__init__(acc, call_id)
        self.agent, self.acc, self.cid = agent, acc, cid

    def onCallState(self, prm):
        ci = self.getInfo()
        emit(ev="state", call=self.cid, name=self.acc.name, state=ci.stateText, code=ci.lastStatusCode,
             reason=ci.lastReason, remote=ci.remoteUri)
        if ci.state == pj.PJSIP_INV_STATE_DISCONNECTED:
            self.agent.calls.pop(self.cid, None)

    def onCallMediaState(self, prm):
        ci = self.getInfo()
        for mi in ci.media:
            if mi.type == pj.PJMEDIA_TYPE_AUDIO and mi.status in (pj.PJSUA_CALL_MEDIA_ACTIVE, pj.PJSUA_CALL_MEDIA_REMOTE_HOLD):
                emit(ev="media", call=self.cid, status=int(mi.status))

    def onCallTransferStatus(self, prm):
        emit(ev="xfer", call=self.cid, code=prm.statusCode, reason=prm.reason, final=prm.finalNotify)

    def onCallTransferRequest(self, prm):
        emit(ev="xfer_request", call=self.cid, dst=prm.dstUri)


class Account(pj.Account):
    def __init__(self, agent, name, allowed_peer):
        super().__init__()
        self.agent, self.name, self.allowed_peer = agent, name, allowed_peer
        self.mode, self.delay = "ring", 0.0
        self.n = 0

    def onRegState(self, prm):
        emit(ev="registered", name=self.name, code=prm.code, reason=prm.reason)

    def onIncomingCall(self, prm):
        self.n += 1
        cid = f"in:{self.name}:{self.n}"
        c = Call(self.agent, self, cid, prm.callId)
        self.agent.calls[cid] = c
        ci = c.getInfo()
        src = prm.rdata.srcAddress
        emit(ev="incoming", call=cid, name=self.name, remote=ci.remoteUri, local=ci.localUri, src=src, mode=self.mode)
        op = pj.CallOpParam()
        if not src.startswith(self.allowed_peer):
            op.statusCode = 403
            c.hangup(op)
            return
        if self.mode == "busy":
            op.statusCode = 486
            c.hangup(op)
            return
        if self.mode == "decline":
            op.statusCode = 603
            c.hangup(op)
            return
        op.statusCode = 180
        c.answer(op)
        if self.mode == "answer":
            self.agent.later(self.delay, lambda: self.agent.answer(cid))


class Agent:
    def __init__(self):
        self.ep = pj.Endpoint()
        self.ep.libCreate()
        cfg = pj.EpConfig()
        cfg.uaConfig.threadCnt = 0
        cfg.uaConfig.mainThreadOnly = True
        cfg.uaConfig.maxCalls = 32
        cfg.logConfig.level = 3
        cfg.logConfig.consoleLevel = 0
        cfg.logConfig.filename = os.path.expanduser("~/lct/agent-pjsip.log")
        cfg.medConfig.noVad = True
        self.ep.libInit(cfg)
        self.accounts = {}
        self.calls = {}
        self.timers = []
        self.commands = queue.Queue()
        self.started = False

    def later(self, delay, fn):
        self.timers.append((time.time() + delay, fn))

    def transport(self, port, ip="127.0.0.1"):
        tc = pj.TransportConfig()
        tc.port = port
        tc.boundAddress = ip
        tc.publicAddress = ip
        return self.ep.transportCreate(pj.PJSIP_TRANSPORT_UDP, tc)

    def start(self, m):
        self.ep.libStart()
        self.ep.audDevManager().setNullDev()
        # G.711 only and no SRTP: the INVITE stays under pjsip's 1300-byte UDP threshold, as a desk phone's does.
        for c in self.ep.codecEnum2():
            self.ep.codecSetPriority(c.codecId, 0)
        for c in ("PCMU/8000/1", "PCMA/8000/1"):
            self.ep.codecSetPriority(c, 200)
        fs, fs_port = m["fs"], m.get("fs_port", 5060)
        # One transport for every phone (pjsip caps transports at 8): an incoming INVITE finds its account by the
        # user in its Request-URI, each account's Contact being sip:<extension>@127.0.0.1:<port>.
        tid = self.transport(m["phones"][0]["port"]) if m["phones"] else None
        for p in m["phones"]:
            ac = pj.AccountConfig()
            ac.idUri = f"sip:{p['user']}@{p['domain']}"
            ac.regConfig.registrarUri = f"sip:{p['domain']}"
            ac.regConfig.timeoutSec = 300
            ac.sipConfig.proxies.append(f"sip:{fs}:{fs_port};lr")
            ac.sipConfig.transportId = tid
            ac.sipConfig.authCreds.append(pj.AuthCredInfo("digest", "*", p["user"], 0, p["password"]))
            ac.natConfig.sipOutboundUse = 0
            ac.natConfig.contactRewriteUse = 0
            ac.natConfig.viaRewriteUse = 0
            ac.natConfig.sdpNatRewriteUse = 0
            ac.mediaConfig.transportConfig.boundAddress = "127.0.0.1"
            ac.mediaConfig.transportConfig.publicAddress = "127.0.0.1"
            ac.mediaConfig.srtpUse = pj.PJMEDIA_SRTP_DISABLED
            a = Account(self, p["name"], fs)
            a.create(ac)
            self.accounts[p["name"]] = a
        c = m.get("carrier")
        if c:
            tid = self.transport(c["port"], c["ip"])
            ac = pj.AccountConfig()
            ac.idUri = f"sip:{c.get('user', 'carrier')}@{c['ip']}:{c['port']}"
            ac.sipConfig.transportId = tid
            ac.mediaConfig.transportConfig.boundAddress = c["ip"]
            ac.mediaConfig.transportConfig.publicAddress = c["ip"]
            ac.mediaConfig.srtpUse = pj.PJMEDIA_SRTP_DISABLED
            a = Account(self, "carrier", fs)
            a.mode = "answer"
            a.create(ac)
            a.ext_target = f"{fs}:{m.get('fs_ext_port', 5080)}"
            self.accounts["carrier"] = a
        self.started = True

    def uri(self, acc, to):
        if to.startswith("sip:"):
            return to
        if acc.name == "carrier":
            return f"sip:{to}@{acc.ext_target}"
        return f"sip:{to}@{acc.getInfo().uri.split('@', 1)[1]}"

    def answer(self, cid):
        c = self.calls.get(cid)
        if c is None:
            return
        op = pj.CallOpParam()
        op.statusCode = 200
        try:
            c.answer(op)
        except pj.Error as e:
            emit(ev="error", call=cid, op="answer", msg=e.info())

    def handle(self, m):
        op = m.get("op")
        tag = m.get("tag")
        try:
            if op == "start":
                self.start(m)
            elif op == "mode":
                a = self.accounts[m["name"]]
                a.mode, a.delay = m["mode"], float(m.get("delay", 0))
            elif op == "call":
                a = self.accounts[m["name"]]
                c = Call(self, a, m["id"])
                self.calls[m["id"]] = c
                c.makeCall(self.uri(a, m["to"]), pj.CallOpParam(True))
            elif op == "answer":
                self.answer(m["call"])
            elif op == "hangup":
                c = self.calls.get(m["call"])
                if c:
                    c.hangup(pj.CallOpParam())
            elif op == "hold":
                self.calls[m["call"]].setHold(pj.CallOpParam())
            elif op == "unhold":
                prm = pj.CallOpParam(True)
                prm.opt.flag = pj.PJSUA_CALL_UNHOLD
                self.calls[m["call"]].reinvite(prm)
            elif op == "dtmf":
                self.calls[m["call"]].dialDtmf(m["digits"])
            elif op == "xfer":
                c = self.calls[m["call"]]
                c.xfer(self.uri(c.acc, m["to"]), pj.CallOpParam())
            elif op == "xfer_replaces":
                self.calls[m["call"]].xferReplaces(self.calls[m["dest"]], pj.CallOpParam())
            elif op == "hangup_all":
                self.ep.hangupAllCalls()
            elif op == "quit":
                return False
            else:
                raise ValueError(f"unknown op {op}")
            emit(ev="ok", op=op, tag=tag)
        except (pj.Error, KeyError, ValueError) as e:
            emit(ev="error", op=op, tag=tag, msg=e.info() if isinstance(e, pj.Error) else repr(e))
        return True

    def run(self):
        def reader():
            for line in sys.stdin:
                line = line.strip()
                if line:
                    self.commands.put(json.loads(line))
            self.commands.put({"op": "quit"})
        threading.Thread(target=reader, daemon=True).start()
        emit(ev="ready")
        running = True
        while running:
            self.ep.libHandleEvents(10)
            now = time.time()
            due = [t for t in self.timers if t[0] <= now]
            self.timers = [t for t in self.timers if t[0] > now]
            for _, fn in due:
                fn()
            while not self.commands.empty():
                if not self.handle(self.commands.get()):
                    running = False
                    break
        self.ep.hangupAllCalls()
        for _ in range(100):
            self.ep.libHandleEvents(10)
        for a in self.accounts.values():
            a.shutdown()
        self.ep.libDestroy()


if __name__ == "__main__":
    Agent().run()
