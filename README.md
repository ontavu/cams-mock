# cams-mock

A mock ONVIF camera, for [Cams](https://github.com/ontavu/cams).

It stands in for real cameras, with no hardware:

- **in tests**, to exercise Cams' infrastructure from the camera's end;
- **in [Cams' Lab](https://github.com/ontavu/cams/blob/main/LAB.md)**, as the fake cameras
  that its agents discover and drive.

It is a test tool, not a camera: do not expose it to the Internet.

**Status:** the cameras do what Profile S asks: they are found by WS-Discovery, answer the
ONVIF device, media and event services, send events, and stream over RTSP, metadata included.
[What is not there](#what-is-not-there) says the rest. ONVIF's own Device Test Tool has not
been tried on them.

## Running it

One process plays up to 32 cameras. [`ci/image.sh`](ci/image.sh) builds its image,
`cams-mock:local`, and tries it. Without Docker, `go build ./bin/cams-mock` builds the program.

32 cameras with a viewer each take some 35 MB, and 64 MB hold them with all the clients that the
limits allow. `GOGC`, the variable of Go, is 50 unless it is set: more is faster, and takes more.

An illustration, not to be run:

```text
docker run --rm -e CAMS_ONVIF_PASSWORD cams-mock:local serve --interface eth0 \
    --camera home-1-front-door --camera home-1-garden,clip=test,audio=pcmu
```

`-e CAMS_ONVIF_PASSWORD`, without a value, takes the password from the environment of who
runs it, which keeps it off the command line.

Once the cameras can be reached, it prints a line for each on standard output: its name, its
UUID, its ONVIF address and the RTSP address of its first stream. The log is on standard
error, and `docker stop` ends it.

The program takes the same arguments without Docker. It serves on `lo` by default, so
`--interface` names the interface that others reach it by. `cams-mock serve --help` tells
of the other flags. `--debug` has the log tell of each request that is refused, and why;
without it the log starts at `info`.

## The login

Every camera has one account, an Administrator, for ONVIF and RTSP alike:

| Variable | Meaning |
|---|---|
| `CAMS_ONVIF_USER` | its name, `admin` by default |
| `CAMS_ONVIF_PASSWORD` | its password: without one, `serve` refuses to start |

[`--insecure-no-auth`](docs/configuration.md#without-a-login) turns the login off.

## Ports

| Port | Use | Flag |
|---|---|---|
| 8081 to 8112/tcp | ONVIF, and RTSP through HTTP, one for each camera, in order | `--http-port`, the first |
| 8554/tcp | RTSP, all cameras | `--rtsp-port` |
| 8000 and 8001/udp | RTP and RTCP, all cameras | `--rtp-port`, RTP |
| 3702/udp | WS-Discovery, all cameras | none, the standard sets it |

The ONVIF services of a camera are at `/onvif/device_service`, `/onvif/media_service` and
`/onvif/event_service` on its port. Each answers its own operations alone, as on a camera that is
strict: what is sent to another gets the fault `ter:UnknownAction`, which says where to send it,
and a path that is of none of them, nor of a subscription, the HTTP status 404.

`GetStreamUri` gives an `http://` address for RTSP through HTTP, as ONVIF has it. GStreamer
wants the same address with `rtsph://` in its place.

## On your network

- **Names are unique across a deployment.** A camera's UUID is made from its name, so two
  cameras of one name are one camera to their clients, even when two processes play them:
  give `--camera lab,count=4` to two, and both play `lab-1` to `lab-4`.
- **Discovery takes an interface with multicast.** On `lo`, the default, the cameras are
  served and not announced, and the log says so.
- **Discovery does not cross published ports.** A client outside the cameras' network needs
  the ports published under the same numbers, `--advertise` with the host that it reaches
  them by, and the cameras' addresses given to it.
- **An address of 169.254.0.0/16 is announced** when the interface has no other of IPv4.
- **Who can log in to a camera can have it send its events to any address that the mock
  reaches**: that is what ONVIF's `Subscribe` is. So keep it to a network of tests.
- **Discovery has no login**, in the standard itself: whoever is on the same link can answer
  in the place of a camera, or send so many requests that the cameras are not found.

What a client changes in a camera, as its profiles, users or scopes, is lost when the program
ends. The network settings are kept and told until then, and change nothing on the host.

## What is not there

What ONVIF has and the mock has not is answered with the fault `ter:ActionNotSupported`, and no
camera claims it:

- PTZ, imaging, analytics, relay outputs, and sound sent to the camera;
- snapshots and on-screen text (OSD);
- Media2, and so Profile T; recordings, and so Profile G;
- dynamic DNS, zero configuration, the filter of IP addresses, certificates;
- the system's logs, backups and firmware upgrades;
- HTTPS, which `SetNetworkProtocols` refuses to turn on.

Three have another answer:

- streaming by multicast: `GetStreamUri` answers `ter:InvalidStreamSetup`;
- streaming sound alone, which ONVIF would allow: `GetStreamUri` answers `ter:IncompleteConfiguration`;
- WS-Eventing: its `Subscribe` is answered `ter:UnknownAction`. For events, use a pull point or
  the `Subscribe` of WS-BaseNotification.

There is no MPEG-4 nor G.726 either.

## Configuration

A JSON file, `--config`, says what flags cannot: the profiles of a camera, event policies
and clips of your own. [docs/configuration.md](docs/configuration.md) describes it, and has
[the limits](docs/configuration.md#limits) that a client may meet.

## Changing it

[AGENTS.md](AGENTS.md) holds the rules. [`ci/check.sh`](ci/check.sh) runs the checks, and
[`ci/image.sh`](ci/image.sh) those of the image, which need Docker.
[`ci/try-agent.sh`](ci/try-agent.sh) has a real `cams-agent` look for 32 cameras.

## Licence

[AGPL-3.0](LICENSE).
