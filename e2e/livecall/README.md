# Live call state: call-flow permutation harness (dev only)

End-to-end checks of item 5's live call state (fusion-svelte `docs/live-call-state.md`) on **f1-dev** and
**fusionpbx-dev** only: real SIP calls through FreeSWITCH, fs-api's emitter, `live_call_ingest`, the views, the pushes
pggo-notify-listen reads, the events, and the hand-off to the record.

## Safety

- Two throwaway accounts, `lct-a.emaktech.test` and `lct-b.emaktech.test` (ids derived from names in `topology.py`).
  Every extension, ring group, queue, IVR, time condition, call flow, follow-me and conference routes only to the
  harness's own pjsua2 endpoints or voicemail boxes; `python provision.py check` lists every destination for a human
  to inspect before calling.
- "Outside" is emulated: a pjsua2 endpoint on `127.0.0.2:7999` is the carrier. Outbound `1555010xxxx` goes through a
  gateway of the harness's own pointing at it (no NANP route matches exchange 010); inbound comes from it to the
  harness's numbers `1555010090x` on the external profile, allowed by a temporary `providers` ACL node for
  `127.0.0.2/32` only (the phones are on `127.0.0.1` and still authenticate).
- `*611` always goes to EMAK's support account (the global `Support` dialplan hard-codes it), so the cross-account case
  uses `*612`, a dialplan of account A with `*611`'s own steps that sends the call into account B instead.
- Voicemail boxes have no e-mail; users have Postmark blackhole addresses.
- `remote.py` refuses any database but `fusionpbx-dev`, any host but f1-dev/db3/db4, and `fsctl loglevel`.

## Parts

| File | Runs on | Does |
|---|---|---|
| `provision.py up/down/check` | operator | the accounts and routing in fusionpbx-dev; loads queues, ACL and gateway into FreeSWITCH |
| `agent.py` | f1-dev | the SIP endpoints (pjsua2), driven by JSON lines over SSH |
| `observer.py` | db3 | `LISTEN live_call`; for each of the accounts' roots, the views, pushes (`live_call_relay.live_call_pushes`), legs, ended pushes |
| `run.py` | operator | the cases and their assertions; writes `runs/<time>/report.json` |
| `webhooks.py up <url>/down` | operator | an API key and webhook per account, their `event_types` set to `call.*` in the dev DB |
| `receiver.py`, `start-receiver.sh` | f1-dev | the temporary webhook receiver on 127.0.0.1:7480 and its Cloudflare quick tunnel |
| `deliveries.py [since]` | operator | signatures, order and replay of the deliveries; works once item 6 publishes `call.*` |

## Setup (once)

On f1-dev, pjsua2 for Python 3 (pjproject 2.15.1, no video or sound devices):

```sh
sudo apt-get install -y swig python3-dev libssl-dev libopus-dev
mkdir -p ~/lct && cd ~/lct && git clone --depth 1 --branch 2.15.1 https://github.com/pjsip/pjproject.git && cd pjproject
echo 'export CFLAGS += -fPIC' > user.mak
printf '#define PJSUA_MAX_CALLS 32\n#define PJSUA_MAX_ACC 32\n#define PJMEDIA_HAS_VIDEO 0\n' > pjlib/include/pj/config_site.h
./configure --disable-video --disable-sound --enable-shared=no && make dep && make && cd pjsip-apps/src/swig/python && make
mkdir -p ~/lct/py && cp build/lib.*/* ~/lct/py/ && cp pjsua2.py ~/lct/py/
```

Then copy `agent.py` and `receiver.py` to `~/lct/py/` on f1-dev, and `observer.py` to `/tmp/lct-observer.py` on db3
(it needs `python3-psycopg2`, installed there).

## Run

```sh
python provision.py up && python provision.py check      # read every destination before calling
# webhooks (optional): on f1-dev ~/lct/start-receiver.sh, then the trycloudflare URL from ~/lct/tunnel.log:
python webhooks.py up https://<name>.trycloudflare.com
python run.py                                            # or: python run.py c01 c17
python deliveries.py <epoch the run started>
python webhooks.py down && python provision.py down      # removes everything, the records and CDRs of its calls too
```

`c35` restarts fs-api and `c36` restarts FreeSWITCH on f1-dev: every call on the box drops. Check `show calls` for
other people's calls first.

Until item 6 adds `call.*` to the events catalogue with a `call` projection, call events are recorded and fanned out
to deliveries, but the app can't project them: deliveries stay `pending` (logged `events.delivery_unprojectable`) and
`GET /api/v2/events` on the account answers `500 event_unprojectable` by design. `deliveries.py` then reports them
missing; it checks the full path once item 6 ships.
