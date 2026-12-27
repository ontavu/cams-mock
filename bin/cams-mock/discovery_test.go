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

package main

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ontavu/cams-mock/internal/camera"
	"github.com/ontavu/cams-mock/internal/config"
	"github.com/ontavu/cams-mock/internal/discovery"
	"github.com/ontavu/cams-mock/internal/stream"
	"github.com/ontavu/cams-mock/internal/uuid"
	"github.com/ontavu/go-wsd/v2/wsd"
	"github.com/ontavu/go-wsd/v2/wsd/transport"
	"github.com/ontavu/onvif/v2/device"
	"github.com/ontavu/onvif/v2/media"
	"github.com/ontavu/onvif/v2/xsd"
	"github.com/ontavu/onvif/v2/xsd/onvif"
)

// onLoopback is run as it is on an interface with multicast, but on the loopback, the only
// one that a test sends anything on: this host is on somebody's network, where cameras that
// do not exist are not to be announced.
func (l *link) onLoopback(ctx context.Context, cfg *config.Config, out io.Writer) error {
	return play(ctx, cfg, "127.0.0.1", l.lo, out)
}

// ownName is a name for the cameras of one test. Others of this machine, at the same time,
// speak to the same group: a test looks for its own cameras, and counts no other.
func ownName() string { return "t" + string(uuid.V4()) }

// link is what is said on the loopback to the group of discovery.
type link struct {
	lo  *net.Interface
	in  *net.UDPConn
	out transport.PacketConn
	to  net.Addr

	mu   sync.Mutex
	seen map[string]bool     // the identifiers of the messages, as each leaves twice; and marks
	said map[string][]string // by the UUID of a camera
}

// listen hears what is said on the loopback until the test ends. Where nothing is heard
// there, the test is skipped.
func listen(t *testing.T) *link {
	t.Helper()
	lo, err := net.InterfaceByName("lo")
	if err != nil {
		t.Skipf("no loopback interface: %v", err)
	}
	group := transport.TargetsFor(lo)[0] // that of IPv4
	l := &link{lo: lo, to: group.GroupAddr(), seen: map[string]bool{}, said: map[string][]string{}}
	if l.in, err = group.ListenMulticast(lo); err != nil {
		t.Skipf("no multicast on lo: %v", err)
	}
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		l.read()
	}()
	t.Cleanup(func() {
		if err := l.in.Close(); err != nil {
			t.Error(err)
		}
		<-ended
	})
	if l.out, err = group.Dial(lo, 1); err != nil {
		t.Skipf("no multicast from lo: %v", err)
	}
	t.Cleanup(func() {
		if err := l.out.Close(); err != nil {
			t.Error(err)
		}
	})
	if err := l.settle(2 * time.Second); err != nil {
		t.Skipf("no multicast comes back on lo: %v", err)
	}
	return l
}

// read takes what comes, until the socket is closed.
func (l *link) read() {
	b := make([]byte, 1<<16)
	for {
		n, _, err := l.in.ReadFrom(b)
		if err != nil {
			return
		}
		type words struct {
			UUID    string `xml:"EndpointReference>Address"`
			Address string `xml:"XAddrs"`
			Version string `xml:"MetadataVersion"`
		}
		var m struct {
			ID    string `xml:"Header>MessageID"`
			Hello *words `xml:"Body>Hello"`
			Bye   *words `xml:"Body>Bye"`
		}
		err = xml.Unmarshal(b[:n], &m)
		l.mu.Lock()
		if err != nil {
			m.ID = string(b[:n]) // it may be a mark
		}
		switch {
		case l.seen[m.ID]:
		case m.Hello != nil:
			l.said[m.Hello.UUID] = append(l.said[m.Hello.UUID], hello(m.Hello.Version, m.Hello.Address))
		case m.Bye != nil:
			l.said[m.Bye.UUID] = append(l.said[m.Bye.UUID], bye)
		}
		l.seen[m.ID] = true
		l.mu.Unlock()
	}
}

// What a camera says, as link has it.
const bye = "Bye"

func hello(version, address string) string { return "Hello " + version + " " + address }

// settle waits until all that was sent so far is heard: a mark that is sent now comes after.
func (l *link) settle(patience time.Duration) error {
	mark := "mark " + string(uuid.V4())
	for end := time.Now().Add(patience); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if _, err := l.out.WriteTo([]byte(mark), l.to); err != nil {
			return err
		}
		l.mu.Lock()
		back := l.seen[mark]
		l.mu.Unlock()
		if back {
			return nil
		}
	}
	return fmt.Errorf("nothing in %v", patience)
}

func (l *link) saidBy(id uuid.UUID) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.said[id.URN()])
}

// await waits until a camera has said these, and nothing else, since the test listens.
func (l *link) await(id uuid.UUID, want ...string) error {
	for end := time.Now().Add(patience); !slices.Equal(l.saidBy(id), want); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			return fmt.Errorf("the camera says %q, want %q", l.saidBy(id), want)
		}
	}
	return nil
}

func (l *link) hears(t testing.TB, id uuid.UUID, want ...string) {
	t.Helper()
	if err := l.await(id, want...); err != nil {
		t.Fatal(err)
	}
}

// A client finds 32 cameras by one Probe, each at the address that answers it, with its own
// scopes.
func TestDiscovery(t *testing.T) {
	l := listen(t)
	cfg := configure(t, "", ownName()+",count=32")
	addresses := startBy(t, cfg, l.onLoopback)
	// A scope that no other camera has, so that no other answers.
	ours := "onvif://www.onvif.org/location/" + string(uuid.V4())
	for _, address := range addresses {
		add := device.AddScopes{ScopeItem: xsd.AnyURI(ours)}
		if _, err := device.Call_AddScopes(t.Context(), connect(t, address).calls, add); err != nil {
			t.Fatal(err)
		}
	}

	opts := wsd.ProbeOptions{Attempts: 1, Timeout: wsd.MatchTimeout, Scopes: []string{ours}}
	var found []wsd.Device
	var replies []string // to another Probe, for what a Device does not tell
	var errs [2]error
	var both sync.WaitGroup
	both.Go(func() { found, errs[0] = wsd.Discover(t.Context(), l.lo.Name, opts) })
	both.Go(func() { replies, errs[1] = wsd.SendProbe(t.Context(), l.lo.Name, opts) })
	both.Wait()
	if err := errors.Join(errs[:]...); err != nil {
		t.Fatal(err)
	}

	scopes := map[string]string{}
	for _, reply := range replies {
		var m struct {
			UUID    string `xml:"Body>ProbeMatches>ProbeMatch>EndpointReference>Address"`
			Scopes  string `xml:"Body>ProbeMatches>ProbeMatch>Scopes"`
			Version string `xml:"Body>ProbeMatches>ProbeMatch>MetadataVersion"`
		}
		if err := xml.Unmarshal([]byte(reply), &m); err != nil {
			t.Fatal(err)
		}
		scopes[m.UUID] = m.Version + " " + strings.Join(strings.Fields(m.Scopes), " ")
	}
	for i, c := range cfg.Cameras {
		if !slices.ContainsFunc(found, func(d wsd.Device) bool {
			return d.UUID == c.UUID.URN() && d.DeviceServiceURL == addresses[i]
		}) {
			t.Errorf("camera %d is not found at %s", i+1, addresses[i])
		}
		want := "2 onvif://www.onvif.org/Profile/Streaming onvif://www.onvif.org/hardware/cams-mock onvif://www.onvif.org/name/" +
			c.Name + " onvif://www.onvif.org/type/video_encoder " + ours
		if got := scopes[c.UUID.URN()]; got != want {
			t.Errorf("camera %d has the version and the scopes\n%q, want\n%q", i+1, got, want)
		}
	}
	if len(found) != len(cfg.Cameras) {
		t.Errorf("%d devices found, want %d", len(found), len(cfg.Cameras))
	}
}

// What a client changes of a camera is announced, and the end of each.
func TestAnnouncements(t *testing.T) {
	l := listen(t)
	name := ownName()
	cfg := configure(t, "", name+",count=4")
	r := launchBy(t, cfg, l.onLoopback)
	var clients []client
	var hellos []string // of each, at the start
	for i, c := range cfg.Cameras {
		address := strings.Fields(r.lines[i])[2]
		clients = append(clients, connect(t, address))
		hellos = append(hellos, hello("1", address))
		l.hears(t, c.UUID, hellos[i])
	}
	const other, hidden, restarted, quiet = 0, 1, 2, 3 // quiet has nothing to say of its profiles
	setMode := func(mode string) {
		t.Helper()
		set := device.SetDiscoveryMode{DiscoveryMode: onvif.DiscoveryMode(mode)}
		if _, err := device.Call_SetDiscoveryMode(t.Context(), clients[hidden].calls, set); err != nil {
			t.Fatal(err)
		}
	}

	set := device.SetScopes{Scopes: "onvif://www.onvif.org/location/hall"}
	if _, err := device.Call_SetScopes(t.Context(), clients[other].calls, set); err != nil {
		t.Fatal(err)
	}
	remove := media.RemoveVideoEncoderConfiguration{ProfileToken: "sub"}
	if _, err := media.Call_RemoveVideoEncoderConfiguration(t.Context(), clients[quiet].calls, remove); err != nil {
		t.Fatal(err)
	}
	setMode("NonDiscoverable")
	found, err := wsd.Discover(t.Context(), l.lo.Name, wsd.ProbeOptions{
		Attempts: 1, Timeout: wsd.MatchTimeout, Scopes: []string{"onvif://www.onvif.org/name/" + name + "-2"}})
	if err != nil || len(found) != 0 {
		t.Errorf("a camera that is not discoverable is found: %v, %v", found, err)
	}
	l.hears(t, cfg.Cameras[hidden].UUID, hellos[hidden]) // neither a Bye nor a Hello
	setMode("Discoverable")
	// The last, for it is back in five seconds, and is to be away at the end.
	if _, err := device.Call_SystemReboot(t.Context(), clients[restarted].calls, device.SystemReboot{}); err != nil {
		t.Fatal(err)
	}

	want := [][]string{
		other:     {hellos[other], strings.Replace(hellos[other], " 1 ", " 2 ", 1)},
		hidden:    {hellos[hidden], hellos[hidden]},
		restarted: {hellos[restarted], bye},
		quiet:     {hellos[quiet]},
	}
	for i, c := range cfg.Cameras {
		l.hears(t, c.UUID, want[i]...)
	}

	begun := time.Now()
	r.stop()
	if err := r.end(t); err != nil {
		t.Errorf("run gives %v", err)
	}
	took := time.Since(begun)
	t.Logf("it ends after %v", took)
	if took < 50*time.Millisecond || took > 5*time.Second {
		t.Errorf("it ends after %v, want the time of the second copies of the Byes, 50ms at least, and 5s at most", took)
	}
	if err := l.settle(patience); err != nil {
		t.Fatal(err)
	}
	for i, c := range cfg.Cameras {
		if i != restarted { // it is still away, and has said so
			want[i] = append(want[i], bye)
		}
		l.hears(t, c.UUID, want[i]...)
	}
	noneLeft(t, r.before)
}

// A camera that restarts says Bye, and Hello once it is back.
func TestAnnouncements_Restart(t *testing.T) {
	l := listen(t)
	src, _ := source(t, configure(t, "", ownName()))
	cam := src.Camera
	responder := newResponder(l.lo, []stream.Source{src})
	ctx, stop := context.WithCancel(t.Context())
	ended := make(chan error, 1)
	go func() { ended <- responder.Run(ctx) }()
	defer func() {
		stop()
		if err := <-ended; err != nil {
			t.Error(err)
		}
	}()
	up := hello("1", cam.ServiceURL("device_service"))
	l.hears(t, cam.UUID(), up)

	// The camera runs in a bubble, whose clock has the five seconds that it is away go by at
	// once. The responder and the network are outside: while the bubble waits for what is heard
	// there, its clock stands still.
	heard := make(chan error, 2)
	go func() {
		heard <- l.await(cam.UUID(), up, bye)
		heard <- l.await(cam.UUID(), up, bye, up)
	}()
	synctest.Test(t, func(t *testing.T) {
		var running sync.WaitGroup
		running.Go(func() { cam.Run(t.Context()) })
		t.Cleanup(running.Wait)
		cam.Reboot()
		if err := <-heard; err != nil {
			t.Fatal(err)
		}
		time.Sleep(camera.RebootTime)
		if err := <-heard; err != nil {
			t.Fatal(err)
		}
	})
}

// Discovery that cannot go on ends the program, as a server does.
func TestDiscoveryFails(t *testing.T) {
	cfg := configure(t, "", "lab,count=2")
	before, gone := runtime.NumGoroutine(), &net.Interface{Index: 1 << 30, Name: "gone0"}
	ctx, stop := context.WithTimeout(t.Context(), patience)
	defer stop()
	for range draws {
		draw(cfg)
		err := play(ctx, cfg, "127.0.0.1", gone, io.Discard)
		noneLeft(t, before)
		if errors.Is(err, syscall.EADDRINUSE) {
			continue
		}
		if !errors.Is(err, discovery.ErrNoSocket) {
			t.Fatalf("run gives %v", err)
		}
		says(t, err, "gone0")
		allFree(t, cfg)
		return
	}
	t.Fatalf("one of the ports was taken, %d times", draws)
}

// The loopback has no multicast, by its flags: the cameras are played and not announced
// there, though the kernel of Linux would take it. TestWarnings has what is logged.
func TestLoopbackIsSilent(t *testing.T) {
	l := listen(t)
	cfg := configure(t, "", ownName()+",count=32")
	r := launch(t, cfg)
	// The first Hello of 32 cameras, each within half a second, would be there by now.
	time.Sleep(200 * time.Millisecond)
	r.stop()
	if err := r.end(t); err != nil {
		t.Error(err)
	}
	if err := l.settle(patience); err != nil {
		t.Fatal(err)
	}
	for i, c := range cfg.Cameras {
		if got := l.saidBy(c.UUID); len(got) > 0 {
			t.Errorf("camera %d says %q", i+1, got)
		}
	}
}

func TestAnnounceOn(t *testing.T) {
	const up = net.FlagUp | net.FlagRunning
	for name, tc := range map[string]struct {
		flags net.Flags
		want  bool
	}{
		"that of a network":            {up | net.FlagBroadcast | net.FlagMulticast, true},
		"a loopback":                   {up | net.FlagLoopback, false},
		"a loopback that was given it": {up | net.FlagLoopback | net.FlagMulticast, true},
		"a link of two":                {up | net.FlagPointToPoint, false},
	} {
		t.Run(name, func(t *testing.T) {
			iface := &net.Interface{Name: "eth0", Flags: tc.flags}
			want := iface
			if !tc.want {
				want = nil
			}
			if got := announceOn(iface); got != want {
				t.Errorf("the cameras are announced on %v, want %v", got, want)
			}
		})
	}
}
