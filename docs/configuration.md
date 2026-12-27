# Configuration

`serve` takes its cameras from `--camera` flags, from a file given by `--config`, or from
both. The file also says what flags cannot: the profiles of a camera, event policies and
clips of your own.

## The file

It is one JSON object, of at most 1 MiB, with any of `cameras`, `policies` and `clips`.

- A field that is not described here is an error. So is a key given twice in one object,
  letter case aside: `name` and `Name` are one key.
- All of it is checked before anything listens: `serve` says what is wrong, and ends with
  [status](#exit-status) 1 or 2.
- The paths of clips are relative to the directory that `serve` runs in, not to that of the
  file.
- With the image, mount the file and the clips in the container. The program runs as user
  10001, which has to be able to read them, and its directory is `/`.

## Cameras

```json
{
  "cameras": [
    { "name": "home-1-front-door", "events": "front-door" },
    { "name": "home-1-garden", "clip": "test", "audio": "pcmu" },
    { "name": "home-1-garage", "uuid": "00000000-0000-4000-8000-000000000013" },
    { "name": "lab", "count": 4, "clip": "test2", "events": "city-street" }
  ]
}
```

| Field | Meaning | Without it |
|---|---|---|
| `name` | 1 to 63 ASCII letters, digits, `.`, `_` or `-`, the first a letter or a digit | needed |
| `uuid` | the camera's identifier | made from the name |
| `clip` | what it films: `bars`, `test`, `test2`, or a clip of the file | `bars` |
| `events` | its event policy, [below](#event-policies) | `quiet` |
| `audio` | its sound, `pcmu`, `pcma` or `aac` | none |
| `count` | this many cameras alike, `NAME-1` to `NAME-N`, each with its own UUID; not with `uuid` | one, `NAME` |
| `profiles` | its media profiles, [below](#profiles) | from the clip |

`--camera NAME,key=value,...` gives the same fields, but for `profiles`. The cameras of the
file come first, for the ports, then those that only flags name. A flag that names a camera
of the file changes the fields that it gives. Groups are expanded before names are compared:
with the file above, `--camera lab-2,clip=bars` changes one camera of the four, while
`--camera lab,clip=bars` adds a camera called `lab`.

With `audio`, every profile has sound. `aac` plays that of the clip's files when they have
some, and else a built-in tone, which `pcmu` and `pcma` always play. A camera offers the one
that it was given and no other, while Profile S asks G.711 of those that have sound: take
`pcmu` or `pcma` for a client that counts on it.

## Profiles

Without `profiles`, a camera has `main`, the largest picture of its clip in H.264 or H.265,
`sub`, the next one if there is one (at one size, H.264 comes first), and `mjpeg`. With a
built-in clip, those are H.264 at 1280x720 and 640x360, and MJPEG at 640x360. A clip in
MJPEG alone gives a camera that has `mjpeg` alone.

With `profiles`, it has those, and `mjpeg` when none of them is in JPEG, up to 16 in all.
So a profile of yours named `mjpeg` has to be in JPEG, unless another of yours is.
Each has a `name`, a `codec` (`h264`, `h265` or `jpeg`), and the `width` and `height` of a
picture that its clip has in that codec. The built-in clips have `h264` at 1280x720 and
640x360, `h265` at 640x360 and `jpeg` at 640x360. The name is in the address of the stream:
`rtsp://HOST:8554/CAMERA/PROFILE`.

```json
{
  "cameras": [
    { "name": "home-1-hall",
      "profiles": [
        { "name": "full", "codec": "h264", "width": 1280, "height": 720 },
        { "name": "small", "codec": "h265", "width": 640, "height": 360 }
      ] }
  ]
}
```

**H.265 is outside Profile S**, which has no way to describe it: a camera reports such a
profile with the encoding `H265`, the word that cams-agent understands. With a built-in
clip, no camera has H.265 unless a profile asks for it.

## Clips

A clip of your own is a name for a set of MP4 files, one for each variant, and is then used
as a built-in one is.

```json
{
  "clips": {
    "street": [ "clips/street-720p.mp4", "clips/street-360p.mp4" ]
  },
  "cameras": [
    { "name": "home-1-street", "clip": "street", "audio": "aac" }
  ]
}
```

Each file:

- is an MP4 that is not fragmented, of 64 MB at most;
- holds one video track, H.264, H.265 or MJPEG, at most one audio track, in AAC-LC, and no
  other;
- has two frames at least, no B-frame (ffmpeg's `-bf 0`), and starts on a key frame;
- in H.264, is of the Baseline, Main, Extended or High profile;
- in MJPEG, has sides that are multiples of 8, at most 2040, and needs both
  `-pix_fmt yuvj420p` and `-huffman default` from ffmpeg.

The codec, size and rate of a file are read from it. No two files of a clip may have the
same three, and no clip the name of a built-in one. A file that does not fit is refused at
startup, with the reason. It is read into memory once, however many cameras play it.

Profile S asks MJPEG of every camera: when a clip has none, the `mjpeg` profile plays the
built-in `bars`, and the log says so.

## Event policies

A policy says what happens in front of the cameras that have it, and when. It is a function
of the policy, the camera's name and the time: a restart changes nothing of the day, and two
cameras of one policy see different things. A regular beat, `every`, is the exception: all
the cameras of the policy keep it together.

Built in are `quiet`, where nothing happens, `rural-road`, `city-street`, `front-door`, and
`steady`, a vehicle every ten seconds at any hour.
[`builtin.json`](../internal/scene/builtin.json) holds them, written as yours would be; yours
may not take their names.

```json
{
  "policies": {
    "school-gate": {
      "timezone": "Europe/Paris",
      "activities": [
        { "kind": "person", "lasts": ["5s", "20s"],
          "when": [
            { "days": ["mon", "tue", "thu", "fri"], "from": "08:00", "to": "09:00", "per_hour": 240 },
            { "days": ["mon", "tue", "thu", "fri"], "from": "16:00", "to": "17:00", "per_hour": 180 }
          ] },
        { "kind": "digital-input", "lasts": "1s", "when": [ { "every": "30m" } ] }
      ]
    }
  },
  "cameras": [
    { "name": "home-1-gate", "events": "school-gate" }
  ]
}
```

- `timezone`: the zone of the policy's hours; without it, that of `--timezone`, `UTC` by
  default.
- `activities`: what happens, `[]` for nothing. Each has:
  - `kind`: `vehicle`, `person`, `animal`, `motion` or `digital-input`;
  - `lasts`: a duration as `"3s"`, or bounds as `["3s", "8s"]`, from 100ms to 1h;
  - `when`: its windows, one at least, which may not overlap. Outside them it does not
    happen.
- A window has:
  - `days`: those it starts on, among `mon`, `tue`, `wed`, `thu`, `fri`, `sat` and `sun`;
    every day without it;
  - `from` and `to`, as `"HH:MM"`, or neither for all day. It may pass midnight, and
    `"to": "00:00"` ends at midnight;
  - either `per_hour`, how often on average, at random, over 0 and up to 3600, or `every`, a
    regular beat, from 1s to 1h.

A policy has at most 32 activities, and an activity 64 windows. Over a whole policy, at most
3600 activities come an hour, and 32 are under way at once, counting each at its busiest
window and its longest `lasts`.

## Limits

| What | At most | Beyond it |
|---|---|---|
| cameras of a process | 32 | `serve` refuses to start |
| viewers of a camera | 16 | RTSP status 453 |
| viewers in all | 128 | RTSP status 453 |
| RTSP connections in all | 640 | closed at once |
| RTSP connections without a login | 128 | the one that has waited longest is closed |
| web connections to a camera | 32 | wait, as below |
| web connections in all | 256 | wait, as below |
| subscriptions to the events of a camera | 10 | a fault |
| events kept for a subscription | 100 | the oldest is dropped, and the log says so |
| KB in an ONVIF request | 256 | HTTP status 413 |

A `PullMessages` that waits holds a web connection for as long.

Nobody is refused a web connection: a client that finds no place waits for one, and the log
warns of it. A connection on which nothing was asked for half a second gives its place to who
waits. A request sent at that very moment is lost, and the client has to ask again, as with any
server that ends idle connections.

## The login

A `CAMS_ONVIF_USER` longer than 64 characters, that is not in UTF-8 or that has control
characters is refused, and so is a `CAMS_ONVIF_PASSWORD` longer than 128. The error names the
variable, and does not show the password.

## Without a login

`--insecure-no-auth` has every camera accept any request, ONVIF and RTSP alike, from
whoever can reach it; the log warns of it. Leave `CAMS_ONVIF_PASSWORD` unset then: `serve`
refuses the two together. Nothing else turns the login off: without the flag, `serve` refuses to
start without that password.

## Exit status

| Status | When `serve` ends |
|---|---|
| 0 | once it is told to stop, by `SIGTERM` or `SIGINT` |
| 1 | for a clip, a policy, a profile or an interface that is not there or cannot be used, a port that is taken, or a server that fails |
| 2 | when the flags, the file that they name or the login of the environment are refused |

## https

The image holds no root certificates: a push to an `https` consumer fails there until you
mount a file of them and name it in `SSL_CERT_FILE`.
