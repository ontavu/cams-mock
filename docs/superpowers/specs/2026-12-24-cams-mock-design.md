# cams-mock: design

A single Go binary that plays several ONVIF cameras at once, for testing
[Cams](https://github.com/ontavu/cams) and for its Lab.

Items marked **(call)** were decided by the author of this document, not by the project's
owner, and are open to correction.

## Why

Cams needs fake cameras, in its tests and in its Lab. Today they come from
`onvif-simulator`, which is cumbersome to deploy: one process and one container per
camera, a JSON file written by a script for each, video clips to encode beforehand, a
default route needed for discovery, and an image built from source at a pinned commit.

`cams-mock` replaces it there. Success is a home of the Lab played by one container
started with a few flags, which a real `cams-agent` discovers, drives and streams.

## Goals

* Up to 32 cameras in one process, compact in memory: the media is shared.
* Profile S in full, on the device side: every mandatory feature, and the conditional
  ones listed under [Profile S](#profile-s). Structured so that Profile T can follow.
* The standards respected: WS-Discovery, ONVIF Core and Media, RTSP, RTP, RTCP.
* The common codecs: H.264, H.265, MJPEG; G.711 and AAC.
* A configurable event generation policy: what each camera "sees", when and how often.
* Pure Go, built with `CGO_ENABLED=0` into one static binary with its clips inside.

## Non-goals

* Encoding or transcoding at run time. What is streamed was encoded beforehand.
* Making the picture match the events. A camera that reports a vehicle still shows its
  clip.
* Profile T, G, M, and the OASIS 1.1 dialect of WS-Discovery.
* Simulated faults (delays, malformed replies). They may come later.
* A graphical or text interface, and persisted state.
* Changing the `cams` repository. Moving the Lab to this tool is a change there, made once
  this one works.

## What would make it a failure

* A deployment that needs a script, a generated file or a state volume.
* Memory that grows with the number of idle cameras beyond the [budget](#memory).
* A build that needs cgo, or ffmpeg.
* A camera that claims what it does not do.

## Constraints

* `AGENTS.md` applies in full: its Go rules, its rules of the mock, its layout and its
  list of ontavu modules.
* Third-party modules: `gortsplib` v5 and `mediacommon` v2 for the streaming, with
  `pion/rtp` that they rest on; `cobra` for the command line, as in `cams-agent`; `etree`
  if XML needs it, as in `go-wsd`. All are MIT or BSD-like, and pure Go.
* `cams-agent` always calls `http://<host:port>/onvif/device_service`. Cameras therefore
  cannot share an HTTP port.

## Approaches

| Approach | For | Against |
|---|---|---|
| **New code on `gortsplib` and `mediacommon`** (chosen) | Sharing and size shape the design from the start; follows our rules; T adds parts. | All of Profile S is ours to write, events included. |
| Reuse the ONVIF code of `onvif-simulator` (MIT, about 8,500 lines) | Profile S coverage sooner. | Built around one camera per process; configuration, media, startup and discovery to rewrite. |
| MediaMTX for the streams, with an ONVIF front of ours | No streaming code. | Two programs to deploy and keep in step, which is the problem to solve. |

The owner chose the first. `onvif-simulator` remains a useful comparison.

## Using it

One command, `cams-mock serve`. Illustration, not to be run:

```text
cams-mock serve --interface eth0 --timezone Europe/Paris \
    --camera home-1-front-door,clip=bars,events=front-door \
    --camera home-1-garden,events=rural-road \
    --camera home-1-garage,uuid=00000000-0000-4000-8000-000000000013
```

| Flag | Meaning | Default |
|---|---|---|
| `--camera NAME[,key=value...]` | A camera, or `count` alike; repeated. Keys: `uuid`, `clip`, `events`, `audio`, `count`. | at least one is required |
| `--interface NAME` | The interface to serve and announce on. | `lo` |
| `--advertise HOST` | The host written in every address the cameras give. | the first address of the interface that is of IPv4 and not link-local, else the first of IPv4, else the first of IPv6 that is not link-local |
| `--http-port N` | The first camera's ONVIF port; the others follow, in order: 8081 to 8112 for 32 cameras. | 8081 |
| `--rtsp-port N` | RTSP, for all cameras. | 8554 |
| `--rtp-port N` | RTP, an even number, for all cameras; RTCP is the next one. | 8000 |
| `--timezone ZONE` | The zone of every camera, and of the policies' hours. | UTC |
| `--config FILE` | The JSON file described below. | none |
| `--insecure-no-auth` | Accept any request without a credential; refused beside `CAMS_ONVIF_PASSWORD`. | off |
| `--debug` | Have the log tell of each request that is refused, and why. | off |

* **The credentials** are `CAMS_ONVIF_USER` (default `admin`) and `CAMS_ONVIF_PASSWORD`,
  from the environment: the names the Lab already gives its agents. They make one
  Administrator, on every camera. Without a password, and without `--insecure-no-auth`,
  the tool refuses to start.
* **The identifier** is a version 5 UUID of the camera's name, in a namespace that is a
  constant of the program and never changes. `uuid=` overrides it, so that the Lab's
  cameras keep theirs. Two cameras with one name or one identifier are refused. Names must
  be unique across a deployment, since equal names give equal identifiers: the
  documentation says so.
* **A process plays 32 cameras at most**, a named constant. One more is refused at startup,
  with a message that says to start a second process.
* **`count=N` stands for N cameras alike (call)**, named `NAME-1` to `NAME-N`, so that 32
  cameras take one flag: `--camera lab,count=32,events=city-street`. Each has its own
  identifier, traffic and place in the clip, since all three come from the name; a larger
  count later changes nothing of the first ones. It is refused together with `uuid`. The
  file takes it too, and groups are expanded before names are compared.
* **Ports are never chosen by the program.** One that is taken stops it, and so does an
  ONVIF range that passes 65535 or runs over the RTSP or RTP ports. Everything is
  validated and bound before the first Hello. The image exposes the ports of 32 cameras.
* **The file (call)** is JSON, as `cams-agent`'s. It takes what flags express badly: event
  policies, a camera's profiles, and clips of the user's. It may also list cameras. A flag
  wins over the file, field by field for a camera of the same name; cameras of the file
  come first, for the ports. An unknown field is an error.
* **On stdout**, once ready, one line per camera: name, UUID, ONVIF address, RTSP address.
  Logs go to stderr.
* **`SIGTERM` or `SIGINT`** sends each camera's Bye, closes the sessions within five
  seconds, and exits.
* **The image** is built by a `Dockerfile` here, from the static binary alone, as an
  unprivileged user. Time zones are embedded in the binary.

Discovery does not cross Docker's port publishing. A client outside the cameras' network
needs `--advertise`, the same port numbers on both sides, and the cameras' addresses given
to it. Inside the Lab nothing is published.

## The parts

| Part | Does | Knows of |
|---|---|---|
| `camera` | The model of one camera: identity, scopes, users, network settings, clock offset, sources, encoder configurations, profiles. The one owner of that state. | nothing else |
| `media` | The library of clips: read once, shared, read-only. Finds a variant by codec, size and rate. | nothing else |
| `stream` | The RTSP server; one player per watched stream; the metadata stream. | `camera`, `media`, `scene`, `events` |
| `scene` | The event policies: what happens in front of a camera, and when. | nothing else |
| `events` | Subscriptions, filters, pull points, push notifications. | `camera`, `scene` |
| `soap` | Envelopes, faults, authentication, access classes, dispatch by operation. | nothing else |
| `web` | The HTTP servers, one for each camera, and what their clients can hold. | nothing else |
| `service/device`, `service/media`, `service/event` | The ONVIF operations, translated to and from the model. | `soap`, `camera`, `events` |
| `discovery` | WS-Discovery for all the cameras. | nothing else |
| `config` | Flags, file and environment, into one validated structure. | `camera` |

All are under `internal/`, with a few small ones that `AGENTS.md` lists; `bin/cams-mock`
wires them.

**How Profile T fits.** A service is a namespace, a path, and a table of operations, each
with its access class and its handler. Media2 is another such table, over the same
`camera` model. The model therefore never uses a type of the Media (ver10) schema: an
encoder configuration holds a codec, a size, a rate, a bitrate and a GOP, H.265 included,
and each service says what it can of it.

## Media

### Clips

* Three patterns, `bars`, `test` and `test2`, each a loop of about ten seconds, with a
  key frame every second and no B-frame.
* Each in H.264 at 1280x720 and 640x360, H.265 at 640x360, and MJPEG at 640x360. One tone
  for audio, in G.711 mu-law, G.711 A-law and AAC. All embedded files together stay under
  10 MB. **(call)**
* They are committed, with the script that makes them with ffmpeg, which nobody needs to
  build the tool.

### Clips of the user's

A clip of the user's is **a name for a set of MP4 files**, one per variant, declared in the
configuration file and then used as a built-in one is. **(call)** Illustration:

```json
{
  "clips": {
    "street": [ "/clips/street-720p.mp4", "/clips/street-360p.mp4" ]
  },
  "cameras": [
    { "name": "home-1-street", "clip": "street", "events": "city-street", "audio": "aac" }
  ]
}
```

* A file holds one video track, H.264, H.265 or MJPEG, and optionally one of AAC. Codec,
  size and rate are read from the file, never declared.
* **The camera's H.264 and H.265 profiles are those its files feed, and no other**: `main`
  is the largest, `sub` the next one when there is one. Were the gap filled with a
  built-in pattern, `cams-agent`, which prefers the smallest H.264 of 360 lines or more,
  would show the pattern rather than the clip.
* **MJPEG comes from a file of the set, or from the built-in `bars`**, since Profile S
  makes it mandatory. The log says at startup when the pattern stands in.
* Naming an H.265 file is asking for H.265: such a camera has the profile without another
  setting.
* `audio=aac` plays the track of the files, or the built-in tone when they have none. The
  G.711 choices always play the tone. Without `audio`, a track is ignored.
* A file is checked at startup, and read into memory once however many cameras play it. It
  is refused if its codec is not supported, or if it has B-frames, does not start on a key
  frame, or exceeds 64 MB.

### Sharing

* The bytes of a clip exist once. Splitting them into frames keeps offsets, not copies.
* **An RTP packet structure is never shared between cameras**: `gortsplib` writes the
  stream's SSRC into the packet it is given. Payloads may be shared, headers are not.
* A player belongs to one profile of one camera, as a stream does. It starts with the
  first viewer and ends with the last. Its position is its own: each camera starts at another
  point of the clip, derived from its name, so that two cameras on one clip differ.
* Timestamps and sequence numbers go on across the end of the loop.
* **`SetSynchronizationPoint`** makes the player jump to the clip's next key frame.
* A slow viewer never slows another: its queue is bounded, and what overflows is dropped
  and counted.

### Streaming

* RTSP over TCP on one port, with a path per camera and profile:
  `rtsp://<host>:8554/<camera>/<profile token>`. RTP over UDP or interleaved, and RTCP
  sender reports, by `gortsplib`. RTSP uses the camera's own users, with digest.
* `GetStreamUri` answers for RTP unicast over UDP, over RTSP, and over RTSP on HTTP. That is
  on the port of the camera's web service, as Media 5.15.1 wants: a client behind a firewall
  needs that port alone. `gortsplib` v5.8.0 knows the tunnel, and also accepts it on the RTSP
  port; the web server hands it the connections that open one.
* Multicast streaming is conditional in Profile S, and not offered: the capabilities say
  so.
* The metadata stream, mandatory in Profile S, is one more media of the session,
  `vnd.onvif.metadata/90000`, present when the profile has a metadata configuration.
  `gortsplib` has no specific support for it, and its generic format serves: tried with 32
  cameras and a viewer each, every packet arrived, over UDP and over TCP.
* That stream carries the objects of the scene, and **the camera's events too, when the
  metadata configuration asks for them** with its `Events` element, through its filter if
  it has one. `SetMetadataConfiguration` is mandatory, so a client may ask, and a setting
  accepted and not honoured is a camera that claims what it does not do. The messages and
  the filters are those of `events`.

### Profiles

By default, with a built-in clip, a camera has three media profiles: `main` (H.264, 720p), `sub` (H.264, 360p)
and `mjpeg` (MJPEG, 360p). Each has a video source and a metadata configuration.

* Setting an encoder configuration picks among the variants that exist, and
  `GetVideoEncoderConfigurationOptions` lists exactly those. Another is refused with the
  fault ONVIF names. Rate and quality limits are accepted within the listed ranges.
* **H.265 is an extra, off by default**: Profile S cannot describe it. A camera given an
  H.265 profile by the file reports the encoding `H265`, the word `cams-agent` already
  understands, and the documentation calls that outside the standard.
* Audio is off by default. `audio=pcmu`, `pcma` or `aac` adds an audio source and an audio
  encoder configuration to each profile, and the audio operations then apply. **(call)**

## Profile S

Every function marked M for devices in the Profile S specification, v1.3:

| Section | Feature | Here |
|---|---|---|
| 7.1 | Authentication | WS-UsernameToken, with nonce and time checked against replay. HTTP Digest too, which is optional but which many clients expect. **(call)** |
| 7.2 to 7.6 | Capabilities, discovery, network, system, users | All |
| 7.7 | Events | Pull points, WS-BaseNotification push, topic and message content filters |
| 7.8, 7.9 | Streaming, MJPEG | All |
| 7.10 to 7.13 | Encoder, profile, source, metadata configuration | All |
| 8.2 | H.264 | All |
| 8.9, 8.11 | Audio, G.711 and AAC | When the camera has audio: the one that it was given |
| 8.14 | NTP | `GetNTP`, `SetNTP`, as settings |

And, from ONVIF Core, `GetServices`, `GetServiceCapabilities` and `GetEndpointReference`,
which `cams-agent` or ordinary clients call.

**Not offered**, and not claimed in the capabilities: MPEG-4 video, PTZ, G.726, multicast
streaming, relay outputs, dynamic DNS, zero configuration, IP address filtering. All are
conditional in Profile S, so a device without them conforms. **(call)**

What the operations that change a device do here:

* **A setting is kept in memory, reported back, and lost when the process stops.** The
  network settings change nothing on the host, nor where the mock listens.
* `SetSystemDateAndTime` moves the camera's own clock, used for its replies, for checking
  authentication and for stamping events. The event policy goes on by the host's clock.
* `SystemReboot` sends a Bye, drops the camera's sessions and subscriptions, refuses
  requests for five seconds, and sends a Hello. Settings survive it.
* `SetSystemFactoryDefault` restores what the configuration said, then reboots.
* The last Administrator cannot be deleted.

## Discovery

* The April 2005 dialect, which ONVIF Core requires, over IPv4, and over IPv6 when the
  interface has it. The sockets come from `go-wsd`'s `wsd/transport`, and are joined on
  the named interface, so that no default route is needed.
* One listener for the whole process. Each camera that matches answers for itself, with
  its own message, after a random delay of up to 500 ms, drawn for each camera. The Hellos
  at startup are spread the same way.
* **32 answers must all fit in the client's socket.** `go-wsd` sends its three copies of a
  Probe before it reads anything, so the answers wait in a buffer of the system's default
  size. On Linux that was measured to keep 92 datagrams of up to 1400 bytes, and only 48
  of 1700. Therefore the copies of one Probe, recognised by their `MessageID`, are answered
  once; an answer is sent twice at most; and with the scopes a camera starts with, it
  stays under 1400 bytes. That makes 64 datagrams for 32 cameras.
* Hello, Bye, Probe and Resolve. Types are `dn:NetworkVideoTransmitter` and `tds:Device`.
  Scopes include `Profile/Streaming`, the name and the hardware, and are matched by the
  rules of the specification.
* On an interface without multicast, the cameras are served and not announced, and the log
  says so at startup.
* `SetDiscoveryMode` to `NonDiscoverable` silences a camera. A change of scopes raises its
  metadata version and sends a Hello.
* Malformed datagrams are dropped. The limit on the rate, for each source address, counts
  Probes and not answers: counting answers would cut a set of 32 cameras short.

## The event generation policy

A policy says what happens in front of a camera. A camera has one, by name; the default is
`quiet`, where nothing does.

### What a client sees

A policy produces **activities**, and one activity shows consistently wherever ONVIF lets
a client look:

| Activity | Motion alarm | Line crossed | Object in the metadata stream |
|---|---|---|---|
| `vehicle` | on, then off | yes | class `Vehicle`, moving across the frame |
| `person` | on, then off | yes | class `Human`, moving across the frame |
| `animal` | on, then off | no | class `Animal`, moving across the frame |
| `motion` | on, then off | no | none |
| `digital-input` | no | no | none; `Device/Trigger/DigitalInput` on, then off |

* The topics are `tns1:VideoSource/MotionAlarm`, `tns1:RuleEngine/LineDetector/Crossed`
  and `tns1:Device/Trigger/DigitalInput`. **Profile S has no event that says "vehicle"**:
  the class is in the metadata stream, and the crossing carries the same object
  identifier. No vendor's topic is invented.
* Motion alarm and digital input are properties: a new subscriber first gets their current
  state, as `Initialized`. Overlapping activities keep the alarm on until the last ends.
* `GetEventProperties` lists only the topics the camera's policy can produce, and the
  motion alarm always.

### How it is written

In the configuration file. Illustration:

```json
{
  "policies": {
    "rural-road": {
      "activities": [
        { "kind": "vehicle", "lasts": ["3s", "8s"],
          "when": [
            { "from": "06:00", "to": "09:00", "per_hour": 20 },
            { "from": "09:00", "to": "21:00", "per_hour": 8 },
            { "from": "21:00", "to": "06:00", "per_hour": 0.5 }
          ] },
        { "kind": "animal", "lasts": ["5s", "30s"],
          "when": [ { "from": "22:00", "to": "05:00", "per_hour": 0.3 } ] },
        { "kind": "person", "lasts": ["10s", "40s"],
          "when": [ { "days": ["sat", "sun"], "from": "10:00", "to": "18:00", "per_hour": 1 } ] }
      ]
    }
  }
}
```

* `per_hour` is an average: activities come at random, as passing cars do. `every`, a
  duration, may stand in its place, for a regular beat.
* A window may cross midnight, and then belongs to the day it starts. Without `days` it is
  every day; without `from` and `to`, all day. Outside every window nothing happens. Two
  windows of one activity that overlap are refused.
* `lasts` is a duration, or a range drawn from uniformly. Rates go up to 3600 an hour, and
  durations from 100 ms to an hour. An activity has at most 64 windows. Over a whole
  policy, counting each activity at its busiest window and its longest `lasts`, at most
  3600 come an hour, and at most 32 are under way at once.
* Hours are those of `--timezone`, or of the policy's own `timezone`.

### The policies built in

`quiet`; `rural-road`, as above; `city-street`, busy by day and never silent; `front-door`,
a few persons a day, with a digital input for the bell; and `steady`, one vehicle every ten
seconds at any hour, for tests that cannot wait for the morning. The file may redefine none
of them, and adds its own beside them. **(call)**

### Chance that can be repeated

What happens is a pure function of the policy, the camera's name and the time. The program
draws each hour of UTC from a generator seeded with the three, and thins the draw by the
rate of the local hour.

* A restart changes nothing of the day, and needs no state.
* Two cameras under one policy see different traffic, and the same camera sees the same on
  every run at the same hour.
* A change of summer time needs no special case.
* A test asks for the activities between two instants, without waiting for them.

### Reaching the subscribers

* One goroutine per camera waits for its next activity. It works with no subscriber, since
  the state of the properties must be right when one comes.
* **Every queue is bounded**: ten subscriptions per camera, and a hundred messages in each.
  The oldest message is dropped first, counted and logged. An event is kept once for all the
  subscriptions of its camera, and written as XML when it is sent: with 32 cameras, 32,000
  messages kept as text would be the largest thing in memory.
* A push consumer that fails five times in a row loses its subscription. Its address comes
  from a request, so only `http` and `https` are taken, redirects are not followed, and a
  call is given five seconds.

`cams-agent` listens to no event today. Until it does, `onvif-cli subscribe`, in our
`onvif` repository, is the client that shows them.

## Memory

* Embedded clips are pages of the binary: the system loads them when they are read, and may
  discard them.
* **An idle camera costs less than 512 KB of heap**, goroutine stacks included, so 32 cost
  less than 16 MB. A test starts one camera, then 32, and fails above that. **(call)**
* A viewer costs about 130 KB, its queue of 64 packets included.
* The target is 32 cameras with one viewer each within 64 MB, which the Lab gives one
  camera today. **(call)** The process takes 31 MB with the cameras, two thirds of it the
  binary and its clips, 35 with the viewers, and 48 once an agent has asked for the profiles
  of all the cameras at once. A test does the same, and fails above 64.
* With all the subscriptions that there may be besides, it was measured at 60 MB. It was up to
  78 with the garbage collector as Go sets it: it now lets half as much garbage wait, unless
  `GOGC` is set.

## Errors and safety

`AGENTS.md` holds the rules. What is particular to this design:

* A client's mistake is answered with the SOAP fault ONVIF names, and logged at debug. A
  failure of ours is a `Receiver` fault, and logged as an error. An operation that is not
  offered gets `ter:ActionNotSupported`, and one sent to the address of another service
  `ter:UnknownAction`.
* If one of the servers fails while running, the process stops with an error: half a set
  of cameras is worse than none.
* What a client can hold is limited: [the table](../../configuration.md#limits) has the
  figures. RTSP sessions are 16 per camera and 128 per process **(call)**: 16 on each of 32
  cameras could hold 50 MB of queues. A datagram has 64 KB at most. XML with a DTD is refused.

## Checking it

* **Units**: the policies over simulated days, daylight saving included; windows and rates;
  scope matching; filters; the wire form of every reply, namespaces included; the parsers
  by fuzzing.
* **End to end, in Go, on loopback**: the `onvif` client drives a camera through every
  operation of Profile S, `gortsplib`'s client plays each codec over UDP and TCP across
  the end of a loop, and 32 cameras are played at once from one clip.
* **Discovery** with `go-wsd`'s client, which must find all 32 cameras with one Probe,
  skipped where there is no multicast.
* **With a real `cams-agent`**, which has to find and take in 32 cameras: `ci/try-agent.sh`.
* **By hand**, before the first release: the ONVIF Device Test Tool for Profile S, if the owner
  has access to it.
* `ci/check.sh` runs all but the last two, and builds with `CGO_ENABLED=0`. A GitHub workflow
  runs it, and `ci/image.sh`, which builds the image and tries it.

## Left to the builder

The order of work, the shape of the packages' interfaces, the XML technique, the exact
figures of `city-street` and `front-door`, and the encoder settings of the clips.
