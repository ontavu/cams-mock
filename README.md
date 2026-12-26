# cams-mock

A mock ONVIF camera, for [Cams](https://github.com/ontavu/cams).

It stands in for real cameras, with no hardware:

- **in tests**, to exercise Cams' infrastructure from the camera's end;
- **in [Cams' Lab](https://github.com/ontavu/cams/blob/main/LAB.md)**, as the fake cameras
  that its agents discover and drive.

It is a test tool, not a camera: do not expose it to the Internet.

## Status

The camera is found, identified and asked for its streams. It streams nothing yet.

| | |
|---|---|
| WS-Discovery | Hello, Bye, and the answer to a Probe, by types and by scopes; no answer to a Resolve |
| Device service | `GetSystemDateAndTime`, `GetCapabilities`, `GetEndpointReference`, `GetDeviceInformation`, `GetScopes` |
| Media service | `GetProfiles`, `GetProfile`: two H.264 profiles, `main` and `sub` |
| Authentication | WS-UsernameToken, digest only; no HTTP Digest yet |
| Everything else | `ter:ActionNotSupported`, `GetStreamUri` included |

It speaks IPv4 for discovery, and plain HTTP for ONVIF.

## Running it

`bin/cams-mock` is the command, and its `--help` lists the flags. What they do not say:

- **The account comes from the environment**, `CAMS_ONVIF_USER` and `CAMS_ONVIF_PASSWORD`,
  under the names cams-agent reads its own from. With no password it refuses to start:
  `--no-auth` is what asks for a camera open to anybody.
- **It is to be found only where it is told to be.** By default it listens on loopback and
  says nothing on any network: a client then has to be given its address, as cams-agent is
  by a configured camera. `--interface` names the one network interface it is found on,
  and `--listen` then needs an address of that interface, or an empty host for all of them.
- **A name makes a camera.** Its UUID is drawn from `--name`, so that the same name is the
  same camera at every run, and two names on a link are two cameras. `--uuid` replaces it.

## Changing it

[AGENTS.md](AGENTS.md) holds the rules, and [`ci/check.sh`](ci/check.sh) the checks.

## Licence

[AGPL-3.0](LICENSE).
