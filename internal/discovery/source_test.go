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
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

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
		{"a link-local address over IPv4", "169.254.3.50:40000", true},
		{"the network over IPv6", "[2001:db8:7::50]:40000", true},
		// Every interface has fe80::/64: the zone tells by which one the datagram came.
		{"a link-local address over IPv6", "[fe80::50%eth0]:40000", true},
		{"a link-local address by another interface", "[fe80::50%docker0]:40000", false},
		{"a link-local address by one whose name begins as ours", "[fe80::50%eth0.100]:40000", false},
		{"a link-local address by one whose name ours begins with", "[fe80::50%eth]:40000", false},
		{"a link-local address by one whose name is ours in another case", "[fe80::50%ETH0]:40000", false},
		{"a link-local address by no interface", "[fe80::50]:40000", false},
		{"the address of the interface by another", "[fe80::7%docker0]:40000", false},
		{"the network over IPv6 by another interface", "[2001:db8:7::50%docker0]:40000", false},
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

// Nobody else than the link has a datagram parsed, which is far more work than to look
// at where it came from.
func TestAnswer_SourceFirst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBench(t, newCameras(1), setup{})
		b.startQuiet()
		data := datagram("x", strings.Repeat("<a/>", 10000)) // no request, so that parsing is all it costs
		allocations := func(from string) float64 {
			return testing.AllocsPerRun(5, func() { b.receive(0, from, data) })
		}
		if got := allocations(client); got < 10000 {
			t.Fatalf("a datagram of the link makes %.0f allocations: this test does not see it parsed", got)
		}
		for _, from := range []string{"192.0.3.50:9", "[fe80::50%docker0]:9"} {
			if got := allocations(from); got > 100 {
				t.Errorf("a datagram from %s makes %.0f allocations, want it not parsed", from, got)
			}
		}
		b.stop()
	})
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
	t.Run("over IPv4", func(t *testing.T) { testLimiter(t, "192.0.2.50", "192.0.2.51") })
	t.Run("from an address with a zone", func(t *testing.T) { testLimiter(t, "fe80::50%eth0", "fe80::51%eth0") })
}

func testLimiter(t *testing.T, one, another string) {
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
			from := net.JoinHostPort(address, strconv.Itoa(40000+n))
			for range 2 {
				b.receive(0, from, datagram(fmt.Sprint("request-", n), body))
			}
		}
		answered := func(address string) int {
			t.Helper()
			all := twice(t, b.in(0).take())
			return len(slices.DeleteFunc(all, func(m heard) bool {
				peer := m.peer.(*net.UDPAddr)
				return (&net.IPAddr{IP: peer.IP, Zone: peer.Zone}).String() != address
			}))
		}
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

// watched is a camera that counts how often it is asked for its scopes.
type watched struct {
	Target
	asked atomic.Int64
}

func (w *watched) ScopeURIs() []string {
	w.asked.Add(1)
	return w.Target.ScopeURIs()
}

// To look at the cameras may take longer than to read a request. So a source that has
// nothing left is refused before that, whatever it asks for, until its allowance comes back.
// What no camera answers takes nothing from it, neither then nor before.
func TestLimiter_BeforeTheMatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// An answer asks for the scopes as well: with this delay, it leaves between two steps.
		b := newBench(t, newCameras(1), setup{draw: fixed(100 * ms)})
		w := &watched{Target: b.targets[0]}
		b.targets[0] = w
		b.startQuiet()
		n := 0
		send := func(what, body string, times int, looked bool) {
			t.Helper()
			before := w.asked.Load()
			for range times {
				n++
				b.receive(0, client, datagram(fmt.Sprint("request-", n), body))
			}
			want := 0
			if looked {
				want = times
			}
			if got := int(w.asked.Load() - before); got != want {
				t.Errorf("%s: the camera is asked for its scopes %d times for %d requests, want %d", what, got, times, want)
			}
		}
		const forIt, forNone = `<d:Probe/>`, `<d:Probe><d:Scopes>a:nowhere</d:Scopes></d:Probe>`
		send("for no camera, at first", forNone, 100, true)
		send("its burst", forIt, 8, true)
		send("with nothing left", forIt, 100, false)
		send("for no camera, with nothing left", forNone, 100, false)
		time.Sleep(500*ms - time.Nanosecond)
		send("just before it may ask again", forIt, 1, false)
		time.Sleep(time.Nanosecond)
		send("for no camera, when it may ask again", forNone, 100, true)
		send("when it may ask again", forIt, 1, true)
		send("with nothing left again", forIt, 1, false)
		time.Sleep(time.Minute)
		if got := len(twice(t, b.in(0).take())); got != 9 {
			t.Errorf("%d answers, want 9", got)
		}
		b.stop()
	})
}

// That holds when the queue is full as well, and it is told of as a source that asks too
// often: it is why it gets no answer.
func TestLimiter_BeforeTheQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logs := captureLogs(t)
		b := newBench(t, newCameras(cameraCount), setup{draw: fixed(100 * ms)})
		w := &watched{Target: b.targets[0]}
		b.targets[0] = w
		b.startQuiet()
		for i := range 8 {
			b.receive(0, client, datagram(fmt.Sprint("request-", i), `<d:Probe/>`))
		}
		for i := range queueSize/cameraCount - 8 { // the room that is left, to the last
			b.receive(0, neighbour(i), goWSDProbe)
		}
		before := w.asked.Load()
		b.receive(0, client, datagram("one more", `<d:Probe/>`))
		if got := w.asked.Load() - before; got != 0 {
			t.Errorf("a camera is asked for its scopes %d times for a source with nothing left", got)
		}
		if got := logs(); !strings.Contains(got, `"limited":1,"full":0,`) {
			t.Errorf("the log is %q, want one request over the limit of its source, and none without room", got)
		}
		b.stop()
	})
}

// nothing is a request that no camera answers.
const nothing = `<d:Probe><d:Types>dn:NetworkVideoDisplay</d:Types></d:Probe>`

// neighbour is one of many other addresses of the link.
func neighbour(i int) string { return fmt.Sprintf("[2001:db8:7::1:%x]:9", i) }

// What brings no answer takes nothing from the allowance of its source: neither a
// request that no camera answers, nor one whose answers find no room.
func TestLimiter_NoAnswer(t *testing.T) {
	for _, tc := range []struct {
		name   string
		before func(b *bench)
	}{
		{"requests for no camera", func(b *bench) {
			for i := range 100 {
				b.receive(0, client, datagram(fmt.Sprint("nothing-", i), nothing))
			}
		}},
		{"requests that find the queue full", func(b *bench) {
			for i := range queueSize / cameraCount {
				b.receive(0, neighbour(i), goWSDProbe)
			}
			for i := range 100 {
				b.receive(0, client, datagram(fmt.Sprint("full-", i), `<d:Probe/>`))
			}
			time.Sleep(351 * ms) // the queue is empty, and an allowance would not have grown by one
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				b := newBench(t, newCameras(cameraCount), setup{draw: fixed(150 * ms)})
				b.startQuiet()
				tc.before(b)
				b.in(0).take()
				for i := range 9 {
					b.receive(0, client, datagram(fmt.Sprint("probe-", i), `<d:Probe/>`))
				}
				time.Sleep(time.Minute)
				if got := len(twice(t, b.in(0).take())); got != 8*cameraCount {
					t.Errorf("%d answers after them, want %d: those to a burst of eight", got, 8*cameraCount)
				}
				b.stop()
			})
		})
	}
}

// However many addresses ask for what no camera is, twice a second each, a client has
// its answers once. Its Probe comes three times, as far apart as go-wsd sends them.
func TestFlood_Copies(t *testing.T) {
	for _, sources := range []int{250, 1500} {
		t.Run(fmt.Sprint(sources, " other sources"), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				logs := captureLogs(t)
				b := newBench(t, newCameras(cameraCount), setup{})
				b.startQuiet()
				for i := range 2 * sources { // in a second
					if i == 0 || i == sources/2 || i == sources*3/2 {
						b.receive(0, client, goWSDProbe)
					}
					b.receive(0, neighbour(i%sources), datagram(fmt.Sprint("nothing-", i), nothing))
					time.Sleep(time.Second / time.Duration(2*sources))
				}
				time.Sleep(time.Minute)
				if got := len(b.in(0).take()); got != 64 {
					t.Errorf("the client is sent %d datagrams, want 64", got)
				}
				if logs() != "" {
					t.Errorf("the log is %q, want nothing: no request was refused", logs())
				}
				b.stop()
			})
		})
	}
}

// Nor do they give an address its allowance back: whoever writes that address in its own
// requests has no more sent to it.
func TestFlood_Allowance(t *testing.T) {
	for _, others := range []int{0, 1100} {
		t.Run(fmt.Sprint(others, " other sources"), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				b := newBench(t, newCameras(cameraCount), setup{})
				b.startQuiet()
				for round := range 4 { // in 2.28 s
					for i := range 8 {
						b.receive(0, client, datagram(fmt.Sprint("probe-", round, "-", i), `<d:Probe/>`))
					}
					time.Sleep(ms) // the client is the oldest source
					for i := range others {
						b.receive(0, neighbour(i), datagram(fmt.Sprint("nothing-", round), nothing))
					}
					time.Sleep(759 * ms)
				}
				time.Sleep(time.Minute)
				// Eight requests, and one for each half second since the first.
				if got, want := len(b.in(0).take()), (8+4)*64; got != want {
					t.Errorf("the client is sent %d datagrams, want %d", got, want)
				}
				b.stop()
			})
		})
	}
}

// What is remembered of requests and of their sources is bounded, and the oldest is
// forgotten first. Only what has its answers in the queue takes the place of another.
func TestMemory(t *testing.T) {
	probe := func(id string) string { return datagram(id, `<d:Probe/>`) }
	// others have so many other sources ask, so many times each.
	others := func(sources, times int) func(b *bench) {
		return func(b *bench) {
			for i := range sources * times {
				if i%queueSize == queueSize-10 { // the client may have eight there
					time.Sleep(50*ms + time.Microsecond) // the queue is empty again
				}
				b.receive(0, neighbour(i%sources), probe(fmt.Sprint("other-", i)))
			}
		}
	}
	// refused have so many other sources ask while the queue is full.
	refused := func(sources int) func(b *bench) {
		return func(b *bench) {
			time.Sleep(50*ms + time.Microsecond)
			others(queueSize-10, 1)(b)
			for i := range 10 + sources {
				b.receive(0, neighbour(queueSize+i), probe("other"))
			}
			time.Sleep(50*ms + time.Microsecond)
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
		{"a source too old, refused since", spend, func(b *bench) {
			others(1023, 1)(b)
			b.receive(0, client, probe("refused"))
			b.receive(0, neighbour(1023), probe("other"))
		}, "new", true},
		{"a source among some that find no room", spend, refused(1024), "new", false},
		{"a source among some that ask again", spend, others(1023, 2), "new", false},
		{"a source older than the client", func(b *bench) {
			b.receive(0, "192.0.2.51:9", probe("older"))
			time.Sleep(time.Microsecond)
			spend(b)
		}, others(1023, 1), "new", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				// An answer leaves at once, and again 50 ms later: all of a case takes less than
				// the half second in which the client may ask once more.
				b := newBench(t, newCameras(1), setup{draw: fixed(0)})
				b.startQuiet()
				tc.before(b)
				time.Sleep(time.Microsecond)
				tc.after(b)
				time.Sleep(time.Microsecond)
				b.receive(0, client, probe(tc.again))
				time.Sleep(time.Minute)
				sent := slices.DeleteFunc(b.in(0).take(), func(p packet) bool { return p.peer.String() != client })
				answers := map[string]int{}
				for _, m := range twice(t, sent) {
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
		// A link-local address over IPv6 is known by its zone, which is not in the list.
		if got, want := l.has(p.Addr()), p.Addr().Is4() || !p.Addr().IsLinkLocalUnicast(); got != want {
			t.Errorf("%s, an address of this host, is on the link: %t, want %t", p.Addr(), got, want)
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
