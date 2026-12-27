# cams-mock

A mock ONVIF camera, as a single Go binary: it answers WS-Discovery and ONVIF requests
the way a camera would, so that ONVIF clients can be tested without hardware. Read
[README.md](README.md) first. This file holds the rules for changing the code.

## Commands

[`ci/check.sh`](ci/check.sh) runs every check that needs no Docker, and is the list of what
is checked. It passes before a change is handed back, and it refuses a run that changed the
working tree. It ends with the tests that were skipped: read them. Add a new check to the
script, never to a CI workflow or a document alone.

Two need Docker: [`ci/image.sh`](ci/image.sh) builds the image and tries it, and
[`ci/try-agent.sh`](ci/try-agent.sh) has a real `cams-agent` find its 32 cameras.
[`internal/media/clips/make.sh`](internal/media/clips/make.sh) makes the built-in clips.

It sets `GOWORK=off`, to build this module alone against tagged versions. Do the same when
running `go` by hand if a `go.work` in a parent directory gets in the way, and never
commit a `go.work`.

The `go` line of `go.mod` is the language floor. Do not raise it past the locally
installed toolchain without intending to: with `GOTOOLCHAIN=auto`, Go then downloads a
toolchain silently on the next build. Where CI or an image pins a Go release, the pins
move together, and the floor stays at or below them.

## Layout

- **`bin/cams-mock/` holds `main`**, and `bin/` is source, not build output: do not
  ignore it in git. `main` only parses flags, wires the parts, and maps errors to an exit
  status.
- **Everything else is under `internal/`**: this is a tool, and nothing imports it.
- **Packages are named for what they do** (`discovery`, `soap`), never `common` or
  `helpers`. Create one when there is code for it, not before.

| Under `internal/` | Holds |
|---|---|
| `camera` | the model of a camera, the one owner of its state |
| `config` | the flags, the file and the environment, into one checked configuration |
| `discovery` | WS-Discovery, for all the cameras |
| `events` | the events of a camera, their filters and their subscriptions |
| `media` | the clips, built in or the user's, split into frames |
| `ns` | the XML namespaces and their prefixes |
| `scene` | the event policies: what happens in front of a camera, and when |
| `service/device`, `service/event`, `service/media` | the ONVIF operations, a package for each service |
| `service/filter` | the filter of events, as two of the services read and write it |
| `service/servicetest` | calls to the services as clients make them, for tests alone |
| `soap` | envelopes, faults, logins, and dispatch to the operations |
| `stream` | RTSP: a server for all, a player for each profile that is watched, the metadata |
| `tz` | the time zones, by name |
| `uuid` | UUIDs, versions 4 and 5 |
| `web` | the HTTP servers, and what their clients can hold |

## Dependencies

The ontavu modules that may be imported, and no other without asking:

| Module | For |
|---|---|
| `github.com/ontavu/cams-go-utils` | `utils`: logging (zerolog), `OnSignals`, `Stopped`, `ExitCode`, `ConstError` |
| `github.com/ontavu/go-swarm` | supervised groups of goroutines |
| `github.com/ontavu/onvif/v2` | ONVIF types; its client, in tests |
| `github.com/ontavu/go-wsd/v2` | WS-Discovery multicast sockets (`wsd/transport`); its client, in tests |

- **Require a tagged version, never a `replace`.** A change to one of these modules is a
  release there first, then `go get <module>@vX.Y.Z` here.
- **`onvif` must be v2.0.2 or later**: v2.0.1 declares another module path.
- **Look in these modules and the standard library before writing a helper or adding a
  third-party module.** A new third-party module needs a reason in the commit message,
  and a licence compatible with the AGPL-3.0.

**`onvif` and `go-wsd` are client libraries, and the mock is the server.**

- `go-wsd` sends Probes and parses the answers. It does not answer a Probe or send a
  Hello or a Bye: that is written here.
- The `...Response` structs of `onvif` are made to be unmarshalled, and many carry no XML
  namespace. Never assume that marshalling one gives a valid reply: assert the namespaces
  on the wire.
- Their clients are the best end-to-end test of the mock, but not the reference. Where a
  client and the specification disagree, the specification wins.

## Design

- **The camera's state is separate from the protocols.** Its identity, profiles and
  settings form a plain model that knows nothing of SOAP, HTTP or UDP. The protocol
  handlers translate to and from it.
- **Interfaces are small, and declared by their consumer.** Return concrete types. No
  interface for a single implementation unless a test needs the seam.
- **Dependencies are passed to constructors.** No mutable global, no `init()` with side
  effects. Clock, randomness and listeners are injected wherever a test needs to control
  them.
- **Behaviour is deterministic.** The same configuration gives the same camera, UUID
  included. A simulated fault (delay, malformed reply, refused login) is asked for
  explicitly, never random by default.
- **What is not implemented says so**, with the SOAP fault ONVIF specifies
  (`ter:ActionNotSupported`), never an empty success.
- **Configuration is validated in full before anything listens.**
- Prefer the simplest code that works. No option or abstraction for a need nobody has.

## Go engineering rules

These are requirements, not preferences. They are the rules of
[cams-agent](https://github.com/ontavu/cams-agent) (its `AGENTS.md`, "Go engineering
rules"), restated here so that this repository stands alone. Where this file is silent on
a point of Go, follow cams-agent's; a rule changed there is changed here.

### The code has to be unit tested

New or modified logic ships with its tests, in the same change.

* Every package has tests. Prefer a narrow interface on the consumer side over a fixture
  that needs a server.
* Anything touching goroutines or channels must also pass `go test -race ./...`.
* Test through the exported API where possible.
* Prefer a table test over a hand-rolled loop, and `t.Fatal` over logging and carrying
  on with a broken fixture.
* When a test's comment and its assertion disagree, the comment usually records the
  intent. Read the implementation before deciding which of the two is the bug.

### Errors are never silently ignored

* No `_ = f()`, no empty `if err != nil {}`, no naked `return` that drops an error. When
  an error truly cannot be acted upon, log it and leave a comment saying why.
* Add context on the way up with `fmt.Errorf("describe: %w", err)`, and only under an
  `if err != nil`: a nil error wrapped with `%w` is a non-nil one, reading
  `describe: %!w(<nil>)`, and `go vet` does not see it. `%v` in place of `%w` severs
  `errors.Is`; and a sentinel is compared with `errors.Is`, never with `==`.
* A failure a caller may branch on wraps a sentinel, a `const` of type
  `utils.ConstError`. cams-agent's own `errkind` is not importable from here.
* `github.com/juju/errors` is not used, directly or through a dependency.
* An error raised inside a goroutine reaches its owner through the group that supervises
  it, not through a log line alone.
* `go vet ./...` must stay clean; it catches the cheapest half of this class.

### No goroutine may leak

Every goroutine has an end that is reachable from the outside.

* A goroutine either takes a `context.Context` and returns when it is done, or belongs
  to an `errgroup.Group` or a `swarm.Swarm` that somebody waits on.
* `swarm.New` and `swarm.NewEnsemble`, from
  [go-swarm](https://github.com/ontavu/go-swarm), are the local idiom for a supervised
  group: they hold the cancel and the `WaitGroup`, and count live members.
* Whoever cancels also waits. A `Cancel()` with no matching `Wait()` lets the process
  tear down while work is still running.
* An owner joins what it started, on every path out: the teardown belongs in a `defer`,
  not at the end of the happy path.
* A library that knows nothing about contexts needs an explicit bridge. A blocked socket
  read is the case here: a watcher closes the socket, or moves its deadline, to release
  it.
* Watch for the deadlock shape where every member of a group waits on a cancellation
  that only that group's own `Wait()` could ever produce.

### A service stops when it is told to

`cams-mock` is meant to run under something that stops it with `SIGTERM`: a container
runtime, a supervisor, a test harness. That signal is the only notice it gets.

* **Trap `syscall.SIGTERM` and `syscall.SIGINT`, and never `os.Kill`.** `os.Kill` is
  `SIGKILL`, which cannot be caught; Go accepts it in `signal.Notify` and ignores it, so
  a binary listing it and `os.Interrupt` handles `SIGINT` alone, and dies undrained on
  `SIGTERM`. `utils.OnSignals` traps the right two.
* On either signal: stop accepting, send the Bye, drain within a deadline, exit.

### No buffer may grow indefinitely

A client is an adversarial producer by default: it floods, stalls, or sends malformed
requests forever.

* Every channel crossing a goroutine boundary is created with an explicit capacity, and
  that capacity is a named constant near the type, not a literal at the call site.
* Every queue has a deliberate policy for being full: drop, or apply back-pressure.
  There is no third choice, and "block forever" is not a policy.
* On a media path, dropping beats blocking. Count the drops and report them.
* Never accumulate per-packet, per-frame or per-request data in a slice or a map that
  nothing prunes.

### Review the local code as a senior Go developer

When reviewing what is already here, apply the judgement of somebody who has operated Go
services, not a linter's.

* Say plainly what is wrong and why it will fail, naming the input or the interleaving
  that breaks it, rather than expressing a general unease.
* Look at concurrency first: races, missed cancellations, unbounded growth, lock
  ordering, a stream that tolerates a single writer being fed from two goroutines.
* Separate what must change from what you would merely prefer, and let the second
  category go.
* Verify a claim against the code before making it. Read the dependency's own source
  when its contract is not obvious.
* Report a pre-existing defect found along the way even when it falls outside the task,
  and say that it is pre-existing.

## Rules of the mock

What being a server on an untrusted network adds to the rules above.

* **No input may cause a panic.** Every datagram and request is hostile until parsed, and
  each parser has a fuzz test.
* **Every size is bounded** by a named constant: HTTP bodies (`http.MaxBytesReader`),
  datagrams, sessions, subscriptions. Every `http.Server` sets its timeouts,
  `ReadHeaderTimeout` included.
* **A malformed multicast datagram is dropped, never answered** (ONVIF Core section
  7.3.6). Replies are rate-limited, so that a forged source address does not make the
  mock an amplifier.
* **It listens on loopback by default**; any other interface is named explicitly.
* **Nothing is made insecure by omission.** No zero value, missing file or empty setting
  disables authentication or TLS: only an option that says so by name.
* **A key is a path, and a camera's password an environment variable**, never a flag's
  value, and neither reaches a log or an error message.
* MD5 and SHA-1 appear only where HTTP Digest, WS-UsernameToken and UUID version 5
  require them.
* Tests need no camera, no Internet and no fixed port: listen on `127.0.0.1:0`. One that
  needs multicast skips, saying why, where there is none.
* Protocol code cites its source in a comment: `ONVIF Core section 7.3.6`.
* A test waits for what it wants to see, never for a time, unless it shows that nothing comes
  or measures while something lasts. It passes on a busy machine and on one processor
  (`GOMAXPROCS=1`). A bound on memory is on what the load does not move.
* A test of what works already is seen to fail once: break the code in a copy.
* A test opens few connections: the kernel keeps each for minutes, in a table for the machine.
* No real camera's credentials, serial number or address in the code or the fixtures.

## Licence header on every `.go` file

This repository is under the AGPL-3.0. Keep the blank line between the notice and
`package`, or Go takes the licence for the package's doc comment.

```go
// Copyright (c) 2022-2024 The authors (see the AUTHORS file)
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as
// published by the Free Software Foundation, either version 3 of the
// License, or (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program.  If not, see <http://www.gnu.org/licenses/>.
```

Never copy code from `cams-hub`, which is proprietary, and never let it import this
module, which would put it under the AGPL.

## Git

- Small commits, each of which builds and passes the tests. The message says why.
- **`Assisted-By: <tool>`, never `Co-Authored-By`.** Work an assistant helped with ends
  its commit message and pull request description with one such line, for example
  `Assisted-By: Claude Code`: the tool, not the model, and no address. Add it once, and
  nothing of the kind in the sources.
- Never move or recreate a pushed tag: the Go checksum database remembers the first one.

## The documents here

* **A Markdown file points to a script, and embeds none.** No fenced block of shell
  commands to copy: put them in a script in the repository, under `ci/` when it is a
  check, and link to it with a line on what it is for. A script can be run, reviewed and
  tested; a copy of it in a document drifts. Naming a command inline, as in `go mod tidy`,
  is fine, and so is a block that is not to be run, such as the licence header above.
* **A script explains itself**: its header says what it does and how to call it. The
  document does not repeat it.
