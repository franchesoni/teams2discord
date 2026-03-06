set shell := ["bash", "-cu"]

up:
	#!/usr/bin/env bash
	set -euo pipefail
	cd /home/franchesoni/repos/teams2discord
	if pgrep -f '/home/franchesoni/repos/teams2discord/teams2discord|./teams2discord' >/dev/null; then
		pkill -f '/home/franchesoni/repos/teams2discord/teams2discord|./teams2discord'
		sleep 1
	fi
	go build -o teams2discord .
	setsid bash -lc 'cd /home/franchesoni/repos/teams2discord && set -a && source .env && set +a && exec ./teams2discord' > /home/franchesoni/repos/teams2discord/teams2discord.log 2>&1 < /dev/null &
	sleep 1
	curl -fsS http://127.0.0.1:8008/healthz
