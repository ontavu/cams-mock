# cams-mock

A mock ONVIF camera, for [Cams](https://github.com/ontavu/cams).

It stands in for real cameras, with no hardware:

- **in tests**, to exercise Cams' infrastructure from the camera's end;
- **in [Cams' Lab](https://github.com/ontavu/cams/blob/main/LAB.md)**, as the fake cameras
  that its agents discover and drive.

It is a test tool, not a camera: do not expose it to the Internet.

**Status:** not implemented yet.

[AGENTS.md](AGENTS.md) holds the rules for changing it.

## Licence

[AGPL-3.0](LICENSE).
