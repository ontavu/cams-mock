#!/usr/bin/env bash
# Builds the image of the Dockerfile and tries it, from anywhere in the clone.
#
#   ci/image.sh [TAG]
#
# It tags the image TAG, cams-mock:local by default, and leaves it there. It tries the
# image that it has built, by its id, whatever the tag names by then. It removes the
# containers that it makes. It takes a Docker daemon, curl and jq. Docker has to see the
# clone: one installed from a snap sees neither /tmp nor a hidden directory of the home.
#
# ci/check.sh, which needs no Docker, does not call it: the job "image" of the CI does.
#
# It tries that:
#   - cams-mock --help exits 0;
#   - the image holds one file, the program, and is under 40 MB;
#   - with a password, serve --interface eth0 --camera lab,count=32 gives 32 lines on
#     standard output within 10 seconds;
#   - an ONVIF request without login is answered;
#   - docker stop returns within 5 seconds, and serve exits 0;
#   - the password is in neither of its outputs;
#   - once it has ended, its standard output has those 32 lines and no more;
#   - without a password, serve refuses to start.

set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/.."

log() { printf '\n=== %s\n' "$*"; }
die() { printf 'error: %s\n' "$*" >&2; exit 1; }
now_ms() { echo "$(($(date +%s%N) / 1000000))"; }

[ $# -le 1 ] || die "usage: ci/image.sh [TAG]"
readonly tag="${1:-cams-mock:local}"
readonly max_size=40000000 # bytes: 40 MB, as docker counts them

for tool in docker curl jq tar; do
    command -v "$tool" >/dev/null || die "$tool is not on PATH"
done
docker version >/dev/null || die "there is no Docker daemon to talk to"
[ -f Dockerfile ] || die "there is no Dockerfile"
[ -w . ] || die "$PWD cannot be written to, and docker build leaves the id of the image there"

# One name, for one container at a time: what is removed on the way out is no other.
readonly name="cams-mock-image-$$-$RANDOM"
scratch="$(mktemp -d)"
# The id of the image that is built. In the clone, which Docker sees, and not in scratch:
# a snap would not find the /tmp of this script.
readonly iidfile="$PWD/.$name.iid"
cleanup() {
    trap '' INT TERM # a second Ctrl-C does not stop the removal
    # It says nothing, and succeeds, when there is no such container.
    docker rm --force "$name" >/dev/null ||
        printf 'error: the container %s is left: remove it\n' "$name" >&2
    rm -rf "$scratch" "$iidfile"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

log "the image"
if ! docker build --tag "$tag" --iidfile "$iidfile" . 2>&1 | tee "$scratch/build"; then
    # The Dockerfile and go.mod are here: what Docker does not find, it does not see.
    if grep -qE 'failed to read dockerfile|go\.mod.*not found' "$scratch/build"; then
        die "the context came empty: Docker does not see $PWD." \
            "One installed from a snap sees neither /tmp nor a hidden directory of the home: move the clone"
    fi
    die "the image does not build"
fi
# Another clone may move the tag while this runs: what is tried is what was built here.
image="$(cat "$iidfile")"
[ -n "$image" ] || die "docker build gives no id of the image"

log "--help"
docker run --rm --name "$name" "$image" --help >/dev/null || die "cams-mock --help fails in the image"

log "the image holds the program alone"
mkdir "$scratch/image"
# To the standard output, which the shell opens: a snap would write a file into its own /tmp.
docker save "$image" >"$scratch/image.tar"
tar -xf "$scratch/image.tar" -C "$scratch/image"
# Every layer, so that a file that a later one removes is seen too.
layers="$(jq -r '.[0].Layers[]' "$scratch/image/manifest.json")"
for layer in $layers; do
    tar -tvf "$scratch/image/$layer" >>"$scratch/files"
done
# The entries that are not directories: their names, and their sizes.
held="$(awk '$1 !~ /^d/ { print $6 }' "$scratch/files" | paste -sd' ')"
[ "$held" = cams-mock ] || die "the image must hold the program alone, cams-mock, and it holds: $held"
size="$(awk '$1 !~ /^d/ { total += $3 } END { print total + 0 }' "$scratch/files")"
[ "$size" -lt "$max_size" ] || die "the image has $size bytes, want under $max_size"
echo "it holds $held, $size bytes"

log "32 cameras"
password="check-$(od -An -N12 -tx1 /dev/urandom | tr -d ' \n')"
started="$(now_ms)"
# The password goes by the environment, and is on no command line.
CAMS_ONVIF_PASSWORD="$password" docker run --detach --name "$name" --env CAMS_ONVIF_PASSWORD \
    --publish 127.0.0.1::8081 "$image" serve --interface eth0 --camera lab,count=32 >/dev/null
while true; do
    lines="$(docker logs "$name" 2>"$scratch/stderr")" ||
        die "docker logs fails: $(cat "$scratch/stderr")"
    # grep -c exits 1 when it counts none, which is no failure.
    cameras="$(grep -cE '^lab-[0-9]+ ' <<<"$lines" || [ $? -eq 1 ])"
    total="$(grep -c . <<<"$lines" || [ $? -eq 1 ])"
    [ "$cameras" -eq 32 ] && [ "$total" -eq 32 ] && break
    running="$(docker inspect --format '{{.State.Running}}' "$name")"
    if [ "$running" != true ] || [ $(($(now_ms) - started)) -ge 10000 ]; then
        docker logs "$name" >&2 || printf 'error: docker logs fails\n' >&2
        die "want 32 lines on standard output within 10 seconds, one a camera:" \
            "there are $total, of which $cameras tell of a camera"
    fi
    sleep 0.2
done
echo "32 lines, in $(($(now_ms) - started)) ms"

log "an ONVIF request without login"
address="$(docker port "$name" 8081/tcp)"
request='<?xml version="1.0"?><s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope"><s:Body>'
request+='<GetSystemDateAndTime xmlns="http://www.onvif.org/ver10/device/wsdl"/></s:Body></s:Envelope>'
reply="$(curl --silent --show-error --max-time 5 --noproxy '*' \
    --header 'Content-Type: application/soap+xml; charset=utf-8' --data "$request" \
    "http://$address/onvif/device_service")" || die "GetSystemDateAndTime is not answered"
grep -q 'GetSystemDateAndTimeResponse' <<<"$reply" ||
    die "GetSystemDateAndTime without login: want its response, got: $reply"
echo "answered on $address"

log "docker stop"
stopping="$(now_ms)"
docker stop "$name" >/dev/null
took=$(($(now_ms) - stopping))
[ "$took" -le 5000 ] || die "docker stop took $took ms, want at most 5000: serve does not end when told to"
status="$(docker inspect --format '{{.State.ExitCode}}' "$name")"
[ "$status" -eq 0 ] || die "serve ended with status $status on docker stop, want 0"
echo "$took ms, status $status"

log "the password is in neither output"
# All of them, those of the end included.
docker logs "$name" >"$scratch/stdout" 2>"$scratch/stderr" ||
    die "docker logs fails: $(cat "$scratch/stderr")"
if grep -qF -- "$password" "$scratch/stdout" "$scratch/stderr"; then
    die "the password is in the output of serve"
fi

log "nothing but the lines on standard output"
# grep -c '' counts every line, an empty one and one without its end too.
total="$(grep -c '' "$scratch/stdout" || [ $? -eq 1 ])"
[ "$total" -eq 32 ] ||
    die "once serve has ended, its standard output has $total lines, want the 32 of the cameras and no more"
echo "$total lines"
docker rm "$name" >/dev/null

log "no password, no start"
docker run --detach --name "$name" "$image" serve --interface eth0 --camera lab >/dev/null
status="$(timeout --foreground 10 docker wait "$name")" || die "serve started without a password"
[ "$status" -ne 0 ] || die "serve exited 0 without a password, want a refusal"
docker logs "$name" >"$scratch/refusal" 2>&1 || die "docker logs fails: $(cat "$scratch/refusal")"
grep -q CAMS_ONVIF_PASSWORD "$scratch/refusal" ||
    die "serve ended without a password for another reason: $(cat "$scratch/refusal")"
echo "status $status"

log "OK"
