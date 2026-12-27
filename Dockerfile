# The image of cams-mock: the program alone, on nothing.
#
# ci/image.sh builds it, as cams-mock:local, and tries it.
#
# The program is the entry point, so what follows the image's name on docker run is its
# command line. In a container, serve wants --interface eth0: it serves on lo by default.

# The toolchain. .github/workflows/ci.yml pins this release too: the two move together.
ARG GO_VERSION=1.27.1

FROM golang:${GO_VERSION} AS build

WORKDIR /src

# Never a workspace. .dockerignore keeps go.work out of a directory given as the context,
# but not out of an archive on the standard input, and go refuses to build in a workspace
# that names modules outside the context.
ENV GOWORK=off

# The module graph first, so that a change to the sources does not download it again.
COPY go.mod go.sum ./
RUN go mod download

COPY . .

# CGO_ENABLED=0 makes a static binary, the only kind that runs on an empty image.
# -buildvcs=false: .dockerignore keeps .git out, so there is no revision to stamp, and a
# .git that reached the context could neither change the binary nor fail the build.
# -trimpath keeps the directories of this stage out of the binary.
RUN CGO_ENABLED=0 GOFLAGS=-buildvcs=false go build -trimpath -o /out/cams-mock ./bin/cams-mock

# Nothing at all: no shell, no libc, and no time zones, which are in the binary. No root
# certificates either: a client of https needs SSL_CERT_FILE and a file mounted.
FROM scratch

COPY --from=build /out/cams-mock /cams-mock

# Not root. There is no /etc/passwd, so the numbers are given.
USER 10001:10001

# The ports of 32 cameras: ONVIF, one a camera; RTSP; RTP and RTCP; WS-Discovery.
# EXPOSE says which they are, and publishes none.
EXPOSE 8081-8112 8554 8000-8001/udp 3702/udp

# The JSON form and the full path: there is no shell and no PATH to count on.
ENTRYPOINT ["/cams-mock"]
