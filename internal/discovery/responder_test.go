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

package discovery

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"net"
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ontavu/cams-go-utils/utils"
	"github.com/ontavu/cams-mock/internal/uuid"
	"github.com/ontavu/go-wsd/v2/wsd"
	"github.com/ontavu/go-wsd/v2/wsd/transport"
)

// The numbers of the design, written again: a test that took them from the code would
// follow a mistake there.
const (
	ms            = time.Millisecond
	answerDelay   = 500 * ms // the longest, and that of a Hello
	leastRepeat   = 50 * ms
	mostRepeat    = 250 * ms
	maxAnswerSize = 1400 // it stays under, see TestCompose_Size
	cameraCount   = 32
	queueSize     = 512
)

// camera is a Target that a test changes.
type camera struct {
	id    uuid.UUID
	xaddr string

	mu           sync.Mutex
	scopes       []string
	version      uint32
	hidden, down bool
}

func (c *camera) set(f func(c *camera)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	f(c)
}

func (c *camera) UUID() uuid.UUID { return c.id }
func (c *camera) XAddr() string   { return c.xaddr }

func (c *camera) ScopeURIs() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.scopes
}

func (c *camera) MetadataVersion() uint32 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.version
}

func (c *camera) Discoverable() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return !c.hidden
}

func (c *camera) Down() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.down
}

// newCameras makes cameras with the scopes of the program's, and drawn UUIDs.
func newCameras(n int) []*camera {
	var all []*camera
	for i := range n {
		all = append(all, &camera{
			id:      uuid.V4(),
			xaddr:   fmt.Sprintf("http://192.0.2.7:%d/onvif/device_service", 8081+i),
			version: 1,
			scopes: []string{
				"onvif://www.onvif.org/Profile/Streaming",
				"onvif://www.onvif.org/hardware/cams-mock",
				fmt.Sprintf("onvif://www.onvif.org/name/lab-%d", i+1),
				"onvif://www.onvif.org/type/video_encoder",
			},
		})
	}
	return all
}

// packet is a datagram, sent or to be read.
type packet struct {
	at   time.Time
	data string
	peer net.Addr
}

// socket is a conn without a network.
type socket struct {
	inbox  chan packet
	closed chan struct{}
	close  func()

	mu       sync.Mutex
	sent     []packet
	deadline time.Time
	readErr  error         // what every read fails with, but one that has begun
	writeErr error         // what every write fails with
	stuck    bool          // it takes nothing more: a write waits for its deadline
	linger   time.Duration // what a read takes to end, once the socket is closed
	reading  bool
}

func newSocket() *socket {
	s := &socket{inbox: make(chan packet), closed: make(chan struct{})}
	s.close = sync.OnceFunc(func() { close(s.closed) })
	return s
}

func (s *socket) set(f func(s *socket)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f(s)
}

func (s *socket) ReadFrom(b []byte) (int, net.Addr, error) {
	s.mu.Lock()
	err, linger := s.readErr, s.linger
	s.reading = true
	s.mu.Unlock()
	defer s.set(func(s *socket) { s.reading = false })
	if err != nil {
		return 0, nil, err
	}
	select {
	case p := <-s.inbox:
		return copy(b, p.data), p.peer, nil
	case <-s.closed:
		time.Sleep(linger)
		return 0, nil, &net.OpError{Op: "read", Net: "udp", Err: net.ErrClosed}
	}
}

func (s *socket) SetWriteDeadline(t time.Time) error {
	s.set(func(s *socket) { s.deadline = t })
	return nil
}

func (s *socket) WriteTo(b []byte, to net.Addr) (int, error) {
	s.mu.Lock()
	err, stuck, deadline := s.writeErr, s.stuck, s.deadline
	s.mu.Unlock()
	if stuck {
		var expired <-chan time.Time
		if !deadline.IsZero() {
			expired = time.After(time.Until(deadline))
		}
		select {
		case <-expired:
			err = os.ErrDeadlineExceeded
		case <-s.closed:
			err = net.ErrClosed
		}
	}
	select {
	case <-s.closed:
		err = net.ErrClosed
	default:
	}
	if err != nil {
		return 0, &net.OpError{Op: "write", Net: "udp", Err: err}
	}
	s.set(func(s *socket) { s.sent = append(s.sent, packet{at: time.Now(), data: string(b), peer: to}) })
	return len(b), nil
}

func (s *socket) Close() error {
	s.close()
	return nil
}

// take gives what was sent since the last time.
func (s *socket) take() []packet {
	s.mu.Lock()
	defer s.mu.Unlock()
	sent := s.sent
	s.sent = nil
	return sent
}

var (
	group4 = net.UDPAddrFromAddrPort(netip.MustParseAddrPort("239.255.255.250:3702"))
	group6 = net.UDPAddrFromAddrPort(netip.MustParseAddrPort("[ff02::c]:3702"))
)

// bench is a Responder under test, in a bubble of synctest.
type bench struct {
	*Responder
	t        *testing.T
	families []family
	cancel   func()
	done     chan error
}

// setup is what a test changes of a bench.
type setup struct {
	families int                                    // 1 when it is zero
	draw     func(most time.Duration) time.Duration // at random when it is nil
	networks func() ([]netip.Prefix, error)         // testNetworks when it is nil
}

// The link of a bench: networks of each family, and an address on another.
func testNetworks() ([]netip.Prefix, error) {
	return []netip.Prefix{
		netip.MustParsePrefix("192.0.2.7/24"),
		netip.MustParsePrefix("fe80::7/64"),
		netip.MustParsePrefix("198.51.100.7/32"),
		netip.MustParsePrefix("203.0.113.0/31"),
	}, nil
}

func newBench(t *testing.T, cameras []*camera, s setup) *bench {
	t.Helper()
	b := &bench{t: t, done: make(chan error, 1)}
	var open []func() (family, error)
	for i := range max(s.families, 1) {
		f := family{in: newSocket(), out: newSocket(), group: []net.Addr{group4, group6}[i]}
		b.families = append(b.families, f)
		open = append(open, func() (family, error) { return f, nil })
	}
	if s.draw == nil {
		s.draw = rand.N[time.Duration]
	}
	if s.networks == nil {
		s.networks = testNetworks
	}
	var targets []Target
	for _, c := range cameras {
		targets = append(targets, c)
	}
	b.Responder = newResponder(targets, open, s.networks, s.draw)
	return b
}

func (b *bench) in(family int) *socket  { return b.families[family].in.(*socket) }
func (b *bench) out(family int) *socket { return b.families[family].out.(*socket) }

func (b *bench) start() {
	ctx, cancel := context.WithCancel(b.t.Context())
	b.cancel = cancel
	go func() { b.done <- b.Run(ctx) }()
}

// stop ends Run, and gives how long it took.
func (b *bench) stop() time.Duration {
	b.t.Helper()
	b.cancel()
	start := time.Now()
	if err := <-b.done; err != nil {
		b.t.Errorf("Run() = %v", err)
	}
	return time.Since(start)
}

// startQuiet starts, and lets the Hellos go by.
func (b *bench) startQuiet() {
	b.start()
	time.Sleep(answerDelay + mostRepeat)
	synctest.Wait()
	for i := range b.families {
		b.out(i).take()
	}
}

// receive has a family read a datagram.
func (b *bench) receive(family int, from, data string) {
	b.t.Helper()
	peer := net.UDPAddrFromAddrPort(netip.MustParseAddrPort(from))
	select {
	case b.in(family).inbox <- packet{data: data, peer: peer}:
	case <-time.After(time.Hour):
		b.stop()
		b.t.Fatal("nobody reads the socket")
	}
	synctest.Wait()
}

// heard is a datagram that was sent, as a client reads it.
type heard struct {
	packet
	kind                         kind
	id, relatesTo, to            string
	instance                     int64
	number                       uint64
	camera, types, scopes, xaddr string
	version                      uint32
}

// read reads what was sent, each strictly.
func read(t *testing.T, sent []packet) []heard {
	t.Helper()
	type service struct {
		Address string `xml:"http://schemas.xmlsoap.org/ws/2004/08/addressing EndpointReference>Address"`
		Types   string `xml:"http://schemas.xmlsoap.org/ws/2005/04/discovery Types"`
		Scopes  string `xml:"http://schemas.xmlsoap.org/ws/2005/04/discovery Scopes"`
		XAddrs  string `xml:"http://schemas.xmlsoap.org/ws/2005/04/discovery XAddrs"`
		Version uint32 `xml:"http://schemas.xmlsoap.org/ws/2005/04/discovery MetadataVersion"`
	}
	var all []heard
	for _, p := range sent {
		var e struct {
			XMLName xml.Name `xml:"http://www.w3.org/2003/05/soap-envelope Envelope"`
			Header  struct {
				Action    string `xml:"http://schemas.xmlsoap.org/ws/2004/08/addressing Action"`
				MessageID string `xml:"http://schemas.xmlsoap.org/ws/2004/08/addressing MessageID"`
				RelatesTo string `xml:"http://schemas.xmlsoap.org/ws/2004/08/addressing RelatesTo"`
				To        string `xml:"http://schemas.xmlsoap.org/ws/2004/08/addressing To"`
				Sequence  struct {
					InstanceID    int64  `xml:"InstanceId,attr"`
					MessageNumber uint64 `xml:"MessageNumber,attr"`
				} `xml:"http://schemas.xmlsoap.org/ws/2005/04/discovery AppSequence"`
			} `xml:"http://www.w3.org/2003/05/soap-envelope Header"`
			Body struct {
				Hello        *service `xml:"http://schemas.xmlsoap.org/ws/2005/04/discovery Hello"`
				Bye          *service `xml:"http://schemas.xmlsoap.org/ws/2005/04/discovery Bye"`
				ProbeMatch   *service `xml:"http://schemas.xmlsoap.org/ws/2005/04/discovery ProbeMatches>ProbeMatch"`
				ResolveMatch *service `xml:"http://schemas.xmlsoap.org/ws/2005/04/discovery ResolveMatches>ResolveMatch"`
			} `xml:"http://www.w3.org/2003/05/soap-envelope Body"`
		}
		if err := xml.Unmarshal([]byte(p.data), &e); err != nil {
			t.Fatalf("%v, in %s", err, p.data)
		}
		bodies := map[kind]*service{hello: e.Body.Hello, bye: e.Body.Bye, probeMatches: e.Body.ProbeMatch,
			resolveMatches: e.Body.ResolveMatch}
		maps.DeleteFunc(bodies, func(_ kind, s *service) bool { return s == nil })
		if len(bodies) != 1 {
			t.Fatalf("%d bodies in %s", len(bodies), p.data)
		}
		for k, s := range bodies {
			if want := nsDiscovery + "/" + string(k); e.Header.Action != want {
				t.Fatalf("the action of a %s is %s", k, e.Header.Action)
			}
			all = append(all, heard{
				packet: p, kind: k, id: e.Header.MessageID, relatesTo: e.Header.RelatesTo, to: e.Header.To,
				instance: e.Header.Sequence.InstanceID, number: e.Header.Sequence.MessageNumber,
				camera: s.Address, types: s.Types, scopes: s.Scopes, xaddr: s.XAddrs, version: s.Version,
			})
		}
	}
	return all
}

// twice checks that each message was sent as two copies of the same bytes to the
// same address, the second at its time after the first, and gives the first ones.
func twice(t *testing.T, sent []packet) []heard {
	t.Helper()
	var firsts []heard
	copies := map[string][]heard{}
	for _, m := range read(t, sent) {
		if len(copies[m.id]) == 0 {
			firsts = append(firsts, m)
		}
		copies[m.id] = append(copies[m.id], m)
	}
	for id, all := range copies {
		if len(all) != 2 {
			t.Errorf("%d copies of the %s %s, want 2", len(all), all[0].kind, id)
			continue
		}
		if all[0].data != all[1].data || all[0].peer.String() != all[1].peer.String() {
			t.Errorf("the copies of the %s %s differ", all[0].kind, id)
		}
		if after := all[1].at.Sub(all[0].at); after < leastRepeat || after > mostRepeat {
			t.Errorf("the second copy of a %s comes %s after the first", all[0].kind, after)
		}
	}
	return firsts
}

// said tells what was sent, in short: "Hello 1" for the first camera's.
func said(t *testing.T, cameras []*camera, sent []packet) string {
	t.Helper()
	var all []string
	for _, m := range read(t, sent) {
		at := slices.IndexFunc(cameras, func(c *camera) bool { return c.id.URN() == m.camera })
		all = append(all, fmt.Sprintf("%s %d", m.kind, at+1))
	}
	return strings.Join(all, ", ")
}

// fixed draws the same delay each time, or the most it may.
func fixed(d time.Duration) func(time.Duration) time.Duration {
	return func(most time.Duration) time.Duration { return min(d, most) }
}

func TestRun_HellosAndByes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cameras := newCameras(32)
		b := newBench(t, cameras, setup{})
		made := time.Now()
		time.Sleep(3 * time.Second)
		start := time.Now()
		b.start()
		time.Sleep(time.Minute)
		hellos := twice(t, b.out(0).take())
		took := b.stop()
		byes := twice(t, b.out(0).take())

		if len(hellos) != 32 || len(byes) != 32 {
			t.Fatalf("%d Hellos and %d Byes, want 32 of each", len(hellos), len(byes))
		}
		if took > time.Second {
			t.Errorf("Run took %s to end, want a second at most", took)
		}
		instants := map[time.Time]bool{}
		number := uint64(0)
		ids := map[string]bool{}
		for i, m := range slices.Concat(hellos, byes) {
			want := hello
			if i >= 32 {
				want = bye
			}
			at := slices.IndexFunc(cameras, func(c *camera) bool { return c.id.URN() == m.camera })
			if m.kind != want || at < 0 {
				t.Fatalf("message %d is a %s of %s, want a %s of a camera", i, m.kind, m.camera, want)
			}
			if m.peer != net.Addr(group4) || m.to != toEverybody || m.relatesTo != "" {
				t.Errorf("a %s goes to %s, says %s, about %q", m.kind, m.peer, m.to, m.relatesTo)
			}
			if ids[string(m.kind)+m.camera] {
				t.Errorf("two %ss of %s", m.kind, m.camera)
			}
			ids[string(m.kind)+m.camera] = true
			if m.number != number+1 || m.instance != made.Unix() {
				t.Errorf("a %s is number %d of %d, after number %d", m.kind, m.number, m.instance, number)
			}
			number = m.number
			if m.kind == bye {
				if m.types+m.scopes+m.xaddr != "" {
					t.Errorf("a Bye says more than who leaves: %s", m.data)
				}
				continue
			}
			c := cameras[at]
			if m.types != types || m.scopes != strings.Join(c.scopes, " ") || m.xaddr != c.xaddr || m.version != 1 {
				t.Errorf("the Hello of camera %d is %+v", at+1, m)
			}
			if after := m.at.Sub(start); after < 0 || after > answerDelay {
				t.Errorf("a Hello leaves after %s, want %s at most", after, answerDelay)
			}
			instants[m.at] = true
		}
		// The chance that three of them draw the same nanosecond is nil.
		if len(instants) < 31 {
			t.Errorf("32 Hellos leave at %d instants", len(instants))
		}
		for _, s := range []*socket{b.in(0), b.out(0)} {
			select {
			case <-s.closed:
			default:
				t.Error("a socket is still open after Run")
			}
		}
	})
}

// What is said goes to the group of every family.
func TestRun_TwoFamilies(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cameras := newCameras(2)
		b := newBench(t, cameras, setup{families: 2})
		b.start()
		time.Sleep(time.Minute)
		b.stop()
		v4, v6 := twice(t, b.out(0).take()), twice(t, b.out(1).take())
		if len(v4) != 4 || len(v6) != 4 {
			t.Fatalf("%d messages over IPv4 and %d over IPv6, want 4", len(v4), len(v6))
		}
		for i := range v4 {
			if v4[i].data != v6[i].data || v6[i].peer != net.Addr(group6) {
				t.Errorf("message %d differs between the families", i+1)
			}
		}
	})
}

func TestRun_AlreadyEnded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBench(t, newCameras(2), setup{draw: fixed(0)})
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if err := b.Run(ctx); err != nil {
			t.Fatal(err)
		}
		if sent := b.out(0).take(); len(sent) != 0 {
			t.Errorf("%d messages sent, want none: no Hello has left", len(sent))
		}
	})
}

// A camera that is hidden, or down, says nothing, ONVIF Core section 7.2, and it is
// asked when a message leaves.
func TestAnnounce_Silent(t *testing.T) {
	hide := func(c *camera) { c.hidden = true }
	fall := func(c *camera) { c.down = true }
	// Each Hello leaves 200 ms after it is called for, and again 250 ms later.
	for _, tc := range []struct {
		name   string
		after  time.Duration // when the camera changes, from the start
		change func(c *camera)
		hellos string
		byes   string
	}{
		{"never hidden", 0, func(*camera) {}, "Hello 1, Hello 1", "Bye 1, Bye 1"},
		{"hidden from the start", 0, hide, "", ""},
		{"hidden while its Hello waits", 100 * ms, hide, "", ""},
		{"hidden between the copies", 300 * ms, hide, "Hello 1", ""},
		{"hidden after its Hello", time.Second, hide, "Hello 1, Hello 1", ""},
		{"down from the start", 0, fall, "", ""},
		{"down while its Hello waits", 100 * ms, fall, "", ""},
		{"down between the copies", 300 * ms, fall, "Hello 1", "Bye 1, Bye 1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cameras := newCameras(1)
				b := newBench(t, cameras, setup{draw: fixed(200 * ms)})
				if tc.after == 0 {
					cameras[0].set(tc.change)
				}
				b.start()
				time.Sleep(tc.after)
				cameras[0].set(tc.change)
				time.Sleep(time.Minute)
				if got := said(t, cameras, b.out(0).take()); got != tc.hellos {
					t.Errorf("it said %q, want %q", got, tc.hellos)
				}
				b.stop()
				if got := said(t, cameras, b.out(0).take()); got != tc.byes {
					t.Errorf("at the end, it said %q, want %q", got, tc.byes)
				}
			})
		})
	}
}

func TestHelloAndBye(t *testing.T) {
	// Every delay is 200 ms: a Hello leaves after that, a Bye at once, and a second
	// copy 250 ms after the first.
	type step struct {
		after time.Duration
		do    func(b *bench, cameras []*camera)
	}
	sayHello := func(b *bench, c []*camera) { b.Hello(c[0]) }
	sayBye := func(b *bench, c []*camera) { b.Bye(c[0]) }
	rescope := func(b *bench, c []*camera) {
		c[0].set(func(c *camera) { c.version++ })
		b.Hello(c[0])
	}
	fall := func(b *bench, c []*camera) {
		c[0].set(func(c *camera) { c.down = true })
		b.Bye(c[0])
	}
	rise := func(b *bench, c []*camera) {
		c[0].set(func(c *camera) { c.down = false })
		b.Hello(c[0])
	}
	hide := func(b *bench, c []*camera) { c[0].set(func(c *camera) { c.hidden = true }) }
	show := func(b *bench, c []*camera) { c[0].set(func(c *camera) { c.hidden = false }) }
	for _, tc := range []struct {
		name  string
		steps []step
		want  string // with the metadata version of a Hello, and the time in ms
	}{
		{"other scopes", []step{{0, rescope}}, "Hello v2 at 200, Hello v2 at 450"},
		{"a reboot", []step{{0, fall}, {5000 * ms, rise}},
			"Bye at 0, Bye at 250, Hello v1 at 5200, Hello v1 at 5450"},
		{"ten changes in a row", []step{{0, rescope}, {0, rescope}, {0, rescope}, {0, rescope}, {0, rescope},
			{20 * ms, rescope}, {40 * ms, rescope}, {60 * ms, rescope}, {80 * ms, rescope}, {199 * ms, rescope}},
			"Hello v11 at 200, Hello v11 at 450"},
		// The version of the first is out of date, its second copy is of no use.
		{"a change between the copies", []step{{0, rescope}, {300 * ms, rescope}},
			"Hello v2 at 200, Hello v3 at 500, Hello v3 at 750"},
		{"Bye takes away a Hello", []step{{0, sayHello}, {100 * ms, sayBye}}, "Bye at 100, Bye at 350"},
		{"Bye takes away the second copy of a Hello", []step{{0, sayHello}, {300 * ms, sayBye}},
			"Hello v1 at 200, Bye at 300, Bye at 550"},
		{"Hello takes away the second copy of a Bye", []step{{0, sayBye}, {100 * ms, sayHello}},
			"Bye at 0, Hello v1 at 300, Hello v1 at 550"},
		{"Bye and Hello at once", []step{{0, func(b *bench, c []*camera) { sayBye(b, c); sayHello(b, c) }}},
			"Hello v1 at 200, Hello v1 at 450"},
		{"Bye twice", []step{{0, sayBye}, {100 * ms, sayBye}}, "Bye at 0, Bye at 250"},
		{"Bye again, later", []step{{0, sayBye}, {1000 * ms, sayBye}}, "Bye at 0, Bye at 250"},
		{"Bye of a hidden camera", []step{{0, hide}, {1000 * ms, sayBye}}, ""},
		{"Bye of a camera hidden between the copies", []step{{0, sayBye}, {100 * ms, hide}}, "Bye at 0"},
		// Its Hello left before it was hidden, and no Bye since.
		{"Bye of a camera hidden for a while", []step{{0, hide}, {0, sayBye}, {1000 * ms, show}, {2000 * ms, sayBye}},
			"Bye at 2000, Bye at 2250"},
		{"a target of no camera", []step{{0, func(b *bench, _ []*camera) {
			b.Hello(newCameras(1)[0])
			b.Bye(newCameras(1)[0])
		}}}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cameras := newCameras(1)
				b := newBench(t, cameras, setup{draw: fixed(200 * ms)})
				b.startQuiet()
				start := time.Now()
				for _, s := range tc.steps {
					time.Sleep(time.Until(start.Add(s.after)))
					synctest.Wait()
					s.do(b, cameras)
				}
				time.Sleep(time.Minute)
				var got []string
				for _, m := range read(t, b.out(0).take()) {
					version := ""
					if m.kind == hello {
						version = fmt.Sprintf(" v%d", m.version)
					}
					got = append(got, fmt.Sprintf("%s%s at %d", m.kind, version, m.at.Sub(start).Milliseconds()))
				}
				if got := strings.Join(got, ", "); got != tc.want {
					t.Errorf("it said %q, want %q", got, tc.want)
				}
				b.stop()
			})
		})
	}
}

// The least and the most that a camera waits, and between the copies.
func TestHello_Delays(t *testing.T) {
	for _, tc := range []struct{ drawn, first, second time.Duration }{
		{0, 0, 50 * ms},
		{time.Hour, 500 * ms, 750 * ms}, // the most it may draw
	} {
		synctest.Test(t, func(t *testing.T) {
			b := newBench(t, newCameras(1), setup{draw: fixed(tc.drawn)})
			start := time.Now()
			b.start()
			time.Sleep(time.Minute)
			got := b.out(0).take()
			if len(got) != 2 || got[0].at.Sub(start) != tc.first || got[1].at.Sub(start) != tc.second {
				t.Errorf("the copies are %v, want them after %s and %s", got, tc.first, tc.second)
			}
			b.stop()
		})
	}
}

// What is due first leaves first, be it an answer or a Hello.
func TestHello_AmongAnswers(t *testing.T) {
	for _, hello := range []time.Duration{100 * ms, 300 * ms} {
		synctest.Test(t, func(t *testing.T) {
			const answer = 200 * ms
			drawn := make(chan time.Duration, 4)
			cameras := newCameras(1)
			b := newBench(t, cameras, setup{draw: func(time.Duration) time.Duration {
				select {
				case d := <-drawn:
					return d
				default:
					return 0
				}
			}})
			b.startQuiet()
			start := time.Now()
			drawn <- answer
			b.receive(0, client, goWSDProbe)
			drawn <- hello
			b.Hello(cameras[0])
			time.Sleep(time.Minute)
			answers, hellos := b.in(0).take(), b.out(0).take()
			if len(answers) != 2 || len(hellos) != 2 {
				t.Fatalf("%d copies of the answer and %d of the Hello, want 2", len(answers), len(hellos))
			}
			if a, h := answers[0].at.Sub(start), hellos[0].at.Sub(start); a != answer || h != hello {
				t.Errorf("the answer leaves after %s and the Hello after %s, want %s and %s", a, h, answer, hello)
			}
			b.stop()
		})
	}
}

// What was asked for one camera is not said again when something is asked for
// another.
func TestHello_OfEach(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cameras := newCameras(3)
		b := newBench(t, cameras, setup{})
		b.startQuiet()
		b.Hello(cameras[0])
		time.Sleep(10 * time.Second)
		b.Hello(cameras[1])
		time.Sleep(10 * time.Second)
		b.Bye(cameras[2])
		time.Sleep(10 * time.Second)
		want := "Hello 1, Hello 1, Hello 2, Hello 2, Bye 3, Bye 3"
		if got := said(t, cameras, b.out(0).take()); got != want {
			t.Errorf("they said %q, want %q", got, want)
		}
		b.stop()
	})
}

// A Bye takes away a Hello that is due already, but waits behind another message.
func TestBye_OfADueHello(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cameras := newCameras(2)
		b := newBench(t, cameras, setup{draw: fixed(200 * ms)})
		b.startQuiet()
		b.Hello(cameras[0])
		b.Hello(cameras[1])
		b.out(0).set(func(s *socket) { s.stuck = true })
		time.Sleep(200*ms + sendTime/2) // the first of them waits for room
		b.out(0).set(func(s *socket) { s.stuck = false })
		b.Bye(cameras[1])
		time.Sleep(time.Minute)
		if got, want := said(t, cameras, b.out(0).take()), "Bye 2, Hello 1, Bye 2"; got != want {
			t.Errorf("they said %q, want %q", got, want)
		}
		b.stop()
	})
}

// Run ends while a reboot has begun: the Bye that is under way is the one there is.
func TestRun_EndsDuringABye(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cameras := newCameras(1)
		b := newBench(t, cameras, setup{draw: fixed(200 * ms)})
		b.startQuiet()
		b.Bye(cameras[0])
		time.Sleep(100 * ms)
		b.stop()
		if got := twice(t, b.out(0).take()); len(got) != 1 || got[0].kind != bye {
			t.Errorf("%d messages, want one Bye", len(got))
		}
	})
}

// Before Run, Hello and Bye change nothing of what it says, and after it, nothing
// is said. They never block, whoever calls them and however often.
func TestHelloAndBye_WithoutRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cameras := newCameras(2)
		b := newBench(t, cameras, setup{})
		for range 1000 {
			b.Hello(cameras[0])
			b.Bye(cameras[1])
		}
		b.start()
		time.Sleep(time.Minute)
		if got := twice(t, b.out(0).take()); len(got) != 2 {
			t.Errorf("%d Hellos, want 2", len(got))
		}
		b.stop()
		if got := twice(t, b.out(0).take()); len(got) != 2 {
			t.Errorf("%d Byes, want 2", len(got))
		}
		for range 1000 {
			b.Bye(cameras[0])
			b.Hello(cameras[1])
		}
		time.Sleep(time.Minute)
		if got := b.out(0).take(); len(got) != 0 {
			t.Errorf("%d messages after Run", len(got))
		}
	})
}

// For the race detector, and for what is left at the end: the last call wins.
func TestHelloAndBye_Together(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cameras := newCameras(4)
		b := newBench(t, cameras, setup{})
		var callers sync.WaitGroup
		b.start()
		for i := range 8 {
			callers.Go(func() {
				for n := range 200 {
					c := cameras[(i+n)%len(cameras)]
					c.set(func(c *camera) { c.version++ })
					if n%2 == 0 {
						b.Hello(c)
					} else {
						b.Bye(c)
					}
					time.Sleep(rand.N(20 * ms))
				}
			})
		}
		callers.Wait()
		for _, c := range cameras {
			b.Hello(c)
		}
		time.Sleep(time.Minute)
		last := map[string]heard{}
		for _, m := range read(t, b.out(0).take()) {
			last[m.camera] = m
		}
		for i, c := range cameras {
			if m := last[c.id.URN()]; m.kind != hello || m.version != c.MetadataVersion() {
				t.Errorf("camera %d ends with a %s of version %d, want a Hello of version %d",
					i+1, m.kind, m.version, c.MetadataVersion())
			}
		}
		b.stop()
	})
}

const client = "192.0.2.50:40000"

// 32 cameras answer a Probe that comes three times as 64 datagrams that fit in the
// socket of a client which does not read yet: that of Linux was measured to keep 92
// of 1400 bytes.
func TestAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cameras := newCameras(32)
		b := newBench(t, cameras, setup{})
		b.startQuiet()
		start := time.Now()
		for range 3 {
			b.receive(0, client, goWSDProbe)
			time.Sleep(200 * ms)
		}
		time.Sleep(time.Minute)
		sent := b.in(0).take()
		if len(sent) != 64 {
			t.Errorf("%d datagrams, want 64", len(sent))
		}
		for _, p := range sent {
			if len(p.data) >= maxAnswerSize {
				t.Errorf("an answer of %d bytes, want fewer than %d", len(p.data), maxAnswerSize)
			}
			if after := p.at.Sub(start); after > answerDelay+mostRepeat {
				t.Errorf("a datagram leaves after %s", after)
			}
		}
		answers := twice(t, sent)
		who, instants := map[string]bool{}, map[time.Time]bool{}
		for _, m := range answers {
			who[m.camera], instants[m.at] = true, true
			if m.kind != probeMatches || m.relatesTo != probeID || m.to != toRequester || m.peer.String() != client {
				t.Errorf("a %s about %s goes to %s, says %s", m.kind, m.relatesTo, m.peer, m.to)
			}
			if after := m.at.Sub(start); after > answerDelay {
				t.Errorf("a camera answers after %s, want %s at most", after, answerDelay)
			}
		}
		if len(answers) != 32 || len(who) != 32 {
			t.Errorf("%d answers of %d cameras, want one of each of 32", len(answers), len(who))
		}
		if len(instants) < 31 {
			t.Errorf("32 cameras answer at %d instants", len(instants))
		}
		if sent := b.out(0).take(); len(sent) != 0 {
			t.Errorf("%d datagrams go to the group", len(sent))
		}
		b.stop()
	})
}

// A request is a copy of another when its identifier, its address and its port are
// the same, within ten seconds.
func TestAnswer_Copies(t *testing.T) {
	const other = "192.0.2.50:40001"
	for _, tc := range []struct {
		name  string
		again func(b *bench)
		want  int // answers, with that to the first request
	}{
		{"a copy", func(b *bench) { b.receive(0, client, goWSDProbe) }, 1},
		{"another port", func(b *bench) { b.receive(0, other, goWSDProbe) }, 2},
		{"another address", func(b *bench) { b.receive(0, "192.0.2.51:40000", goWSDProbe) }, 2},
		{"another identifier", func(b *bench) { b.receive(0, client, datagram("x", `<d:Probe/>`)) }, 2},
		{"a copy just before ten seconds", func(b *bench) {
			time.Sleep(10*time.Second - time.Nanosecond)
			b.receive(0, client, goWSDProbe)
		}, 1},
		{"a copy after ten seconds", func(b *bench) {
			time.Sleep(10 * time.Second)
			b.receive(0, client, goWSDProbe)
		}, 2},
		// The time counts from the first of them.
		{"a copy after ten seconds and another", func(b *bench) {
			time.Sleep(5 * time.Second)
			b.receive(0, client, goWSDProbe)
			time.Sleep(5 * time.Second)
			b.receive(0, client, goWSDProbe)
		}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				b := newBench(t, newCameras(1), setup{})
				b.startQuiet()
				b.receive(0, client, goWSDProbe)
				tc.again(b)
				time.Sleep(time.Minute)
				if got := twice(t, b.in(0).take()); len(got) != tc.want {
					t.Errorf("%d answers, want %d", len(got), tc.want)
				}
				b.stop()
			})
		})
	}
}

// go-wsd sends one Probe over IPv4, then the same over IPv6. Each is answered from
// the socket that it came by.
func TestAnswer_TwoFamilies(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const client6 = "[fe80::50%eth0]:40000"
		b := newBench(t, newCameras(1), setup{families: 2})
		b.startQuiet()
		b.receive(0, client, goWSDProbe)
		b.receive(1, client6, goWSDProbe)
		time.Sleep(time.Minute)
		for i, want := range []string{client, client6} {
			got := twice(t, b.in(i).take())
			if len(got) != 1 || got[0].peer.String() != want {
				t.Errorf("family %d gives %d answers, want one to %s", i, len(got), want)
			}
		}
		b.stop()
	})
}

func TestAnswer_Resolve(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cameras := newCameras(3)
		b := newBench(t, cameras, setup{})
		b.startQuiet()
		b.receive(0, client, datagram("x", resolveOf(cameras[1].id.URN())))
		time.Sleep(time.Minute)
		got := twice(t, b.in(0).take())
		if len(got) != 1 || got[0].kind != resolveMatches || got[0].camera != cameras[1].id.URN() ||
			got[0].relatesTo != "x" || got[0].xaddr != cameras[1].xaddr {
			t.Errorf("the answers are %+v, want a ResolveMatches of the second camera", got)
		}
		b.stop()
	})
}

// Wherever a request wants its answer sent, it goes where the request came from.
func TestAnswer_ReplyTo(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBench(t, newCameras(1), setup{})
		b.startQuiet()
		b.receive(0, client, strings.Replace(datagram("x", `<d:Probe/>`), "</s:Header>",
			`<wsa:ReplyTo><wsa:Address>soap.udp://192.0.2.99:9</wsa:Address></wsa:ReplyTo></s:Header>`, 1))
		time.Sleep(time.Minute)
		if got := twice(t, b.in(0).take()); len(got) != 1 || got[0].peer.String() != client || got[0].to != toRequester {
			t.Errorf("the answers are %+v, want one to %s", got, client)
		}
		b.stop()
	})
}

// An answer is what the camera is when it leaves, 200 ms after the request, and its
// second copy 250 ms later is the same.
func TestAnswer_AsItIsThen(t *testing.T) {
	change := func(c *camera) { c.version, c.scopes = 9, []string{"a:b"} }
	hide := func(c *camera) { c.hidden = true }
	fall := func(c *camera) { c.down = true }
	for _, tc := range []struct {
		name   string
		after  time.Duration
		change func(c *camera)
		want   string // the versions sent
	}{
		{"changed before", 100 * ms, change, "[9 9]"},
		{"changed between the copies", 300 * ms, change, "[1 1]"},
		{"hidden before", 100 * ms, hide, "[]"},
		{"hidden between the copies", 300 * ms, hide, "[1]"},
		{"down before", 100 * ms, fall, "[]"},
		{"down between the copies", 300 * ms, fall, "[1]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cameras := newCameras(1)
				b := newBench(t, cameras, setup{draw: fixed(200 * ms)})
				b.startQuiet()
				b.receive(0, client, goWSDProbe)
				time.Sleep(tc.after)
				cameras[0].set(tc.change)
				time.Sleep(time.Minute)
				versions := []uint32{}
				for _, m := range read(t, b.in(0).take()) {
					versions = append(versions, m.version)
				}
				if got := fmt.Sprint(versions); got != tc.want {
					t.Errorf("the versions sent are %s, want %s", got, tc.want)
				}
				b.stop()
			})
		})
	}
}

// The answers that wait when Run is told to end are dropped, the Byes are not.
func TestAnswer_DroppedAtTheEnd(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBench(t, newCameras(4), setup{draw: fixed(200 * ms)})
		b.startQuiet()
		b.receive(0, client, goWSDProbe)
		time.Sleep(100 * ms)
		b.stop()
		if sent := b.in(0).take(); len(sent) != 0 {
			t.Errorf("%d answers sent, want none", len(sent))
		}
		if byes := twice(t, b.out(0).take()); len(byes) != 4 {
			t.Errorf("%d Byes, want 4", len(byes))
		}
	})
}

// Only a source on the link is answered: ruled so that nobody else can be flooded by
// means of the cameras.
func TestAnswer_Source(t *testing.T) {
	for _, tc := range []struct {
		name, from string
		want       bool
	}{
		{"the network of the interface", "192.0.2.50:40000", true},
		{"the address of the interface", "192.0.2.7:40000", true},
		{"as IPv4 in IPv6", "[::ffff:192.0.2.50]:40000", true},
		{"the network over IPv6, with its zone", "[fe80::50%eth0]:40000", true},
		{"an address of the host on another interface", "198.51.100.7:40000", true},
		{"its neighbour", "198.51.100.8:40000", false},
		{"the first of a network of two", "203.0.113.0:40000", true},
		{"the second of a network of two", "203.0.113.1:40000", true},
		{"another network", "192.0.3.50:40000", false},
		{"another network over IPv6", "[2001:db8::50]:40000", false},
		{"another link over IPv6", "[fe80:0:0:1::50%eth0]:40000", false},
		// These would reach every host of the link.
		{"the broadcast address of the network", "192.0.2.255:40000", false},
		{"the address of the network itself", "192.0.2.0:40000", false},
		{"every host", "255.255.255.255:40000", false},
		{"a group", "239.255.255.250:3702", false},
		{"no address", "0.0.0.0:40000", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				b := newBench(t, newCameras(1), setup{})
				b.startQuiet()
				b.receive(0, tc.from, goWSDProbe)
				time.Sleep(time.Minute)
				if got := len(twice(t, b.in(0).take())) == 1; got != tc.want {
					t.Errorf("a Probe from %s is answered: %t, want %t", tc.from, got, tc.want)
				}
				b.stop()
			})
		})
	}
}

// The networks are read again every ten seconds, and not more often. When they
// cannot be, those that were known are used.
func TestAnswer_NetworksReadAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logs := captureLogs(t)
		var mu sync.Mutex
		reads, network, fails := 0, "192.0.2.0/24", false
		b := newBench(t, newCameras(1), setup{families: 2, networks: func() ([]netip.Prefix, error) {
			mu.Lock()
			defer mu.Unlock()
			if reads++; fails {
				return nil, errors.New("no list today")
			}
			return []netip.Prefix{netip.MustParsePrefix(network)}, nil
		}})
		b.startQuiet()
		n := 0
		probe := func(from string, answered bool, wantReads int) {
			t.Helper()
			n++
			b.receive(n%2, from, datagram(fmt.Sprint("probe-", n), `<d:Probe/>`))
			time.Sleep(time.Second)
			got := len(b.in(n%2).take()) > 0
			mu.Lock()
			defer mu.Unlock()
			if got != answered || reads != wantReads {
				t.Errorf("Probe %d from %s: answered %t after %d readings of the networks, want %t after %d",
					n, from, got, reads, answered, wantReads)
			}
		}
		change := func(to string, failing bool) {
			mu.Lock()
			defer mu.Unlock()
			network, fails = to, failing
		}
		probe("192.0.2.50:1", true, 1)
		change("203.0.113.0/24", false)
		probe("203.0.113.50:1", false, 1) // 1 s
		probe("192.0.2.50:1", true, 1)
		time.Sleep(6*time.Second + 999*ms)
		probe("192.0.2.50:1", true, 1) // 9.999 s
		probe("203.0.113.50:1", true, 2)
		probe("192.0.2.50:1", false, 2)
		change("192.0.2.0/24", true)
		time.Sleep(time.Minute)
		probe("203.0.113.50:1", true, 3)
		probe("192.0.2.50:1", false, 3)
		if got := logs(); strings.Count(got, "no list today") != 1 {
			t.Errorf("the failure is logged as %q, want it once", got)
		}
		b.stop()
	})
}

// A source has eight requests answered at once, then two a second, whatever its
// ports. Copies do not count, nor what other sources do.
func TestLimiter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBench(t, newCameras(1), setup{})
		b.startQuiet()
		n := 0
		// ask sends a new request, as a Resolve every other time, and its copy.
		ask := func(address string) {
			n++
			body := `<d:Probe/>`
			if n%2 == 0 {
				body = resolveOf(b.targets[0].UUID().URN())
			}
			from := fmt.Sprintf("%s:%d", address, 40000+n)
			for range 2 {
				b.receive(0, from, datagram(fmt.Sprint("request-", n), body))
			}
		}
		answered := func(address string) int {
			t.Helper()
			all := twice(t, b.in(0).take())
			return len(slices.DeleteFunc(all, func(m heard) bool {
				return m.peer.(*net.UDPAddr).IP.String() != address
			}))
		}
		const one, another = "192.0.2.50", "192.0.2.51"
		for range 100 { // in a second
			ask(one)
			time.Sleep(10 * ms)
		}
		ask(another)
		time.Sleep(answerDelay + mostRepeat)
		sent := b.in(0).take()
		b.in(0).set(func(s *socket) { s.sent = slices.Clone(sent) })
		// Eight, and one for each half second that has passed since the first.
		if got := answered(one); got != 9 {
			t.Errorf("%d of 100 requests in a second are answered, want 9", got)
		}
		b.in(0).set(func(s *socket) { s.sent = sent })
		if got := answered(another); got != 1 {
			t.Errorf("another source has %d requests of 1 answered", got)
		}

		time.Sleep(time.Minute) // its allowance is whole again
		ask(one)
		time.Sleep(time.Minute) // and no more than whole
		b.in(0).take()
		for range 100 {
			ask(one)
		}
		time.Sleep(499 * ms)
		ask(one)
		time.Sleep(ms)
		ask(one)
		ask(one)
		time.Sleep(time.Second)
		if got := answered(one); got != 9 {
			t.Errorf("%d requests are answered in half a second, want 9", got)
		}
		b.stop()
	})
}

// A request that is refused is not remembered: its next copy is answered, when the
// source may ask again by then.
func TestLimiter_NextCopy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBench(t, newCameras(1), setup{})
		b.startQuiet()
		for i := range 8 {
			b.receive(0, client, datagram(fmt.Sprint("probe-", i), `<d:Probe/>`))
		}
		b.receive(0, client, goWSDProbe)
		time.Sleep(500*ms - time.Nanosecond)
		b.receive(0, client, goWSDProbe)
		time.Sleep(time.Nanosecond)
		b.receive(0, client, goWSDProbe)
		time.Sleep(time.Minute)
		all := twice(t, b.in(0).take())
		if !slices.ContainsFunc(all, func(m heard) bool { return m.relatesTo == probeID }) || len(all) != 9 {
			t.Errorf("%d answers, want 9, one of them to the copy", len(all))
		}
		b.stop()
	})
}

// What is remembered of requests and of their sources is bounded, and the oldest is
// forgotten first.
func TestMemory(t *testing.T) {
	const client = "10.1.1.1:9"
	probe := func(id string) string { return datagram(id, `<d:Probe/>`) }
	nothing := datagram("nothing", `<d:Probe><d:Types>dn:Nothing</d:Types></d:Probe>`)
	address := func(i int) string { return fmt.Sprintf("10.0.%d.%d:9", i/250, i%250+1) }
	// others have so many other sources ask for nothing, so many times each.
	others := func(sources, times int) func(b *bench) {
		return func(b *bench) {
			for range times {
				for i := range sources {
					b.receive(0, address(i), nothing)
				}
			}
		}
	}
	once := func(b *bench) { b.receive(0, client, probe("request-0")) }
	// spend has the client use all of its allowance.
	spend := func(b *bench) {
		for i := range 8 {
			b.receive(0, client, probe(fmt.Sprint("request-", i)))
		}
	}
	for _, tc := range []struct {
		name          string
		before, after func(b *bench)
		again         string // the identifier of the last request of the client
		answered      bool
	}{
		{"an identifier among the latest", once, others(255, 1), "request-0", false},
		{"an identifier too old", once, others(256, 1), "request-0", true},
		{"a source among the latest", spend, others(1023, 1), "new", false},
		{"a source too old", spend, others(1024, 1), "new", true},
		{"a source among some that ask again", spend, others(1023, 2), "new", false},
		{"a source older than the client", func(b *bench) {
			b.receive(0, "10.2.2.2:9", nothing)
			time.Sleep(time.Microsecond)
			spend(b)
		}, others(1023, 1), "new", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				b := newBench(t, newCameras(1), setup{networks: func() ([]netip.Prefix, error) {
					return []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}, nil
				}})
				b.startQuiet()
				tc.before(b)
				time.Sleep(time.Microsecond)
				tc.after(b)
				time.Sleep(time.Microsecond)
				b.receive(0, client, probe(tc.again))
				time.Sleep(time.Minute)
				answers := map[string]int{}
				for _, m := range twice(t, b.in(0).take()) {
					answers[m.relatesTo]++
				}
				want := 0
				if tc.answered {
					want = 1
				}
				if tc.again == "request-0" {
					want++ // the first of the two
				}
				if answers[tc.again] != want {
					t.Errorf("%s has %d answers, want %d", tc.again, answers[tc.again], want)
				}
				b.stop()
			})
		})
	}
}

// When the answers of a Probe do not all fit in the queue, none is made, and its next
// copy is seen as new.
func TestAnswer_QueueFull(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logs := captureLogs(t)
		cameras := newCameras(33)
		b := newBench(t, cameras, setup{draw: fixed(200 * ms)})
		b.startQuiet()
		for i := range queueSize / 33 { // 495
			b.receive(0, fmt.Sprintf("192.0.2.%d:9", i+1), datagram(fmt.Sprint("probe-", i), `<d:Probe/>`))
		}
		b.receive(0, client, goWSDProbe)
		one := func(id string, i int) string { return datagram(id, resolveOf(cameras[i].id.URN())) }
		for i := range queueSize - 495 { // the room that is left, to the last
			b.receive(0, fmt.Sprintf("192.0.2.%d:9", i+100), one("fits", i))
		}
		b.receive(0, "192.0.2.200:9", one("too many", 0))

		time.Sleep(449 * ms) // all but the last copies have left
		b.receive(0, "192.0.2.200:9", one("too many", 0))
		time.Sleep(2 * ms)
		b.receive(0, client, goWSDProbe)
		time.Sleep(20 * time.Second)

		count := map[string]int{}
		for _, m := range twice(t, b.in(0).take()) {
			count[m.relatesTo]++
		}
		if count["fits"] != queueSize-495 || count["too many"] != 0 || count[probeID] != 33 {
			t.Errorf("the answers are %v, want %d to those that fit, none to the one too many, 33 to the copy",
				count, queueSize-495)
		}
		if got := logs(); !strings.Contains(got, `"full":1`) {
			t.Errorf("the log is %q, want the request dropped", got)
		}
		b.stop()
	})
}

// captureLogs has the log written to what the function returned gives.
func captureLogs(t *testing.T) func() string {
	t.Helper()
	var mu sync.Mutex
	var text bytes.Buffer
	old := utils.Logger
	utils.Logger = old.Output(writer(func(b []byte) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		return text.Write(b)
	}))
	t.Cleanup(func() { utils.Logger = old })
	return func() string {
		mu.Lock()
		defer mu.Unlock()
		return text.String()
	}
}

type writer func([]byte) (int, error)

func (w writer) Write(b []byte) (int, error) { return w(b) }

// What is dropped is counted, and logged once a minute at most, with who was last.
func TestDropped_Log(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logs := captureLogs(t)
		b := newBench(t, newCameras(1), setup{})
		b.startQuiet()
		lines := func(want ...string) {
			t.Helper()
			synctest.Wait()
			got := strings.Split(strings.TrimSuffix(logs(), "\n"), "\n")
			if logs() == "" {
				got = nil
			}
			if len(got) != len(want) {
				t.Fatalf("%d lines, want %d: %q", len(got), len(want), got)
			}
			for i := range want {
				if !strings.Contains(got[i], want[i]) {
					t.Errorf("line %d is %s, want %s in it", i+1, got[i], want[i])
				}
			}
		}
		n := 0
		flood := func(count int) {
			for range count {
				n++
				b.receive(0, client, datagram(fmt.Sprint("secret-", n), `<d:Probe/>`))
			}
		}
		flood(8)
		lines()
		flood(1) // at once, and the rest a minute later
		lines(`"limited":1`)
		time.Sleep(time.Second)
		flood(7) // two are answered
		time.Sleep(58 * time.Second)
		lines(`"limited":1`)
		time.Sleep(time.Second)
		lines(`"limited":1`, `"limited":5`)
		time.Sleep(time.Hour)
		lines(`"limited":1`, `"limited":5`)
		flood(9)
		lines(`"limited":1`, `"limited":5`, `"limited":1`)
		if !strings.Contains(logs(), `"source":"`+client+`"`) || strings.Contains(logs(), "secret") {
			t.Errorf("the log is %q, want the source in it, and nothing of the datagram", logs())
		}
		flood(1)
		b.stop()
		lines(`"limited":1`, `"limited":5`, `"limited":1`)
	})
}

// A datagram that is no request is dropped: ONVIF Core section 7.3.6. The next one
// is read.
func TestAnswer_Malformed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logs := captureLogs(t)
		b := newBench(t, newCameras(1), setup{})
		b.startQuiet()
		for _, data := range []string{"", "secret", "<secret>", goWSDProbe[:500], datagram("secret", "<d:Hello/>")} {
			b.receive(0, client, data)
		}
		time.Sleep(time.Minute)
		if sent := b.in(0).take(); len(sent) != 0 || logs() != "" {
			t.Errorf("%d datagrams sent, the log is %q, want nothing", len(sent), logs())
		}
		b.receive(0, client, goWSDProbe)
		time.Sleep(time.Minute)
		if got := twice(t, b.in(0).take()); len(got) != 1 {
			t.Errorf("%d answers to a good one after them, want 1", len(got))
		}
		b.stop()
	})
}

// A socket that fails to read is left alone for a second, and tried again.
func TestRun_ReadFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logs := captureLogs(t)
		b := newBench(t, newCameras(1), setup{})
		b.startQuiet()
		b.in(0).set(func(s *socket) { s.readErr = errors.New("the interface is down") })
		b.receive(0, client, "") // it reads this, then fails
		time.Sleep(5500 * ms)
		if got := strings.Count(logs(), "the interface is down"); got != 6 {
			t.Errorf("%d failures in 5.5 s, want one a second, 6", got)
		}
		b.in(0).set(func(s *socket) { s.readErr = nil })
		b.receive(0, client, goWSDProbe)
		time.Sleep(time.Minute)
		if got := twice(t, b.in(0).take()); len(got) != 1 {
			t.Errorf("%d answers once it reads again, want 1", len(got))
		}
		// Told to end during the pause, it ends.
		b.in(0).set(func(s *socket) { s.readErr = errors.New("the interface is down") })
		b.receive(0, client, "")
		if took := b.stop(); took > time.Second {
			t.Errorf("Run took %s to end", took)
		}
	})
}

// A failure to send is counted with what is dropped, for a client can cause as many
// as it wants: the log is not flooded.
func TestRun_WriteFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logs := captureLogs(t)
		cameras := newCameras(32)
		b := newBench(t, cameras, setup{})
		b.out(0).set(func(s *socket) { s.writeErr = errors.New("no route today") })
		b.in(0).set(func(s *socket) { s.writeErr = errors.New("no route today") })
		b.start()
		time.Sleep(10 * time.Second)
		b.receive(0, client, goWSDProbe)
		time.Sleep(5 * time.Minute)
		// One line for the first Hello, and one a minute later for all the rest.
		if got := strings.Count(logs(), "\n"); got != 2 {
			t.Errorf("%d lines, want 2: %s", got, logs())
		}
		if got := logs(); !strings.Contains(got, `"unsent":127`) || !strings.Contains(got, "no route today") ||
			strings.Contains(got, "source") {
			t.Errorf("the log is %q, want 127 datagrams and why", got)
		}
		// No Hello has left, so no Bye does.
		b.out(0).set(func(s *socket) { s.writeErr = nil })
		b.stop()
		if sent := b.out(0).take(); len(sent) != 0 {
			t.Errorf("%d Byes of cameras that never said Hello", len(sent))
		}
	})
}

// The log has the Byes that could not leave: nobody hears of it otherwise.
func TestRun_ByeFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logs := captureLogs(t)
		b := newBench(t, newCameras(2), setup{})
		b.startQuiet()
		b.out(0).set(func(s *socket) { s.writeErr = errors.New("no route today") })
		b.stop()
		if got := logs(); strings.Count(got, "\n") != 1 || !strings.Contains(got, `"unsent":4`) {
			t.Errorf("the log is %q, want one line, about 4 datagrams", got)
		}
	})
}

// One family that takes nothing does not silence the other, whichever it is.
func TestRun_OneFamilyFails(t *testing.T) {
	for failing := range 2 {
		synctest.Test(t, func(t *testing.T) {
			b := newBench(t, newCameras(2), setup{families: 2})
			b.out(failing).set(func(s *socket) { s.writeErr = errors.New("no route today") })
			b.start()
			time.Sleep(time.Minute)
			b.stop()
			if got := twice(t, b.out(1-failing).take()); len(got) != 4 {
				t.Errorf("%d messages over the other family than %d, want 4", len(got), failing)
			}
		})
	}
}

// What is sent to hosts that do not exist fills a socket, for as long as the kernel
// looks for them. The rest goes on, and so does the end.
func TestRun_SocketFull(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cameras := newCameras(32)
		b := newBench(t, cameras, setup{families: 2})
		b.startQuiet()
		b.in(0).set(func(s *socket) { s.stuck = true })
		for i := range queueSize / cameraCount { // the queue is full, too
			b.receive(0, fmt.Sprintf("192.0.2.%d:9", i+1), goWSDProbe)
		}
		start := time.Now()
		b.Hello(cameras[0])
		time.Sleep(time.Minute)
		got := read(t, b.out(0).take())
		if len(got) != 2 {
			t.Fatalf("%d copies of the Hello, want 2", len(got))
		}
		// Every datagram has its delay and a millisecond for each that is due before it.
		if after := got[1].at.Sub(start); after > 2*time.Second {
			t.Errorf("the second copy of the Hello leaves after %s", after)
		}
		b.out(0).set(func(s *socket) { s.stuck = true })
		b.out(1).set(func(s *socket) { s.stuck = true })
		if took := b.stop(); took > time.Second {
			t.Errorf("Run took %s to end, want a second at most", took)
		}
	})
}

// Run waits for its goroutines, and none is held up by the others that have left.
func TestRun_WaitsForReaders(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBench(t, newCameras(1), setup{families: 2, draw: fixed(0)})
		for i := range 2 {
			b.in(i).set(func(s *socket) { s.linger = 100 * ms })
		}
		b.startQuiet()
		// The goroutine of Run waits for room to send an answer, the queue of requests is
		// full, and the reader has one more.
		b.in(0).set(func(s *socket) { s.stuck = true })
		for i := range 1 + requestQueue + 1 {
			b.receive(0, client, datagram(fmt.Sprint("request-", i), `<d:Probe/>`))
		}
		b.stop()
		for i := range 2 {
			b.in(i).set(func(s *socket) {
				if s.reading {
					t.Errorf("Run has returned, and the socket %d is still read", i)
				}
			})
		}
	})
}

func TestRun_Open(t *testing.T) {
	broken := errors.New("no such address")
	synctest.Test(t, func(t *testing.T) {
		logs := captureLogs(t)
		b := newBench(t, newCameras(1), setup{families: 2})
		b.open[0] = func() (family, error) { return family{}, broken }
		b.start()
		time.Sleep(time.Minute)
		b.stop()
		if got := twice(t, b.out(1).take()); len(got) != 2 {
			t.Errorf("%d messages over the family that opens, want 2", len(got))
		}
		if got := logs(); strings.Count(got, broken.Error()) != 1 || !strings.Contains(got, `"level":"warn"`) {
			t.Errorf("the log is %q, want a warning", got)
		}

		b.open[1] = b.open[0]
		err := b.Run(t.Context())
		if !errors.Is(err, ErrNoSocket) || !errors.Is(err, broken) || strings.Contains(err.Error(), "\n") {
			t.Errorf("Run() = %q, want %q and why, on one line", err, ErrNoSocket)
		}
	})
}

// lockWatcher is a Target that fails the test when it is called with the lock held.
type lockWatcher struct {
	*camera
	t *testing.T
	r *Responder
}

func (w *lockWatcher) check() {
	if w.r == nil { // New has not returned
		return
	}
	// Nobody else takes it: the test sleeps while Run works, and Run while it calls.
	if !w.r.mu.TryLock() {
		w.t.Error("a target is called with the lock held")
		return
	}
	w.r.mu.Unlock()
}

func (w *lockWatcher) UUID() uuid.UUID         { w.check(); return w.camera.UUID() }
func (w *lockWatcher) XAddr() string           { w.check(); return w.camera.XAddr() }
func (w *lockWatcher) ScopeURIs() []string     { w.check(); return w.camera.ScopeURIs() }
func (w *lockWatcher) MetadataVersion() uint32 { w.check(); return w.camera.MetadataVersion() }
func (w *lockWatcher) Discoverable() bool      { w.check(); return w.camera.Discoverable() }
func (w *lockWatcher) Down() bool              { w.check(); return w.camera.Down() }

func TestTarget_CalledWithoutTheLock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBench(t, nil, setup{})
		w := &lockWatcher{camera: newCameras(1)[0], t: t}
		open := []func() (family, error){func() (family, error) { return b.families[0], nil }}
		b.Responder = newResponder([]Target{w}, open, testNetworks, fixed(0))
		w.r = b.Responder
		b.start()
		time.Sleep(time.Second)
		b.receive(0, client, goWSDProbe)
		b.receive(0, client, datagram("x", resolveOf(w.id.URN())))
		time.Sleep(time.Second)
		b.Bye(w)
		time.Sleep(time.Second)
		b.Hello(w)
		time.Sleep(time.Second)
		b.stop()
		if got := len(twice(t, b.in(0).take())) + len(twice(t, b.out(0).take())); got != 6 {
			t.Errorf("%d messages, want 6: the test does not see all the calls", got)
		}
	})
}

// loopback is the only interface that a test sends anything on: this host is on
// somebody's network, where cameras that do not exist are not to be announced.
func loopback(t *testing.T) *net.Interface {
	t.Helper()
	all, err := net.Interfaces()
	if err != nil {
		t.Fatal(err)
	}
	for _, i := range all {
		if i.Flags&net.FlagLoopback != 0 {
			return &i
		}
	}
	t.Skip("no loopback interface")
	return nil
}

// multicastLoopback is the loopback interface, once a datagram has gone to the group
// of IPv4 and come back. Where none does, the test is skipped.
func multicastLoopback(t *testing.T) *net.Interface {
	t.Helper()
	lo := loopback(t)
	f, err := openFamily(lo, transport.TargetsFor(lo)[0])
	if err != nil {
		t.Skipf("no discovery on %s: %v", lo.Name, err)
	}
	defer closeAll([]family{f})
	in := f.in.(*net.UDPConn)
	want := []byte("cams-mock " + uuid.V4())
	if _, err := f.out.WriteTo(want, f.group); err != nil {
		t.Skipf("no multicast on %s: %v", lo.Name, err)
	}
	if err := in.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	b := make([]byte, maxDatagram)
	for {
		n, _, err := in.ReadFrom(b)
		if err != nil {
			t.Skipf("no multicast comes back on %s: %v", lo.Name, err)
		}
		if bytes.Equal(b[:n], want) {
			return lo
		}
	}
}

// startReal runs a Responder on real sockets, whose cameras have a scope of their own:
// others may be doing the same on this port, and are not to answer. It gives what
// ends it.
func startReal(t *testing.T, lo *net.Interface) (cameras []*camera, scope string, stop func()) {
	t.Helper()
	cameras = newCameras(32)
	scope = "onvif://www.onvif.org/location/" + string(uuid.V4())
	var targets []Target
	for _, c := range cameras {
		c.scopes = append(c.scopes, scope)
		targets = append(targets, c)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- New(lo, targets).Run(ctx) }()
	stop = sync.OnceFunc(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Run() = %v", err)
		}
	})
	t.Cleanup(stop)
	return cameras, scope, stop
}

// The client of go-wsd finds the cameras, with one Probe and with the three copies
// that it sends before it reads anything: 64 answers then wait in its socket.
func TestReal_Discover(t *testing.T) {
	t.Parallel()
	lo := multicastLoopback(t)
	cameras, scope, _ := startReal(t, lo)
	time.Sleep(50 * ms) // for the sockets to open
	for _, tc := range []struct {
		name string
		opts wsd.ProbeOptions
	}{
		{"one copy", wsd.ProbeOptions{Attempts: 1}},
		{"by default", wsd.ProbeOptions{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			opts := tc.opts
			opts.Timeout, opts.Scopes = wsd.MatchTimeout, []string{scope}
			var found []wsd.Device
			// Whoever runs this test on this host at the same time asks from the same
			// address, and has a part of its allowance. A Probe that is refused has no
			// answer at all, and is the only one sent again.
			for try := 0; len(found) == 0 && try < 5; try++ {
				var err error
				if found, err = wsd.Discover(t.Context(), lo.Name, opts); err != nil {
					t.Fatal(err)
				}
			}
			for i, c := range cameras {
				if !slices.ContainsFunc(found, func(d wsd.Device) bool {
					return d.UUID == c.id.URN() && d.DeviceServiceURL == c.xaddr
				}) {
					t.Errorf("camera %d is not found", i+1)
				}
			}
			if len(found) != len(cameras) {
				t.Errorf("%d devices found, want %d", len(found), len(cameras))
			}
		})
	}
}

// Who listens hears each camera come and go.
func TestReal_Listen(t *testing.T) {
	t.Parallel()
	lo := multicastLoopback(t)
	announcements, err := wsd.Listen(t.Context(), lo.Name)
	if err != nil {
		t.Fatal(err)
	}
	cameras, _, stop := startReal(t, lo)
	hear := func(kind wsd.AnnouncementKind) {
		t.Helper()
		missing := map[string]string{}
		for _, c := range cameras {
			missing[c.id.URN()] = c.xaddr
		}
		late := time.After(2 * time.Second)
		for len(missing) > 0 {
			select {
			case a := <-announcements:
				xaddr, ours := missing[a.Device.UUID]
				if !ours || a.Kind != kind {
					continue
				}
				if kind == wsd.KindHello && (!a.IsOnvif() || a.Device.DeviceServiceURL != xaddr) {
					t.Errorf("a Hello says %+v", a)
				}
				delete(missing, a.Device.UUID)
			case <-late:
				t.Fatalf("no %s of %d cameras", kind, len(missing))
			}
		}
	}
	hear(wsd.KindHello)
	go stop()
	hear(wsd.KindBye)
}

// The networks of the real thing: the loopback interface, and the addresses of the
// others, each alone.
func TestNetworksOf(t *testing.T) {
	networks, err := networksOf(loopback(t))
	if err != nil {
		t.Fatal(err)
	}
	l := link{read: func() ([]netip.Prefix, error) { return networks, nil }}
	for address, want := range map[string]bool{
		"127.0.0.1": true, "127.1.2.3": true, "192.0.2.1": false, "2001:db8::1": false,
	} {
		if got := l.has(netip.MustParseAddr(address)); got != want {
			t.Errorf("%s is on the link: %t, want %t", address, got, want)
		}
	}
	own, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range own {
		p := netip.MustParsePrefix(a.String())
		if !l.has(p.Addr()) {
			t.Errorf("%s, an address of this host, is not on the link", p.Addr())
		}
		next := p.Addr().Next()
		if p.Addr().IsLoopback() || slices.Contains(networks, netip.PrefixFrom(next, next.BitLen())) {
			continue
		}
		if l.has(next) {
			t.Errorf("%s, a neighbour on another interface, is on the link", next)
		}
	}
}
