#!/usr/bin/env bash
# Tries the image with a real client: a cams-agent that has to find 32 cameras by
# WS-Discovery, all at one address, and take each in.
#
#   ci/try-agent.sh [AGENT_IMAGE]
#
# AGENT_IMAGE is cams-agent:v0.8.0 by default. The cameras are those of cams-mock:local, which
# ci/image.sh builds. It takes a Docker daemon and setsid, and it neither pulls nor builds an
# image.
#
# It says how many cameras the agent has found and taken in, and in how long, and how much
# memory cams-mock took at most. It exits 0 when all 32 came in the first round of the agent,
# and cams-mock was not killed, in 64 MB. That the agent can log in to them with the password
# is not seen here. No hub is needed: the agent is given an address where there is none, and
# says so in its log.
#
# The two containers are on a network of their own, and are removed with it on every way out.
# It is a bridge without an address, so what they send elsewhere goes nowhere. It is not an
# --internal one: Docker drops the multicast of those, and discovery with it. Their DNS server
# is their own loopback, where there is none: Docker would else pass a lookup on by the host.
#
# ci/check.sh, which needs no Docker, does not call it.

set -euo pipefail

# First, for a program that ends well on Ctrl-C would else have the script go on.
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM

log() { printf '\n=== %s\n' "$*"; }
die() { printf 'error: %s\n' "$*" >&2; exit 1; }
now_ms() { echo "$(($(date +%s%N) / 1000000))"; }

[ $# -le 1 ] || die "usage: ci/try-agent.sh [AGENT_IMAGE]"
readonly mock_image=cams-mock:local
readonly agent_image="${1:-cams-agent:v0.8.0}"
readonly cameras=32
readonly start_limit=10000 # ms, for cams-mock to say where its cameras are
readonly round_limit=30000 # ms, for the first round of the agent: the next is a minute later

for tool in docker setsid; do
    command -v "$tool" >/dev/null || die "$tool is not on PATH"
done
docker version >/dev/null || die "there is no Docker daemon to talk to"
# there_is IMAGE HOW: an error says how to get the one that is missing.
there_is() { docker image inspect "$1" >/dev/null 2>&1 || die "there is no image $1 here: $2"; }
there_is "$mock_image" "ci/image.sh builds it"
there_is "$agent_image" "build it in a clone of https://github.com/ontavu/cams-agent, or name another"

# whole does what makes or removes something. A terminal sends Ctrl-C, and its own end, to all
# that runs in it, and a client of Docker that ends halfway may leave what the daemon goes on
# making. This one is out of its reach, and the script ends after it.
whole() { setsid --wait docker "$@" >/dev/null; }

# Names of this run: what is removed on the way out is no other.
readonly network="cams-mock-agent-$$-$RANDOM"
readonly mock="$network-mock" agent="$network-agent"
cleanup() {
    trap '' HUP INT TERM # a second Ctrl-C does not stop the removal
    # They say nothing, and succeed, when there is no such thing.
    whole rm --force "$mock" "$agent" ||
        printf 'error: the containers %s and %s may be left: remove them\n' "$mock" "$agent" >&2
    whole network rm --force "$network" ||
        printf 'error: the network %s is left: remove it\n' "$network" >&2
}
trap cleanup EXIT

is_running() { [ "$(docker inspect --format '{{.State.Running}}' "$1")" = true ]; }
# ended CONTAINER WHAT: it says how a container ended that was to go on, with the end of its log.
ended() {
    docker logs --tail 40 "$1" >&2 || true # or why they cannot be read
    die "$2 has ended: $(docker inspect --format \
        'status {{.State.ExitCode}}, out of memory: {{.State.OOMKilled}}' "$1")"
}

log "$cameras cameras of $mock_image"
whole network create --opt com.docker.network.bridge.inhibit_ipv4=true "$network"
# By the environment, and on no command line. It is the password of the cameras, which the agent
# is given too.
CAMS_ONVIF_PASSWORD="try-$(od -An -N12 -tx1 /dev/urandom | tr -d ' \n')"
export CAMS_ONVIF_PASSWORD
started="$(now_ms)"
whole run --detach --pull never --name "$mock" --network "$network" --dns 127.0.0.1 \
    --env CAMS_ONVIF_PASSWORD --memory 64m --memory-swap 64m --read-only \
    "$mock_image" serve --interface eth0 --camera "lab,count=$cameras"
# It writes its lines at once, when all its ports are open.
until [ -n "$(docker logs "$mock" 2>/dev/null)" ]; do
    is_running "$mock" || ended "$mock" cams-mock
    if [ $(($(now_ms) - started)) -ge "$start_limit" ]; then
        docker logs --tail 40 "$mock" >&2 || true # or why they cannot be read
        die "cams-mock says nothing in $start_limit ms"
    fi
    sleep 0.1
done
echo "they are there after $(($(now_ms) - started)) ms"

# taken counts the addresses that the agent has added, in what it logs, without the colours.
taken() {
    local logs
    # The agent logs on standard error: what docker says of a failure comes with it, at the end.
    logs="$(docker logs "$agent" 2>&1)" || die "cannot read the log of $agent: ${logs##*$'\n'}"
    sed $'s/\x1b\\[[0-9;]*m//g' <<<"$logs" |
        awk '/ action=add / && match($0, / endpoint=[^ ]+/) && !seen[substr($0, RSTART, RLENGTH)]++ { n++ } END { print n + 0 }'
}

log "$agent_image looks for them"
started="$(now_ms)"
whole run --detach --pull never --name "$agent" --network "$network" --dns 127.0.0.1 \
    --env CAMS_ONVIF_PASSWORD "$agent_image" cams-agent --insecure --user test --control 127.0.0.1:1
while true; do
    came="$(taken)"
    took=$(($(now_ms) - started))
    [ "$came" -ne "$cameras" ] || break
    is_running "$mock" || ended "$mock" cams-mock
    is_running "$agent" || ended "$agent" cams-agent
    [ "$took" -lt "$round_limit" ] || break
    sleep 0.2
done
echo "$came of $cameras cameras, in $took ms"

log "cams-mock"
is_running "$mock" || ended "$mock" cams-mock
# From the files of the kernel, if the daemon runs on this one: the group then names the container.
read -r id pid <<<"$(docker inspect --format '{{.Id}} {{.State.Pid}}' "$mock")"
group="$(sed -n "s/^0::\(.*$id.*\)/\1/p" "/proc/$pid/cgroup" 2>/dev/null || true)"
peak="$(cat "/sys/fs/cgroup${group:-/none}/memory.peak" 2>/dev/null || true)"
echo "memory: ${peak:-an unknown number of} bytes at most, of 64 MB"

[ "$came" -eq "$cameras" ] || die "the agent took $came cameras of $cameras"

log "OK"
