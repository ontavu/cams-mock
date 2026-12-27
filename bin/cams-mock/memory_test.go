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
	"fmt"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ontavu/cams-mock/internal/config"
	"github.com/ontavu/cams-mock/internal/events"
	"github.com/ontavu/cams-mock/internal/scene"
	"github.com/ontavu/onvif/v2/networking"
	"github.com/ontavu/onvif/v2/sdk"
	"github.com/ontavu/onvif/v2/xsd/onvif"
)

// inUse is the memory of the heap and of the stacks, in bytes, after two collections: the
// second one frees what was in a sync.Pool.
func inUse() int64 {
	runtime.GC()
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return int64(m.HeapInuse + m.StackInuse)
}

// alive is the memory of what is still used in the heap, in bytes.
func alive() int64 {
	runtime.GC()
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return int64(m.HeapAlloc)
}

// memory plays cameras that have everything but a login, with an event policy, and gives
// what is in use once they are used.
func memory(t *testing.T, cameras int, policy string, use func(*testing.T, *config.Config)) (bytes int64) {
	t.Helper()
	t.Run(fmt.Sprintf("%d cameras on %s", cameras, policy), func(t *testing.T) {
		cfg := withoutLogin(t, "", fmt.Sprintf("lab,count=%d,audio=aac,events=%s", cameras, policy))
		start(t, cfg)
		use(t, cfg)
		bytes = inUse()
	})
	return bytes
}

func skipUnderRace(t *testing.T) {
	t.Helper()
	if raceDetector {
		t.Skip("the race detector has memory of its own")
	}
}

func idle(*testing.T, *config.Config) {}

func TestMemoryIdle(t *testing.T) {
	skipUnderRace(t)
	const most = 512 << 10 // for each camera
	for _, policy := range scene.Builtins() {
		one, all := memory(t, 1, policy, idle), memory(t, config.MaxCameras, policy, idle)
		each := (all - one) / (config.MaxCameras - 1)
		t.Logf("%d KB with one camera on %s, and %d KB for each one more", one>>10, policy, each>>10)
		if each >= most {
			t.Errorf("an idle camera on %s takes %d KB, want under %d", policy, each>>10, most>>10)
		}
	}
}

// All the subscriptions that there may be, whose clients take nothing: each has as many
// events as it keeps, that no other has. What they hold is all in the heap, and only what is
// alive there is counted: the rest depends on how busy the machine is.
func TestMemorySubscriptions(t *testing.T) {
	skipUnderRace(t)
	const (
		subscriptions = config.MaxCameras * events.MaxSubscriptions
		most          = 8 << 20
	)
	cfg := withoutLogin(t, "", fmt.Sprintf("lab,count=%d,events=quiet", config.MaxCameras))
	start(t, cfg)
	none := alive()
	ask := newCaller(t)
	var clients sync.WaitGroup
	var last string // of the subscriptions
	for _, c := range cfg.Cameras {
		at := fmt.Sprintf("http://127.0.0.1:%d/onvif/event_service", c.HTTPPort)
		for range events.MaxSubscriptions {
			manager := ask.subscribe(t, at, createPullPoint) // with an event
			last = manager
			clients.Go(func() {
				for range events.MaxQueued - 1 {
					reply, err := ask.call(t.Context(), manager, "<tev:SetSynchronizationPoint/>")
					if err != nil || len(subcodes(reply)) > 0 {
						t.Errorf("SetSynchronizationPoint is answered %v, %v", reply, err)
					}
				}
			})
		}
		clients.Wait()
	}
	ask.CloseIdleConnections()
	var taken int64
	defer func() {
		t.Logf("%d KB for %d subscriptions, of %d events each, want under %d", taken>>10, subscriptions, events.MaxQueued, most>>10)
	}()
	eventually(t, "the connections closed, and little memory for what is left", func() bool {
		taken = alive() - none
		return taken < most
	})
	if n := len(happenings(t, ask.ask(t, last, pull("PT0S")))); n != events.MaxQueued {
		t.Errorf("a subscription has kept %d events, want %d", n, events.MaxQueued)
	}
}

// The viewers are in this process too, and their part is counted.
func TestMemoryStreaming(t *testing.T) {
	skipUnderRace(t)
	const (
		most  = 40 << 20
		plays = 2 * time.Second
	)
	all := memory(t, config.MaxCameras, "steady", func(t *testing.T, cfg *config.Config) {
		ask := newCaller(t)
		var viewers []*viewer
		for _, c := range cfg.Cameras {
			ask.ask(t, fmt.Sprintf("http://127.0.0.1:%d/onvif/media_service", c.HTTPPort), tellEvents(""))
			viewers = append(viewers, view(t, streamURL(cfg, c.Name, "main")))
		}
		ask.CloseIdleConnections()
		// They keep nothing of what they are sent.
		packets, documents := make([]int, len(viewers)), make([]int, len(viewers))
		for end := time.Now().Add(plays); time.Now().Before(end); time.Sleep(time.Millisecond) {
			for i, v := range viewers {
				for len(v.packets) > 0 {
					<-v.packets
					packets[i]++
				}
				for len(v.documents) > 0 {
					<-v.documents
					documents[i]++
				}
			}
		}
		for i, n := range packets {
			if n < 25 { // pictures a second, and each is a packet at least
				t.Errorf("viewer %d has %d packets in %v", i, n, plays)
			}
			if documents[i] == 0 { // one a second at least
				t.Errorf("viewer %d has no metadata in %v", i, plays)
			}
		}
	})
	t.Logf("%d KB with %d cameras and a viewer each", all>>10, config.MaxCameras)
	if all >= most {
		t.Errorf("they take %d KB, want under %d", all>>10, most>>10)
	}
}

// peak is the most memory that a process has had at once, by what Linux tells of it, in KB.
func peak(t testing.TB, p *process) int {
	t.Helper()
	status, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", p.Process.Pid))
	if err != nil {
		t.Fatal(err)
	}
	found := regexp.MustCompile(`(?m)^VmHWM:\s*(\d+) kB$`).FindSubmatch(status)
	if found == nil {
		t.Fatalf("there is no VmHWM in %s", status)
	}
	kb, err := strconv.Atoi(string(found[1]))
	if err != nil {
		t.Fatal(err)
	}
	return kb
}

// The program as a user has it, with all its cameras and a viewer on each, holds in 64 MB; then
// too when an agent that has just started asks for all that they have, of all at once.
func TestMemoryViewers(t *testing.T) {
	skipUnderRace(t)
	needsLinux(t, "it tells the most memory that a process has had")
	const (
		most  = 64 << 10 // KB
		plays = 5 * time.Second
		asks  = 1100 // requests of an agent, at least
	)
	p := launchSelf(t, fmt.Sprintf("lab,count=%d,events=steady", config.MaxCameras))
	rest := peak(t, p)
	var viewers []*viewer
	for _, c := range p.cfg.Cameras {
		viewers = append(viewers, view(t, streamURL(p.cfg, c.Name, "main")))
	}
	time.Sleep(plays)
	watched := peak(t, p)

	// The client of each camera is told nothing, as that of an agent: it has as many
	// connections as requests.
	var agents sync.WaitGroup
	var requests [config.MaxCameras]counted
	for i, line := range p.lines {
		agents.Go(func() { requests[i].fetches(t, strings.Fields(line)[2]) })
	}
	agents.Wait()
	asked := 0
	for i := range requests {
		asked += requests[i].asked
		if n := len(requests[i].failed); n > 0 {
			t.Errorf("%d requests to camera %d fail, as by: %v", n, i+1, requests[i].failed[0])
		}
	}
	if asked < asks {
		t.Errorf("the agent has sent %d requests, want %d at least", asked, asks)
	}
	for i, v := range viewers {
		// What came before says nothing of whether the viewer still plays.
		empty(v.packets)
		empty(v.documents)
		v.next(t)
		next(t, v.documents, "metadata")
		if n := v.lost.Load(); n > 0 {
			t.Errorf("viewer %d has lost %d packets", i+1, n)
		}
	}
	all := peak(t, p)
	t.Logf("at most %d KB with %d cameras, %d with a viewer each, and %d once an agent has sent %d requests, want under %d",
		rest, config.MaxCameras, watched, all, asked, most)
	if all >= most {
		t.Errorf("the program takes %d KB, want under %d", all, most)
	}
	p.stop(t)
}

// empty takes all that waits on a channel.
func empty[T any](from <-chan T) {
	for len(from) > 0 {
		<-from
	}
}

// fetches asks a camera for all of its profiles, at the same time.
func (c *counted) fetches(t *testing.T, address string) {
	at, err := url.Parse(address)
	if err != nil {
		t.Error(err)
		return
	}
	c.Transport = http.DefaultTransport.(*http.Transport).Clone()
	defer c.CloseIdleConnections()
	appliance, err := sdk.NewDevice(t.Context(), networking.ClientInfo{Xaddr: at.Host},
		networking.ClientAuth{Username: user, Password: password}, &http.Client{Transport: c})
	if err != nil {
		t.Error(err)
		return
	}
	camera, _ := appliance.ProfileS()
	profiles := camera.FetchMediaProfiles(t.Context()).Profiles
	for _, token := range []onvif.ReferenceToken{"main", "sub", "mjpeg"} {
		if uri := profiles[token].Uris.Stream.Uri; !strings.HasSuffix(string(uri), "/"+string(token)) {
			t.Errorf("%s: the address of %s is %q", address, token, uri)
		}
	}
}
