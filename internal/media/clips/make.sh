#!/usr/bin/env bash
# Makes the clips and the tones that are built into the binary, in the directory
# of this script, over those that are there.
#
#   internal/media/clips/make.sh
#
# Building cams-mock does not need it: what it makes is committed. It takes the
# ffmpeg of the machine, with libx264 and libx265. Where there is none, it runs
# itself in a container of Debian 13 with Docker and the network; the committed
# files came from there. The script goes in and the files come out through pipes,
# since a Docker installed from a snap does not see every directory.
#
# Two runs do not always give the same bytes: with a limit on the bit rate, x264
# depends on the timing of its threads. Commit the clips again only when they have
# to change.
#
# "make.sh --to-stdout" is what the container runs: it installs ffmpeg, and
# writes the files to its standard output as a tar archive.

set -euo pipefail

seconds=10

ff() { ffmpeg -nostdin -hide_banner -loglevel error -y -bitexact "$@"; }

# clip NAME SOURCE: the four files of a clip, from a test source of ffmpeg.
#
# No B-frame, a key frame every second and none at a change of scene: the player
# takes the frames in the order of the file, and joins at a key frame.
clip() {
    local name="$1" source="$2"
    local h264=(-t "$seconds" -pix_fmt yuv420p -c:v libx264 -profile:v main -preset slow -crf 30
        -bf 0 -g 25 -keyint_min 25 -sc_threshold 0)

    ff -f lavfi -i "$source=size=1280x720:rate=25" "${h264[@]}" -maxrate 1500k -bufsize 1500k \
        "$name-h264-720p.mp4"
    ff -f lavfi -i "$source=size=640x360:rate=25" "${h264[@]}" -maxrate 500k -bufsize 500k \
        "$name-h264-360p.mp4"
    ff -f lavfi -i "$source=size=640x360:rate=25" -t "$seconds" -pix_fmt yuv420p \
        -c:v libx265 -crf 30 -tag:v hvc1 \
        -x265-params log-level=error:bframes=0:keyint=25:min-keyint=25:scenecut=0 \
        "$name-h265-360p.mp4"
    # RTP does not carry the Huffman tables of a JPEG (RFC 2435): they have to be
    # the default ones, which are not what ffmpeg takes unless told.
    ff -f lavfi -i "$source=size=640x360:rate=10" -t "$seconds" -pix_fmt yuvj420p \
        -c:v mjpeg -huffman default -q:v 12 "$name-mjpeg-360p.mp4"
}

# tones: one note, in the three audio codecs of a camera.
tones() {
    local note="sine=frequency=440"

    ff -f lavfi -i "$note:sample_rate=16000" -t "$seconds" -ac 1 -c:a aac -b:a 32k tone.mp4
    ff -f lavfi -i "$note:sample_rate=8000" -t "$seconds" -ac 1 -c:a pcm_mulaw -f mulaw tone.ulaw
    ff -f lavfi -i "$note:sample_rate=8000" -t "$seconds" -ac 1 -c:a pcm_alaw -f alaw tone.alaw
}

# make_all: every file, in the current directory.
make_all() {
    local pid pids=()

    ffmpeg -version | sed -n 1p >&2
    clip bars smptehdbars & pids+=("$!")
    clip test testsrc & pids+=("$!")
    clip test2 testsrc2 & pids+=("$!")
    tones & pids+=("$!")
    # One at a time: a bare wait would hide a failure.
    for pid in "${pids[@]}"; do wait "$pid"; done
}

to_stdout() {
    export DEBIAN_FRONTEND=noninteractive
    {
        apt-get update -qq
        apt-get install -y -qq --no-install-recommends ffmpeg
    } </dev/null >/dev/null
    cd "$(mktemp -d)"
    make_all
    tar -cf - -- *
}

# Everything is made aside first: a run that fails leaves the clips as they were.
# scratch is not local: the trap runs when the function is over.
to_this_directory() {
    local script here
    script="$(realpath "${BASH_SOURCE[0]}")"
    here="$(dirname "$script")"
    scratch="$(mktemp -d)"
    trap 'rm -rf "$scratch"' EXIT

    cd "$scratch"
    if command -v ffmpeg >/dev/null; then
        make_all
    else
        docker run --rm --init -i debian:13 bash -s -- --to-stdout <"$script" | tar -xf -
    fi
    chmod 644 -- *
    cp -- * "$here/"
}

# Read in full before it runs, for in the container it comes through a pipe that
# the commands it calls could read from.
main() {
    case "${1-}" in
    '') to_this_directory ;;
    --to-stdout) to_stdout ;;
    *) printf 'usage: make.sh\n' >&2; exit 2 ;;
    esac
}

main "$@"
