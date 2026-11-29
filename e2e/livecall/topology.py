"""The harness's own throwaway accounts on fusionpbx-dev / f1-dev, and everything they route to.

Every destination below is one of the harness's own SIP endpoints (pjsua2 accounts bound to 127.0.0.1 on f1-dev),
its own voicemail boxes, or its emulated carrier (a pjsua2 account on 127.0.0.1:7999 reached through a gateway of
its own). Numbers use the 555-010x exchange, which no NANP route matches (exchange digits must start 2-9), so a
mistake can never reach a carrier.
"""
import uuid

NS = uuid.UUID("2f8f5a7e-3c1d-4b6a-9e0f-6c1e5d7a9b31")  # the harness's namespace: every id is derived from a name


def uid(name: str) -> str:
    return str(uuid.uuid5(NS, name))


FS_HOST = "f1-dev.emaktech.com"
FS_IP = "158.69.70.132"          # f1-dev's internal profiles and external profile bind here
FS_INTERNAL_PORT = 5060
FS_EXTERNAL_PORT = 5080
DB_LEADER = "db3.emaktalk.com"
DB_NAME = "fusionpbx-dev"
HOSTNAME = "f1-dev.emaktech.com"  # FreeSWITCH's hostname (cache file names)

A = {"name": "lct-a.emaktech.test", "uuid": uid("domain:lct-a"), "desc": "Live call e2e harness A (throwaway)"}
B = {"name": "lct-b.emaktech.test", "uuid": uid("domain:lct-b"), "desc": "Live call e2e harness B (throwaway)"}
DOMAINS = [A, B]

# Phones: (domain, extension). Each gets a user (so participants resolve), an extension and a pjsua2 endpoint.
PHONES = [(A, e) for e in ("101", "102", "103", "104", "105", "106", "107")] + [(B, "201"), (B, "202")]
VOICEMAIL = [(A, "101"), (A, "102"), (A, "103"), (B, "201")]
CALL_GROUP = {"102": "lct", "103": "lct"}          # group intercept (*8)
RECORD_ALL = {"107"}                                # user_record=all
FOLLOW_ME = {"106": ["107"]}                        # 106 rings, then follow-me rings 107
EAVESDROP_PIN = "4321"

CARRIER_IP = "127.0.0.2"                            # its own address: the providers ACL lets it skip auth, not the phones
CARRIER_PORT = 7999
GATEWAY = uid("gateway:lct-carrier")
OUT_PREFIX = "1555010"                              # outbound route: 1555010xxxx -> our carrier only
EXTERNAL_CALLER = "15550109999"                     # the carrier's caller ID on inbound calls

RING_GROUPS = {
    # ext: (strategy, members, timeout per member, timeout action data, follow_me)
    "200": ("simultaneous", ["102", "103"], 15, "*99102", False),
    "201": ("sequence", ["102", "103"], 8, "*99102", False),
    "202": ("simultaneous", ["106", "104"], 25, "*99102", True),
    "203": ("simultaneous", ["103"], 10, "*99103", False),
}
QUEUES = {
    # ext: (strategy, agents in tier order, agent timeout, max wait, timeout transfer target)
    "300": ("top-down", ["104", "105"], 8, 0, "*99102"),
    "301": ("top-down", ["104"], 6, 14, "203"),
}
IVR = {"500": {"1": "300", "2": "301", "3": "102"}}
TIME_CONDITIONS = {"600": ("match", "102", "103"), "601": ("never", "102", "103")}
CALL_FLOW = {"ext": "700", "code": "*700", "normal": "102", "alternate": "103"}
CONFERENCE = "800"
CROSS_ACCOUNT_CODE = "*612"   # emulates *611: transfers into account B's 201 (see README)
CROSS_ACCOUNT_TARGET = "201"

# Inbound numbers (public context) for calls from "outside" (the emulated carrier).
DIDS = {
    "15550100901": "101",
    "15550100902": "500",
    "15550100903": "200",
    "15550100904": "201",
    "15550100905": "600",
    "15550100906": "601",
    "15550100907": "700",
    "15550100908": "202",
    "15550100909": "103",
    "15550100910": "107",
    "15550100911": "800",
    "15550100912": "105",
}

AGENT_BASE_PORT = 7100  # endpoint i binds 127.0.0.1:(7100 + i)
TAG = "lct-harness"     # written into descriptions; cleanup also deletes by domain
