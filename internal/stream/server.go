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

// Package stream plays the clips over RTSP: one server for all the cameras, and
// one player for each profile that somebody watches.
//
// The lock of a Server guards what its handlers share. That of a camera is taken
// under it, never the other way round. A player never takes the first, so that nothing
// holds it back, and nobody waits for a player with that lock held. For the metadata it
// asks the camera and the broker of its events, holding no lock when it does; each takes
// its own for an instant, and the broker takes that of the camera under its own. The lock
// of the listener is taken with none of them held.
package stream

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"math"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bluenviron/gortsplib/v5"
	"github.com/bluenviron/gortsplib/v5/pkg/auth"
	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/headers"
	"github.com/bluenviron/gortsplib/v5/pkg/liberrors"
	"github.com/ontavu/cams-go-utils/utils"
	"github.com/ontavu/cams-mock/internal/camera"
	"github.com/ontavu/cams-mock/internal/events"
	"github.com/ontavu/cams-mock/internal/media"
	"github.com/ontavu/cams-mock/internal/scene"
)

// The most viewers at a time.
const (
	MaxSessionsPerCamera = 16
	MaxSessions          = 128

	// MaxConnections bounds the connections of TCP, whichever port they come by. Its terms
	// are two for each viewer there may be and two for each newcomer, as each takes two
	// through HTTP, and those of the web that wait for the library. One that waits has a
	// place, and is no newcomer yet, for which another would be closed: it is one once
	// OnConnOpen has run, a little after the library has taken it. With a smaller sum, viewers,
	// tunnels without a login and those that wait can fill the places, and whoever comes next
	// is refused, with none closed for it.
	//
	// Not in the sum are those between the two, taken and no newcomers yet, which nothing else
	// bounds; the one that the port of RTSP holds for the library; and those who have logged in
	// and do not play: they have the password, unless none is asked for.
	MaxConnections = 2*MaxSessions + 2*MaxNewcomers + maxHanded

	// MaxNewcomers bounds those that have not logged in, since each costs goroutines
	// and buffers. One more closes the one that has waited longest: whoever has the
	// password logs in within milliseconds.
	MaxNewcomers = MaxSessions

	// QueueSize is the most packets that wait for one viewer. What overflows is
	// dropped, and counted.
	QueueSize = 64
)

const (
	// maxWriteBuffer bounds what the system holds for a connection, beyond the
	// queue: Linux lets it grow to 4 MB for a viewer who stops reading.
	maxWriteBuffer = 256 << 10

	// logPeriod is the least time between two lines of the log on the same losses.
	logPeriod = 10 * time.Second

	// maxQuoted is how much is repeated in the log of what a client sent, in characters.
	maxQuoted = 64
)

// ErrBadSetting is what New refuses its settings with.
const ErrBadSetting = utils.ConstError("bad setting")

// Source is a camera and what it plays.
type Source struct {
	Camera *camera.Camera
	Clip   *media.Clip  // with a track for each video mode of the camera
	Tone   *media.Track // Clip.Audio, or a built-in tone; nil without audio

	// What the metadata tell: both, for a camera that has a configuration of them.
	Policy *scene.Policy
	Events *events.Broker
}

// Options are the settings of a Server.
type Options struct {
	Host              string // where to listen
	RTSPPort, RTPPort int    // RTCP is on the port after RTP, which is even
	NoAuth            bool

	// Offset puts a camera at a position of its loops, that is the time since
	// 1970 plus this. When nil it comes from the name, so that two cameras on one
	// clip differ, and that a restart changes nothing.
	Offset func(camera string) time.Duration
}

// Server is the RTSP server of all the cameras.
type Server struct {
	opts        Options
	rtsp        *gortsplib.Server
	clock       clock
	cameras     map[string]*source // by name; the map is never written to after New
	listenTCP   func(network, address string) (net.Listener, error)
	listener    *listener // since Start
	refused     tally     // connections
	writeBuffer int
	started     atomic.Bool

	// failure ends, with its cause, when a player cannot go on.
	failure context.Context
	fail    context.CancelCauseFunc

	mu        sync.Mutex
	sessions  int                     // that hold a place, of all the cameras
	newcomers []*gortsplib.ServerConn // that have not logged in, in the order they came
}

// source is a camera of the server.
type source struct {
	Source
	losses tally // packets, of its viewers

	// Under the lock of the server:
	streams  map[string]*stream // by the token of the profile
	sessions int                // that hold a place
}

// stream is what the viewers of a profile share. It is made for the first of
// them, and kept until the profile or the camera changes, so that its packets
// are numbered on from one player to the next.
type stream struct {
	rtsp   *gortsplib.ServerStream
	tracks []played // of the player, one player at a time

	// Under the lock of the server:
	viewers map[*viewer]bool // true for those who play
	player  *player          // nil when nobody does
	last    *player          // the last one started
}

// viewer is a session that holds a place.
type viewer struct {
	session          *gortsplib.ServerSession
	source           *source
	stream           *stream
	profile, address string
	loses            atomic.Bool // it has lost packets
}

// New checks the settings and makes a server. It has the cameras tell it of
// their changes, so it is called before anything changes them.
func New(opts Options, sources []Source) (*Server, error) {
	if opts.Host == "" {
		return nil, fmt.Errorf("%w: no host to listen on", ErrBadSetting)
	}
	s := &Server{
		opts:        opts,
		clock:       clock{time.Now()},
		cameras:     make(map[string]*source, len(sources)),
		listenTCP:   net.Listen,
		refused:     tally{message: "RTSP connections refused: there are too many"},
		writeBuffer: maxWriteBuffer,
	}
	s.failure, s.fail = context.WithCancelCause(context.Background())
	for _, given := range sources {
		name := given.Camera.Name()
		if s.cameras[name] != nil {
			return nil, fmt.Errorf("camera %s: %w: two cameras have this name", name, ErrBadSetting)
		}
		if err := given.check(); err != nil {
			return nil, fmt.Errorf("camera %s: %w", name, err)
		}
		s.cameras[name] = &source{
			Source:  given,
			losses:  tally{camera: name, message: "RTP packets dropped: a viewer does not keep up"},
			streams: map[string]*stream{},
		}
	}
	// Now that nothing can be refused.
	for _, src := range s.cameras {
		src.Camera.OnChange(func(change camera.Change) { s.changed(src, change) })
	}
	address := func(port int) string { return net.JoinHostPort(opts.Host, strconv.Itoa(port)) }
	s.rtsp = &gortsplib.Server{
		Handler:        handler{s},
		RTSPAddress:    address(opts.RTSPPort),
		UDPRTPAddress:  address(opts.RTPPort),
		UDPRTCPAddress: address(opts.RTPPort + 1),
		Listen:         s.listen,
		WriteQueueSize: QueueSize,
		// ONVIF Core section 5.12.1 asks for RFC 2617, which has MD5 alone.
		AuthMethods: []auth.Method{auth.MethodDigestMD5},
	}
	return s, nil
}

// check refuses a camera that says what its clip, its tone or its metadata do not do.
func (src Source) check() error {
	for _, mode := range src.Camera.VideoModes() {
		if variant(src.Clip, mode) == nil {
			return fmt.Errorf("%w: the clip %s has no %v", ErrBadSetting, src.Clip.Name, mode)
		}
	}
	var says camera.Codec
	for _, encoder := range src.Camera.AudioEncoders() { // one at most
		says = encoder.Mode.Codec
	}
	var plays media.Codec
	if src.Tone != nil {
		plays = src.Tone.Codec
	}
	if string(says) != string(plays) {
		return fmt.Errorf("%w: its audio is %q, and it is given the sound %q", ErrBadSetting, says, plays)
	}
	if len(src.Camera.MetadataConfigs()) > 0 && (src.Policy == nil || src.Events == nil) {
		return fmt.Errorf("%w: it has metadata, and is given no policy or no events", ErrBadSetting)
	}
	return nil
}

// variant is the track of a clip that a mode is about, nil for none. Two of them
// may differ by their rate alone.
func variant(clip *media.Clip, mode camera.VideoMode) *media.Track {
	var nearest *media.Track
	for _, t := range clip.Video {
		if string(t.Codec) != string(mode.Codec) || t.Width != mode.Width || t.Height != mode.Height {
			continue
		}
		if nearest == nil || math.Abs(t.FPS-mode.FPS) < math.Abs(nearest.FPS-mode.FPS) {
			nearest = t
		}
	}
	return nearest
}

// Start listens, on all the ports or on none.
func (s *Server) Start() error {
	if err := s.rtsp.Start(); err != nil {
		return fmt.Errorf("RTSP server: %w", err)
	}
	s.started.Store(true)
	return nil
}

// Wait waits, once Start has succeeded, until the server ends: by an error, or
// by Close, and it then gives nil.
func (s *Server) Wait() error {
	var err error
	ended := make(chan struct{})
	go func() { defer close(ended); err = s.rtsp.Wait() }() // until Close, below or by the caller
	select {
	case <-s.failure.Done():
		s.rtsp.Close()
	case <-ended:
	}
	<-ended
	if cause := context.Cause(s.failure); cause != nil {
		return cause
	}
	if err == nil || errors.Is(err, liberrors.ErrServerTerminated{}) {
		return nil
	}
	return fmt.Errorf("RTSP server: %w", err)
}

// Close ends the sessions and the players, and waits for them. It may be called
// again, and does nothing before Start or after a Start that failed.
func (s *Server) Close() {
	if s.started.Load() { // the library panics otherwise
		s.rtsp.Close()
	}
}

// Synchronize makes the next picture of a stream a key frame, and has its metadata tell
// the state of the camera again. It never blocks, and does nothing for a stream that
// nobody watches.
func (s *Server) Synchronize(camera, profile string) {
	src := s.cameras[camera]
	if src == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if st := src.streams[profile]; st != nil && st.player != nil {
		st.player.synchronize()
	}
}

// retell has the metadata of the stream of a viewer tell the state of the camera again. Its
// picture and its sound go on: a viewer of the lowest level comes as often as they like, and
// those who watch already are not to get a key frame for each time.
func (s *Server) retell(v *viewer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p := v.stream.player; p != nil {
		p.retell()
	}
}

// changed ends the sessions that a change of their camera has left without a
// stream, and the last of them ends the player. A stream that is out of the
// table gets no other viewer.
//
// The stream of the library is left alone: it holds nothing to give back, and its
// Close reads what a second SETUP may be writing, a race in gortsplib v5.8.0.
func (s *Server) changed(src *source, change camera.Change) {
	if change.Kind != camera.WentDown && change.Kind != camera.ProfileChanged {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for profile, st := range src.streams {
		if change.Kind == camera.WentDown || profile == change.Profile {
			delete(src.streams, profile)
			for v := range st.viewers {
				v.session.Close() // which waits for nothing
			}
		}
	}
}

// open gives the stream of a profile, and makes it when there is none. It is
// called with the lock held: whether the camera is down, what the profile is and
// the place in the table are seen at one moment, else a change between them
// would leave a stream that nothing closes.
func (s *Server) open(src *source, profile string) (*stream, base.StatusCode) {
	if src.Camera.Down() {
		return nil, base.StatusServiceUnavailable
	}
	video, sound, metadata := src.feed(profile)
	if video == nil {
		return nil, base.StatusNotFound
	}
	if st := src.streams[profile]; st != nil {
		return st, base.StatusOK
	}
	st, err := s.newStream(src, video, sound, metadata)
	if err != nil {
		s.fail(fmt.Errorf("camera %s: profile %s: %w", src.Camera.Name(), profile, err))
		return nil, base.StatusInternalServerError
	}
	src.streams[profile] = st
	return st, base.StatusOK
}

// feed tells what a profile plays: no video when there is no such profile, or when it has
// no pictures. The metadata are the token of their configuration, empty without one.
func (src *source) feed(profile string) (video *media.Track, sound bool, metadata string) {
	p, err := src.Camera.Profile(profile)
	if err != nil { // there is no such profile
		return nil, false, ""
	}
	pictures, sound := p.Plays()
	if !pictures {
		return nil, false, ""
	}
	for _, encoder := range src.Camera.VideoEncoders() {
		if encoder.Token == p.VideoEncoder {
			return variant(src.Clip, encoder.Mode), sound, p.Metadata
		}
	}
	return nil, false, ""
}

func (s *Server) newStream(src *source, video *media.Track, sound bool, metadata string) (*stream, error) {
	offset := func(length time.Duration) time.Duration {
		if s.opts.Offset != nil {
			return s.opts.Offset(src.Camera.Name())
		}
		hash := fnv.New64a()
		hash.Write([]byte(src.Camera.Name())) // it never fails
		return time.Duration(hash.Sum64() % uint64(length))
	}
	picture, err := newTrack(video, nil, offset)
	if err != nil {
		return nil, err
	}
	st := &stream{tracks: []played{picture}, viewers: map[*viewer]bool{}}
	if sound {
		var follows *track // the sound of a clip follows its picture, a tone does not
		if src.Tone == src.Clip.Audio {
			follows = picture
		}
		tone, err := newTrack(src.Tone, follows, offset)
		if err != nil {
			return nil, err
		}
		st.tracks = append(st.tracks, tone)
	}
	if metadata != "" {
		told, err := newMetadata(src.Source, metadata, s.clock)
		if err != nil {
			return nil, err
		}
		st.tracks = append(st.tracks, told)
	}
	desc := &description.Session{}
	for _, t := range st.tracks {
		desc.Medias = append(desc.Medias, t.describe())
	}
	st.rtsp = &gortsplib.ServerStream{Server: s.rtsp, Desc: desc}
	if err := st.rtsp.Initialize(); err != nil {
		return nil, fmt.Errorf("stream: %w", err)
	}
	return st, nil
}

// enter gives a session without a stream a place on one, when there is one left.
func (s *Server) enter(session *gortsplib.ServerSession, src *source, profile, address string) (*stream, base.StatusCode) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// The library may refuse what was granted, for there is no such track, and the
	// session go on with another connection.
	if v, ok := session.UserData().(*viewer); ok {
		s.release(v)
		session.SetUserData(nil)
	}
	st, status := s.open(src, profile)
	if status != base.StatusOK {
		return nil, status
	}
	if src.sessions >= MaxSessionsPerCamera || s.sessions >= MaxSessions {
		return nil, base.StatusNotEnoughBandwidth // RFC 2326 section 11.3.7
	}
	src.sessions++
	s.sessions++
	v := &viewer{session: session, source: src, stream: st, profile: profile, address: address}
	st.viewers[v] = false
	session.SetUserData(v)
	return st, base.StatusOK
}

// release takes the place of a viewer back, with the lock held.
func (s *Server) release(v *viewer) {
	v.source.sessions--
	s.sessions--
	delete(v.stream.viewers, v)
}

// play has a viewer watch its stream, with a player from the first one on. It tells
// whether the viewer did not already.
func (s *Server) play(v *viewer) (comes bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := v.stream
	comes = !st.viewers[v]
	st.viewers[v] = true
	if st.player == nil {
		st.player = startPlayer(st.last, s.clock, st.rtsp, st.tracks, &v.source.losses, func(err error) {
			s.fail(fmt.Errorf("camera %s: profile %s: %w", v.source.Camera.Name(), v.profile, err))
		})
		st.last = st.player
	}
	return comes
}

// leave takes the place of a viewer back, and gives the player to stop when
// nobody else watches.
func (s *Server) leave(v *viewer) *player {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.release(v)
	for _, plays := range v.stream.viewers {
		if plays {
			return nil
		}
	}
	p := v.stream.player
	v.stream.player = nil
	return p
}

// arrive notes a connection that has not logged in. When it is one too many, the
// one that has waited longest is told to end, and given back. That is done with the
// lock held, so that it is never one that has logged in meanwhile.
//
// But it may be half of a tunnel that has: the halves stay here until the library ends
// their goroutines, an instant after it has joined them. That takes a login in the same
// write as the POST, which NoAuth alone allows, and 128 others within microseconds.
func (s *Server) arrive(c *gortsplib.ServerConn) (oldest *gortsplib.ServerConn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.newcomers = append(s.newcomers, c)
	if len(s.newcomers) > MaxNewcomers {
		oldest = s.newcomers[0]
		s.newcomers = slices.Delete(s.newcomers, 0, 1)
		oldest.Close() // which waits for nothing
	}
	return oldest
}

// settle takes a connection out of the newcomers, if it is one: it has logged in,
// for good, or is closed.
func (s *Server) settle(c *gortsplib.ServerConn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if i := slices.Index(s.newcomers, c); i >= 0 {
		s.newcomers = slices.Delete(s.newcomers, i, i+1)
	}
}

// refuse counts a connection that is closed for want of room.
func (s *Server) refuse() {
	s.refused.add()
	s.refused.report(s.clock.at(time.Now()))
}

// handler is what the library calls. It has no pause and no publishing, which
// the library then answers with 501.
//
// Those on a connection come from its goroutine, those on a session from that of
// the session, and the library holds no lock then, but where it is said.
type handler struct{ s *Server }

// OnConnOpen is called for each connection, and for the one that joins the two of
// a viewer through HTTP: none has logged in.
func (h handler) OnConnOpen(ctx *gortsplib.ServerHandlerOnConnOpenCtx) {
	oldest := h.s.arrive(ctx.Conn)
	if oldest == nil {
		return
	}
	// Its socket too: for a client who reads none of its answers, the library would
	// else go on for ten seconds, trying to write one.
	if err := oldest.NetConn().Close(); err != nil && !errors.Is(err, net.ErrClosed) {
		utils.Logger.Debug().Err(err).Msg("RTSP connection refused, and not closed well")
	}
	h.s.refuse()
}

func (h handler) OnConnClose(ctx *gortsplib.ServerHandlerOnConnCloseCtx) {
	h.s.settle(ctx.Conn)
	h.s.refused.report(h.s.clock.at(time.Now()))
}

func (h handler) OnDescribe(ctx *gortsplib.ServerHandlerOnDescribeCtx) (
	*base.Response, *gortsplib.ServerStream, error) {
	src, profile, refusal, err := h.admit(ctx.Conn, ctx.Request, ctx.Path)
	if refusal != nil {
		return refusal, nil, err
	}
	h.s.mu.Lock()
	st, status := h.s.open(src, profile)
	h.s.mu.Unlock()
	if status != base.StatusOK {
		return refused(ctx.Conn, src.Camera.Name(), profile, "", status), nil, nil
	}
	return answer(status), st.rtsp, nil
}

func (h handler) OnSetup(ctx *gortsplib.ServerHandlerOnSetupCtx) (*base.Response, *gortsplib.ServerStream, error) {
	src, profile, refusal, err := h.admit(ctx.Conn, ctx.Request, ctx.Path)
	if refusal != nil {
		return refusal, nil, err
	}
	// A session keeps the stream of its first SETUP, whatever has become of it: the
	// library panics when it is given another.
	if st := ctx.Session.Stream(); st != nil {
		return answer(base.StatusOK), st, nil
	}
	address := ctx.Conn.NetConn().RemoteAddr().String()
	st, status := h.s.enter(ctx.Session, src, profile, address)
	if status != base.StatusOK {
		return refused(ctx.Conn, src.Camera.Name(), profile, "", status), nil, nil
	}
	utils.Logger.Debug().Str("camera", src.Camera.Name()).Str("profile", profile).Str("address", address).
		Msg("RTSP session started")
	return answer(status), st.rtsp, nil
}

// OnPlay is called for each PLAY of a session.
func (h handler) OnPlay(ctx *gortsplib.ServerHandlerOnPlayCtx) (*base.Response, error) {
	v, ok := ctx.Session.UserData().(*viewer)
	if !ok { // the library wants a SETUP before, so this never happens
		return answer(base.StatusMethodNotValidInThisState), nil
	}
	if h.s.play(v) {
		ctx.Conn.SetUserData(v) // for OnResponse
	}
	// Its reports come by the same connection, for as long as it plays.
	if c := h.s.listener.of(ctx.Conn); c != nil {
		c.plays.Store(true)
	}
	return answer(base.StatusOK), nil
}

// OnResponse is called for each answer, before it is sent. The one to the first PLAY of a
// viewer is when the state of the camera is asked to be told again, if the metadata have
// events: it was told to others, or before this viewer was there. In OnPlay it would be
// too soon, for the library sends it nothing yet.
func (h handler) OnResponse(conn *gortsplib.ServerConn, _ *base.Response) {
	v, ok := conn.UserData().(*viewer)
	if !ok {
		return
	}
	conn.SetUserData(nil)
	if _, _, metadata := v.source.feed(v.profile); metadataConfig(v.source.Camera, metadata).Events {
		h.s.retell(v)
	}
}

// OnSessionClose is called for every session, those that got no place too.
func (h handler) OnSessionClose(ctx *gortsplib.ServerHandlerOnSessionCloseCtx) {
	v, ok := ctx.Session.UserData().(*viewer)
	if !ok {
		return
	}
	if p := h.s.leave(v); p != nil {
		p.stop()
	}
	if v.loses.Load() {
		v.source.losses.flush()
	} else {
		v.source.losses.report(h.s.clock.at(time.Now()))
	}
	utils.Logger.Debug().Str("camera", v.source.Camera.Name()).Str("profile", v.profile).Str("address", v.address).
		Msg("RTSP session ended")
}

// OnStreamWriteError counts a packet that a viewer has no room for. It comes from
// the player, with a lock of the library held that a session needs to end: it
// takes none.
func (h handler) OnStreamWriteError(ctx *gortsplib.ServerHandlerOnStreamWriteErrorCtx) {
	if v, ok := ctx.Session.UserData().(*viewer); ok {
		v.loses.Store(true)
		v.source.losses.add()
	}
}

// OnDecodeError drops a report of a viewer that cannot be read: the reports
// change nothing here. Without it, the library prints a line for each, and
// anybody could fill the log.
func (h handler) OnDecodeError(*gortsplib.ServerHandlerOnDecodeErrorCtx) {}

func answer(status base.StatusCode) *base.Response { return &base.Response{StatusCode: status} }

// refused is the answer to a request that is refused, which the log is told of. The camera and
// the profile are those asked for, be they there or not. The user is that of a wrong login.
func refused(conn *gortsplib.ServerConn, camera, profile, user string, status base.StatusCode) *base.Response {
	line := utils.Logger.Debug().Str("camera", cut(camera)).Str("profile", cut(profile)).
		Str("address", conn.NetConn().RemoteAddr().String())
	if user != "" {
		line = line.Str("user", cut(user))
	}
	line.Int("status", int(status)).Msg("RTSP request refused")
	return answer(status)
}

// cut is the start of what a client sent, for the log.
func cut(s string) string { return fmt.Sprintf("%.*s", maxQuoted, s) }

// admit tells which profile of which camera a request is about, or refuses it.
// The connection stays open after a refusal, but for a wrong credential.
func (h handler) admit(conn *gortsplib.ServerConn, req *base.Request, path string) (
	src *source, profile string, refusal *base.Response, err error) {
	// RFC 2326 section 12.32. ONVIF clients ask so for the back channel of the
	// sound, and then try without.
	name, profile, two := strings.Cut(strings.TrimPrefix(path, "/"), "/") // of /camera/profile
	if options, ok := req.Header["Require"]; ok {
		refusal = refused(conn, name, profile, "", base.StatusOptionNotSupported)
		refusal.Header = base.Header{"Unsupported": options}
		return nil, "", refusal, nil
	}
	src = h.s.cameras[name]
	if src == nil || !two || strings.Contains(profile, "/") {
		return nil, "", refused(conn, name, profile, "", base.StatusNotFound), nil
	}
	if src.Camera.Down() {
		return nil, "", refused(conn, name, profile, "", base.StatusServiceUnavailable), nil
	}
	c := h.s.listener.of(conn) // nil once it is closed
	if !h.s.opts.NoAuth {
		if user, ok := authentic(src.Camera, conn, req); !ok {
			_, given := req.Header["Authorization"]
			if !given && c != nil && !c.asked.Swap(true) { // as every login begins, which is not for the log
				return nil, "", answer(base.StatusUnauthorized), liberrors.ErrServerAuth{}
			}
			return nil, "", refused(conn, name, profile, user, base.StatusUnauthorized), liberrors.ErrServerAuth{}
		}
	}
	h.s.settle(conn)
	if c != nil {
		c.sent.Store(0)
	}
	return src, profile, nil, nil
}

// authentic tells whose credential a request has, empty for none, and whether it is that of a
// user of a camera, of any level.
func authentic(c *camera.Camera, conn *gortsplib.ServerConn, req *base.Request) (name string, ok bool) {
	var given headers.Authorization
	if err := given.Unmarshal(req.Header["Authorization"]); err != nil {
		given = headers.Authorization{} // none, or one that says nothing
	}
	user, known := c.User(given.Username)
	if !known {
		// The library makes the nonce of its challenge when it compares, so it is
		// given something to compare with. The result means nothing then: whoever
		// sends this name and no password would be let in.
		user = camera.User{Name: "nobody"}
	}
	same := conn.VerifyCredentials(req, user.Name, user.Password)
	return given.Username, known && same
}

// tally counts losses, for a log that nobody can flood: the first is told at
// once, then their number since, one line for each logPeriod.
type tally struct {
	camera  string // empty for those of no camera
	message string

	lost atomic.Uint64 // since the last line
	next atomic.Int64  // no line before this time of the server
}

func (l *tally) add() { l.lost.Add(1) }

// report logs the losses since the last line, unless it is too soon.
func (l *tally) report(now time.Duration) {
	next := l.next.Load()
	if l.lost.Load() == 0 || int64(now) < next || !l.next.CompareAndSwap(next, int64(now+logPeriod)) {
		return
	}
	l.flush()
}

// flush logs the losses since the last line, however soon.
func (l *tally) flush() {
	lost := l.lost.Swap(0)
	if lost == 0 {
		return
	}
	line := utils.Logger.Warn()
	if l.camera != "" {
		line = line.Str("camera", l.camera)
	}
	line.Uint64("count", lost).Msg(l.message)
}
