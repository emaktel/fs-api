#!/bin/sh
cd "$HOME/lct"
pgrep -f "python3 py/receiver.py" >/dev/null || setsid nohup python3 py/receiver.py > receiver.out 2>&1 < /dev/null &
pgrep -x cloudflared >/dev/null || setsid nohup ./cloudflared tunnel --no-autoupdate --url http://127.0.0.1:7480 > tunnel.log 2>&1 &
