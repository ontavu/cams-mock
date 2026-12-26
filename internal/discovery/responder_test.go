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
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ontavu/cams-mock/internal/soap"
	"github.com/ontavu/go-wsd/v2/wsd"
)

// loopback is a UDP socket of this host alone.
func loopback(t *testing.T) *net.UDPConn {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := conn.Close(); err != nil {
			t.Error(err)
		}
	})
	return conn
}

func receive(t *testing.T, conn *net.UDPConn) soap.Message {
	t.Helper()
	if err := conn.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 65536)
	n, err := conn.Read(buf)
	if err != nil {
		t.Fatal(err)
	}
	m, err := soap.Parse(buf[:n])
	if err != nil {
		t.Fatalf("%v in %s", err, buf[:n])
	}
	return m
}

// checkSays holds a message to what WS-Discovery has it say.
func checkSays(t *testing.T, m soap.Message, action, to, relatesTo string) {
	t.Helper()
	for local, want := range map[string]string{"Action": action, "To": to, "RelatesTo": relatesTo} {
		if got := m.Header.Child(soap.NamespaceAddressing, local).Value(); got != want {
			t.Errorf("%s is %q, want %q", local, got, want)
		}
	}
	if id := m.Header.Child(soap.NamespaceAddressing, "MessageID").Value(); !strings.HasPrefix(id, "urn:uuid:") || len(id) != 45 {
		t.Errorf("MessageID is %q", id)
	}
	sequence := m.Header.Child(namespaceDiscovery, "AppSequence")
	if sequence == nil || sequence.Attr("", "InstanceId") == "" || sequence.Attr("", "MessageNumber") == "" {
		t.Errorf("AppSequence is %+v", sequence)
	}
}

func checkDescribes(t *testing.T, e *soap.Element, target Target) {
	t.Helper()
	if e == nil {
		t.Fatal("no description")
	}
	if got := e.Child(soap.NamespaceAddressing, "EndpointReference").Child(soap.NamespaceAddressing, "Address").Value(); got != target.EndpointReference {
		t.Errorf("identifier %q, want %q", got, target.EndpointReference)
	}
	for local, want := range map[string]string{
		"Types": typesText, "Scopes": strings.Join(target.Scopes, " "), "XAddrs": strings.Join(target.XAddrs, " "), "MetadataVersion": "1",
	} {
		if got := e.Child(namespaceDiscovery, local).Value(); got != want {
			t.Errorf("%s is %q, want %q", local, got, want)
		}
	}
}

// everybody stands in for the multicast socket, and keeps what is said.
type everybody struct {
	net.PacketConn // nil: nothing else is asked of it
	said           chan string
	err            error
}

func (e *everybody) WriteTo(b []byte, _ net.Addr) (int, error) {
	e.said <- string(b)
	return len(b), e.err
}

func (e *everybody) ReadFrom([]byte) (int, net.Addr, error) { return 0, nil, net.ErrClosed }

func (e *everybody) next(t *testing.T) soap.Message {
	t.Helper()
	select {
	case data := <-e.said:
		m, err := soap.Parse([]byte(data))
		if err != nil {
			t.Fatal(err)
		}
		return m
	case <-time.After(10 * time.Second):
		t.Fatal("nothing was said")
		return soap.Message{}
	}
}

// A camera says Hello, answers the Probes that look for it and no other
// datagram, and says Bye when it is told to stop.
func TestStayOnALink(t *testing.T) {
	target := testTarget(t)
	r := NewResponder(target, time.Now)
	r.delay = 0
	group, client := loopback(t), loopback(t)
	all := &everybody{said: make(chan string, 2)}

	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	done := make(chan error, 1)
	go func() { done <- r.Run(ctx, &Link{group: group, announcer: all}) }()

	hello := all.next(t)
	checkSays(t, hello, actionHello, toEverybody, "")
	checkDescribes(t, hello.Body.Child(namespaceDiscovery, "Hello"), target)

	// What is not to be answered comes first: an answer to it would be read in
	// place of the one expected.
	ignored := []string{
		probeOf(`<d:Scopes>onvif://www.onvif.org/name/garden</d:Scopes>`),
		probeOf(strings.Repeat(" ", maxDatagram)),
	}
	for _, datagram := range unread {
		ignored = append(ignored, datagram)
	}
	for _, datagram := range append(ignored, probeOf(`<d:Types/>`)) {
		if _, err := client.WriteTo([]byte(datagram), group.LocalAddr()); err != nil {
			t.Fatal(err)
		}
	}
	answer := receive(t, client)
	checkSays(t, answer, actionProbeMatches, toTheSender, probeID)
	matches := answer.Body.Child(namespaceDiscovery, "ProbeMatches")
	if matches == nil || len(matches.Children) != 1 {
		t.Fatalf("matches %+v", matches)
	}
	checkDescribes(t, matches.Child(namespaceDiscovery, "ProbeMatch"), target)

	stop()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("it does not stop")
	}
	bye := all.next(t)
	checkSays(t, bye, actionBye, toEverybody, "")
	leaving := bye.Body.Child(namespaceDiscovery, "Bye")
	if leaving == nil || len(leaving.Children) != 1 {
		t.Fatalf("Bye is %+v", leaving)
	}

	// Nothing else was answered.
	if err := client.SetReadDeadline(time.Now().Add(50 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if n, err := client.Read(make([]byte, 10)); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("%d bytes more, %v", n, err)
	}
}

// flood is a socket that receives the same Probe over and over, and then
// nothing more.
type flood struct {
	probes  int
	drained chan struct{}
	stopped chan struct{}
	once    sync.Once
	sent    chan netip.AddrPort
}

func (f *flood) ReadFromUDPAddrPort(b []byte) (int, netip.AddrPort, error) {
	if f.probes == 0 {
		close(f.drained)
		<-f.stopped
		return 0, netip.AddrPort{}, os.ErrDeadlineExceeded
	}
	f.probes--
	return copy(b, probeOf("")), netip.MustParseAddrPort("192.0.2.1:3702"), nil
}

func (f *flood) WriteToUDPAddrPort(b []byte, to netip.AddrPort) (int, error) {
	f.sent <- to
	return len(b), nil
}

func (f *flood) SetReadDeadline(time.Time) error {
	f.once.Do(func() { close(f.stopped) })
	return nil
}

// Whoever forges the address a Probe comes from does not have the camera flood
// it.
func TestAnswersAreLimited(t *testing.T) {
	start := time.Unix(1_800_000_000, 0)
	r := NewResponder(testTarget(t), func() time.Time { return start })
	r.delay = 0
	const probes = 10 * maxAnswers
	f := &flood{probes: probes, drained: make(chan struct{}), stopped: make(chan struct{}), sent: make(chan netip.AddrPort, probes)}
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	done := make(chan error, 1)
	go func() { done <- r.Serve(ctx, f) }()
	<-f.drained
	for range maxAnswers {
		select {
		case <-f.sent:
		case <-time.After(10 * time.Second):
			t.Fatal("fewer answers than allowed")
		}
	}
	stop()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if n := len(f.sent); n != 0 {
		t.Fatalf("%d answers more than the %d allowed in a second", n, maxAnswers)
	}
}

func TestLimiterStartsAgainEachSecond(t *testing.T) {
	l := limiter{most: 2}
	at := time.Unix(1_800_000_000, 0)
	for i, tc := range []struct {
		after time.Duration
		want  bool
	}{
		{0, true}, {0, true}, {0, false}, {999 * time.Millisecond, false}, {time.Second, true},
		// A clock set back does not stop the camera from answering.
		{-time.Hour, true},
	} {
		if got := l.allow(at.Add(tc.after)); got != tc.want {
			t.Errorf("event %d: %v, want %v", i, got, tc.want)
		}
	}
}

type broken struct{ flood }

func (*broken) ReadFromUDPAddrPort([]byte) (int, netip.AddrPort, error) {
	return 0, netip.AddrPort{}, errors.New("no such device")
}

// A socket that fails for good ends the camera, with the reason why, rather
// than being read for ever.
func TestBrokenSocket(t *testing.T) {
	r := NewResponder(testTarget(t), time.Now)
	b := &broken{flood{stopped: make(chan struct{})}}
	if err := r.Serve(t.Context(), b); err == nil || !strings.Contains(err.Error(), "no such device") {
		t.Fatalf("Serve = %v", err)
	}
}

// The cameras of a link do not all answer at once, and each answers in time.
func TestDelaysAreSpread(t *testing.T) {
	seen := map[time.Duration]bool{}
	for i := range 50 {
		id := fmt.Sprintf("urn:uuid:%d", i)
		d := delayOf(id)
		if d < 0 || d >= maxDelay {
			t.Fatalf("a delay of %s", d)
		}
		if d != delayOf(id) {
			t.Fatal("a delay that changes")
		}
		seen[d] = true
	}
	if len(seen) < 25 {
		t.Fatalf("50 cameras answer at %d moments", len(seen))
	}
}

func TestAddressAmong(t *testing.T) {
	addrs := []net.Addr{
		&net.IPNet{IP: net.ParseIP("fe80::1"), Mask: net.CIDRMask(64, 128)},
		&net.IPNet{IP: net.IPv4(192, 0, 2, 7), Mask: net.CIDRMask(24, 32)},
		&net.IPNet{IP: net.IPv4(198, 51, 100, 7), Mask: net.CIDRMask(24, 32)},
	}
	for _, tc := range []struct {
		title string
		addrs []net.Addr
		host  net.IP
		want  string
	}{
		{"no host", addrs, nil, "192.0.2.7"},
		{"every address", addrs, net.IPv4zero, "192.0.2.7"},
		{"every address, over IPv6", addrs, net.IPv6unspecified, "192.0.2.7"},
		{"one of its own", addrs, net.IPv4(198, 51, 100, 7), "198.51.100.7"},
		{"loopback", addrs, net.IPv4(127, 0, 0, 1), ""},
		{"an interface with none", addrs[:1], nil, ""},
	} {
		t.Run(tc.title, func(t *testing.T) {
			got, err := addressAmong("eth0", tc.addrs, tc.host)
			if tc.want == "" {
				if !errors.Is(err, errNoAddress) {
					t.Fatalf("%s, %v", got, err)
				}
				return
			}
			if err != nil || got.String() != tc.want {
				t.Fatalf("%s, %v, want %s", got, err, tc.want)
			}
		})
	}
}

// multicastInterface is an interface of this host that a camera can be found
// on, or the test is skipped.
func multicastInterface(t *testing.T) *net.Interface {
	t.Helper()
	if testing.Short() {
		t.Skip("multicast on this host's own network: not with -short")
	}
	itfs, err := net.Interfaces()
	if err != nil {
		t.Fatal(err)
	}
	for _, itf := range itfs {
		if itf.Flags&net.FlagUp == 0 || itf.Flags&net.FlagMulticast == 0 || itf.Flags&net.FlagLoopback != 0 {
			continue
		}
		if _, err := AddressOn(&itf, nil); err == nil {
			return &itf
		}
	}
	t.Skip("no interface of this host has multicast and an IPv4 address")
	return nil
}

// The client cams-agent discovers with finds the camera, over real multicast.
func TestFoundByTheClientOfCamsAgent(t *testing.T) {
	itf := multicastInterface(t)
	target := testTarget(t)
	link, err := OpenLink(itf)
	if err != nil {
		t.Skipf("multicast on %s: %v", itf.Name, err)
	}
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- NewResponder(target, time.Now).Run(ctx, link) }()
	defer func() {
		stop()
		if err := errors.Join(<-done, link.Close()); err != nil {
			t.Error(err)
		}
	}()

	// It listens once it has said Hello, and a client sends its Probe three times.
	time.Sleep(maxDelay)
	devices, err := wsd.Discover(t.Context(), itf.Name, wsd.ProbeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	at := slices.IndexFunc(devices, func(d wsd.Device) bool { return d.UUID == target.EndpointReference })
	if at < 0 {
		t.Fatalf("not among the %d devices found on %s", len(devices), itf.Name)
	}
	if got := fmt.Sprint(devices[at]); !strings.Contains(got, "192.0.2.7:8080") {
		t.Errorf("found as %s, with no address of its own", got)
	}
}
