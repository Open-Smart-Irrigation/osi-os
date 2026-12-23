#!/bin/sh
# Started by /etc/init.d/osi-tailscale-login. Waits for tailscaled, then logs
# in if there is no login yet. "tailscale up" has no time limit: without an
# uplink it waits, and it ends with an error when the key is refused.
# tailscale reads the key from the file, and its output is dropped, so the key
# reaches neither the process list nor the log.
# OSI_TAILSCALE_ROOT prefixes the key file, for the tests.
key="${OSI_TAILSCALE_ROOT:-}/etc/tailscale/authkey"
say() { logger -t osi-tailscale-login "$1"; }

tries=0
while :; do
	state=$(tailscale status --json 2>/dev/null | jsonfilter -e '@.BackendState' 2>/dev/null)
	case "$state" in
		NeedsLogin) break ;;
		'' | NoState) ;;
		*) exit 0 ;; # logged in before, also when an operator stopped it
	esac
	tries=$((tries + 1))
	[ "$tries" -lt 150 ] || { say "no login state from tailscaled after 5 minutes; trying again at the next boot"; exit 1; }
	sleep 2
done

if tailscale up --auth-key="file:$key" --hostname="$(uci -q get system.@system[0].hostname || echo osi-device)" \
	--advertise-tags=tag:osi-device --accept-dns=false >/dev/null 2>&1; then
	say "logged in with the auth key"
else
	say "login with the auth key failed; trying again at the next boot"
	exit 1
fi
