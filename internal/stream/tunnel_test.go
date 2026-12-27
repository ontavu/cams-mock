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
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/bluenviron/gortsplib/v5/pkg/liberrors"
	"github.com/ontavu/cams-mock/internal/media"
	"github.com/ontavu/cams-mock/internal/stream"
	"github.com/ontavu/cams-mock/internal/web"
)

// elsewhere is what a web answers here to all that opens no tunnel.
var elsewhere = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) })

// front opens the web of a camera before a server, until the test ends. It gives the same
// server, that is dialled by the port of the web.
func front(t testing.TB, s *server) *server {
	t.Helper()
	return behind(t, s.Server, s.Tunnel(elsewhere))
}

// behind is front, with what answers on the web.
func behind(t testing.TB, s *stream.Server, handler http.Handler) *server {
	t.Helper()
	var err error
	// A port found free may be taken by another test before it is listened on.
	for range 20 {
		port, _ := freePorts(t)
		host := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
		var w *web.Server
		if w, err = new(web.Limits).Listen(host, handler); errors.Is(err, syscall.EADDRINUSE) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		ended := make(chan error, 1)
		go func() { ended <- w.Serve() }()
		t.Cleanup(func() {
			w.Close()
			if err := <-ended; err != nil {
				t.Errorf("the web gives %v once it is closed", err)
			}
		})
		return &server{s, host}
	}
	t.Fatal(err)
	return nil
}

// status is that of the answer to a request of HTTP. Its body is not read: it may be a
// tunnel.
func status(t testing.TB, r *raw, request string) int {
	t.Helper()
	send(t, r.Conn, request)
	res, err := http.ReadResponse(bufio.NewReader(r.Conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	return res.StatusCode
}

// half opens one half of a tunnel, by its request.
func half(t testing.TB, s *server, request string) *raw {
	t.Helper()
	r := dial(t, s)
	if got := status(t, r, request); got != http.StatusOK {
		t.Fatalf("status %d for half a tunnel, want 200", got)
	}
	return r
}

// called gives a tunnel, or half of it, a name of its own.
func called(name, request string) string { return strings.Replace(request, "a1", name, 1) }

// A viewer who has the port of a camera's web has all: ONVIF Media section 5.15.1.
func TestPlayByTheWeb(t *testing.T) {
	t.Parallel()
	source := newSource(t, builtin(t, "test"), media.PCMU)
	s := front(t, serve(t, setting{}, source))
	v := watch(t, s.url(source, sd), byHTTP)
	for range 10 {
		v.next(0)
		v.next(1)
	}
	eventually(t, "two connections counted", func() bool { return s.Connections() == 2 })

	// The rest of the web answers beside, as to who wants a tunnel by a WebSocket, and as to
	// what has the cookie of a tunnel and is none.
	for _, request := range []string{
		"GET /onvif HTTP/1.1\r\nHost: lab\r\n\r\n",
		upgradeOf("lab"),
		strings.Replace(upgradeWithCookie, "\r\n", "\r\nHost: lab\r\n", 1),
		"POST /onvif/device_service HTTP/1.1\r\nHost: lab\r\nContent-Type: application/soap+xml\r\n" +
			"X-Sessioncookie: a1\r\nContent-Length: 0\r\n\r\n",
	} {
		if got := status(t, dial(t, s), request); got != http.StatusTeapot {
			t.Errorf("status %d for %.40q, want that of the web", got, request)
		}
	}

	var refusal liberrors.ErrClientBadStatusCode
	_, err := tryWatch(t, strings.Replace(s.url(source, sd), password, "wrong", 1), byHTTP)
	if !errors.As(err, &refusal) || refusal.Code != base.StatusUnauthorized {
		t.Errorf("a wrong password gives %v, want status 401", err)
	}
	v.next(0)
	v.Close()
	eventually(t, "no connection counted", func() bool { return s.Connections() == 0 && s.Newcomers() == 0 })
}

// upgradeOf is a request for a WebSocket that net/http takes: with a host.
func upgradeOf(host string) string {
	return strings.Replace(upgrade, "\r\n", "\r\nHost: "+host+"\r\n", 1)
}

// What clients send, by their sources: libavformat/rtsp.c and http.c of FFmpeg 7.1,
// liveMedia/RTSPClient.cpp of live555, which VLC has, and gstrtspconnection.c of
// GStreamer 1.24.
func TestTunnelsOfClients(t *testing.T) {
	t.Parallel()
	source := newSource(t, builtin(t, "bars"), "")
	s := serve(t, setting{}, source)
	on := front(t, s)
	const (
		tunnelled = "application/x-rtsp-tunnelled\r\n"
		fresh     = "Pragma: no-cache\r\nCache-Control: no-cache\r\n"
		length    = "Content-Length: 32767\r\nExpires: Sun, 9 Jan 1972 00:00:00 GMT\r\n"
		ffmpeg    = "User-Agent: Lavf/61.7.100\r\n"
		vlc       = "CSeq: 1\r\nUser-Agent: LibVLC/3.0.20 (LIVE555 Streaming Media v2016.11.28)\r\nHost: 127.0.0.1\r\n"
		gst       = "Host: 127.0.0.1:8081\r\n"
	)
	for name, by := range map[string]struct{ get, post string }{
		"ffmpeg": {
			ffmpeg + "Range: bytes=0-\r\nConnection: close\r\nHost: 127.0.0.1:8081\r\nIcy-MetaData: 1\r\n" +
				"x-sessioncookie: 5e8dd2f0fc2b9b51\r\nAccept: " + tunnelled + fresh,
			ffmpeg + "Accept: */*\r\nConnection: close\r\nHost: 127.0.0.1:8081\r\nIcy-MetaData: 1\r\n" +
				"x-sessioncookie: 5e8dd2f0fc2b9b51\r\nContent-Type: " + tunnelled + fresh + length,
		},
		"VLC": {
			vlc + "x-sessioncookie: 4e3b6bcff0d8a1b2c3d4e5f\r\nAccept: " + tunnelled + fresh,
			vlc + "x-sessioncookie: 4e3b6bcff0d8a1b2c3d4e5f\r\nContent-Type: " + tunnelled + fresh + length,
		},
		"GStreamer": {
			"x-sessioncookie: kqzfwbtyhavnmdlx\r\nAccept: " + tunnelled + fresh + gst,
			"x-sessioncookie: kqzfwbtyhavnmdlx\r\nAccept: " + tunnelled + "Content-Type: " + tunnelled + fresh + length + gst,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			line := " /" + source.Camera.Name() + "/" + sd + " HTTP/1.1\r\n"
			r, post := joined(t, on, on, []string{"GET" + line + by.get + "\r\n"}, []string{"POST" + line + by.post + "\r\n"})
			goesOn(t, r, encoded{post.Conn}, on.url(source, sd), 1, 1<<10)
		})
	}
}

// The path and the login say what is played, and not the port that a tunnel comes by, nor
// whether its two halves come by the same.
func TestTunnelOfAnotherPort(t *testing.T) {
	t.Parallel()
	source, down := newSource(t, builtin(t, "bars"), ""), newSource(t, builtin(t, "bars"), "")
	down.Camera.Reboot() // for good: nothing runs it
	s := serve(t, setting{}, source, down)
	one, two := front(t, s), front(t, s)
	for name, ports := range map[string][2]*server{
		"of two cameras":           {one, two},
		"of a camera, and of RTSP": {one, s},
		"of RTSP, and of a camera": {s, one},
	} {
		t.Run(name, func(t *testing.T) {
			r, post := joined(t, ports[0], ports[1], whole(tunnelGet), whole(tunnelPost))
			r.do(base.StatusServiceUnavailable, base.Describe, s.url(down, sd), nil)
			goesOn(t, r, encoded{post.Conn}, s.url(source, sd), 1, 1<<10)
			closeIt(t, r.Conn)
			closeIt(t, post.Conn)
			eventually(t, "the two places given back", func() bool { return s.Connections() == 0 && s.Newcomers() == 0 })
		})
	}
}

// The POST may be there first, with a request that waits for the GET.
func TestPostBeforeItsGet(t *testing.T) {
	t.Parallel()
	source := newSource(t, builtin(t, "bars"), "")
	s := serve(t, setting{}, source)
	for name, port := range map[string]*server{"RTSP": s, "the web": front(t, s)} {
		t.Run(name, func(t *testing.T) {
			request := fmt.Sprintf("DESCRIBE %s RTSP/1.0\r\nCSeq: 7\r\n\r\n", s.url(source, sd))
			half(t, port, called(name[:1], tunnelPost)+base64.StdEncoding.EncodeToString([]byte(request)))
			get := dial(t, port)
			send(t, get.Conn, called(name[:1], tunnelGet))
			in := bufio.NewReader(get.Conn)
			if res, err := http.ReadResponse(in, nil); err != nil || res.StatusCode != http.StatusOK {
				t.Fatalf("the GET has the answer %v, %v", res, err)
			}
			var res base.Response
			if err := res.Unmarshal(in); err != nil || res.StatusCode != base.StatusUnauthorized || res.Header["CSeq"][0] != "7" {
				t.Errorf("the request that came with the POST has the answer %v, %v", res, err)
			}
		})
	}
}

// arrivals is a web in memory before a server, and gives what it accepts from.
func arrivals(t testing.TB, s *stream.Server, wrap func(http.Handler) http.Handler) offer {
	t.Helper()
	from := make(offer, 1)
	w := &http.Server{Handler: wrap(s.Tunnel(elsewhere))}
	ended := make(chan error, 1)
	go func() { ended <- w.Serve(from) }()
	t.Cleanup(func() {
		closeIt(t, w)
		if err := <-ended; !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("the web gives %v once it is closed", err)
		}
	})
	return from
}

func alone(tunnel http.Handler) http.Handler { return tunnel }

// The library reads each byte that came, once: those that the web has kept in its buffer,
// the one that net/http reads ahead to see whether the client is there, and the others. Of
// the headers, it reads those that it looks at.
func TestBytesOfATunnel(t *testing.T) {
	t.Parallel()
	const (
		get  = "GET /lab/sd HTTP/1.1\r\nAccept: application/x-rtsp-tunnelled\r\nX-Sessioncookie: a1\r\n\r\n"
		post = "POST /lab/sd HTTP/1.0\r\nContent-Length: 32767\r\nContent-Type: application/x-rtsp-tunnelled\r\n" +
			"X-Sessioncookie: a1\r\n\r\n"
	)
	s, ln, _ := offered(t)
	defer closeIt(t, ln)
	from := arrivals(t, s, alone)
	for _, test := range []struct{ name, sent, body, read string }{
		{"GET", tunnelGet, "", get},
		{"GET and more", tunnelGet, "what follows", get},
		{"POST", tunnelPost, "", post},
		{"POST and its body", tunnelPost, "T1BUSU9OUw==", post},
		{"POST of no length", strings.Replace(tunnelPost, "Content-Length: 32767\r\n", "", 1), "T1BUSU9OUw==",
			strings.Replace(post, "Content-Length: 32767\r\n", "", 1)},
		// The buffer of the web is of 4 KB.
		{"POST and a long body", tunnelPost, strings.Repeat("T1BU", 3<<10), post},
		{"a query", strings.Replace(tunnelGet, "/lab/sd", "/lab/sd?a=%0d%0aX:%20b", 1), "", strings.Replace(get, "/lab/sd", "/lab/sd?a=%0d%0aX:%20b", 1)},
		{"a value on two lines", called("a\r\n 1", tunnelGet), "", called("a 1", get)},
		{"two cookies", strings.Replace(tunnelGet, "\r\n\r\n", "\r\nX-Sessioncookie: b2\r\n\r\n", 1), "", get},
		{"other headers, of 12 KB", strings.Replace(padded(12<<10), "X-Padding", "Cookie", 1), "", get},
	} {
		text := test.sent + test.body
		cuts := [][]string{{text}, strings.Split(text, "")}
		for i := 1; i < min(len(text), 300); i++ {
			cuts = append(cuts, []string{text[:i], text[i:]})
		}
		for i, pieces := range cuts {
			if got, want := handed(t, ln, from, pieces), test.read+test.body; got != want {
				t.Fatalf("%s, cut %d: the library reads %.300q, want %.300q", test.name, i, got, want)
			}
		}
	}

	// The byte that is read ahead is known to be, in this one.
	ahead := make(chan struct{})
	from = arrivals(t, s, func(tunnel http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			<-ahead
			tunnel.ServeHTTP(w, r)
		})
	})
	client, server := net.Pipe()
	from <- ofTCP(server)
	send(t, client, tunnelGet, "w")
	close(ahead)
	c := accept(t, ln)
	go func() {
		if _, err := io.WriteString(client, "hat follows"); err != nil {
			t.Error(err)
		}
		closeIt(t, client)
	}()
	if got, err := io.ReadAll(c); err != nil || string(got) != get+"what follows" {
		t.Errorf("the library reads %q, %v, want %q", got, err, get+"what follows")
	}
	closeIt(t, c)
}

// handed has a client send its pieces to a web, one write each, then leave. It gives what
// the library reads of them.
func handed(t testing.TB, ln net.Listener, from offer, pieces []string) string {
	t.Helper()
	client, server := net.Pipe()
	from <- ofTCP(server)
	var wg sync.WaitGroup
	wg.Go(func() {
		for _, piece := range pieces {
			if _, err := io.WriteString(client, piece); err != nil {
				t.Error(err)
			}
		}
		closeIt(t, client)
	})
	c := accept(t, ln)
	got, err := io.ReadAll(c)
	if err != nil {
		t.Errorf("after %d bytes: %v", len(got), err)
	}
	wg.Wait()
	closeIt(t, c)
	return string(got)
}

// What the port of RTSP refuses is refused here.
func TestTunnelOfTooLongACookie(t *testing.T) {
	t.Parallel()
	source := newSource(t, builtin(t, "bars"), "")
	s := front(t, serve(t, setting{}, source))
	r := dial(t, s)
	send(t, r.Conn, called(strings.Repeat("a", 9<<10), tunnelGet))
	refusedByHTTP(t, r)
	eventually(t, "the place given back", func() bool { return s.Connections() == 0 && s.Newcomers() == 0 })
}

// ask connects a client to a web in memory, and sends a request. The system would close a
// socket that is forgotten, sooner or later, and nobody closes this.
func ask(t testing.TB, from offer, request string) *raw {
	t.Helper()
	client, server := net.Pipe()
	if err := client.SetDeadline(time.Now().Add(patience)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeIt(t, client) })
	from <- ofTCP(server)
	send(t, client, request)
	return &raw{Conn: client, t: t}
}

// A web that serves too soon, or too late, or faster than the library takes what comes.
func TestTunnelThatNobodyTakes(t *testing.T) {
	t.Parallel()
	source := newSource(t, builtin(t, "bars"), "")
	closed := func(t *testing.T, from offer) { // two
		t.Helper()
		ask(t, from, tunnelGet).closed()
		ask(t, from, tunnelPost).closed()
	}
	t.Run("before Start", func(t *testing.T) {
		s, err := stream.New(stream.Options{Host: "127.0.0.1"}, []stream.Source{source})
		if err != nil {
			t.Fatal(err)
		}
		closed(t, arrivals(t, s, alone))
	})
	t.Run("after Close", func(t *testing.T) {
		s := serve(t, setting{}, source)
		from := arrivals(t, s.Server, alone)
		s.Close()
		closed(t, from)
		if n := s.Connections(); n != 0 {
			t.Errorf("%d connections once the server is closed", n)
		}
		if n := s.Refused(); n != 0 {
			t.Errorf("%d are told of as refused for want of room, once the server is closed", n)
		}
	})
	t.Run("too many at once", func(t *testing.T) {
		s, ln, _ := offered(t)
		from := arrivals(t, s, alone)
		var waiting []*raw
		for i := range stream.MaxHanded {
			waiting = append(waiting, ask(t, from, tunnelGet))
			eventually(t, "one more that waits", func() bool { return s.Connections() == i+1 })
		}
		closed(t, from)
		if n := s.Connections(); n != stream.MaxHanded {
			t.Errorf("%d connections wait, want %d", n, stream.MaxHanded)
		}
		if n := s.Refused(); n != 1 {
			t.Errorf("%d refused after the line of the log on the first of two", n)
		}
		closeIt(t, accept(t, ln))
		waiting = append(waiting, ask(t, from, tunnelGet))
		eventually(t, "the place of one that is taken", func() bool { return s.Connections() == stream.MaxHanded })
		closeIt(t, ln)
		if n := s.Connections(); n != 0 {
			t.Errorf("%d connections once the listener is closed", n)
		}
		for _, r := range waiting {
			r.closed()
		}
	})
	// The library has taken as many as the viewers and the newcomers may hold, and takes no
	// more: those that then wait for it have places of their own.
	t.Run("beside all that are taken", func(t *testing.T) {
		const taken = 2*stream.MaxSessions + 2*stream.MaxNewcomers
		s, ln, _ := offered(t)
		defer closeIt(t, ln)
		hand := func() *raw {
			client, server := net.Pipe()
			r := rawOn(t, client)
			s.Hand(ofTCP(server)) // which waits for nothing
			return r
		}
		for i := range taken {
			hand()
			if n := s.Connections(); n != i+1 {
				t.Fatalf("%d connections, want %d", n, i+1)
			}
			accept(t, ln) // and Close of the listener closes it
		}
		for range stream.MaxSessions {
			hand()
		}
		if n := s.Connections(); n != taken+stream.MaxSessions {
			t.Fatalf("%d connections, want %d that are taken and %d that wait", n, taken, stream.MaxSessions)
		}
		accept(t, ln) // one that waited: there is room to wait, and it is for the bound to refuse
		hand().closed()
		if n := s.Connections(); n != taken+stream.MaxSessions {
			t.Errorf("%d connections once one more has come, want %d", n, taken+stream.MaxSessions)
		}
	})
	// The library takes one as it comes, and the web hands each over at once: the halves of
	// all the viewers that a camera may have are kept, when the library has taken none.
	t.Run("the viewers of a camera at once", func(t *testing.T) {
		const halves = 2 * stream.MaxSessionsPerCamera
		s, ln, _ := offered(t)
		defer closeIt(t, ln)
		from := arrivals(t, s, alone)
		for range halves / 2 {
			ask(t, from, tunnelGet)
			ask(t, from, tunnelPost)
		}
		eventually(t, told(func() string { return fmt.Sprintf("%d halves kept, %d are", halves, s.Connections()) }),
			func() bool { return s.Connections() == halves })
	})
	// A web may listen on what is not TCP, on which the library would end the process.
	t.Run("not of TCP", func(t *testing.T) {
		s := serve(t, setting{}, source)
		from := arrivals(t, s.Server, alone)
		client, pipe := net.Pipe()
		defer closeIt(t, client)
		if err := client.SetDeadline(time.Now().Add(patience)); err != nil {
			t.Fatal(err)
		}
		from <- pipe
		send(t, client, tunnelGet)
		(&raw{Conn: client, t: t}).closed()
		if n := s.Connections(); n != 0 {
			t.Errorf("%d connections, want none", n)
		}
	})
	t.Run("by a server that cannot", func(t *testing.T) {
		s, ln, _ := offered(t)
		defer closeIt(t, ln)
		r := httptest.NewRequest(http.MethodGet, "/lab/sd", nil)
		r.Header.Set("Accept", "application/x-rtsp-tunnelled")
		r.Header.Set("X-Sessioncookie", "a1")
		answer := httptest.NewRecorder()
		s.Tunnel(elsewhere).ServeHTTP(answer, r)
		if answer.Code != http.StatusInternalServerError {
			t.Errorf("status %d, want 500", answer.Code)
		}
	})
}

// Halves come from everywhere as the server is closed: none is left, for -race too.
func TestCloseAsTunnelsCome(t *testing.T) {
	t.Parallel()
	source := newSource(t, builtin(t, "bars"), "")
	for range 16 {
		s := serve(t, setting{}, source)
		on := front(t, s)
		var clients sync.WaitGroup
		come := make(chan struct{}, 8)
		for range cap(come) {
			clients.Go(func() {
				first := sync.OnceFunc(func() { come <- struct{}{} })
				defer first()
				// The first is under way as the server is closed, the second comes then or after.
				for range 2 {
					c, err := net.Dial("tcp4", on.host)
					if err != nil {
						t.Error(err)
						return
					}
					freesPort(t, c)
					if err := c.SetDeadline(time.Now().Add(patience)); err != nil {
						t.Error(err)
					}
					if _, err := io.WriteString(c, tunnelGet); err != nil {
						t.Error(err)
					}
					first()
					// The answer, or none, then the end, for which the library may wait.
					if _, err := io.Copy(io.Discard, c); err != nil && !errors.Is(err, syscall.ECONNRESET) {
						t.Errorf("the connection stays open: %v", err)
					}
					closeIt(t, c)
				}
			})
		}
		for range cap(come) {
			<-come
		}
		s.Close()
		if err := s.Wait(); err != nil {
			t.Error(err)
		}
		clients.Wait()
		if n := s.Connections(); n != 0 {
			t.Errorf("%d connections once the server is closed", n)
		}
	}
}

// Twice as many halves as may wait, that never meet, by the ports of three cameras. Their
// client leaves most of them open, and goes from the others. Not parallel: it counts the
// goroutines of the process.
func TestHalvesLeftOpen(t *testing.T) {
	const each = 32 // places on the web of a camera
	source := newSource(t, builtin(t, "bars"), "")
	s := serve(t, setting{}, source)
	begun, release := make(chan struct{}, each), make(chan struct{})
	holds := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		begun <- struct{}{}
		<-release
	})
	var ports []*server
	for range 3 {
		ports = append(ports, behind(t, s.Server, s.Tunnel(holds)))
	}
	defer close(release)
	idle := runtime.NumGoroutine()
	known := watch(t, ports[0].url(source, sd), byHTTP)
	known.next(0)

	for i := range 2 * stream.MaxNewcomers {
		request := tunnelGet
		if i%2 == 0 {
			request = tunnelPost
		}
		r := half(t, ports[i%len(ports)], called(fmt.Sprint("half", i), request))
		freesPort(t, r.Conn)
		if i%5 == 0 {
			closeIt(t, r.Conn)
		}
		if newcomers := s.Newcomers(); newcomers > stream.MaxNewcomers {
			t.Fatalf("after %d halves, %d newcomers", i+1, newcomers)
		}
	}
	// Who plays plays on, and who has the password comes in.
	for range len(known.packets[0]) + 1 {
		known.next(0)
	}
	late := watch(t, ports[1].url(source, sd), byHTTP)
	late.next(0)
	late.Close()
	known.Close()
	roomIn(t, s, idle)

	// Each web has all its places, and no more.
	for i, port := range ports {
		for range each {
			send(t, dial(t, port).Conn, "GET / HTTP/1.1\r\nHost: lab\r\n\r\n")
			select {
			case <-begun:
			case <-time.After(patience):
				t.Fatalf("port %d has lost a place", i)
			}
		}
		// One more waits for a place, and has the first that is given back.
		send(t, dial(t, port).Conn, "GET / HTTP/1.1\r\nHost: lab\r\n\r\n")
		select {
		case <-begun:
			t.Fatalf("port %d has a place more", i)
		case <-time.After(200 * time.Millisecond): // who waits looks after 100
		}
		release <- struct{}{}
		select {
		case <-begun:
		case <-time.After(patience):
			t.Fatalf("port %d: who waits does not have the place that is given back", i)
		}
		for range each {
			release <- struct{}{} // or the next port would have one of these released
		}
	}
}

// All the viewers that a camera may have play by the port of its web, on as many connections
// as that has places, and it answers beside them.
func TestTunnelsLeaveTheWeb(t *testing.T) {
	t.Parallel()
	source := newSource(t, builtin(t, "bars"), "")
	s := front(t, serve(t, setting{}, source))
	var viewers []*viewer
	for range stream.MaxSessionsPerCamera {
		viewers = append(viewers, watch(t, s.url(source, sd), byHTTP))
	}
	if n := s.Connections(); n != 2*stream.MaxSessionsPerCamera {
		t.Errorf("%d connections, want 2 for each of %d viewers", n, len(viewers))
	}
	if got := status(t, dial(t, s), "GET / HTTP/1.1\r\nHost: lab\r\n\r\n"); got != http.StatusTeapot {
		t.Errorf("status %d from the web, want its own", got)
	}
	for _, v := range viewers {
		v.next(0)
	}
	var full liberrors.ErrClientBadStatusCode
	if _, err := tryWatch(t, s.url(source, sd), byHTTP); !errors.As(err, &full) || full.Code != base.StatusNotEnoughBandwidth {
		t.Errorf("one viewer more gives %v, want status 453", err)
	}
}

// Who has no password holds all the places that it may, and takes them back before each of
// the last viewers, and before one by TCP. As many viewers as there may be come through HTTP:
// each is let in, for a newcomer that waits is closed before anybody is refused. So is the
// one by TCP after them.
func TestIdleTunnelsGiveWay(t *testing.T) {
	t.Parallel()
	var sources []stream.Source
	for range stream.MaxSessions / stream.MaxSessionsPerCamera {
		sources = append(sources, newSource(t, builtin(t, "bars"), ""))
	}
	s := serve(t, setting{}, sources...)
	tunnel := func(name string) (get, post *raw) {
		get, post = unseen(t, s), unseen(t, s)
		join(t, get, post, whole(called(name, tunnelGet)), whole(called(name, tunnelPost)))
		return get, post
	}

	var held []*raw // by the attacker
	var named int
	// take has the attacker leave what it holds, and take all that it may beside the viewers:
	// a tunnel for each newcomer but one, which is a connection alone. It cannot have a tunnel
	// for that one too, as the halves of a tunnel that is joined are newcomers for a moment.
	take := func(viewers int) {
		for _, r := range held {
			closeIt(t, r.Conn)
		}
		held = held[:0]
		places := func() int { return s.Connections() - 2*viewers }
		eventually(t, "the attacker gone", func() bool { return places() == 0 && s.Newcomers() == 0 })
		// The library may note a joined tunnel before its halves have ended. Then the oldest
		// makes room for it, and another try is needed.
		for tries := 0; s.Newcomers() < stream.MaxNewcomers-1; tries++ {
			if tries == 10*stream.MaxNewcomers {
				t.Fatalf("%d tunnels held after %d tries", s.Newcomers(), tries)
			}
			named++
			get, post := tunnel(fmt.Sprint("idle", named))
			get.do(base.StatusOK, base.Options, "rtsp://"+s.host, nil) // which is no login
			held = append(held, get, post)
			eventually(t, "its halves gone", func() bool { return places() == 2*s.Newcomers() })
		}
		alone := unseen(t, s)
		alone.do(base.StatusOK, base.Options, "rtsp://"+s.host, nil)
		held = append(held, alone)
		if n, newcomers := places(), s.Newcomers(); n != 2*stream.MaxNewcomers-1 || newcomers != stream.MaxNewcomers {
			t.Fatalf("the attacker holds %d places with %d newcomers", n, newcomers)
		}
	}

	var pictures, reading sync.WaitGroup
	t.Cleanup(reading.Wait) // until the cleanups of the connections, which run before
	for i := range stream.MaxSessions {
		if i == 0 || i >= stream.MaxSessions-4 {
			take(i)
		}
		t.Logf("viewer %d comes, with %d connections there", i+1, s.Connections())
		r, _ := tunnel(fmt.Sprint("viewer", i))
		address := s.url(sources[i/stream.MaxSessionsPerCamera], sd)
		r.authenticate(address, admin.Name, password)
		r.setup(base.StatusOK, address, 0)
		r.do(base.StatusOK, base.Play, address, nil)
		// A picture is a while coming, so they are not waited for one after the other. It
		// reads on, for the server to have no reason to leave it.
		pictures.Add(1)
		reading.Go(func() {
			seen := func() bool {
				defer pictures.Done()
				for {
					f, err := r.conn.ReadInterleavedFrame()
					if err != nil {
						t.Errorf("viewer %d has no picture: %v", i+1, err)
						return false
					}
					if f.Channel == 0 {
						return true
					}
				}
			}
			if !seen() {
				return
			}
			if err := r.SetDeadline(time.Time{}); err != nil {
				t.Error(err)
			}
			if _, err := io.Copy(io.Discard, r.Conn); err != nil && !errors.Is(err, net.ErrClosed) {
				t.Log(err)
			}
		})
	}
	pictures.Wait()
	take(stream.MaxSessions)
	one := dial(t, s)
	one.authenticate(s.url(sources[0], sd), admin.Name, password)
	one.do(base.StatusOK, base.Describe, s.url(sources[0], sd), nil)
	if _, all := s.Sessions(sources[0].Camera.Name()); all != stream.MaxSessions {
		t.Errorf("%d viewers play, want %d", all, stream.MaxSessions)
	}
}

// Whatever a request says, what is put back of it is one request that opens the same half of
// the same tunnel, and what follows is what followed.
func FuzzHead(f *testing.F) {
	for _, seed := range []string{
		tunnelGet, tunnelPost, tunnelAndUpgrade, upgradeWithCookie, padded(8 << 10),
		called("a\rb", tunnelGet), called("a\r\n\tb", tunnelGet), called("a: b\x00\xff", tunnelGet),
		strings.Replace(tunnelGet, "/lab/sd", "http://lab:80/lab/sd?a#b", 1),
		strings.Replace(tunnelGet, "/lab/sd", "*", 1),
		strings.Replace(tunnelPost, "Content-Length: 32767", "Transfer-Encoding: chunked", 1),
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, sent string) {
		r, err := http.ReadRequest(bufio.NewReader(strings.NewReader(sent)))
		if err != nil || !stream.OpensTunnel(r) {
			return
		}
		in := bufio.NewReader(io.MultiReader(strings.NewReader(string(stream.Head(r))), strings.NewReader("what follows")))
		again, err := http.ReadRequest(in)
		if err != nil {
			t.Fatalf("%q is read back with %v", stream.Head(r), err)
		}
		// net/http lets no end of a line in a value, and the fuzzer has some that it would refuse.
		cookie := strings.TrimSpace(strings.ReplaceAll(r.Header.Get("X-Sessioncookie"), "\r", " "))
		if !stream.OpensTunnel(again) || again.Method != r.Method || again.RequestURI != r.RequestURI || again.Proto != r.Proto ||
			again.Header.Get("X-Sessioncookie") != cookie || len(again.Header) > 4 {
			t.Errorf("%q is read back as %+v", sent, again)
		}
		if rest, err := io.ReadAll(in); err != nil || string(rest) != "what follows" {
			t.Errorf("%q is followed by %q, %v", stream.Head(r), rest, err)
		}
	})
}
