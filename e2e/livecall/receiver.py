"""A temporary webhook receiver: records every POST to /hook/<name> (headers, body, receipt time) as one JSON line in
~/lct/receiver.jsonl and answers 200. Listens on 127.0.0.1:7480 only; a Cloudflare quick tunnel gives it the public
HTTPS URL the webhook points at (see README). Run on f1-dev: python3 receiver.py
"""
import json
import os
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

LOG = os.path.expanduser("~/lct/receiver.jsonl")


class Hook(BaseHTTPRequestHandler):
    def do_POST(self):
        body = self.rfile.read(int(self.headers.get("Content-Length") or 0)).decode("utf-8", "replace")
        if not self.path.startswith("/hook/"):
            self.send_response(404)
            self.end_headers()
            return
        with open(LOG, "a", encoding="utf-8") as f:
            f.write(json.dumps({"at": time.time(), "path": self.path, "headers": {k.lower(): v for k, v in self.headers.items()},
                                "body": body}) + "\n")
        self.send_response(200)
        self.send_header("Content-Type", "text/plain")
        self.end_headers()
        self.wfile.write(b"ok")

    def log_message(self, *args):
        pass


if __name__ == "__main__":
    ThreadingHTTPServer(("127.0.0.1", 7480), Hook).serve_forever()
