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

package stream_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/bluenviron/gortsplib/v5"
	"github.com/bluenviron/gortsplib/v5/pkg/auth"
	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/bluenviron/gortsplib/v5/pkg/conn"
	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/bluenviron/gortsplib/v5/pkg/format/rtph264"
	"github.com/bluenviron/gortsplib/v5/pkg/headers"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"
	"github.com/ontavu/cams-go-utils/utils"
	"github.com/ontavu/cams-mock/internal/camera"
	"github.com/ontavu/cams-mock/internal/events"
	"github.com/ontavu/cams-mock/internal/media"
	"github.com/ontavu/cams-mock/internal/ns"
	"github.com/ontavu/cams-mock/internal/stream"
	"github.com/ontavu/cams-mock/internal/uuid"
	"github.com/pion/rtp"
)

const (
	password = "s3cr3t-pa55word"
	ms       = time.Millisecond

	// patience is how long a test waits for what has to come.
	patience = 10 * time.Second
)

var admin = camera.User{Name: "admin", Password: password, Level: camera.LevelAdministrator}

// printed is what the standard logger gets, from the library.
var printed stream.Lines

func TestMain(m *testing.M) {
	utils.Logger = utils.Logger.Output(&stream.Log)
	log.SetOutput(&printed)
	os.Exit(m.Run())
}

var builtins = sync.OnceValues(func() (*media.Library, error) { return media.NewLibrary(nil) })

func library(t testing.TB) *media.Library {
	t.Helper()
	l, err := builtins()
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func builtin(t testing.TB, name string) *media.Clip {
	t.Helper()
	clip, ok := library(t).Clip(name)
	if !ok {
		t.Fatalf("no clip %s", name)
	}
	return clip
}

// The profiles of the cameras here, by the variants of a built-in clip.
const (
	hd    = "hd"    // H.264, 720p
	sd    = "sd"    // H.264, 360p
	hevc  = "hevc"  // H.265, 360p
	mjpeg = "mjpeg" // 360p
)

var profiles = []string{hd, sd, hevc, mjpeg}

// cameras counts those made, for each to have a name of its own in the log.
var cameras atomic.Int64

// newSource makes a camera that plays a clip, with a tone unless its codec is
// empty. The activities in front of it are those of stream.NewPolicy.
func newSource(t testing.TB, clip *media.Clip, tone media.Codec, activities ...string) stream.Source {
	t.Helper()
	source := stream.Source{Clip: clip}
	spec := camera.Spec{
		Name:     fmt.Sprintf("lab-%d", cameras.Add(1)),
		Host:     "127.0.0.1",
		UUID:     uuid.UUID("0f0e0d0c-0b0a-4908-8706-3f12abcdef01"),
		HTTPPort: 8081,
		RTSPPort: 8554,
		Users:    []camera.User{admin},
		Version:  "v1.2.3",
	}
	for i, track := range clip.Video {
		mode := modeOf(track)
		spec.Modes = append(spec.Modes, mode)
		spec.Profiles = append(spec.Profiles, camera.ProfileSpec{Name: profiles[i], Mode: mode})
	}
	if tone != "" {
		source.Tone = library(t).Tone(tone)
		spec.Audio = audioOf(source.Tone)
	}
	var err error
	if source.Camera, err = camera.New(spec); err != nil {
		t.Fatal(err)
	}
	source.Policy = stream.NewPolicy(t, activities...)
	source.Events = events.New(source.Camera, source.Policy)
	return source
}

// run runs a camera, and its events, until the end of the test.
func run(t testing.TB, source stream.Source) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	var running sync.WaitGroup
	running.Go(func() { source.Camera.Run(ctx) })
	running.Go(func() { source.Events.Run(ctx) })
	t.Cleanup(func() { cancel(); running.Wait() })
}

// setMetadata changes the configuration of the metadata of a camera.
func setMetadata(t testing.TB, source stream.Source, change func(*camera.Metadata)) {
	t.Helper()
	config := source.Camera.MetadataConfigs()[0]
	change(&config)
	if err := source.Camera.SetMetadata(config); err != nil {
		t.Error(err)
	}
}

func withEvents(m *camera.Metadata) { m.Events = true }

func modeOf(track *media.Track) camera.VideoMode {
	mode := camera.VideoMode{Codec: camera.Codec(track.Codec), Width: track.Width, Height: track.Height,
		FPS: track.FPS, GOP: 25}
	if mode.Codec == camera.H264 {
		mode.Profile = "Main" // whatever it is, for the camera wants one
	}
	return mode
}

func audioOf(tone *media.Track) camera.AudioMode {
	return camera.AudioMode{Codec: camera.Codec(tone.Codec), SampleRate: tone.SampleRate, Channels: 1, Bitrate: 64}
}

// retimed is a clip of the first frames of a track, one for each interval.
func retimed(track *media.Track, n int, interval time.Duration) *media.Track {
	other := *track
	other.Frames = slices.Clone(track.Frames[:n])
	for i := range other.Frames {
		other.Frames[i].At = time.Duration(i) * interval
	}
	other.Length = time.Duration(n) * interval
	other.FPS = float64(time.Second) / float64(interval)
	return &other
}

// server is a server that listens on loopback, until the test ends.
type server struct {
	*stream.Server
	host string
}

// setting is how a server is made.
type setting struct {
	stream.Options
	prepare func(*stream.Server) // may be nil
	fails   bool                 // it ends by itself, and the test calls Wait
}

var open = setting{Options: stream.Options{NoAuth: true}}

func serve(t testing.TB, with setting, sources ...stream.Source) *server {
	t.Helper()
	with.Host = "127.0.0.1"
	var err error
	// A port found free may be taken by another test before it is listened on.
	for range 20 {
		with.RTSPPort, with.RTPPort = freePorts(t)
		var s *stream.Server
		if s, err = stream.New(with.Options, sources); err != nil {
			t.Fatal(err)
		}
		if with.prepare != nil {
			with.prepare(s)
		}
		if err = s.Start(); errors.Is(err, syscall.EADDRINUSE) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			s.Close()
			if err := s.Wait(); err != nil && !with.fails {
				t.Errorf("Wait after Close: %v", err)
			}
		})
		return &server{s, net.JoinHostPort(with.Host, strconv.Itoa(with.RTSPPort))}
	}
	t.Fatal(err)
	return nil
}

// freePorts finds a free port of TCP, and an even one of UDP followed by a free
// one.
func freePorts(t testing.TB) (rtsp, rtp int) {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer closeIt(t, ln)
	for range 100 {
		first := listenUDP(t, 0)
		defer closeIt(t, first)
		port := first.LocalAddr().(*net.UDPAddr).Port
		if port%2 != 0 {
			continue
		}
		if second, err := net.ListenPacket("udp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(port+1))); err == nil {
			defer closeIt(t, second)
			return ln.Addr().(*net.TCPAddr).Port, port
		}
	}
	t.Fatal("no two ports of UDP that follow each other")
	return 0, 0
}

func listenUDP(t testing.TB, port int) net.PacketConn {
	t.Helper()
	pc, err := net.ListenPacket("udp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		t.Fatal(err)
	}
	return pc
}

func closeIt(t testing.TB, c io.Closer) {
	t.Helper()
	if err := c.Close(); err != nil {
		t.Error(err)
	}
}

// url is the address of a stream, with the credential of its user.
func (s *server) url(source stream.Source, profile string) string {
	return fmt.Sprintf("rtsp://%s:%s@%s/%s/%s", admin.Name, password, s.host, source.Camera.Name(), profile)
}

func parseURL(t testing.TB, address string) *base.URL {
	t.Helper()
	u, err := base.ParseURL(address)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

// told is what a wait tells when it fails, made at that moment.
type told func() string

func (f told) String() string { return f() }

// eventually waits until a condition is true. What it waits for is a string, or told.
func eventually(t testing.TB, what any, condition func() bool) {
	t.Helper()
	for end := time.Now().Add(patience); !condition(); time.Sleep(ms) {
		if time.Now().After(end) {
			t.Fatalf("not after %v: %v", patience, what)
		}
	}
}

// viewer is a client that plays a stream.
type viewer struct {
	*gortsplib.Client
	t       testing.TB
	desc    *description.Session
	packets []chan *rtp.Packet // of each media
	h264    *rtph264.Decoder   // of the pictures, since the first call of picture
}

func byTCP(c *gortsplib.Client) { c.Protocol = new(gortsplib.ProtocolTCP) }
func byUDP(c *gortsplib.Client) { c.Protocol = new(gortsplib.ProtocolUDP) }

func byHTTP(c *gortsplib.Client) { c.Tunnel = gortsplib.TunnelHTTP }

// tryWatch connects a viewer, which leaves at the end of the test.
func tryWatch(t testing.TB, address string, change ...func(*gortsplib.Client)) (*viewer, error) {
	t.Helper()
	u := parseURL(t, address)
	c := &gortsplib.Client{
		Scheme:            u.Scheme,
		Host:              u.Host,
		OnPacketsLost:     func(n uint64) { t.Errorf("the viewer of %s lost %d packets", u.Path, n) },
		OnDecodeError:     func(err error) { t.Errorf("the viewer of %s: %v", u.Path, err) },
		OnTransportSwitch: func(err error) { t.Errorf("the viewer of %s: %v", u.Path, err) },
	}
	for _, f := range change {
		f(c)
	}
	if err := c.Start(); err != nil {
		return nil, err
	}
	t.Cleanup(c.Close)
	desc, _, err := c.Describe(u)
	if err != nil {
		return nil, fmt.Errorf("DESCRIBE: %w", err)
	}
	if err := c.SetupAll(desc.BaseURL, desc.Medias); err != nil {
		return nil, fmt.Errorf("SETUP: %w", err)
	}
	v := &viewer{Client: c, t: t, desc: desc}
	for _, m := range desc.Medias {
		packets := make(chan *rtp.Packet, 1<<14)
		v.packets = append(v.packets, packets)
		c.OnPacketRTP(m, m.Formats[0], func(p *rtp.Packet) { packets <- p })
	}
	if _, err := c.Play(nil); err != nil {
		return nil, fmt.Errorf("PLAY: %w", err)
	}
	return v, nil
}

func watch(t testing.TB, address string, change ...func(*gortsplib.Client)) *viewer {
	t.Helper()
	v, err := tryWatch(t, address, change...)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// next is the next packet of a media.
func (v *viewer) next(media int) *rtp.Packet {
	v.t.Helper()
	select {
	case p := <-v.packets[media]:
		return p
	case <-time.After(patience):
		v.t.Fatalf("no packet of media %d in %v", media, patience)
		return nil
	}
}

// ended waits until the server ends the session.
func (v *viewer) ended() {
	v.t.Helper()
	ended := make(chan error, 1)
	go func() { ended <- v.Wait() }()
	select {
	case <-ended:
	case <-time.After(patience):
		v.t.Fatalf("the session goes on after %v", patience)
	}
}

// picture is the next whole picture of H.264, without the parameter sets.
func (v *viewer) picture() (units, params [][]byte, timestamp uint32) {
	v.t.Helper()
	if v.h264 == nil {
		var err error
		if v.h264, err = v.desc.Medias[0].Formats[0].(*format.H264).CreateDecoder(); err != nil {
			v.t.Fatal(err)
		}
		// The session may begin in the middle of a picture.
		for !v.next(0).Marker {
		}
	}
	for {
		p := v.next(0)
		units, err := v.h264.Decode(p)
		if err != nil {
			continue
		}
		first := slices.IndexFunc(units, func(u []byte) bool {
			kind := h264.NALUType(u[0] & 0x1f)
			return kind != h264.NALUTypeSPS && kind != h264.NALUTypePPS
		})
		return units[first:], units[:first], p.Timestamp
	}
}

// place finds a picture that is once in the track, and gives its number and its
// timestamp.
func (v *viewer) place(track *media.Track) (frame int, timestamp uint32) {
	v.t.Helper()
	for {
		units, _, timestamp := v.picture()
		var found []int
		for i := range track.Frames {
			if slices.EqualFunc(units, unitsOf(v.t, track.Payload(i)), bytes.Equal) {
				found = append(found, i)
			}
		}
		if len(found) == 0 {
			v.t.Fatal("a picture that is not in the clip")
		}
		if len(found) == 1 {
			return found[0], timestamp
		}
	}
}

func unitsOf(t testing.TB, payload []byte) [][]byte {
	t.Helper()
	var units h264.AVCC
	if err := units.Unmarshal(payload); err != nil {
		t.Fatal(err)
	}
	return units
}

// raw is a connection that says what a test wants, one request after the other.
type raw struct {
	net.Conn
	t       testing.TB
	conn    *conn.Conn
	seq     int
	session string
	login   *auth.Sender             // nil without a credential
	frames  []*base.InterleavedFrame // read while waiting for a response
}

func dial(t testing.TB, s *server) *raw {
	t.Helper()
	c, err := net.Dial("tcp4", s.host)
	if err != nil {
		t.Fatal(err)
	}
	return rawOn(t, c)
}

// rawOn is a connection that a test has, until it ends.
func rawOn(t testing.TB, c net.Conn) *raw {
	t.Helper()
	t.Cleanup(func() {
		if err := c.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			t.Error(err)
		}
	})
	if err := c.SetDeadline(time.Now().Add(patience)); err != nil {
		t.Error(err)
	}
	return &raw{Conn: c, t: t, conn: conn.NewConn(bufio.NewReader(c), c)}
}

// unseen is dial for those whose way to the server does not matter: by a pair of sockets that
// are not of TCP, of which the server is handed one as the web does. The system keeps each
// connection of TCP for two minutes after its end, in a table that all the machine shares.
//
// The server holds only so many that it has not taken: whoever makes many, and needs all of
// them, waits for an answer on each.
func unseen(t testing.TB, s *server) *raw {
	t.Helper()
	c, err := pair(s)
	if err != nil {
		t.Fatal(err)
	}
	return rawOn(t, c)
}

// pair is unseen for whoever makes them without end, from any goroutine: the caller closes
// the connection, and nothing else holds it.
func pair(s *server) (net.Conn, error) {
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		return nil, os.NewSyscallError("socketpair", err)
	}
	for _, fd := range fds {
		syscall.CloseOnExec(fd) // which macOS cannot ask of Socketpair
	}
	var ends [2]net.Conn
	for i, fd := range fds {
		file := os.NewFile(uintptr(fd), "socketpair")
		end, failed := net.FileConn(file) // which takes a copy
		ends[i], err = end, errors.Join(err, failed, file.Close())
	}
	if err != nil {
		for _, end := range ends {
			if end != nil {
				err = errors.Join(err, end.Close())
			}
		}
		return nil, err
	}
	s.Hand(ofTCP(ends[1]))
	return ends[0], nil
}

// ofTCP has a connection say that it is of TCP, as one of a web does: the library takes no other.
func ofTCP(c net.Conn) net.Conn {
	return fromOnePort{c, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5000}}
}

func (r *raw) try(method base.Method, address string, header base.Header) (*base.Response, error) {
	r.t.Helper()
	r.seq++
	req := &base.Request{Method: method, URL: parseURL(r.t, address), Header: base.Header{
		"CSeq": {strconv.Itoa(r.seq)},
	}}
	if r.session != "" {
		req.Header["Session"] = base.HeaderValue{r.session}
	}
	for k, v := range header {
		req.Header[k] = v
	}
	if r.login != nil {
		r.login.AddAuthorization(req)
	}
	if err := r.conn.WriteRequest(req); err != nil {
		return nil, err
	}
	for {
		what, err := r.conn.Read()
		if err != nil {
			return nil, err
		}
		switch what := what.(type) {
		case *base.Response:
			var session headers.Session
			if v, ok := what.Header["Session"]; ok {
				if err := session.Unmarshal(v); err != nil {
					r.t.Fatal(err)
				}
				r.session = session.Session
			}
			return what, nil
		case *base.InterleavedFrame:
			r.keep(what)
		}
	}
}

func (r *raw) keep(f *base.InterleavedFrame) {
	r.frames = append(r.frames, &base.InterleavedFrame{Channel: f.Channel, Payload: slices.Clone(f.Payload)})
}

// frame is the next frame of a channel.
func (r *raw) frame(channel int) []byte {
	r.t.Helper()
	for {
		for i, f := range r.frames {
			if f.Channel == channel {
				r.frames = slices.Delete(r.frames, i, i+1)
				return f.Payload
			}
		}
		f, err := r.conn.ReadInterleavedFrame()
		if err != nil {
			r.t.Fatal(err)
		}
		r.keep(f)
	}
}

// do makes a request that has to be answered with a status.
func (r *raw) do(want base.StatusCode, method base.Method, address string, header base.Header) *base.Response {
	r.t.Helper()
	res, err := r.try(method, address, header)
	if err != nil {
		r.t.Fatalf("%s: %v", method, err)
	}
	if res.StatusCode != want {
		r.t.Fatalf("%s: status %d, want %d", method, res.StatusCode, want)
	}
	return res
}

func interleaved(track int) base.Header {
	return base.Header{"Transport": {fmt.Sprintf("RTP/AVP/TCP;unicast;interleaved=%d-%d", 2*track, 2*track+1)}}
}

// setup asks for a track of a stream, by TCP.
func (r *raw) setup(want base.StatusCode, address string, track int) *base.Response {
	r.t.Helper()
	return r.do(want, base.Setup, fmt.Sprintf("%s/trackID=%d", address, track), interleaved(track))
}

// authenticate has the requests that follow carry a credential.
func (r *raw) authenticate(address, name, password string) {
	r.t.Helper()
	res := r.do(base.StatusUnauthorized, base.Describe, address, nil)
	r.login = &auth.Sender{WWWAuth: res.Header["WWW-Authenticate"], User: name, Pass: password}
	if err := r.login.Initialize(); err != nil {
		r.t.Fatal(err)
	}
}

// closed fails the test unless the server closes the connection.
func (r *raw) closed() {
	r.t.Helper()
	if _, err := io.Copy(io.Discard, r.Conn); err != nil && !errors.Is(err, syscall.ECONNRESET) {
		r.t.Errorf("the connection stays open: %v", err)
	}
}

// sinceEpoch is a time as the server counts it.
func sinceEpoch(t time.Time) time.Duration { return time.Duration(t.UnixNano()) }

// ticks is a time in units of the clock of the pictures, 90 kHz.
func ticks(d time.Duration) uint32 {
	return uint32(int64(d/time.Second)*90000 + int64(d%time.Second)*90000/int64(time.Second))
}

// watchBefore has a viewer see the end of a loop, a second after the server starts,
// or later when the machine is too slow for that. It gives the first packet, and
// when the loop ends.
func watchBefore(t *testing.T, source stream.Source, profile string, transport func(*gortsplib.Client)) (
	v *viewer, first *rtp.Packet, loop time.Duration) {
	t.Helper()
	for wait := time.Second; wait <= 8*time.Second; wait *= 2 {
		loop = sinceEpoch(time.Now()) + wait
		s := serve(t, setting{Options: stream.Options{
			Offset: func(string) time.Duration { return -loop },
		}}, source)
		v = watch(t, s.url(source, profile), transport)
		first = v.next(0)
		if int32(ticks(loop)-first.Timestamp) >= 0 {
			return v, first, loop
		}
		v.Close()
	}
	t.Fatal("the first packet comes after the end of the loop, however late that is")
	return nil, nil, 0
}

func TestPlayAcrossTheLoop(t *testing.T) {
	clip := builtin(t, "test")
	for _, test := range []struct {
		profile string
		step    uint32
	}{{sd, 3600}, {hevc, 3600}, {mjpeg, 9000}} {
		for name, transport := range map[string]func(*gortsplib.Client){"UDP": byUDP, "TCP": byTCP} {
			t.Run(test.profile+" by "+name, func(t *testing.T) {
				t.Parallel()
				v, first, loop := watchBefore(t, newSource(t, clip, ""), test.profile, transport)
				start := clip.Video[slices.Index(profiles, test.profile)].Payload(0)
				looped := false
				for last := first; int32(last.Timestamp-ticks(loop)) < 90000/2; {
					p := v.next(0)
					// The end of the first picture, in the last of its packets.
					if d := int32(p.Timestamp - ticks(loop)); p.Marker && d >= -1 && d <= 1 {
						looped = bytes.Contains(start, p.Payload[len(p.Payload)-16:])
					}
					if p.SequenceNumber != last.SequenceNumber+1 {
						t.Fatalf("sequence number %d after %d", p.SequenceNumber, last.SequenceNumber)
					}
					if d := p.Timestamp - last.Timestamp; d != 0 && (d < test.step-1 || d > test.step+1) {
						t.Fatalf("a step of %d ticks, want %d", int32(d), test.step)
					}
					last = p
				}
				if !looped {
					t.Error("the clip does not begin again when it is due to")
				}
			})
		}
	}
}

// A viewer can begin at any key frame, with the SDP or without it.
func TestParameterSetsReachTheViewer(t *testing.T) {
	t.Parallel()
	clip := builtin(t, "test")
	source := newSource(t, clip, "")
	s := serve(t, open, source)
	for i, profile := range []string{hd, sd} {
		v := watch(t, s.url(source, profile), byTCP)
		f, ok := v.desc.Medias[0].Formats[0].(*format.H264)
		if !ok || f.PayloadTyp != 96 || f.PacketizationMode != 1 {
			t.Fatalf("%s: format %v", profile, v.desc.Medias[0].Formats[0])
		}
		want := clip.Video[i].Params
		if !bytes.Equal(f.SPS, want[0]) || !bytes.Equal(f.PPS, want[1]) {
			t.Errorf("%s: the SDP has other parameter sets than the clip", profile)
		}
		for {
			units, params, _ := v.picture()
			if key := h264.IsRandomAccess(units); key != (len(params) > 0) {
				t.Fatalf("%s: %d parameter sets, key frame: %v", profile, len(params), key)
			} else if !key {
				continue
			}
			if !slices.EqualFunc(params, want, bytes.Equal) {
				t.Errorf("%s: a key frame has other parameter sets than the clip", profile)
			}
			break
		}
	}
	v := watch(t, s.url(source, hevc), byTCP)
	f, want := v.desc.Medias[0].Formats[0].(*format.H265), clip.Video[2].Params
	if f.PayloadTyp != 96 || !slices.EqualFunc([][]byte{f.VPS, f.SPS, f.PPS}, want, bytes.Equal) {
		t.Errorf("H.265: payload type %d, or other parameter sets than the clip", f.PayloadTyp)
	}
}

func TestSound(t *testing.T) {
	for _, test := range []struct {
		codec       media.Codec
		payloadType uint8
		clock       int
		step        uint32
		sdp         string
	}{
		{media.PCMU, 0, 8000, 160, "a=rtpmap:0 PCMU/8000\r\n"},
		{media.PCMA, 8, 8000, 160, "a=rtpmap:8 PCMA/8000\r\n"},
		{media.AAC, 97, 16000, 1024, "a=rtpmap:97 mpeg4-generic/16000/1\r\n"},
	} {
		t.Run(string(test.codec), func(t *testing.T) {
			t.Parallel()
			source := newSource(t, builtin(t, "bars"), test.codec)
			now := sinceEpoch(time.Now()) // the start of the loop, for its end to be far
			s := serve(t, setting{Options: stream.Options{
				NoAuth: true,
				Offset: func(string) time.Duration { return -now },
			}}, source)
			v := watch(t, s.url(source, sd), byTCP)
			if len(v.desc.Medias) != 3 || v.desc.Medias[1].Type != description.MediaTypeAudio {
				t.Fatalf("medias %v, want a video, an audio and the metadata", v.desc.Medias)
			}
			f := v.desc.Medias[1].Formats[0]
			if f.PayloadType() != test.payloadType || f.ClockRate() != test.clock {
				t.Errorf("%s of type %d, want %d at %d Hz", f.RTPMap(), f.PayloadType(), test.payloadType, test.clock)
			}
			// The client above knows the types of RFC 3551 without the words of the SDP.
			sdp := dial(t, s).do(base.StatusOK, base.Describe, s.url(source, sd), nil).Body
			if !strings.Contains(string(sdp), test.sdp) {
				t.Errorf("the SDP has no %q:\n%s", test.sdp, sdp)
			}
			for last, n := v.next(1), 0; n < 5; n++ {
				p := v.next(1)
				if d := p.Timestamp - last.Timestamp; d != test.step {
					t.Errorf("a step of %d ticks, want %d", d, test.step)
				}
				if !holds(source.Tone, p.Payload) {
					t.Error("a packet of another sound")
				}
				last = p
			}
			v.next(0)

			if err := source.Camera.Detach(hd, camera.SlotAudioEncoder); err != nil {
				t.Fatal(err)
			}
			if v := watch(t, s.url(source, hd), byTCP); len(v.desc.Medias) != 2 {
				t.Errorf("medias %v without an audio encoder, want the video and the metadata", v.desc.Medias)
			}
		})
	}
	t.Run("none", func(t *testing.T) {
		t.Parallel()
		source := newSource(t, builtin(t, "bars"), "")
		if v := watch(t, serve(t, open, source).url(source, sd), byTCP); len(v.desc.Medias) != 2 {
			t.Errorf("medias %v, want the video and the metadata", v.desc.Medias)
		}
	})
}

// holds tells whether a packet ends with a frame of a track.
func holds(track *media.Track, packet []byte) bool {
	for i := range track.Frames {
		if bytes.HasSuffix(packet, track.Payload(i)) {
			return true
		}
	}
	return false
}

// A clip of the user's has a sound shorter than its picture: silence follows it.
func TestSoundOfTheClip(t *testing.T) {
	t.Parallel()
	clip := *builtin(t, "bars")
	clip.Audio = retimed(library(t).Tone(media.PCMU), 5, 20*ms)
	source := newSource(t, &clip, media.PCMU)
	source.Tone = clip.Audio
	v, _, loop := watchBefore(t, source, sd, byTCP)
	for int32(v.next(0).Timestamp-ticks(loop)) < 90000/2 {
	}
	if n := len(v.packets[1]); n != 5 {
		t.Errorf("%d packets of sound in half a second, want 5", n)
	}
}

func TestThroughHTTP(t *testing.T) {
	t.Parallel()
	source := newSource(t, builtin(t, "test"), media.PCMU)
	s := serve(t, setting{}, source)
	v := watch(t, s.url(source, sd), byHTTP)
	for range 10 {
		v.next(0)
		v.next(1)
	}
	// It holds two connections of TCP.
	eventually(t, "two connections counted", func() bool { return s.Connections() == 2 })
	v.Close()
	eventually(t, "no connection counted", func() bool { return s.Connections() == 0 })
}

func TestLogin(t *testing.T) {
	t.Parallel()
	source := newSource(t, builtin(t, "test"), media.PCMU)
	guest := camera.User{Name: "guest", Password: "gu3st-pa55", Level: camera.LevelUser}
	if err := source.Camera.CreateUsers([]camera.User{guest}); err != nil {
		t.Fatal(err)
	}
	s := serve(t, setting{}, source)
	address := s.url(source, sd)

	// Without a credential, the connection stays open for one: with digest and
	// MD5 alone, ONVIF Core section 5.12.1.
	r := dial(t, s)
	r.setup(base.StatusUnauthorized, address, 0)
	challenges := r.do(base.StatusUnauthorized, base.Describe, address, nil).Header["WWW-Authenticate"]
	if len(challenges) != 1 {
		t.Fatalf("challenges %v, want one", challenges)
	}
	var challenge headers.Authenticate
	if err := challenge.Unmarshal(challenges); err != nil {
		t.Fatal(err)
	}
	if challenge.Method != headers.AuthMethodDigest || challenge.Nonce == "" ||
		challenge.Algorithm == nil || *challenge.Algorithm != headers.AuthAlgorithmMD5 {
		t.Errorf("challenge %v, want a digest of MD5 with a nonce", challenges)
	}

	for _, user := range []camera.User{admin, guest} {
		r := dial(t, s)
		r.authenticate(address, user.Name, user.Password)
		r.do(base.StatusOK, base.Describe, address, nil)
		r.setup(base.StatusOK, address, 0)
		// Each SETUP needs the credential.
		login := r.login
		r.login = nil
		r.setup(base.StatusUnauthorized, address, 1)
		r.login = login
		r.setup(base.StatusOK, address, 1)
		r.do(base.StatusOK, base.Play, address, nil)
		r.frame(0)
	}
	for _, user := range []camera.User{
		{Name: admin.Name, Password: "wrong"},
		{Name: admin.Name},
		{Name: admin.Name, Password: guest.Password},
		{Name: "stranger", Password: password},
		{Name: "nobody"}, // the name that stands in for an unknown one
	} {
		r := dial(t, s)
		r.authenticate(address, user.Name, user.Password)
		r.do(base.StatusUnauthorized, base.Describe, address, nil)
		r.closed()
		r = dial(t, s)
		r.authenticate(address, user.Name, user.Password)
		r.setup(base.StatusUnauthorized, address, 0)
		r.closed()
	}
	basic := headers.Authorization{Method: headers.AuthMethodBasic, Username: admin.Name, BasicPass: password}
	dial(t, s).do(base.StatusUnauthorized, base.Describe, address, base.Header{"Authorization": basic.Marshal()})

	free := serve(t, open, source)
	watch(t, "rtsp://"+free.host+"/"+source.Camera.Name()+"/"+sd, byTCP).next(0)
}

// In the order of the checks: what is asked for that nobody offers, the camera,
// whether it is up, the credential, the profile.
func TestRefusals(t *testing.T) {
	t.Parallel()
	up, down := newSource(t, builtin(t, "test"), ""), newSource(t, builtin(t, "test"), "")
	down.Camera.Reboot() // for ever, since nobody runs it
	if _, err := up.Camera.CreateProfile("empty", "empty"); err != nil {
		t.Fatal(err)
	}
	s := serve(t, setting{}, up, down)
	name := up.Camera.Name()
	backChannel := base.Header{"Require": {"www.onvif.org/ver20/backchannel"}}
	for _, test := range []struct {
		path   string
		login  bool
		header base.Header
		want   base.StatusCode
	}{
		{"/nobody/sd", false, backChannel, base.StatusOptionNotSupported},
		{"/" + name + "/sd", true, backChannel, base.StatusOptionNotSupported},
		{"/nobody/sd", false, nil, base.StatusNotFound},
		{"/", false, nil, base.StatusNotFound},
		{"/" + name, false, nil, base.StatusNotFound},
		{"//" + name + "/sd", false, nil, base.StatusNotFound},
		{"//" + name, false, nil, base.StatusNotFound},
		{"/" + name + "/sd/more", false, nil, base.StatusNotFound},
		{"/" + down.Camera.Name() + "/sd", false, nil, base.StatusServiceUnavailable},
		{"/" + down.Camera.Name() + "/sd", true, nil, base.StatusServiceUnavailable},
		{"/" + name + "/nothing", false, nil, base.StatusUnauthorized},
		{"/" + name + "/nothing", true, nil, base.StatusNotFound},
		{"/" + name + "/empty", true, nil, base.StatusNotFound},
		{"/" + name + "/sd", true, nil, base.StatusOK},
		{"/" + name + "/sd?profile=nothing", true, nil, base.StatusOK},
	} {
		for _, method := range []base.Method{base.Describe, base.Setup} {
			r := dial(t, s)
			if test.login {
				r.authenticate(s.url(up, sd), admin.Name, password)
			}
			header := base.Header{}
			for k, v := range test.header {
				header[k] = v
			}
			address := "rtsp://" + s.host + test.path
			if method == base.Setup {
				address += "/trackID=0"
				header["Transport"] = interleaved(0)["Transport"]
			}
			res := r.do(test.want, method, address, header)
			if got := res.Header["Unsupported"]; !slices.Equal(got, test.header["Require"]) {
				t.Errorf("%s %s: Unsupported is %v", method, test.path, got)
			}
			// The connection stays open.
			r.login = nil
			r.do(base.StatusNotFound, base.Describe, "rtsp://"+s.host+"/nobody/sd", nil)
		}
	}
	// It may go down once a request is let in.
	if status := s.Open(down.Camera.Name(), sd); status != base.StatusServiceUnavailable {
		t.Errorf("the stream of a camera that is down: status %d, want 503", status)
	}
	if its, all := s.Sessions(down.Camera.Name()); its != 0 || all > 4 {
		t.Errorf("%d sessions of the camera that is down, %d of all, want 4 at most", its, all)
	}
}

func TestSessionsOfACamera(t *testing.T) {
	t.Parallel()
	source := newSource(t, builtin(t, "bars"), media.PCMU)
	s := serve(t, open, source)
	address := s.url(source, sd)
	var sessions []*raw
	for range stream.MaxSessionsPerCamera {
		r := dial(t, s)
		r.setup(base.StatusOK, address, 0)
		sessions = append(sessions, r)
	}
	late := dial(t, s)
	late.setup(base.StatusNotEnoughBandwidth, address, 0)
	late.setup(base.StatusNotEnoughBandwidth, s.url(source, hd), 0)
	late.setup(base.StatusNotFound, s.url(source, "nothing"), 0)
	late.do(base.StatusOK, base.Describe, address, nil)
	sessions[3].setup(base.StatusOK, address, 1) // the limits are for new sessions

	leave := []func(){
		func() { sessions[0].do(base.StatusOK, base.Teardown, address, nil) },
		func() { closeIt(t, sessions[1].Conn) }, // no TEARDOWN: as if it was cut
		func() {
			sessions[2].do(base.StatusOK, base.Play, address, nil)
			closeIt(t, sessions[2].Conn)
		},
	}
	for i, f := range leave {
		f()
		eventually(t, "a place for another", func() bool {
			res, err := late.try(base.Setup, address+"/trackID=0", interleaved(0))
			if err != nil {
				t.Fatal(err)
			}
			return res.StatusCode == base.StatusOK
		})
		late = dial(t, s)
		late.setup(base.StatusNotEnoughBandwidth, address, 0)
		if its, all := s.Sessions(source.Camera.Name()); its != stream.MaxSessionsPerCamera || all != its {
			t.Errorf("after %d left: %d sessions of the camera, %d of all", i+1, its, all)
		}
	}
}

// RFC 2326 section 3.4: a session may be that of two connections. When the
// library refuses what was granted, for there is no such track, it closes one of
// them alone.
func TestSessionOfTwoConnections(t *testing.T) {
	t.Parallel()
	source, other := newSource(t, builtin(t, "bars"), ""), newSource(t, builtin(t, "bars"), "")
	s := serve(t, open, source, other)
	one, two := dial(t, s), dial(t, s)
	one.setup(base.StatusNotFound, s.url(source, "nothing"), 0)
	two.session = one.session
	two.setup(base.StatusNotFound, s.url(source, "nothing"), 0)
	one.setup(base.StatusBadRequest, s.url(source, sd), 9)
	one.closed()

	two.setup(base.StatusNotFound, s.url(source, "nothing"), 0)
	two.setup(base.StatusOK, s.url(other, sd), 0)
	if its, all := s.Sessions(source.Camera.Name()); its != 0 || all != 1 {
		t.Errorf("%d sessions of the camera that nobody watches, %d of all, want 0 and 1", its, all)
	}
	if its, _ := s.Sessions(other.Camera.Name()); its != 1 {
		t.Errorf("%d sessions of the other camera, want 1", its)
	}
	two.do(base.StatusOK, base.Teardown, s.url(other, sd), nil)
	eventually(t, "the place given back", func() bool { _, all := s.Sessions(other.Camera.Name()); return all == 0 })
}

func TestSessionsOfTheProcess(t *testing.T) {
	t.Parallel()
	var sources []stream.Source
	for range stream.MaxSessions/stream.MaxSessionsPerCamera + 1 {
		sources = append(sources, newSource(t, builtin(t, "bars"), ""))
	}
	s := serve(t, open, sources...)
	// All are there before one of them asks for anything.
	var all []*raw
	for range stream.MaxSessions {
		all = append(all, dial(t, s))
	}
	eventually(t, "every connection counted", func() bool { return s.Newcomers() == stream.MaxSessions })
	for i, r := range all {
		r.setup(base.StatusOK, s.url(sources[i/stream.MaxSessionsPerCamera], mjpeg), 0)
	}
	idle := sources[len(sources)-1]
	late := dial(t, s)
	late.setup(base.StatusNotEnoughBandwidth, s.url(idle, mjpeg), 0)
	closeIt(t, all[0].Conn)
	eventually(t, "a place for another", func() bool {
		res, err := late.try(base.Setup, s.url(idle, mjpeg)+"/trackID=0", interleaved(0))
		if err != nil {
			t.Fatal(err)
		}
		return res.StatusCode == base.StatusOK
	})
}

// RFC 2326 section 1.1: the session is not that of a connection. By UDP, a
// viewer whose connection is cut keeps its place until it times out.
func TestCutViewerByUDP(t *testing.T) {
	t.Parallel()
	source := newSource(t, builtin(t, "bars"), "")
	with := open
	with.prepare = func(s *stream.Server) { s.SetIdleTimeout(time.Second) }
	s := serve(t, with, source)
	name := source.Camera.Name()

	pc := listenUDP(t, 0)
	defer closeIt(t, pc)
	port := pc.LocalAddr().(*net.UDPAddr).Port
	r := dial(t, s)
	r.do(base.StatusOK, base.Setup, s.url(source, sd)+"/trackID=0", base.Header{
		"Transport": {fmt.Sprintf("RTP/AVP;unicast;client_port=%d-%d", port, port+1)},
	})
	r.do(base.StatusOK, base.Play, s.url(source, sd), nil)
	closeIt(t, r.Conn)
	eventually(t, "the connection closed", func() bool { return s.Connections() == 0 })
	if its, _ := s.Sessions(name); its != 1 || !s.Playing(name, sd) {
		t.Errorf("%d sessions once the connection is cut, playing: %v", its, s.Playing(name, sd))
	}
	eventually(t, "the place given back", func() bool {
		its, _ := s.Sessions(name)
		return its == 0 && !s.Playing(name, sd)
	})
}

// refusals gives the lines of the log on connections refused, and their number.
func refusals() (lines int, refused uint64) {
	for _, line := range stream.Log.Of("") {
		if strings.Contains(line.Message, "connections refused") {
			lines++
			refused += line.Count
		}
	}
	return lines, refused
}

// Not parallel, nor those below: they read lines of the log that are of no camera.
func TestConnections(t *testing.T) {
	source := newSource(t, builtin(t, "bars"), "")
	s := serve(t, open, source)
	address := s.url(source, sd)
	before, already := refusals()
	var all []*raw
	for range stream.MaxConnections {
		r := unseen(t, s)
		r.do(base.StatusOK, base.Describe, address, nil)
		all = append(all, r)
	}
	if n := s.Connections(); n != stream.MaxConnections {
		t.Errorf("%d connections counted, want %d", n, stream.MaxConnections)
	}
	if n := s.Newcomers(); n != 0 {
		t.Errorf("%d connections of those who were let in count as newcomers", n)
	}
	for range 10 {
		dial(t, s).closed()
	}
	if lines, _ := refusals(); lines-before != 1 {
		t.Errorf("%d lines in the log for 10 connections refused, want 1", lines-before)
	}
	for _, r := range all {
		r.do(base.StatusOK, base.Describe, address, nil)
	}
	s.NextLine()
	closeIt(t, all[0].Conn)
	eventually(t, "a place for another", func() bool { return s.Connections() < stream.MaxConnections })
	dial(t, s).do(base.StatusOK, base.Describe, address, nil)
	eventually(t, "the others in the log", func() bool { _, refused := refusals(); return refused-already == 10 })
}

// Who has no password holds no place that a viewer needs. Of those who have not
// logged in, the one that has waited longest makes room.
func TestNewcomers(t *testing.T) {
	source := newSource(t, builtin(t, "bars"), "")
	s := serve(t, setting{}, source)
	address := s.url(source, sd)
	before, _ := refusals()
	known := dial(t, s)
	known.authenticate(address, admin.Name, password)
	known.do(base.StatusOK, base.Describe, address, nil)

	var waiting []*raw
	for i := range stream.MaxNewcomers {
		r := dial(t, s)
		switch i % 3 { // the first says nothing
		case 1:
			r.do(base.StatusOK, base.Options, address, nil)
		case 2:
			r.do(base.StatusUnauthorized, base.Describe, address, nil)
		}
		waiting = append(waiting, r)
		eventually(t, "a newcomer counted", func() bool { return s.Newcomers() == i+1 })
	}
	late := watch(t, s.url(source, sd), byTCP)
	late.next(0)
	waiting[0].closed()
	eventually(t, "its place given back", func() bool { return s.Connections() == stream.MaxNewcomers+1 })
	for _, r := range waiting[1:] {
		r.do(base.StatusOK, base.Options, address, nil)
	}

	for range 2 * stream.MaxNewcomers {
		unseen(t, s).do(base.StatusOK, base.Options, address, nil)
	}
	for _, r := range waiting[1:] {
		r.closed()
	}
	known.do(base.StatusOK, base.Describe, address, nil)
	for range len(late.packets[0]) + 1 {
		late.next(0)
	}
	if n := s.Newcomers(); n > stream.MaxNewcomers {
		t.Errorf("%d newcomers, want %d at most", n, stream.MaxNewcomers)
	}
	if lines, _ := refusals(); lines-before != 1 {
		t.Errorf("%d lines in the log for those that made room, want 1 in ten seconds", lines-before)
	}
}

// freesPort has a connection leave its port at once when it is closed. The system would
// keep it for a minute, and has 28,000 for all that runs on the machine.
func freesPort(t testing.TB, c net.Conn) {
	t.Helper()
	if err := c.(*net.TCPConn).SetLinger(0); err != nil {
		t.Error(err)
	}
}

// roomIn has others come, which close all the newcomers before them. Nothing of these
// is left, sooner than the library ends them by itself.
func roomIn(t *testing.T, s *server, goroutines int) {
	t.Helper()
	const soon = 3 * time.Second
	start := time.Now()
	var others []*raw
	// On a busy machine, one that was there before may be noted after the first of these.
	for range stream.MaxNewcomers + 32 {
		r := unseen(t, s)
		r.do(base.StatusOK, base.Options, "rtsp://"+s.host, nil)
		others = append(others, r)
	}
	for _, r := range others {
		closeIt(t, r.Conn)
	}
	eventually(t, "nothing left", func() bool {
		return s.Connections() == 0 && s.Newcomers() == 0 && runtime.NumGoroutine() <= goroutines
	})
	if d := time.Since(start); d > soon {
		t.Errorf("they make room after %v", d)
	}
}

// The oldest newcomer may be one half of a tunnel. The library has it wait five
// seconds for the other, and does not read it meanwhile.
func TestNewcomerThatIsHalfATunnel(t *testing.T) {
	source := newSource(t, builtin(t, "bars"), "")
	s := serve(t, setting{}, source)
	idle := runtime.NumGoroutine()
	for name, half := range map[string]string{"GET": tunnelGet, "POST": tunnelPost} {
		r := dial(t, s)
		send(t, r.Conn, half)
		if _, err := io.ReadFull(r.Conn, make([]byte, len("HTTP/1.1 200"))); err != nil {
			t.Fatal(name, err)
		}
		roomIn(t, s, idle)
		r.closed()
	}
	get, _ := openTunnel(t, s, func(text string) []string { return []string{text} },
		base64.StdEncoding.EncodeToString([]byte("OPTIONS * RTSP/1.0\r\nCSeq: 1\r\n\r\n")))
	if _, err := get.conn.ReadResponse(); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the two halves gone", func() bool { return s.Newcomers() == 1 })
	roomIn(t, s, idle)
	get.closed()
}

// busy is a listener that counts what is done with its connections.
type busy struct {
	net.Listener
	read         atomic.Int64 // bytes
	begun, ended atomic.Int64 // writes
}

type busyConn struct {
	*net.TCPConn
	of *busy
}

func (b *busy) listen(s *stream.Server) {
	s.SetListen(func(network, address string) (net.Listener, error) {
		var err error
		b.Listener, err = net.Listen(network, address)
		return b, err
	})
}

func (b *busy) Accept() (net.Conn, error) {
	c, err := b.Listener.Accept()
	if err != nil {
		return nil, err
	}
	tcp := c.(*net.TCPConn)
	return busyConn{tcp, b}, tcp.SetWriteBuffer(4 << 10)
}

func (c busyConn) Read(b []byte) (int, error) {
	n, err := c.TCPConn.Read(b)
	c.of.read.Add(int64(n))
	return n, err
}

func (c busyConn) Write(b []byte) (int, error) {
	c.of.begun.Add(1)
	defer c.of.ended.Add(1)
	return c.TCPConn.Write(b)
}

// silence has clients come who read none of their answers: the library then waits ten
// seconds to write one.
func silence(t *testing.T, s *server, b *busy, clients int64) {
	t.Helper()
	// The buffer is set before the connection is made, for the system to hold little.
	dialer := net.Dialer{Control: func(_, _ string, c syscall.RawConn) error {
		var failed error
		err := c.Control(func(fd uintptr) {
			failed = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_RCVBUF, 4<<10)
		})
		return errors.Join(err, failed)
	}}
	for range clients {
		c, err := dialer.Dial("tcp4", s.host)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { closeIt(t, c) })
		send(t, c, strings.Repeat("OPTIONS * RTSP/1.0\r\nCSeq: 1\r\n\r\n", 500))
	}
	eventually(t, "every answer waiting", func() bool {
		ended := b.ended.Load()
		time.Sleep(20 * ms)
		return b.begun.Load()-ended == clients && b.ended.Load() == ended
	})
}

// They make room at once all the same.
func TestNewcomersWhoReadNothing(t *testing.T) {
	b := &busy{}
	s := serve(t, setting{prepare: b.listen}, newSource(t, builtin(t, "bars"), ""))
	idle := runtime.NumGoroutine()
	silence(t, s, b, stream.MaxNewcomers)
	roomIn(t, s, idle)
}

// Docker kills a container that takes ten seconds to end.
func TestCloseWithClientsWhoReadNothing(t *testing.T) {
	source := newSource(t, builtin(t, "bars"), "")
	before := runtime.NumGoroutine()
	b := &busy{}
	s := serve(t, setting{prepare: b.listen}, source)
	silence(t, s, b, 50)
	start := time.Now()
	s.Close()
	if d := time.Since(start); d > time.Second {
		t.Errorf("Close takes %v", d)
	}
	if err := s.Wait(); err != nil {
		t.Errorf("Wait after Close: %v", err)
	}
	if n := s.Connections(); n != 0 {
		t.Errorf("%d connections once the server is closed", n)
	}
	eventually(t, "no goroutine left", func() bool { return runtime.NumGoroutine() <= before })
}

// Connections come without end while each viewer logs in: with -race, some are closed as
// they log in, or as the two halves of their tunnel are joined. For the race detector, and
// for what is left behind. One who has logged in plays on. Not parallel: the others would
// be slowed.
func TestNewcomersAllAtOnce(t *testing.T) {
	source := newSource(t, builtin(t, "bars"), "")
	s := serve(t, setting{}, source)
	on := front(t, s)
	idle := runtime.NumGoroutine()
	address := s.url(source, sd)
	known := watch(t, address, byTCP)
	// Four viewers come at a time, beside goroutines that open connections until the last has
	// come. What these hold is few files for the system, and more than may be newcomers.
	const floods, held, viewers = 16, 16, 3
	done := make(chan struct{})
	var flood sync.WaitGroup
	for range floods {
		flood.Go(func() {
			var last []net.Conn
			defer func() {
				for _, c := range last {
					closeIt(t, c)
				}
			}()
			for {
				select {
				case <-done:
					return
				default:
				}
				runtime.Gosched() // for the logins to go on, on few processors too
				// It waits for no answer: some are dropped, and none is needed.
				c, err := pair(s)
				if err != nil {
					t.Error(err)
					return
				}
				if last = append(last, c); len(last) > held {
					closeIt(t, last[0])
					last = last[1:]
				}
			}
		})
	}
	var in, out atomic.Int32
	t.Run("viewers", func(t *testing.T) {
		for name, by := range map[string]struct {
			address   string
			transport func(*gortsplib.Client)
		}{
			"TCP": {address, byTCP}, "UDP": {address, byUDP}, "HTTP": {address, byHTTP},
			"HTTP by the web": {on.url(source, sd), byHTTP},
		} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				for i := range viewers {
					v, err := tryWatch(t, by.address, by.transport)
					if err != nil {
						out.Add(1)
						continue
					}
					in.Add(1)
					if i%2 == 0 {
						v.next(0)
					}
					v.Close()
				}
			})
		}
	})
	close(done)
	flood.Wait()
	t.Logf("%d viewers were let in, %d were not", in.Load(), out.Load())
	for range len(known.packets[0]) + 1 {
		known.next(0)
	}
	known.Close()
	roomIn(t, s, idle) // for half a tunnel may be left
	if _, sessions := s.Sessions(source.Camera.Name()); sessions != 0 {
		t.Errorf("%d sessions left", sessions)
	}
}

// heapBeforeLogin bounds the memory of all those who have no password. There are 128 of
// them. Each holds 128 KB for a body that it announces, and 60 KB more: the headers that
// fit in the 16 KB that it may send, and the map, the session and the buffers of the
// library. The most measured was 23.5 MB, in tunnels, for 127 clients: by proportion, 128
// would hold 23.7.
const heapBeforeLogin = 25 << 20

// settledHeap gives the heap in use, once it is the same twice and a condition holds.
func settledHeap(t *testing.T, what any, condition func() bool) (heap int) {
	t.Helper()
	eventually(t, what, func() bool {
		last := heap
		time.Sleep(20 * ms)
		runtime.GC()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		heap = int(m.HeapAlloc)
		return condition() && heap == last
	})
	return heap
}

func always() bool { return true }

// announced is a request with the largest body that the library makes room for, of which
// it sends one byte, and with headers whose values have a size.
func announced(headers, value int) string {
	var b strings.Builder
	b.WriteString("DESCRIBE rtsp://lab/lab/sd RTSP/1.0\r\nCSeq: 1\r\nContent-Length: 131072\r\n")
	for i := range headers {
		fmt.Fprintf(&b, "%d:%s\r\n", i, strings.Repeat("x", value))
	}
	return b.String() + "\r\nx"
}

func TestMemoryBeforeLogin(t *testing.T) {
	source := newSource(t, builtin(t, "bars"), "")
	// Who is refused a SETUP has a session. The library keeps 255 headers of a request.
	const setup = "SETUP rtsp://lab/lab/sd/trackID=0 RTSP/1.0\r\nCSeq: 1\r\n" +
		"Transport: RTP/AVP/TCP;unicast;interleaved=0-1\r\n\r\n"
	inTunnel := []string{tunnelGet, tunnelPost + base64.StdEncoding.EncodeToString([]byte(setup+announced(253, 41)))}
	for _, test := range []struct {
		name    string
		clients int
		sent    []string // on a connection each
		byWeb   bool
	}{
		{"a body", 2 * stream.MaxNewcomers, []string{announced(0, 0)}, false},
		{"16 KB and a body", stream.MaxNewcomers, []string{setup + announced(253, 58)}, false},
		{"16 KB and a body, in a tunnel", stream.MaxNewcomers, inTunnel, false},
		{"16 KB and a body, in a tunnel by the web", stream.MaxNewcomers, inTunnel, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			b := &busy{}
			s := serve(t, setting{prepare: b.listen}, source)
			to := s
			if test.byWeb {
				to = front(t, s)
			}
			before := settledHeap(t, "a heap that does not change", always)
			sent := 0
			read := func() bool { return test.byWeb || int(b.read.Load()) == sent } // b does not see the web
			// The two halves of a tunnel are two newcomers until they are joined, then one.
			joined := func() bool { return s.Connections() == s.Newcomers()*len(test.sent) }
			state := told(func() string {
				var m runtime.MemStats
				runtime.ReadMemStats(&m)
				return fmt.Sprintf("all read and joined: read %t, %d newcomers, %d connections, %d KB of heap",
					read(), s.Newcomers(), s.Connections(), m.HeapAlloc>>10)
			})
			for i := range test.clients {
				var first net.Conn
				for _, text := range test.sent {
					c, err := net.Dial("tcp4", to.host) // without the buffer of a raw
					if err != nil {
						t.Fatal(err)
					}
					freesPort(t, c)
					t.Cleanup(func() { closeIt(t, c) })
					send(t, c, text)
					sent += len(text)
					if first == nil {
						first = c
					}
				}
				if test.byWeb {
					answeredInTunnel(t, first)
				}
				// Before one of them makes room for another. A tunnel takes two places more
				// until its halves are joined: the next one would then close three clients
				// for it, not two.
				if i%16 == 0 || len(test.sent) > 1 {
					eventually(t, state, func() bool { return read() && joined() })
				}
			}
			held := settledHeap(t, state, func() bool {
				return read() && s.Newcomers() >= stream.MaxNewcomers-2 && joined()
			}) - before
			t.Logf("%d clients hold %d KB of heap", s.Newcomers(), held>>10)
			if held > heapBeforeLogin {
				t.Errorf("%d clients without a login hold %d KB of heap, want %d at most",
					s.Newcomers(), held>>10, heapBeforeLogin>>10)
			}
		})
	}
}

// answeredInTunnel waits, on the GET of a tunnel, for an answer to its first request: the two
// halves are joined then, wherever they came by.
func answeredInTunnel(t testing.TB, get net.Conn) {
	t.Helper()
	if err := get.SetReadDeadline(time.Now().Add(patience)); err != nil {
		t.Fatal(err)
	}
	in := bufio.NewReader(get)
	if _, err := http.ReadResponse(in, nil); err != nil {
		t.Fatal(err)
	}
	if err := new(base.Response).Unmarshal(in); err != nil {
		t.Fatal(err)
	}
}

// The library would keep 640 KB of a request, beside its body.
func TestMemoryOfLongRequests(t *testing.T) {
	b := &busy{}
	s := serve(t, setting{prepare: b.listen}, newSource(t, builtin(t, "bars"), ""))
	before := settledHeap(t, "a heap that does not change", always)
	text := announced(253, 2040)
	for range stream.MaxNewcomers {
		c := dial(t, s)
		if _, err := io.WriteString(c, text); err != nil && !errors.Is(err, syscall.ECONNRESET) && !errors.Is(err, syscall.EPIPE) {
			t.Fatal(err)
		}
	}
	held := settledHeap(t, "a heap that does not change", func() bool {
		return s.Connections() == 0 || int(b.read.Load()) == stream.MaxNewcomers*len(text)
	}) - before
	if held > heapBeforeLogin {
		t.Errorf("%d clients without a login hold %d KB of heap, want %d at most", s.Newcomers(), held>>10, heapBeforeLogin>>10)
	}
}

// Linux would let the buffer of a connection grow to 4 MB for a viewer who
// stops reading.
func TestWriteBufferIsBounded(t *testing.T) {
	t.Parallel()
	accepted := make(chan net.Conn, 3)
	with := open
	with.prepare = func(s *stream.Server) {
		s.SetListen(func(network, address string) (net.Listener, error) {
			ln, err := net.Listen(network, address)
			return spy{ln, accepted}, err
		})
	}
	source := newSource(t, builtin(t, "bars"), "")
	s := serve(t, with, source)
	on := behind(t, s.Server, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.Tunnel(elsewhere).ServeHTTP(hijacked{w, accepted}, r)
	}))
	for name, connect := range map[string]func() *raw{
		"TCP":              func() *raw { return dial(t, s) },
		"HTTP":             func() *raw { get, _ := openTunnel(t, s, whole, ""); return get },
		"HTTP, by the web": func() *raw { get, _ := openTunnel(t, on, whole, ""); return get },
	} {
		r := connect()
		r.do(base.StatusOK, base.Describe, s.url(source, sd), nil)
		reference := r.Conn.(*net.TCPConn)
		if err := reference.SetWriteBuffer(256 << 10); err != nil {
			t.Fatal(err)
		}
		if len(accepted) == 0 {
			t.Errorf("no connection by %s", name)
		}
		for len(accepted) > 0 {
			if got, want := writeBuffer(t, (<-accepted).(*net.TCPConn)), writeBuffer(t, reference); got != want {
				t.Errorf("by %s, a write buffer of %d bytes, want %d", name, got, want)
			}
		}
	}
}

// hijacked shows the connections that a handler takes from the web, as spy does.
type hijacked struct {
	http.ResponseWriter
	taken chan net.Conn
}

func (h hijacked) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	c, buffer, err := http.NewResponseController(h.ResponseWriter).Hijack()
	if err == nil {
		h.taken <- c.(interface{ NetConn() net.Conn }).NetConn()
	}
	return c, buffer, err
}

// spy is a listener that shows the connections it accepts.
type spy struct {
	net.Listener
	accepted chan net.Conn
}

func (l spy) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err == nil {
		l.accepted <- c
	}
	return c, err
}

func writeBuffer(t testing.TB, c *net.TCPConn) (size int) {
	t.Helper()
	fd, err := c.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var failed error
	if err := fd.Control(func(fd uintptr) {
		size, failed = syscall.GetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_SNDBUF)
	}); err != nil || failed != nil {
		t.Fatal(err, failed)
	}
	return size
}

func TestPositions(t *testing.T) {
	t.Parallel()
	clip := builtin(t, "test")
	one, other := newSource(t, clip, ""), newSource(t, clip, "")
	track := clip.Video[1]
	// How far a viewer is from another, in ticks: zero when they saw the same
	// clip from the same start.
	const loop = 10 * 90000
	apart := func(a, b *viewer) uint32 {
		i, when := a.place(track)
		j, then := b.place(track)
		media := int64(ticks(track.Frames[j].At)) - int64(ticks(track.Frames[i].At))
		return uint32(((int64(int32(then-when))-media)%loop + loop) % loop)
	}
	const near = 90 // a millisecond
	s := serve(t, setting{}, one, other)
	a, b := watch(t, s.url(one, sd), byTCP), watch(t, s.url(other, sd), byTCP)
	if d := apart(a, b); d < near || d > loop-near {
		t.Errorf("two cameras are at the same position, %d ticks apart", d)
	}
	restarted := serve(t, setting{}, one)
	if d := apart(a, watch(t, restarted.url(one, sd), byTCP)); d > near && d < loop-near {
		t.Errorf("a camera is %d ticks away after a restart", d)
	}
}

func TestSynchronize(t *testing.T) {
	t.Parallel()
	source := newSource(t, builtin(t, "test"), media.AAC)
	now := sinceEpoch(time.Now()) // the start of the loops, for their ends to be far
	s := serve(t, setting{Options: stream.Options{
		NoAuth: true,
		Offset: func(string) time.Duration { return -now },
	}}, source)
	name := source.Camera.Name()
	dial(t, s).do(base.StatusOK, base.Describe, s.url(source, sd), nil)
	s.Synchronize(name, sd) // nobody watches
	s.Synchronize(name, "nothing")
	s.Synchronize("nobody", sd)
	v := watch(t, s.url(source, sd), byTCP)
	key := func(limit int) {
		t.Helper()
		for range limit {
			if units, _, _ := v.picture(); h264.IsRandomAccess(units) {
				return
			}
		}
		t.Fatalf("no key frame in %d pictures", limit)
	}
	key(30)
	// The next one is over 20 pictures away. A jump of 24, as from here, would
	// last 15 frames of the tone, and hide that it jumps too.
	v.picture()
	v.picture()
	s.Synchronize(name, sd)
	key(4)
	key(30)
	// A tone is not the sound of the picture, and goes on.
	for last := v.next(1); len(v.packets[1]) > 0; {
		p := v.next(1)
		if d := p.Timestamp - last.Timestamp; d != 1024 {
			t.Errorf("a step of %d ticks in the tone, want 1024", int32(d))
		}
		last = p
	}
}

// fast is a clip of 1500 packets a second, in which a loss comes soon. Its last
// two variants differ by their rate.
func fast(t testing.TB) *media.Clip {
	t.Helper()
	clip := *builtin(t, "test2")
	jpeg := clip.Video[3]
	clip.Video = []*media.Track{clip.Video[0], clip.Video[1], retimed(jpeg, 100, 8*ms), retimed(jpeg, 100, 7*ms)}
	return &clip
}

// stuck is a viewer who asks for a stream, and reads nothing of it.
func stuck(t testing.TB, s *server, address string) *raw {
	t.Helper()
	r := dial(t, s)
	if err := r.Conn.(*net.TCPConn).SetReadBuffer(4 << 10); err != nil {
		t.Fatal(err)
	}
	r.setup(base.StatusOK, address, 0)
	r.do(base.StatusOK, base.Play, address, nil)
	return r
}

func losses(source stream.Source) (lines int, lost uint64) {
	for _, line := range stream.Log.Of(source.Camera.Name()) {
		if line.Level == "warn" {
			lines++
			lost += line.Count
		}
	}
	return lines, lost
}

// sessionEnded waits until the log tells the end of the session of a client.
func sessionEnded(t testing.TB, source stream.Source, client *raw) {
	t.Helper()
	eventually(t, "the end of the session in the log", func() bool {
		return slices.ContainsFunc(stream.Log.Of(source.Camera.Name()), func(l stream.Line) bool {
			return l.Address == client.LocalAddr().String() && strings.Contains(l.Message, "ended")
		})
	})
}

func smallBuffers(s *stream.Server) { s.SetWriteBuffer(4 << 10) }

// Who does not read loses packets, and another goes on receiving meanwhile. That one
// may lose some too, on a machine that is busy.
func TestSlowViewer(t *testing.T) {
	t.Parallel()
	source := newSource(t, fast(t), "")
	with := open
	with.prepare = smallBuffers
	s := serve(t, with, source)
	address := s.url(source, mjpeg)
	var missed atomic.Uint64 // by the good one
	good := watch(t, address, byTCP, func(c *gortsplib.Client) {
		c.OnPacketsLost = func(n uint64) { missed.Add(n) }
	})
	slow := stuck(t, s, address)
	eventually(t, "the loss in the log", func() bool { lines, _ := losses(source); return lines > 0 })

	// The player needs no lock of ours: a change of the camera would else wait for it,
	// and it for the change.
	see := func(n int) {
		for range n {
			good.next(0)
		}
	}
	see(len(good.packets[0]))
	s.Locked(func() { see(500) })

	if lines, _ := losses(source); lines != 1 {
		t.Errorf("%d lines in the log, want 1 in ten seconds", lines)
	}
	closeIt(t, slow.Conn)
	sessionEnded(t, source, slow)
	if lines, lost := losses(source); lines != 2 || lost < missed.Load()+100 {
		t.Errorf("%d packets lost in %d lines of the log, %d of them by who reads, want 100 more in 2",
			lost, lines, missed.Load())
	}
}

// The losses of a viewer are not told each time another one leaves.
func TestLossesOfAnother(t *testing.T) {
	t.Parallel()
	source := newSource(t, fast(t), "")
	with := open
	with.prepare = smallBuffers
	s := serve(t, with, source)
	address := s.url(source, mjpeg)
	stuck(t, s, address)
	eventually(t, "the loss in the log", func() bool { lines, _ := losses(source); return lines > 0 })
	for range 5 {
		eventually(t, "a loss since", func() bool { return s.Losses(source.Camera.Name()) > 0 })
		r := dial(t, s)
		r.setup(base.StatusOK, address, 0)
		r.do(base.StatusOK, base.Teardown, address, nil)
		sessionEnded(t, source, r)
	}
	if lines, _ := losses(source); lines != 1 {
		t.Errorf("%d lines in the log, want 1 in ten seconds", lines)
	}
}

// gate is a listener whose connections write nothing while a test holds the lock.
type gate struct {
	net.Listener
	sync.Mutex
	packets int // of RTP, written on all the connections
}

type gated struct {
	net.Conn
	*gate
}

func (g *gate) Accept() (net.Conn, error) {
	c, err := g.Listener.Accept()
	return gated{c, g}, err
}

func (c gated) Write(b []byte) (int, error) {
	c.Lock()
	defer c.Unlock()
	if b[0] == base.InterleavedFrameMagicByte && b[1] == 0 {
		c.packets++
	}
	return c.Conn.Write(b)
}

// A viewer who does not read is owed QueueSize packets, and the one that is being
// written.
func TestQueue(t *testing.T) {
	t.Parallel()
	for range 5 {
		queued, ok := owed(t)
		if !ok {
			continue
		}
		// The queue may have been full before the first of them was taken out of it.
		if queued != stream.QueueSize+1 && queued != stream.QueueSize {
			t.Errorf("%d packets before the first that is lost, want %d and one", queued, stream.QueueSize)
		}
		return
	}
	t.Fatal("a viewer who reads loses packets, however often it is tried")
}

// owed counts the packets that a viewer gets from when nothing more is written to it,
// before the first that is lost. It fails on a machine so busy that some were lost
// already.
func owed(t *testing.T) (queued int, ok bool) {
	t.Helper()
	g := &gate{}
	with := open
	with.prepare = func(s *stream.Server) {
		s.SetListen(func(network, address string) (net.Listener, error) {
			var err error
			g.Listener, err = net.Listen(network, address)
			return g, err
		})
	}
	source := newSource(t, fast(t), "")
	s := serve(t, with, source)
	r := dial(t, s)
	r.setup(base.StatusOK, s.url(source, mjpeg), 0)
	r.do(base.StatusOK, base.Play, s.url(source, mjpeg), nil)
	next := func() uint16 {
		var p rtp.Packet
		if err := p.Unmarshal(r.frame(0)); err != nil {
			t.Fatal(err)
		}
		return p.SequenceNumber
	}
	last := next()
	g.Lock()
	written := g.packets
	if s.Loses(source.Camera.Name()) {
		g.Unlock()
		return 0, false
	}
	eventually(t, "a loss", func() bool { return s.Loses(source.Camera.Name()) })
	g.Unlock()
	read := 1
	for number := next(); number == last+1; number = next() {
		last = number
		read++
	}
	return read - written, true
}

// A change of the camera closes what is written to at that moment, with viewers
// who lose packets.
func TestChangeWhileLosing(t *testing.T) {
	t.Parallel()
	source := newSource(t, fast(t), "")
	with := open
	with.prepare = smallBuffers
	s := serve(t, with, source)
	encoder := source.Camera.VideoEncoders()[3]
	modes := source.Camera.VideoModes()[2:]
	for i := range 6 {
		stuck(t, s, s.url(source, mjpeg))
		eventually(t, "a loss", func() bool { return s.Losses(source.Camera.Name()) > 0 })
		done := make(chan error, 1)
		go func() {
			encoder.Mode = modes[i%2]
			encoder.FrameRate = encoder.Mode.MaxFrameRate()
			done <- source.Camera.SetVideoEncoder(encoder)
		}()
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(patience):
			t.Fatal("the change and the player wait for each other")
		}
		eventually(t, "the session ended, though its viewer reads nothing", func() bool {
			its, _ := s.Sessions(source.Camera.Name())
			return its == 0
		})
	}
}

func TestChangeEndsTheSessions(t *testing.T) {
	t.Parallel()
	clip := builtin(t, "test")
	source, other := newSource(t, clip, ""), newSource(t, clip, "")
	s := serve(t, setting{}, source, other)
	name := source.Camera.Name()
	tcp, udp := watch(t, s.url(source, sd), byTCP), watch(t, s.url(source, sd), byUDP)
	untouched, neighbour := watch(t, s.url(source, mjpeg), byTCP), watch(t, s.url(other, sd), byTCP)
	tcp.next(0)
	udp.next(0)

	encoder := source.Camera.VideoEncoders()[1]
	encoder.Bitrate = 1024
	if err := source.Camera.SetVideoEncoder(encoder); err != nil { // this changes nothing of the stream
		t.Fatal(err)
	}
	if !s.Playing(name, sd) {
		t.Error("a new bitrate ends the stream")
	}
	encoder.Mode = source.Camera.VideoModes()[0]
	if err := source.Camera.SetVideoEncoder(encoder); err != nil {
		t.Fatal(err)
	}
	if s.Playing(name, sd) {
		t.Error("the player goes on after the change")
	}
	if !s.Playing(name, mjpeg) {
		t.Error("the change of a profile ends the stream of another")
	}
	tcp.ended()
	udp.ended()
	v := watch(t, s.url(source, sd), byTCP)
	if sps := v.desc.Medias[0].Formats[0].(*format.H264).SPS; !bytes.Equal(sps, clip.Video[0].Params[0]) {
		t.Error("the stream is still that of the mode before")
	}
	v.next(0)

	ctx, cancel := context.WithCancel(t.Context())
	ran := make(chan struct{})
	go func() { defer close(ran); source.Camera.Run(ctx) }()
	defer func() { cancel(); <-ran }()
	source.Camera.Reboot()
	v.ended()
	untouched.ended()
	if _, err := tryWatch(t, s.url(source, sd), byTCP); err == nil || !strings.Contains(err.Error(), "503") {
		t.Errorf("a camera that reboots answers %v, want 503", err)
	}
	neighbour.next(0)
	if !s.Playing(other.Camera.Name(), sd) {
		t.Error("the reboot of a camera ends the stream of another")
	}
	eventually(t, "the sessions ended", func() bool { its, all := s.Sessions(name); return its == 0 && all == 1 })
}

// A profile that loses its pictures, by their source or by their encoder, lets its viewers go.
// It has no stream then, though it has sound, until it has both again.
func TestProfileWithoutPictures(t *testing.T) {
	t.Parallel()
	source := newSource(t, builtin(t, "test"), media.PCMU)
	s := serve(t, open, source)
	address := s.url(source, sd)
	for slot, config := range map[camera.Slot]string{camera.SlotVideoSource: "video-source", camera.SlotVideoEncoder: "video-encoder-2"} {
		v := watch(t, address, byTCP)
		v.next(0)
		if err := source.Camera.Detach(sd, slot); err != nil {
			t.Fatal(err)
		}
		v.ended()
		dial(t, s).do(base.StatusNotFound, base.Describe, address, nil)
		if err := source.Camera.Attach(sd, slot, config); err != nil {
			t.Fatal(err)
		}
		watch(t, address, byTCP).next(0)
	}
}

// The library stops the process when the second SETUP of a session is answered
// with another stream than the first.
func TestChangeBetweenTwoSetups(t *testing.T) {
	t.Parallel()
	source := newSource(t, builtin(t, "test"), media.PCMU)
	s := serve(t, open, source)
	address := s.url(source, sd)
	r := dial(t, s)
	r.setup(base.StatusOK, address, 0)
	// What a request finds between the moment a change takes the stream out of
	// the table and the one it closes it.
	s.Forget(source.Camera.Name(), sd)
	r.setup(base.StatusOK, address, 1)

	for i := range 20 {
		r := dial(t, s)
		r.setup(base.StatusOK, address, 0)
		changed := make(chan error, 1)
		go func() {
			encoder := source.Camera.VideoEncoders()[1]
			encoder.Mode = source.Camera.VideoModes()[i%2]
			changed <- source.Camera.SetVideoEncoder(encoder)
		}()
		// It is granted, or refused, or the connection is closed already: all are
		// right, as long as the process goes on.
		if _, err := r.try(base.Setup, address+"/trackID=1", interleaved(1)); err != nil {
			t.Logf("the second SETUP: %v", err)
		}
		if err := <-changed; err != nil {
			t.Fatal(err)
		}
		r.closed()
	}
	dial(t, s).do(base.StatusOK, base.Describe, address, nil)
}

// What clients and changes do at the same time, for -race and for a place or a
// player left behind.
func TestAllAtOnce(t *testing.T) {
	t.Parallel()
	source := newSource(t, builtin(t, "test"), media.PCMU, "vehicle 2s 1s")
	s := serve(t, open, source)
	name, address := source.Camera.Name(), s.url(source, sd)
	describe := func(t *testing.T) { dial(t, s).do(base.StatusOK, base.Describe, address, nil) }
	// The requests may find the session ended by a change. What takes no request is
	// done between them, to last as long as the rest.
	play := func(t *testing.T) {
		r := dial(t, s)
		for _, request := range []struct {
			method base.Method
			path   string
			header base.Header
		}{
			{base.Setup, "/trackID=0", interleaved(0)},
			{base.Setup, "/trackID=1", interleaved(1)},
			{base.Play, "", nil},
			{base.Teardown, "", nil},
		} {
			if res, err := r.try(request.method, address+request.path, request.header); err != nil ||
				res.StatusCode != base.StatusOK {
				return
			}
			s.Synchronize(name, sd)
		}
	}
	modes := source.Camera.VideoModes()
	t.Run("all", func(t *testing.T) {
		for i, do := range []func(t *testing.T, i int){
			func(t *testing.T, _ int) { play(t) },
			func(t *testing.T, _ int) { play(t) },
			func(t *testing.T, _ int) { play(t) },
			func(t *testing.T, _ int) { describe(t) },
			func(t *testing.T, i int) {
				describe(t)
				encoder := source.Camera.VideoEncoders()[1]
				encoder.Mode = modes[i%2]
				if err := source.Camera.SetVideoEncoder(encoder); err != nil {
					t.Error(err)
				}
			},
			func(t *testing.T, i int) {
				play(t)
				setMetadata(t, source, func(m *camera.Metadata) { m.Analytics, m.Events = i%3 == 0, i%2 == 0 })
			},
		} {
			t.Run(strconv.Itoa(i), func(t *testing.T) {
				t.Parallel()
				for i := range 50 {
					do(t, i)
				}
			})
		}
	})
	eventually(t, "every place given back", func() bool { its, all := s.Sessions(name); return its == 0 && all == 0 })
	if s.Playing(name, sd) {
		t.Error("a player is left")
	}
	watch(t, address, byTCP).next(1)
}

// document is the next whole one of a media.
func (v *viewer) document(media int) *stream.Document {
	v.t.Helper()
	return wholeDocument(v.t, func() *rtp.Packet {
		v.t.Helper()
		return v.next(media)
	})
}

// document is the next whole one of a channel.
func (r *raw) document(channel int) *stream.Document {
	r.t.Helper()
	return wholeDocument(r.t, func() *rtp.Packet {
		r.t.Helper()
		p := &rtp.Packet{}
		if err := p.Unmarshal(r.frame(channel)); err != nil {
			r.t.Fatal(err)
		}
		return p
	})
}

// wholeDocument puts together the next document of those whose packets next gives.
func wholeDocument(t testing.TB, next func() *rtp.Packet) *stream.Document {
	t.Helper()
	rest := func() string { // up to the end of a document
		t.Helper()
		var text strings.Builder
		for {
			p := next()
			text.Write(p.Payload)
			if p.Marker {
				return text.String()
			}
		}
	}
	text := rest()
	if !strings.HasPrefix(text, "<?xml ") { // the session may begin in the middle of one
		text = rest()
	}
	return stream.ReadDocument(t, text)
}

func TestMetadata(t *testing.T) {
	t.Parallel()
	// Two vehicles at any time, each two seconds long, and one of them crosses each second.
	source := newSource(t, builtin(t, "test"), media.PCMU, "vehicle 2s 1s")
	setMetadata(t, source, withEvents)
	run(t, source)
	s := serve(t, open, source)
	address := s.url(source, sd)
	const media, format = "m=application 0 RTP/AVP 107\r\n", "a=rtpmap:107 vnd.onvif.metadata/90000\r\n"
	sdp := func() string {
		return string(dial(t, s).do(base.StatusOK, base.Describe, address, nil).Body)
	}
	if text := sdp(); strings.Count(text, media) != 1 || strings.Count(text, format) != 1 {
		t.Errorf("the SDP has not the metadata once:\n%s", text)
	}

	for name, transport := range map[string]func(*gortsplib.Client){"UDP": byUDP, "TCP": byTCP} {
		v := watch(t, address, transport)
		if n := len(v.desc.Medias); n != 3 || v.desc.Medias[2].Type != description.MediaTypeApplication {
			t.Fatalf("%s: medias %v, want a video, an audio and the metadata", name, v.desc.Medias)
		}
		left, crossed := map[string]float64{}, false // by the identifier of the object
		for n := 0; !crossed; n++ {
			if n == 20 { // four seconds of them
				t.Fatalf("%s: no crossing in %d documents", name, n)
			}
			d := v.document(2)
			if len(d.Frames) != 1 || len(d.Frames[0].Objects) != 2 {
				t.Fatalf("%s: the document %+v, want one frame of two objects", name, d)
			}
			for _, o := range d.Frames[0].Objects {
				if before, seen := left[o.ID]; o.Class != "Vehicle" || seen && o.Shape.Box.Left <= before {
					t.Errorf("%s: the %s %s is at %v, after %v", name, o.Class, o.ID, o.Shape.Box.Left, before)
				}
				left[o.ID] = o.Shape.Box.Left
			}
			for _, e := range d.Events {
				if e.Topic != "tns1:RuleEngine/LineDetector/Crossed" {
					continue
				}
				crossed = true
				if _, seen := left[e.Message.Message.Data[0].Value]; !seen {
					t.Errorf("%s: the object %s crosses the line, of those seen at %v", name, e.Message.Message.Data[0].Value, left)
				}
			}
		}
		v.next(0)
		v.next(1)
		if name == "TCP" {
			if err := source.Camera.Detach(sd, camera.SlotMetadata); err != nil {
				t.Fatal(err)
			}
			v.ended()
			if text := sdp(); strings.Contains(text, "application") {
				t.Errorf("without a configuration, the SDP has the metadata:\n%s", text)
			}
			if err := source.Camera.Attach(sd, camera.SlotMetadata, "metadata"); err != nil {
				t.Fatal(err)
			}
		}
		v.Close()
	}
	if text := sdp(); strings.Count(text, media) != 1 {
		t.Errorf("with a configuration again, the SDP has not the metadata once:\n%s", text)
	}
}

// Who comes by RTSP, with the events on, is told the state of the camera, and changes nothing
// for who watches the picture: its key frames stay where the clip has them, one a second.
func TestPictureWhenSomebodyComes(t *testing.T) {
	t.Parallel()
	source := newSource(t, builtin(t, "test"), "", "vehicle 1h 1h") // for documents to come at their fastest
	setMetadata(t, source, withEvents)
	run(t, source)
	s := serve(t, open, source)
	address := s.url(source, sd)
	v := watch(t, address, byTCP)
	var first uint32 // the timestamp of the first key frame
	keys := 0
	picture := func() {
		t.Helper()
		units, _, timestamp := v.picture()
		key := h264.IsRandomAccess(units)
		if keys == 0 {
			if !key {
				return
			}
			first = timestamp
		}
		// A second is 90000 ticks, and the loop a whole number of them.
		if due := (timestamp-first)%90000 == 0; key != due {
			t.Fatalf("a picture %d ticks after the first key frame, key: %v", timestamp-first, key)
		}
		if key {
			keys++
		}
	}
	for range 5 {
		r := dial(t, s)
		r.setup(base.StatusOK, address, 1) // the metadata alone
		r.do(base.StatusOK, base.Play, address, nil)
		for n := 0; ; n++ {
			if n == 10 { // documents, two seconds of them
				t.Fatalf("no state in %d documents", n)
			}
			if len(r.document(2).Events) > 0 {
				break
			}
		}
		r.do(base.StatusOK, base.Teardown, address, nil)
	}
	for len(v.packets[0]) > 0 { // those of the time when they came
		picture()
	}
	for n := 0; n < 3 || keys == 0; n++ { // and of just after
		picture()
	}
}

// Whoever comes is told the state of the properties, which nothing tells again until it
// changes: the first viewer of a stream, and those who find it playing.
func TestStateForEachViewer(t *testing.T) {
	t.Parallel()
	source := newSource(t, builtin(t, "test"), "", "vehicle 1h 1h") // for documents to come at their fastest
	setMetadata(t, source, func(m *camera.Metadata) {
		m.Events, m.Filter.Topics = true, []camera.Expression{{Dialect: events.DialectConcrete,
			Text: "tns1:VideoSource/MotionAlarm", Prefixes: map[string]string{"tns1": ns.Topics}}}
	})
	run(t, source)
	s := serve(t, open, source)
	const most = 10 // documents, two seconds of them, before the one that is waited for
	state := func(v *viewer) {
		t.Helper()
		for range most {
			for _, e := range v.document(1).Events {
				if m := e.Message.Message; e.Topic != "tns1:VideoSource/MotionAlarm" || m.Operation != "Initialized" ||
					!slices.Equal(m.Data, []stream.Item{{Name: "State", Value: "true"}}) {
					t.Fatalf("the event %+v, want the state of the motion", e)
				}
				return
			}
		}
		t.Fatalf("no state in %d documents", most)
	}
	for range 10 {
		v := watch(t, s.url(source, sd), byTCP)
		state(v)
		v.Close()
		eventually(t, "no player left", func() bool { return !s.Playing(source.Camera.Name(), sd) })
	}
	first := watch(t, s.url(source, sd), byTCP)
	state(first)
	for range 10 {
		v := watch(t, s.url(source, sd), byUDP)
		state(v)
		v.Close()
	}

	// A PLAY again is that of nobody who comes: some clients send it for the session to live.
	r := dial(t, s)
	address := s.url(source, hd)
	r.setup(base.StatusOK, address, 1)
	r.do(base.StatusOK, base.Play, address, nil)
	// The state comes with the player, then once more for who has come.
	for n := 0; len(r.document(2).Events) == 0; n++ {
		if n == most {
			t.Fatalf("no state in %d documents", n)
		}
	}
	for n := 0; len(r.document(2).Events) > 0; n++ {
		if n == most {
			t.Fatalf("the state in %d documents", n)
		}
	}
	r.do(base.StatusOK, base.Play, address, nil)
	for range 5 {
		if d := r.document(2); len(d.Events) != 0 {
			t.Errorf("a second PLAY makes the events %+v", d.Events)
		}
	}
}

// A reboot, a change of the metadata, a synchronization point and the end of the server, all
// at the moment that documents are made: nobody waits for another for ever.
func TestMetadataAtOnce(t *testing.T) {
	t.Parallel()
	for _, reboots := range []bool{true, false} {
		source := newSource(t, builtin(t, "test"), "", "vehicle 2s 2s", "digital-input 1s 2s")
		setMetadata(t, source, withEvents)
		run(t, source)
		s := serve(t, open, source)
		name := source.Camera.Name()
		var viewers []*viewer
		for _, profile := range profiles {
			viewers = append(viewers, watch(t, s.url(source, profile), byTCP))
		}
		for _, v := range viewers {
			v.document(1)
		}
		ctx, cancel := context.WithCancel(t.Context())
		var busy sync.WaitGroup
		for i, do := range []func(i int){
			func(i int) { s.Synchronize(name, profiles[i%len(profiles)]) },
			func(i int) {
				setMetadata(t, source, func(m *camera.Metadata) { m.Events, m.Name = i%3 != 0, strconv.Itoa(i) })
			},
			func(int) { source.Events.Watch(nil).Close() },
		} {
			busy.Go(func() {
				for ; ctx.Err() == nil; i++ {
					do(i)
					time.Sleep(ms / 10) // the machine is that of other tests too
				}
			})
		}
		for _, v := range viewers {
			v.document(1)
		}
		if reboots {
			source.Camera.Reboot()
			for _, v := range viewers {
				v.ended()
			}
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			s.Close()
			cancel()
			busy.Wait()
		}()
		select {
		case <-done:
		case <-time.After(2 * patience):
			t.Fatalf("reboot %v: somebody waits for another", reboots)
		}
	}
}

// RFC 2326 section 10.5: PLAY may come again while playing.
func TestPlayTwice(t *testing.T) {
	t.Parallel()
	source := newSource(t, builtin(t, "test"), "")
	s := serve(t, open, source)
	name, address := source.Camera.Name(), s.url(source, sd)
	r, other := dial(t, s), dial(t, s)
	for _, r := range []*raw{r, other} {
		r.setup(base.StatusOK, address, 0)
		for range 2 {
			r.do(base.StatusOK, base.Play, address, nil)
			r.frame(0)
		}
	}
	dial(t, s).setup(base.StatusOK, address, 0) // and never plays
	r.do(base.StatusOK, base.Teardown, address, nil)
	eventually(t, "two sessions left", func() bool { its, _ := s.Sessions(name); return its == 2 })
	if !s.Playing(name, sd) {
		t.Error("the player ends with the first viewer who leaves")
	}
	other.frame(0)
	other.do(base.StatusOK, base.Teardown, address, nil)
	eventually(t, "no player left", func() bool { return !s.Playing(name, sd) })
}

// RFC 2326 section 12.33: RTP-Info tells the number of the first packet, and the
// timestamp of now, to a viewer who comes after the last one left too.
func TestRTPInfo(t *testing.T) {
	t.Parallel()
	source := newSource(t, builtin(t, "test"), "")
	s := serve(t, open, source)
	address := s.url(source, mjpeg)
	last := uint16(0)
	for i := range 3 {
		r := dial(t, s)
		r.setup(base.StatusOK, address, 0)
		res := r.do(base.StatusOK, base.Play, address, nil)
		var first rtp.Packet
		if err := first.Unmarshal(r.frame(0)); err != nil {
			t.Fatal(err)
		}
		if i > 0 {
			var info headers.RTPInfo
			if err := info.Unmarshal(res.Header["RTP-Info"]); err != nil {
				t.Fatal(err)
			}
			number, timestamp := *info[0].SequenceNumber, *info[0].Timestamp
			// The packets of a frame may be written while the server answers.
			if d := number - first.SequenceNumber; d > 20 {
				t.Errorf("RTP-Info tells number %d, the first packet has %d", number, first.SequenceNumber)
			}
			if d := number - last; d > 40 {
				t.Errorf("RTP-Info tells number %d, the viewer before saw %d", number, last)
			}
			if d := int32(ticks(sinceEpoch(time.Now())) - timestamp); d < 0 || d > 2*90000 {
				t.Errorf("RTP-Info tells a timestamp %d ticks before now", d)
			}
		}
		var p rtp.Packet
		for range 5 {
			if err := p.Unmarshal(r.frame(0)); err != nil {
				t.Fatal(err)
			}
		}
		last = p.SequenceNumber
		r.do(base.StatusOK, base.Teardown, address, nil)
		eventually(t, "no player left", func() bool { return !s.Playing(source.Camera.Name(), mjpeg) })
	}
}

// RFC 3550 section 6.4.1: a sender report ties the timestamps to the time of the
// host.
func TestSenderReport(t *testing.T) {
	t.Parallel()
	source := newSource(t, builtin(t, "test"), "")
	s := serve(t, open, source)
	for track, name := range []string{"the picture", "the metadata"} {
		r := dial(t, s)
		r.setup(base.StatusOK, s.url(source, mjpeg), track)
		r.do(base.StatusOK, base.Play, s.url(source, mjpeg), nil)
		report := r.frame(2*track + 1)
		if len(report) < 20 || report[1] != 200 {
			t.Fatalf("%s: % x is not a sender report", name, report)
		}
		const from1900 = 2208988800
		seconds, rest := binary.BigEndian.Uint32(report[8:]), binary.BigEndian.Uint32(report[12:])
		when := time.Unix(int64(seconds)-from1900, int64(uint64(rest)*uint64(time.Second)>>32))
		if ago := time.Since(when); ago < 0 || ago > patience {
			t.Errorf("%s: the report is of %v ago", name, ago)
		}
		if off := int32(binary.BigEndian.Uint32(report[16:]) - ticks(sinceEpoch(when))); off < -90 || off > 90 {
			t.Errorf("%s: the report ties its time to a timestamp %d ticks off", name, off)
		}
	}
}

func TestMethods(t *testing.T) {
	t.Parallel()
	source := newSource(t, builtin(t, "test"), "")
	s := serve(t, open, source)
	address := s.url(source, sd)
	r := dial(t, s)
	want := "DESCRIBE, SETUP, PLAY, GET_PARAMETER, TEARDOWN"
	if got := r.do(base.StatusOK, base.Options, address, nil).Header["Public"]; len(got) != 1 || got[0] != want {
		t.Errorf("methods %v, want %s", got, want)
	}
	r.do(base.StatusNotImplemented, base.Announce, address, nil)
	r.setup(base.StatusOK, address, 0)
	r.do(base.StatusOK, base.Play, address, nil)
	r.do(base.StatusNotImplemented, base.Pause, address, nil)
	r.do(base.StatusNotImplemented, base.Record, address, nil)
	r.do(base.StatusOK, base.GetParameter, address, nil)
	r.frame(0)
}

// A viewer may send anything in place of its reports. The library prints a line
// for each, unless it is told not to.
func TestMalformedReports(t *testing.T) {
	t.Parallel()
	source := newSource(t, builtin(t, "test"), "")
	s := serve(t, open, source)
	address := s.url(source, sd)
	r := dial(t, s)
	r.setup(base.StatusOK, address, 0)
	r.do(base.StatusOK, base.Play, address, nil)
	for range 10 {
		if err := r.conn.WriteInterleavedFrame(&base.InterleavedFrame{Channel: 1, Payload: []byte("nonsense")},
			make([]byte, 64)); err != nil {
			t.Fatal(err)
		}
	}
	r.do(base.StatusOK, base.GetParameter, address, nil)
	if text := printed.String(); text != "" {
		t.Errorf("the library printed %q", text)
	}
}

// Not parallel: it counts the goroutines of the process.
func TestNoGoroutineIsLeft(t *testing.T) {
	source := newSource(t, builtin(t, "test"), media.AAC)
	settled := func(want int) func() bool { return func() bool { return runtime.NumGoroutine() <= want } }
	before := runtime.NumGoroutine()
	t.Run("server", func(t *testing.T) {
		s := serve(t, setting{}, source)
		on := front(t, s)
		idle := runtime.NumGoroutine()
		for range 2 {
			for _, by := range []struct {
				port      *server
				transport func(*gortsplib.Client)
			}{{s, byTCP}, {s, byUDP}, {s, byHTTP}, {on, byHTTP}} {
				one, two := watch(t, by.port.url(source, sd), by.transport), watch(t, by.port.url(source, hd), by.transport)
				one.next(0)
				two.next(1)
				one.Close()
				two.Close()
			}
			eventually(t, "no goroutine of a viewer left", settled(idle))
		}
		ended := watch(t, s.url(source, sd), byTCP)
		ended.next(0)
		encoder := source.Camera.VideoEncoders()[1]
		encoder.Mode = source.Camera.VideoModes()[0]
		if err := source.Camera.SetVideoEncoder(encoder); err != nil {
			t.Fatal(err)
		}
		ended.ended()
		ended.Close()
		eventually(t, "no goroutine left by a change", settled(idle))
		// The server is closed with viewers.
		left := []*viewer{watch(t, s.url(source, sd), byTCP), watch(t, on.url(source, sd), byHTTP)}
		for _, v := range left {
			v.next(0)
		}
		s.Close()
		for _, v := range left {
			v.ended()
		}
		if n := s.Connections(); n != 0 {
			t.Errorf("%d connections once the server is closed", n)
		}
	})
	eventually(t, "no goroutine left", settled(before+1)) // that of the subtest may be on its way out
}

func TestNewRefuses(t *testing.T) {
	clip := builtin(t, "test")
	good, silent := newSource(t, clip, media.PCMU), newSource(t, clip, "")
	small, narrow, low := *clip, *clip, *clip
	small.Video = clip.Video[1:]
	resized := func(width, height int) []*media.Track {
		track := *clip.Video[0]
		track.Width, track.Height = width, height
		return append([]*media.Track{&track}, clip.Video[1:]...)
	}
	narrow.Video, low.Video = resized(960, 720), resized(1280, 960)
	tone := library(t).Tone(media.PCMA)
	for _, test := range []struct {
		name    string
		host    string
		sources []stream.Source
		says    string
	}{
		{"no host", "", []stream.Source{good}, "host"},
		{"one name twice", "127.0.0.1", []stream.Source{good, silent, good}, "two cameras"},
		{"a mode without a track", "127.0.0.1", []stream.Source{{Camera: silent.Camera, Clip: &small}}, "H264 1280x720"},
		{"another width", "127.0.0.1", []stream.Source{{Camera: silent.Camera, Clip: &narrow}}, "H264 1280x720"},
		{"another height", "127.0.0.1", []stream.Source{{Camera: silent.Camera, Clip: &low}}, "H264 1280x720"},
		{"no tone", "127.0.0.1", []stream.Source{{Camera: good.Camera, Clip: clip}}, "PCMU"},
		{"a tone for a silent camera", "127.0.0.1", []stream.Source{{Camera: silent.Camera, Clip: clip, Tone: tone}}, "PCMA"},
		{"another tone", "127.0.0.1", []stream.Source{{Camera: good.Camera, Clip: clip, Tone: tone}}, "PCMA"},
		{"no policy", "127.0.0.1", []stream.Source{{Camera: silent.Camera, Clip: clip, Events: silent.Events}}, "metadata"},
		{"no events", "127.0.0.1", []stream.Source{{Camera: silent.Camera, Clip: clip, Policy: silent.Policy}}, "metadata"},
	} {
		_, err := stream.New(stream.Options{Host: test.host, RTSPPort: 8554, RTPPort: 8000}, test.sources)
		if !errors.Is(err, stream.ErrBadSetting) || !strings.Contains(err.Error(), test.says) {
			t.Errorf("%s: error %v, want one that says %q", test.name, err, test.says)
		}
	}
}

// Two variants may differ by their rate alone.
func TestRateOfTheMode(t *testing.T) {
	t.Parallel()
	clip := *builtin(t, "test")
	clip.Video = []*media.Track{clip.Video[1], retimed(clip.Video[1], 250, 100*ms)}
	source := newSource(t, &clip, "")
	s := serve(t, open, source)
	for profile, step := range map[string]uint32{hd: 3600, sd: 9000} {
		v := watch(t, s.url(source, profile), byTCP)
		var last, d uint32
		for i := 0; d == 0 || i < 2; i++ {
			p := v.next(0)
			d, last = p.Timestamp-last, p.Timestamp
		}
		if d < step-1 || d > step+1 {
			t.Errorf("%s: a step of %d ticks, want %d", profile, d, step)
		}
	}
}

func TestStartAndClose(t *testing.T) {
	source := newSource(t, builtin(t, "test"), "")
	for _, taken := range []string{"RTSP", "RTP", "RTCP"} {
		// Another test may take one of the ports meanwhile.
		eventually(t, "the error of a port that is taken: "+taken, func() bool {
			opts := stream.Options{Host: "127.0.0.1"}
			opts.RTSPPort, opts.RTPPort = freePorts(t)
			ports := map[string]int{"RTSP": opts.RTSPPort, "RTP": opts.RTPPort, "RTCP": opts.RTPPort + 1}
			if !hold(t, ports, taken, func() {
				s, err := stream.New(opts, []stream.Source{source})
				if err != nil {
					t.Fatal(err)
				}
				s.Close() // before Start, it does nothing
				err = s.Start()
				if port := strconv.Itoa(ports[taken]); err == nil || !strings.Contains(err.Error(), port) {
					t.Errorf("%s: error %v, want one that names port %s", taken, err, port)
				}
				s.Close()
				if err := s.Wait(); err != nil {
					t.Errorf("%s: Wait after a Start that failed: %v", taken, err)
				}
			}) {
				return false
			}
			return hold(t, ports, "", func() {})
		})
	}
	s := serve(t, setting{}, source)
	waited := make(chan error, 1)
	go func() { waited <- s.Wait() }()
	v := watch(t, s.url(source, sd), byTCP)
	v.next(0)
	select {
	case err := <-waited:
		t.Fatalf("Wait gives %v while the server runs", err)
	default:
	}
	s.Close()
	s.Close()
	if err := <-waited; err != nil {
		t.Errorf("Wait after Close: %v", err)
	}
	v.ended()
}

// hold listens on one port, or on all of them for an empty name, while it calls
// f. It tells whether it could.
func hold(t testing.TB, ports map[string]int, name string, f func()) bool {
	t.Helper()
	for n, port := range ports {
		if name != "" && n != name {
			continue
		}
		address := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
		var held io.Closer
		var err error
		if n == "RTSP" {
			held, err = net.Listen("tcp4", address)
		} else {
			held, err = net.ListenPacket("udp4", address)
		}
		if err != nil {
			return false
		}
		defer closeIt(t, held)
	}
	f()
	return true
}

// A player that cannot go on ends the server: half of the cameras is worse than
// none.
func TestFailure(t *testing.T) {
	t.Parallel()
	clip := *builtin(t, "test")
	clip.Video = slices.Clone(clip.Video)
	clip.Video[1] = retimed(clip.Video[1], 2, 40*ms)
	clip.Video[1].Frames[1].Size = 3
	source := newSource(t, &clip, "")
	s := serve(t, setting{fails: true}, source)
	v := watch(t, s.url(source, sd), byTCP)
	waited := make(chan error, 1)
	go func() { waited <- s.Wait() }()
	select {
	case err := <-waited:
		if err == nil || !strings.Contains(err.Error(), source.Camera.Name()) || !strings.Contains(err.Error(), "frame 1") {
			t.Errorf("error %v, want that of frame 1 of %s", err, source.Camera.Name())
		}
	case <-time.After(patience):
		t.Fatal("the server goes on without a player")
	}
	if n := s.Connections(); n != 0 {
		t.Errorf("%d connections once Wait has returned", n)
	}
	v.ended()
}

func TestLogOfASession(t *testing.T) {
	t.Parallel()
	source := newSource(t, builtin(t, "test"), "")
	s := serve(t, setting{}, source)
	v := watch(t, s.url(source, sd), byTCP)
	v.next(0)
	address := v.NetConn().LocalAddr().String()
	v.Close()
	var lines []stream.Line
	eventually(t, "two lines in the log", func() bool {
		lines = stream.Log.Of(source.Camera.Name())
		return len(lines) >= 2
	})
	for i, word := range []string{"started", "ended"} {
		if l := lines[i]; l.Level != "debug" || l.Profile != sd || l.Address != address || !strings.Contains(l.Message, word) {
			t.Errorf("line %d is %+v, want that of a session %s", i, l, word)
		}
	}
	for _, secret := range []string{password, "Digest", "nonce", "RTSP/1.0"} {
		if strings.Contains(stream.Log.String(), secret) {
			t.Errorf("the log has %q", secret)
		}
	}
}

// The log has a line for each request that is refused, which says whose camera it was for and
// who asked, but for the one without a login that every login begins with. Of the login there
// is the name alone.
func TestLogOfRefusals(t *testing.T) {
	t.Parallel()
	source := newSource(t, builtin(t, "test"), "")
	name := source.Camera.Name()
	s := serve(t, setting{}, source)
	address, nothing := s.url(source, sd), s.url(source, "nothing")
	was := 0
	// told is what has come since the last time: the line of a request of r, or no line when it
	// has no status.
	told := func(r *raw, want stream.Line) {
		t.Helper()
		lines := stream.Log.Of(name)
		// Those of the sessions beside.
		lines = slices.DeleteFunc(lines, func(l stream.Line) bool { return strings.Contains(l.Message, "session") })
		var wanted []stream.Line
		if want.Status != 0 {
			want.Level, want.Camera, want.Address, want.Message = "debug", name, r.LocalAddr().String(), "RTSP request refused"
			wanted = append(wanted, want)
		}
		if !slices.Equal(lines[was:], wanted) {
			t.Errorf("the log has %+v, want %+v", lines[was:], wanted)
		}
		was = len(lines)
	}

	long := strings.Repeat("e", 65)
	for _, user := range []string{admin.Name, "stranger", long} {
		for _, method := range []base.Method{base.Describe, base.Setup} {
			r := dial(t, s)
			r.authenticate(address, user, "wr0ng-pa55word") // with a first request that has none
			told(r, stream.Line{})
			if method == base.Setup {
				r.setup(base.StatusUnauthorized, address, 0)
			} else {
				r.do(base.StatusUnauthorized, method, address, nil)
			}
			told(r, stream.Line{Profile: sd, User: user[:min(len(user), 64)], Status: base.StatusUnauthorized})
		}
	}
	never := dial(t, s)
	never.do(base.StatusUnauthorized, base.Describe, address, nil)
	told(never, stream.Line{})
	never.do(base.StatusUnauthorized, base.Describe, address, nil)
	told(never, stream.Line{Profile: sd, Status: base.StatusUnauthorized})

	r := dial(t, s)
	r.authenticate(address, admin.Name, password)
	r.do(base.StatusOK, base.Describe, address, nil)
	told(r, stream.Line{})
	r.do(base.StatusNotFound, base.Describe, nothing, nil)
	told(r, stream.Line{Profile: "nothing", Status: base.StatusNotFound})
	r.setup(base.StatusNotFound, nothing, 0)
	told(r, stream.Line{Profile: "nothing", Status: base.StatusNotFound})
	r.do(base.StatusNotFound, base.Describe, "rtsp://"+s.host+"/"+name+"/"+strings.Repeat("é", 65), nil)
	told(r, stream.Line{Profile: strings.Repeat("é", 64), Status: base.StatusNotFound})

	for range stream.MaxSessionsPerCamera {
		r := dial(t, s)
		r.authenticate(address, admin.Name, password)
		r.setup(base.StatusOK, address, 0)
	}
	r.setup(base.StatusNotEnoughBandwidth, address, 0)
	told(r, stream.Line{Profile: sd, Status: base.StatusNotEnoughBandwidth})

	// The camera is what was asked for, be it there or not.
	r.do(base.StatusNotFound, base.Describe, "rtsp://"+s.host+"/none-"+name+"/"+sd, nil)
	if lines := stream.Log.Of("none-" + name); len(lines) != 1 || lines[0].Profile != sd || lines[0].Status != base.StatusNotFound {
		t.Errorf("for a camera that is not there the log has %+v", lines)
	}
	for _, secret := range []string{password, "wr0ng-pa55word", "Digest", "nonce", "response"} {
		if strings.Contains(stream.Log.String(), secret) {
			t.Errorf("the log has %q", secret)
		}
	}
}
