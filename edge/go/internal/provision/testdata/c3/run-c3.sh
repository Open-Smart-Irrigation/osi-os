#!/usr/bin/env bash
# Disposable C3 service for one test command: rootless Podman, one private
# internal network and pod, Redis reachable only inside the pod, SQLite and
# config under a private temporary root, the API on an ephemeral 127.0.0.1
# port. Images are used by immutable digest and never pulled.
#
#   OSI_C3_BASE=<private dir> OSI_C3_POD_ARGS=<containment args> \
#     run-c3.sh go test -tags c3integration -run '^TestC3' -count=1 -v ./internal/provision
#
# OSI_C3_POD_ARGS carries the builder's admitted-job containment for
# `podman pod create` (for example its cgroup parent); this script invents none.
# The secret is never an argument, an environment value or output. Do not add
# shell tracing.
set +x
set -euo pipefail
umask 077

readonly CS_IMAGE='docker.io/chirpstack/chirpstack-sqlite@sha256:487868e1a50c87d73cb0d68f3a16462fb4ec646d620ff059e3d610d643f5e490'
readonly CS_ID='0cb10cc95c9aae28244b946356458e689a2f13245f53d9297c3f843390839cc9'
readonly CS_BINARY='c74afba7ef4e735afcaab57fb0e49bee8ab114348df257848a00a479e93da926'
readonly REDIS_IMAGE='docker.io/library/redis@sha256:9eb3e7df6c1e0ee82db7dcf5bfc9d8d7b8b6119050511b946212665373165145'
readonly REDIS_ID='7de0dedd123b8cb2b105ace4e8d00b8bba5ad7be39617dfa229acff315fe4fbf'
readonly REDIS_BINARY='7a7fddc19f8a9153936a29d0e509765ca09c8df6c76978536c88f0c45935a8b2'

fail() { printf 'c3: %s\n' "$1" >&2; exit 1; }

[[ $# -gt 0 ]] || fail 'no test command given'
[[ -n ${OSI_C3_BASE:-} && -d $OSI_C3_BASE ]] || fail 'OSI_C3_BASE must name an existing private directory'
[[ -n ${OSI_C3_POD_ARGS:-} ]] || fail 'OSI_C3_POD_ARGS must carry the admitted containment arguments'
[[ $(id -u) -ne 0 ]] || fail 'run rootless'
[[ -n ${OSI_HEAVY_UNIT:-} ]] || fail 'an admitted osi-heavy job is required'
job_group=$(cut -d: -f3 /proc/self/cgroup)
[[ $job_group == *"/${OSI_HEAVY_UNIT}.scope" ]] || fail 'the runner is outside its admitted scope'

here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
read -r -a pod_args <<<"$OSI_C3_POD_ARGS"

for pair in "$CS_IMAGE $CS_ID" "$REDIS_IMAGE $REDIS_ID"; do
	read -r image id <<<"$pair"
	[[ $(podman image inspect --format '{{.Id}}' "$image") == "$id" ]] || fail 'a pinned image is not staged'
done

root=$(mktemp -d "$OSI_C3_BASE/osi-c3.XXXXXXXX")
name=${root##*/}
name=osi-c3-${name##*.}
pod=$name
net=$name-net
redis=$name-redis
app=$name-app

child=
cleanup() {
	local status=$?
	trap - EXIT INT TERM HUP
	set +e
	# timeout passes the signal on to the test command it started.
	if [[ -n $child ]] && kill -0 "$child" 2>/dev/null; then
		kill -TERM "$child"
		wait "$child"
	fi
	podman pod rm -f -t 10 "$pod" >/dev/null 2>&1
	podman network rm "$net" >/dev/null 2>&1
	if podman pod exists "$pod" || podman container exists "$app" || podman container exists "$redis" || podman network exists "$net"; then
		printf 'c3: owned resources survived cleanup; %s is kept\n' "$root" >&2
		exit 1
	fi
	rm -rf -- "$root"
	exit "$status"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM HUP

mkdir "$root/conf" "$root/data" "$root/tmp"
secret=$(od -An -N32 -tx1 /dev/urandom | tr -d ' \n')
[[ ${#secret} -eq 64 ]] || fail 'no random secret'
template=$(<"$here/chirpstack.toml.tmpl")
printf '%s\n' "${template//__API_SECRET__/$secret}" >"$root/conf/chirpstack.toml"

podman network create --internal "$net" >/dev/null
# The invoking user appears as 65534 in the containers, so the private config
# and data directories need no other owner or mode.
podman pod create --name "$pod" --network "$net" --userns=keep-id:uid=65534,gid=65534 \
	-p 127.0.0.1::8080 "${pod_args[@]}" >/dev/null
podman run -d --pull=never --pod "$pod" --name "$redis" --user 65534:65534 \
	--read-only --cap-drop=all --security-opt no-new-privileges \
	--image-volume=ignore --tmpfs /data --entrypoint redis-server \
	"$REDIS_IMAGE" --bind 127.0.0.1 --save '' --appendonly no --dir /data >/dev/null
podman run -d --pull=never --pod "$pod" --name "$app" --user 65534:65534 \
	--read-only --cap-drop=all --security-opt no-new-privileges \
	-v "$root/conf:/var/etc/chirpstack:ro,Z" -v "$root/data:/data:Z" \
	"$CS_IMAGE" -c /var/etc/chirpstack >/dev/null

infra=$(podman pod inspect --format '{{.InfraContainerID}}' "$pod")
address=$(podman port "$infra" 8080/tcp)
[[ $address =~ ^127\.0\.0\.1:[0-9]+$ ]] || fail 'the API is not published on loopback only'

# SQLite-only startup: there is no PostgreSQL in the pod, so a database file at
# the configured path and a running service are the backend evidence.
for _ in $(seq 1 60); do
	[[ $(podman inspect --format '{{.State.Running}}' "$app") == true ]] || fail 'the service exited'
	[[ -s $root/data/chirpstack.sqlite ]] && break
	sleep 1
done
[[ -s $root/data/chirpstack.sqlite ]] || fail 'the service created no SQLite database'
magic=$(od -An -N16 -tx1 "$root/data/chirpstack.sqlite" | tr -d ' \n')
[[ $magic == 53514c69746520666f726d6174203300 ]] || fail 'the database has no SQLite 3 header'
cs_version=$(podman exec "$app" /usr/bin/chirpstack --version)
[[ $cs_version == 'chirpstack 4.20.2' || $cs_version == 'ChirpStack 4.20.2' ]] || fail 'the live ChirpStack version differs'
redis_version=$(podman exec "$redis" /usr/local/bin/redis-server --version)
[[ $redis_version == 'Redis server v=6.2.14 '* ]] || fail 'the live Redis version differs'
printf 'c3: live versions %s; %s\n' "$cs_version" "$redis_version"
printf 'c3: manifests %s %s\n' "$CS_IMAGE" "$REDIS_IMAGE"
for container in "$infra" "$redis" "$app"; do
	pid=$(podman inspect --format '{{.State.Pid}}' "$container")
	[[ $pid =~ ^[1-9][0-9]*$ && -r /proc/$pid/cgroup ]] || fail 'an owned container has no live cgroup evidence'
	actual_group=$(cut -d: -f3 "/proc/$pid/cgroup")
	printf 'c3: container %s pid=%s cgroup=%s\n' "$container" "$pid" "$actual_group"
	[[ $actual_group == "$job_group" || $actual_group == "$job_group/"* ]] || fail 'an owned container is outside the admitted scope'
done


read -r got _ <<<"$(podman exec "$app" sha256sum /usr/bin/chirpstack)"
[[ $got == "$CS_BINARY" ]] || fail 'the running service binary differs from the pin'
read -r got _ <<<"$(podman exec "$redis" sha256sum /usr/local/bin/redis-server)"
[[ $got == "$REDIS_BINARY" ]] || fail 'the running Redis binary differs from the pin'
read -r template_sum _ <<<"$(sha256sum "$here/chirpstack.toml.tmpl")"
printf 'c3: images %s %s\n' "$CS_ID" "$REDIS_ID"
printf 'c3: binaries %s %s\n' "$CS_BINARY" "$REDIS_BINARY"
printf 'c3: config template %s; sqlite database present\n' "$template_sum"

# In the background and waited for, so a signal reaches the trap at once.
OSI_C3_ENDPOINT="http://$address" OSI_C3_CONTAINER="$app" TMPDIR="$root/tmp" \
	timeout --signal=TERM --kill-after=30 "${OSI_C3_TIMEOUT:-900}" "$@" >"$root/test.log" 2>&1 &
child=$!
status=0
wait "$child" || status=$?
child=
podman logs "$app" >"$root/server.log" 2>&1 || fail 'the service log is unreadable'
# The pattern reaches grep through a descriptor, not an argument.
canary_status=0
grep -qF -f <(printf '%s\n' "$secret") "$root/test.log" "$root/server.log" || canary_status=$?
case $canary_status in
	1) ;;
	0) fail 'secret canary: the API secret appears in retained output; nothing is printed' ;;
	*) fail 'secret canary could not read all retained output; nothing is printed' ;;
esac
cat "$root/test.log"
printf 'c3: secret canary clean; test exit %d\n' "$status"
exit "$status"
