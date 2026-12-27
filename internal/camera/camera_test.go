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

package camera_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ontavu/cams-mock/internal/camera"
	"github.com/ontavu/cams-mock/internal/uuid"
)

const (
	password = "s3cr3t-pa55word"
	id       = uuid.UUID("0f0e0d0c-0b0a-4908-8706-3f12abcdef01")
)

var (
	large = camera.VideoMode{Codec: camera.H264, Profile: "Main", Width: 1280, Height: 720, FPS: 25, GOP: 25}
	small = camera.VideoMode{Codec: camera.H264, Profile: "Main", Width: 640, Height: 360, FPS: 25, GOP: 25}
	hevc  = camera.VideoMode{Codec: camera.H265, Width: 640, Height: 360, FPS: 25, GOP: 25}
	jpeg  = camera.VideoMode{Codec: camera.JPEG, Width: 640, Height: 360, FPS: 12.5, GOP: 1}

	tone  = camera.AudioMode{Codec: camera.AAC, SampleRate: 16000, Channels: 1, Bitrate: 64}
	admin = camera.User{Name: "admin", Password: password, Level: camera.LevelAdministrator}
)

// spec is that of a camera with a built-in clip, with the changes given.
func spec(change ...func(*camera.Spec)) camera.Spec {
	s := camera.Spec{
		Name:     "lab-1",
		Host:     "192.0.2.7",
		UUID:     id,
		HTTPPort: 8081,
		RTSPPort: 8554,
		Modes:    []camera.VideoMode{large, small, jpeg},
		Users:    []camera.User{admin},
		Version:  "v1.2.3",
	}
	for _, f := range change {
		f(&s)
	}
	return s
}

func withAudio(s *camera.Spec) { s.Audio = tone }

func newCamera(t testing.TB, change ...func(*camera.Spec)) *camera.Camera {
	t.Helper()
	c, err := camera.New(spec(change...))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// must fails the test on the error of a setting that has to be accepted.
func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// refused fails the test unless err wraps want and says each of the words, and
// unless the camera is as it was before.
func refused(t testing.TB, c *camera.Camera, before string, err, want error, says ...string) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("error %v, want %v", err, want)
	}
	for _, word := range says {
		if !strings.Contains(err.Error(), word) {
			t.Errorf("error %q does not say %q", err, word)
		}
	}
	if after := snapshot(t, c); after != before {
		t.Errorf("a refused setting changed the camera\nfrom %s\nto   %s", before, after)
	}
}

// changes collects what a camera emits.
type changes struct {
	mu  sync.Mutex
	all []camera.Change
}

func watch(c *camera.Camera) *changes {
	r := &changes{}
	c.OnChange(func(change camera.Change) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.all = append(r.all, change)
	})
	return r
}

// take gives what was emitted since the last call.
func (r *changes) take() []camera.Change {
	r.mu.Lock()
	defer r.mu.Unlock()
	all := r.all
	r.all = nil
	return all
}

func (r *changes) want(t testing.TB, want ...camera.Change) {
	t.Helper()
	if got := r.take(); !slices.Equal(got, want) {
		t.Errorf("changes emitted: %v, want %v", got, want)
	}
}

func profileChanged(token string) camera.Change {
	return camera.Change{Kind: camera.ProfileChanged, Profile: token}
}

var (
	scopesChanged    = camera.Change{Kind: camera.ScopesChanged}
	discoveryChanged = camera.Change{Kind: camera.DiscoveryChanged}
	wentDown         = camera.Change{Kind: camera.WentDown}
	cameUp           = camera.Change{Kind: camera.CameUp}
)

// getters is all that a camera gives and that FactoryDefault restores.
type getters struct {
	Scopes         []camera.Scope
	Discoverable   bool
	Users          []camera.User
	Network        camera.Network
	Clock          camera.Clock
	Winter, Summer string // two instants, by the camera's clock
	Profiles       []camera.Profile
	Modes          []camera.VideoMode
	VideoSources   []camera.SourceConfig
	AudioSources   []camera.SourceConfig
	VideoEncoders  []camera.VideoEncoder
	AudioEncoders  []camera.AudioEncoder
	Metadata       []camera.Metadata
}

func read(c *camera.Camera) *getters {
	at := func(month time.Month) string {
		return c.At(time.Date(2026, month, 1, 12, 0, 0, 0, time.UTC)).Format(time.RFC3339)
	}
	return &getters{
		Scopes:        c.Scopes(),
		Discoverable:  c.Discoverable(),
		Users:         c.Users(),
		Network:       c.Network(),
		Clock:         c.Clock(),
		Winter:        at(time.January),
		Summer:        at(time.July),
		Profiles:      c.Profiles(),
		Modes:         c.VideoModes(),
		VideoSources:  c.SourceConfigs(camera.SlotVideoSource),
		AudioSources:  c.SourceConfigs(camera.SlotAudioSource),
		VideoEncoders: c.VideoEncoders(),
		AudioEncoders: c.AudioEncoders(),
		Metadata:      c.MetadataConfigs(),
	}
}

// snapshot is a camera as text, which shares nothing with it.
func snapshot(t testing.TB, c *camera.Camera) string {
	t.Helper()
	return read(c).text(t)
}

func (g *getters) text(t testing.TB) string {
	t.Helper()
	text, err := json.Marshal(g)
	if err != nil {
		t.Fatal(err)
	}
	return string(text)
}

// scramble writes over every element of the slices and the maps that v holds, at
// any depth.
func scramble(v reflect.Value) {
	switch v.Kind() {
	case reflect.Pointer:
		scramble(v.Elem())
	case reflect.Struct:
		for i := range v.NumField() {
			if v.Type().Field(i).IsExported() {
				scramble(v.Field(i))
			}
		}
	case reflect.Slice:
		for i := range v.Len() {
			scramble(v.Index(i))
			v.Index(i).SetZero()
		}
	case reflect.Map:
		for _, key := range v.MapKeys() {
			v.SetMapIndex(key, reflect.Zero(v.Type().Elem()))
		}
	}
}

// metadata has each kind of slice and of map that a filter may have.
func metadata() camera.Metadata {
	return camera.Metadata{
		Token: "metadata", Name: "events too", Analytics: true, Events: true,
		SessionTimeout: 30 * time.Second,
		Filter: camera.FilterSpec{
			Topics: []camera.Expression{{
				Dialect: "http://www.onvif.org/ver10/tev/topicExpression/ConcreteSet", Text: "tns1:VideoSource//.",
				Prefixes: map[string]string{"tns1": "http://www.onvif.org/ver10/topics"},
			}},
			Contents: []camera.Expression{{
				Dialect: "http://www.onvif.org/ver10/tev/messageContentFilter/ItemFilter", Text: "boolean(//tt:SimpleItem)",
				Prefixes: map[string]string{"tt": "http://www.onvif.org/ver10/schema"},
			}},
		},
	}
}

// fillNetwork gives n something in each of its lists.
func fillNetwork(n *camera.Network) error {
	n.Hostname = "porch"
	n.DNS = camera.DNS{Search: []string{"cams.lan"}, Servers: []netip.Addr{netip.MustParseAddr("192.0.2.53")}}
	n.NTP = camera.NTP{Servers: []string{"ntp.cams.lan"}}
	n.Gateways = []netip.Addr{netip.MustParseAddr("192.0.2.1")}
	n.Interfaces[0].IPv4.Addresses = []netip.Prefix{netip.MustParsePrefix("192.0.2.9/25")}
	n.Interfaces[0].IPv6 = camera.IPv6{Enabled: true, RouterAdvert: true, DHCP: "Auto",
		Addresses: []netip.Prefix{netip.MustParsePrefix("fd00::9/64")}}
	n.Protocols[0].Ports = []int{80, 8080}
	return nil
}

// changeAll changes every setting of a camera made with audio.
func changeAll(t testing.TB, c *camera.Camera) {
	t.Helper()
	must(t, c.AddScopes([]string{"onvif://www.onvif.org/location/city/lyon"}))
	c.SetDiscoverable(false)
	must(t, c.CreateUsers([]camera.User{{Name: "guest", Password: "guest", Level: camera.LevelUser}}))
	must(t, c.UpdateNetwork(fillNetwork))
	must(t, c.SetClock(time.Now().Add(time.Hour), camera.Clock{Zone: "EST5EDT,M3.2.0,M11.1.0", DaylightSavings: true}))
	if _, err := c.CreateProfile("mine", "mine"); err != nil {
		t.Fatal(err)
	}
	must(t, c.Attach("mine", camera.SlotVideoEncoder, "video-encoder-1"))
	must(t, c.Detach("main", camera.SlotMetadata))
	for _, slot := range []camera.Slot{camera.SlotVideoSource, camera.SlotAudioSource} {
		source := c.SourceConfigs(slot)[0]
		source.Name = "renamed"
		must(t, c.SetSourceConfig(slot, source))
	}
	video := c.VideoEncoders()[0]
	video.Mode, video.Quality = small, 5
	must(t, c.SetVideoEncoder(video))
	audio := c.AudioEncoders()[0]
	audio.Name = "renamed"
	must(t, c.SetAudioEncoder(audio))
	must(t, c.SetMetadata(metadata()))
}

func TestIdentity(t *testing.T) {
	c := newCamera(t, func(s *camera.Spec) { s.UUID = "URN:UUID:" + uuid.UUID(strings.ToUpper(string(id))) })
	if c.Name() != "lab-1" || c.UUID() != id || c.Version() != "v1.2.3" {
		t.Errorf("Name() = %q, UUID() = %q, Version() = %q", c.Name(), c.UUID(), c.Version())
	}
	if got := newCamera(t, func(s *camera.Spec) { s.Version = "v2" }).Version(); got != "v2" {
		t.Errorf("Version() = %q, want that of the Spec, v2", got)
	}
	if c.Down() || !c.Discoverable() {
		t.Errorf("at the start, Down() = %v, Discoverable() = %v", c.Down(), c.Discoverable())
	}
}

func TestURLs(t *testing.T) {
	for _, tc := range []struct{ host, service, stream, tunnel string }{
		{"cams.lan", "http://cams.lan:8081/onvif/device_service",
			"rtsp://cams.lan:8554/lab-1/main", "http://cams.lan:8081/lab-1/main"},
		{"192.0.2.7", "http://192.0.2.7:8081/onvif/device_service",
			"rtsp://192.0.2.7:8554/lab-1/main", "http://192.0.2.7:8081/lab-1/main"},
		{"fd00::1", "http://[fd00::1]:8081/onvif/device_service",
			"rtsp://[fd00::1]:8554/lab-1/main", "http://[fd00::1]:8081/lab-1/main"},
		// RFC 6874 section 2: the percent sign before a zone is escaped.
		{"fe80::1%eth0", "http://[fe80::1%25eth0]:8081/onvif/device_service",
			"rtsp://[fe80::1%25eth0]:8554/lab-1/main", "http://[fe80::1%25eth0]:8081/lab-1/main"},
	} {
		t.Run(tc.host, func(t *testing.T) {
			c := newCamera(t, func(s *camera.Spec) { s.Host = tc.host })
			if got := c.ServiceURL("device_service"); got != tc.service {
				t.Errorf("ServiceURL() = %q, want %q", got, tc.service)
			}
			if got := c.StreamURL("main", false); got != tc.stream {
				t.Errorf("StreamURL() = %q, want %q", got, tc.stream)
			}
			if got := c.StreamURL("main", true); got != tc.tunnel {
				t.Errorf("StreamURL() through a tunnel = %q, want %q", got, tc.tunnel)
			}
		})
	}
}

func TestNew_Refused(t *testing.T) {
	type row struct {
		name   string
		change func(*camera.Spec)
		want   error
		says   []string
	}
	bad := func(name string, change func(*camera.Spec), says ...string) row {
		return row{name, change, camera.ErrBadSetting, says}
	}
	mode := func(name string, change func(*camera.VideoMode), says ...string) row {
		return bad("a mode with "+name, func(s *camera.Spec) { change(&s.Modes[1]) }, says...)
	}
	audio := func(name string, change func(*camera.AudioMode), says ...string) row {
		return bad("audio with "+name, func(s *camera.Spec) { withAudio(s); change(&s.Audio) }, says...)
	}
	users := func(name string, want error, all ...camera.User) row {
		return row{name, func(s *camera.Spec) { s.Users = all }, want, nil}
	}
	profiles := func(name string, want error, all []camera.ProfileSpec, says ...string) row {
		return row{name, func(s *camera.Spec) { s.Profiles = all }, want, says}
	}
	for _, tc := range []row{
		bad("no name", func(s *camera.Spec) { s.Name = "" }, "letters"),
		bad("a space in the name", func(s *camera.Spec) { s.Name = "a b" }, "letters"),
		bad("an accent in the name", func(s *camera.Spec) { s.Name = "entrée" }, "letters"),
		bad("a slash in the name", func(s *camera.Spec) { s.Name = "a/b" }, "letters"),
		bad("a name that starts with a dot", func(s *camera.Spec) { s.Name = ".a" }, "letters"),
		bad("a name of two lines", func(s *camera.Spec) { s.Name = "a\n" }, "letters"),
		bad("a name of 64 letters", func(s *camera.Spec) { s.Name = strings.Repeat("a", 64) }, "63"),
		bad("no host", func(s *camera.Spec) { s.Host = "" }, "host"),
		bad("no UUID", func(s *camera.Spec) { s.UUID = "" }, "UUID"),
		{"a bad UUID", func(s *camera.Spec) { s.UUID = "x" }, uuid.ErrInvalid, nil},
		bad("no ONVIF port", func(s *camera.Spec) { s.HTTPPort = 0 }, "HTTP"),
		bad("an ONVIF port too large", func(s *camera.Spec) { s.HTTPPort = 65536 }, "HTTP", "65536"),
		bad("no RTSP port", func(s *camera.Spec) { s.RTSPPort = -1 }, "RTSP"),
		bad("an RTSP port too large", func(s *camera.Spec) { s.RTSPPort = 65536 }, "RTSP", "65536"),

		bad("no mode", func(s *camera.Spec) { s.Modes = nil }, "mode"),
		mode("no codec", func(m *camera.VideoMode) { m.Codec = "" }, "codec"),
		mode("a codec of sound", func(m *camera.VideoMode) { m.Codec = camera.PCMU }, "codec", "PCMU"),
		mode("no profile of H.264", func(m *camera.VideoMode) { m.Profile = "" }, "profile", "Baseline, Main, Extended or High"),
		mode("a profile in other letters", func(m *camera.VideoMode) { m.Profile = "main" }, "profile", `"main"`),
		mode("a profile that ONVIF has not", func(m *camera.VideoMode) { m.Profile = "High 10" }, "profile", `"High 10"`),
		mode("a profile of H.264 for H.265", func(m *camera.VideoMode) { m.Codec = camera.H265 }, "profile", "H265"),
		bad("a mode with a profile of H.264 for JPEG", func(s *camera.Spec) { s.Modes[2].Profile = "Main" }, "profile", "JPEG"),
		mode("no width", func(m *camera.VideoMode) { m.Width = 0 }, "size"),
		mode("a negative height", func(m *camera.VideoMode) { m.Height = -1 }, "size"),
		mode("no rate", func(m *camera.VideoMode) { m.FPS = 0 }, "rate"),
		mode("a rate that is no number", func(m *camera.VideoMode) { m.FPS = math.NaN() }, "rate"),
		mode("an infinite rate", func(m *camera.VideoMode) { m.FPS = math.Inf(1) }, "rate"),
		mode("no GOP", func(m *camera.VideoMode) { m.GOP = 0 }, "GOP"),

		audio("a codec of pictures", func(a *camera.AudioMode) { a.Codec = camera.H264 }, "codec", "H264"),
		audio("no sample rate", func(a *camera.AudioMode) { a.SampleRate = 0 }, "rate"),
		audio("no channel", func(a *camera.AudioMode) { a.Channels = 0 }, "channel"),
		audio("no bitrate", func(a *camera.AudioMode) { a.Bitrate = 0 }, "bitrate"),

		profiles("a profile without a name", camera.ErrBadSetting, []camera.ProfileSpec{{Mode: large}}),
		profiles("a profile's name with a slash", camera.ErrBadSetting, []camera.ProfileSpec{{"a/b", large}}, "a/b"),
		profiles("a mode the clip does not have", camera.ErrBadSetting,
			[]camera.ProfileSpec{{"main", hevc}}, "main", "H265 640x360"),
		profiles("a mode at another rate", camera.ErrBadSetting, []camera.ProfileSpec{{"main",
			camera.VideoMode{Codec: camera.H264, Profile: "Main", Width: 1280, Height: 720, FPS: 30, GOP: 25}}}, "main"),
		profiles("a mode of another profile of H.264", camera.ErrBadSetting, []camera.ProfileSpec{{"main",
			camera.VideoMode{Codec: camera.H264, Profile: "High", Width: 1280, Height: 720, FPS: 25, GOP: 25}}}, "main", "High"),
		profiles("a profile given twice", camera.ErrProfileExists,
			[]camera.ProfileSpec{{"main", large}, {"main", small}}, "main"),
		profiles("the name of the JPEG profile taken", camera.ErrProfileExists,
			[]camera.ProfileSpec{{"mjpeg", large}}, "mjpeg", "JPEG"),
		profiles("17 profiles", camera.ErrTooManyProfiles, manyProfiles(17, jpeg)),
		profiles("16 profiles, and the JPEG one", camera.ErrTooManyProfiles, manyProfiles(16, large)),

		users("a user without a name", camera.ErrShortName, camera.User{Password: password, Level: camera.LevelUser}),
		users("a user without a password", camera.ErrWeakPassword, camera.User{Name: "a", Level: camera.LevelUser}),
		users("a user without a level", camera.ErrBadSetting, camera.User{Name: "a", Password: password}),
		users("an anonymous user", camera.ErrAnonymous,
			camera.User{Name: "a", Password: password, Level: camera.LevelAnonymous}),
		users("a user given twice", camera.ErrUserExists, admin, admin),
		users("33 users", camera.ErrTooManyUsers, manyUsers(33)...),

		{"a zone without a name", func(s *camera.Spec) { s.Zone = time.FixedZone("", 3600) }, camera.ErrBadTimeZone, nil},
		{"a zone beyond a day", func(s *camera.Spec) { s.Zone = time.FixedZone("ABC", 25*3600) }, camera.ErrBadTimeZone, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := camera.New(spec(tc.change))
			if c != nil || !errors.Is(err, tc.want) {
				t.Fatalf("New() = %v, %v, want %v", c, err, tc.want)
			}
			// Past the name of the camera, which the message starts with.
			_, message, found := strings.Cut(err.Error(), ": ")
			if !found {
				t.Fatalf("New() = %q, which does not start with the camera", err)
			}
			for _, word := range tc.says {
				if !strings.Contains(message, word) {
					t.Errorf("New() = %q, which does not say %q", message, word)
				}
			}
			if strings.Contains(err.Error(), password) {
				t.Errorf("New() = %q, which holds a password", err)
			}
		})
	}
}

// What is at a limit is accepted.
func TestNew_Limits(t *testing.T) {
	c := newCamera(t, func(s *camera.Spec) {
		s.Name = strings.Repeat("a", 63)
		s.HTTPPort, s.RTSPPort = 1, 65535
		s.Profiles = manyProfiles(16, jpeg)
		s.Users = manyUsers(32)
	})
	if got := len(c.Profiles()); got != 16 {
		t.Errorf("%d profiles, want 16", got)
	}
	if got := len(c.Users()); got != 32 {
		t.Errorf("%d users, want 32", got)
	}
}

// run starts Run, and gives what ends it and waits for it.
func run(c *camera.Camera) (stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.Run(ctx)
	}()
	return func() {
		cancel()
		<-done
	}
}

func TestReboot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newCamera(t, withAudio)
		changeAll(t, c)
		before, version := snapshot(t, c), c.MetadataVersion()
		seen := watch(c)
		c.OnChange(func(change camera.Change) {
			if want := change == wentDown; c.Down() != want {
				t.Errorf("Down() = %v when %v is emitted", c.Down(), change)
			}
		})
		defer run(c)()
		synctest.Wait()
		seen.want(t)

		c.Reboot()
		if !c.Down() {
			t.Error("Down() = false just after Reboot")
		}
		time.Sleep(5*time.Second - time.Nanosecond)
		synctest.Wait()
		if !c.Down() {
			t.Error("Down() = false before five seconds")
		}
		seen.want(t, wentDown)
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		if c.Down() {
			t.Error("Down() = true after five seconds")
		}
		seen.want(t, cameUp)
		if after := snapshot(t, c); after != before || c.MetadataVersion() != version {
			t.Errorf("the reboot changed the settings\nfrom %s\nto   %s", before, after)
		}

		c.Reboot()
		time.Sleep(time.Minute)
		synctest.Wait()
		seen.want(t, wentDown, cameUp)
	})
}

func TestReboot_WhileDown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newCamera(t)
		seen := watch(c)
		defer run(c)()
		c.Reboot()
		time.Sleep(3 * time.Second)
		c.Reboot()
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if c.Down() {
			t.Error("the second Reboot put the return off")
		}
		seen.want(t, wentDown, cameUp)
		time.Sleep(time.Minute)
		synctest.Wait()
		seen.want(t)
	})
}

func TestReboot_BeforeRun(t *testing.T) {
	for _, tc := range []struct {
		name string
		wait time.Duration // before Run
	}{
		{"during it", 2 * time.Second},
		{"long after it", time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := newCamera(t)
				seen := watch(c)
				c.Reboot()
				time.Sleep(tc.wait)
				synctest.Wait()
				if !c.Down() {
					t.Error("the camera came back without Run")
				}
				seen.want(t)

				defer run(c)()
				synctest.Wait()
				if left := camera.RebootTime - tc.wait; left > 0 {
					seen.want(t, wentDown)
					time.Sleep(left)
					synctest.Wait()
					seen.want(t, cameUp)
				} else {
					seen.want(t, wentDown, cameUp)
				}
				if c.Down() {
					t.Error("Down() = true once CameUp is emitted")
				}
			})
		})
	}
}

// However long a callback takes, a camera comes up after it went down, and goes
// down again after it came up.
func TestReboot_SlowCallback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newCamera(t)
		again := true
		c.OnChange(func(change camera.Change) {
			time.Sleep(8 * time.Second)
			if change == cameUp && again {
				again = false
				c.Reboot()
			}
		})
		seen := watch(c) // called after the slow one
		defer run(c)()
		c.Reboot()
		time.Sleep(time.Minute)
		synctest.Wait()
		seen.want(t, wentDown, cameUp, wentDown, cameUp)
	})
}

func TestRun_Ends(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newCamera(t)
		seen := watch(c)
		stop := run(c)
		synctest.Wait()
		stop() // it waits for nothing
		seen.want(t)

		stop = run(c)
		c.Reboot()
		time.Sleep(time.Second)
		start := time.Now()
		stop()
		if waited := time.Since(start); waited != 0 {
			t.Errorf("Run returned %v after its context", waited)
		}
		seen.want(t, wentDown)
		time.Sleep(time.Minute)
		synctest.Wait()
		seen.want(t)
		if !c.Down() {
			t.Error("the camera came back without Run")
		}
	})
}

// A context that has ended wins over what is ready at the same instant. The
// repetition is for select, which draws among the ready.
func TestRun_EndedContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for range 50 {
			c := newCamera(t)
			seen := watch(c)
			ctx, cancel := context.WithCancel(context.Background())
			c.OnChange(func(camera.Change) {
				time.Sleep(time.Minute) // the return is due when it ends
				cancel()
			})
			c.Reboot()
			c.Run(ctx)
			seen.want(t, wentDown)
			if !c.Down() {
				t.Fatal("the camera came back after the end of the context")
			}

			c = newCamera(t)
			seen = watch(c)
			c.Reboot()
			c.Run(ctx) // which has ended
			seen.want(t)
		}
	})
}

// bothDefaults runs f on a new camera, for a hard factory default and for a soft
// one. Called before that, wanted gives the camera as it has to be after: as it was
// made, but with the network of now when the factory default is soft.
func bothDefaults(t *testing.T, f func(t *testing.T, c *camera.Camera, hard bool, wanted func() string)) {
	for name, hard := range map[string]bool{"hard": true, "soft": false} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := newCamera(t, withAudio)
				made := read(c)
				f(t, c, hard, func() string {
					want := *made
					if !hard {
						want.Network = c.Network()
					}
					return want.text(t)
				})
			})
		})
	}
}

func TestFactoryDefault(t *testing.T) {
	bothDefaults(t, func(t *testing.T, c *camera.Camera, hard bool, wanted func() string) {
		initial := snapshot(t, c)
		defer run(c)()
		// Twice, for the state restored to be another than the one just changed.
		for range 2 {
			changeAll(t, c)
			want, version := wanted(), c.MetadataVersion()
			if snapshot(t, c) == want || (want == initial) != hard {
				t.Fatal("the test did not change all that it has to")
			}
			seen := watch(c)

			c.FactoryDefault(hard)
			if !c.Down() {
				t.Error("Down() = false just after FactoryDefault")
			}
			if got := snapshot(t, c); got != want {
				t.Errorf("after FactoryDefault\n     %s\nwant %s", got, want)
			}
			if got := c.MetadataVersion(); got != version+1 {
				t.Errorf("MetadataVersion() = %d, want %d", got, version+1)
			}
			time.Sleep(5 * time.Second)
			synctest.Wait()
			if c.Down() {
				t.Error("Down() = true after five seconds")
			}
			seen.want(t, wentDown, cameUp)
		}

		// The scopes are those of the start: the version stays.
		version := c.MetadataVersion()
		c.FactoryDefault(hard)
		if got := c.MetadataVersion(); got != version {
			t.Errorf("MetadataVersion() = %d without a change of scopes, want %d", got, version)
		}
	})
}

func TestFactoryDefault_WhileDown(t *testing.T) {
	bothDefaults(t, func(t *testing.T, c *camera.Camera, hard bool, wanted func() string) {
		changeAll(t, c)
		want, seen := wanted(), watch(c)
		defer run(c)()
		c.Reboot()
		time.Sleep(3 * time.Second)
		c.FactoryDefault(hard)
		if got := snapshot(t, c); got != want {
			t.Errorf("after FactoryDefault\n     %s\nwant %s", got, want)
		}
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if c.Down() {
			t.Error("FactoryDefault put the return off")
		}
		time.Sleep(time.Minute)
		synctest.Wait()
		seen.want(t, wentDown, cameUp)
	})
}

// Whatever a client sends, it makes no error long, nor puts a line of its own in
// a log.
func TestErrors_QuoteTheClient(t *testing.T) {
	hostile := "a\nb " + strings.Repeat("c", 1<<16)
	addr := netip.MustParseAddr("fe80::1").WithZone(hostile)
	c := newCamera(t, withAudio)
	network := func(change func(*camera.Network)) error {
		return c.UpdateNetwork(func(n *camera.Network) error { change(n); return nil })
	}
	video, audio, source := c.VideoEncoders()[0], c.AudioEncoders()[0], c.SourceConfigs(camera.SlotVideoSource)[0]
	video.Mode.Codec, audio.Mode.Codec, source.Source = camera.Codec(hostile), camera.Codec(hostile), hostile
	_, profile := c.Profile(hostile)
	_, name := c.CreateProfile(hostile, "")
	_, token := c.CreateProfile("", hostile)
	for what, err := range map[string]error{
		"a profile":                 profile,
		"the name of a profile":     name,
		"the token of a profile":    token,
		"a profile to delete":       c.DeleteProfile(hostile),
		"a profile to change":       c.Detach(hostile, camera.SlotMetadata),
		"a configuration to attach": c.Attach("main", camera.SlotMetadata, hostile),
		"a source configuration":    c.SetSourceConfig(camera.SlotVideoSource, camera.SourceConfig{Token: hostile}),
		"a source":                  c.SetSourceConfig(camera.SlotVideoSource, source),
		"a video encoder":           c.SetVideoEncoder(camera.VideoEncoder{Token: hostile}),
		"a video codec":             c.SetVideoEncoder(video),
		"an audio encoder":          c.SetAudioEncoder(camera.AudioEncoder{Token: hostile}),
		"an audio codec":            c.SetAudioEncoder(audio),
		"metadata":                  c.SetMetadata(camera.Metadata{Token: hostile}),
		"the name of metadata":      c.SetMetadata(camera.Metadata{Token: "metadata", Name: hostile}),
		"a scope":                   c.AddScopes([]string{hostile}),
		"a scope to remove":         c.RemoveScopes([]string{hostile}),
		"a new user":                c.CreateUsers([]camera.User{user(hostile, camera.LevelUser)}),
		"a user on two lines":       c.CreateUsers([]camera.User{user("a\nb", camera.LevelUser)}),
		"a level":                   c.CreateUsers([]camera.User{user("a", camera.Level(hostile))}),
		"a user to delete":          c.DeleteUsers([]string{hostile}),
		"a zone":                    c.SetClock(time.Time{}, camera.Clock{Zone: hostile}),
		"a hostname":                network(func(n *camera.Network) { n.Hostname = hostile }),
		"a search domain":           network(func(n *camera.Network) { n.DNS.Search = []string{hostile} }),
		"an NTP server":             network(func(n *camera.Network) { n.NTP.Servers = []string{hostile} }),
		"a DNS server":              network(func(n *camera.Network) { n.DNS.Servers = []netip.Addr{addr} }),
		"a gateway":                 network(func(n *camera.Network) { n.Gateways = []netip.Addr{addr} }),
		"a MAC":                     network(func(n *camera.Network) { n.Interfaces[0].MAC = hostile }),
		"a word for DHCP":           network(func(n *camera.Network) { n.Interfaces[0].IPv6.DHCP = hostile }),
		"a protocol":                network(func(n *camera.Network) { n.Protocols[0].Name = hostile }),
	} {
		if err == nil {
			t.Errorf("%s: accepted", what)
		} else if text := err.Error(); len(text) > 300 || strings.Contains(text, "\n") {
			t.Errorf("%s: an error of %d bytes: %.100q", what, len(text), text)
		}
	}
}

// Callbacks are called in the order they were registered, by the goroutine that
// made the change, and may call the camera.
func TestOnChange(t *testing.T) {
	c := newCamera(t)
	var calls []string
	c.OnChange(func(change camera.Change) {
		calls = append(calls, "first")
		read(c)
		if change == scopesChanged {
			must(t, c.DeleteProfile("mine"))
		}
	})
	c.OnChange(func(camera.Change) { calls = append(calls, "second") })
	if _, err := c.CreateProfile("", "mine"); err != nil {
		t.Fatal(err)
	}
	must(t, c.AddScopes([]string{"onvif://www.onvif.org/location/city/lyon"}))
	if want := []string{"first", "first", "second", "second"}; !slices.Equal(calls, want) {
		t.Errorf("called %v, want %v", calls, want)
	}
}

// Nothing that a camera gives, or was given, is a way into it.
func TestCopies(t *testing.T) {
	s := spec(withAudio, func(s *camera.Spec) { s.Profiles = []camera.ProfileSpec{{"main", large}} })
	c, err := camera.New(s)
	if err != nil {
		t.Fatal(err)
	}
	initial := snapshot(t, c)
	scramble(reflect.ValueOf(&s))
	if got := snapshot(t, c); got != initial {
		t.Errorf("the Spec leads to the camera\nfrom %s\nto   %s", initial, got)
	}

	given := struct { // what the setters are given
		Scopes   []string
		Users    []camera.User
		Metadata camera.Metadata
		Network  camera.Network
	}{
		Scopes:   []string{"onvif://www.onvif.org/location/city/lyon", "urn:a"},
		Users:    []camera.User{{Name: "guest", Password: "guest", Level: camera.LevelUser}},
		Metadata: metadata(),
		Network:  c.Network(),
	}
	must(t, fillNetwork(&given.Network))
	must(t, c.SetScopes(given.Scopes))
	must(t, c.CreateUsers(given.Users))
	must(t, c.SetUsers(given.Users))
	must(t, c.SetMetadata(given.Metadata))
	var kept *camera.Network
	must(t, c.UpdateNetwork(func(n *camera.Network) error {
		*n, kept = given.Network, n
		return nil
	}))
	before := snapshot(t, c)
	scramble(reflect.ValueOf(&given))
	kept.Hostname = "other"
	if got := snapshot(t, c); got != before {
		t.Errorf("what a setter was given leads to the camera\nfrom %s\nto   %s", before, got)
	}

	scramble(reflect.ValueOf(read(c)))
	if got := snapshot(t, c); got != before {
		t.Errorf("what a getter gave leads to the camera\nfrom %s\nto   %s", before, got)
	}
	failed := errors.New("no")
	err = c.UpdateNetwork(func(n *camera.Network) error {
		scramble(reflect.ValueOf(n))
		return failed
	})
	refused(t, c, before, err, failed)

	// The state at the start, which FactoryDefault restores.
	c.FactoryDefault(true)
	scramble(reflect.ValueOf(read(c)))
	if got := snapshot(t, c); got != initial {
		t.Errorf("after FactoryDefault\n     %s\nwant %s", got, initial)
	}
}

// Under the race detector, everything at once, with a camera that reboots.
func TestConcurrent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newCamera(t, withAudio)
		seen := watch(c)
		stop := run(c)
		var all sync.WaitGroup
		for i := range 8 {
			name := fmt.Sprintf("g%d", i)
			scope := "onvif://www.onvif.org/location/" + name
			loop := func(f func(n int)) {
				all.Go(func() {
					for n := range 50 {
						f(n)
						time.Sleep(time.Duration(i+1) * 10 * time.Millisecond)
					}
				})
			}
			// What a setting is refused with: another goroutine was there before.
			may := func(err error, allowed ...error) {
				if err != nil && !slices.ContainsFunc(allowed, func(e error) bool { return errors.Is(err, e) }) {
					t.Error(err)
				}
			}
			loop(func(int) {
				read(c)
				c.UseCount(camera.SlotVideoEncoder, "video-encoder-1")
				c.User("admin")
				c.VideoSource()
				c.AudioSource()
				c.MetadataVersion()
				c.Down()
			})
			loop(func(n int) {
				may(c.AddScopes([]string{scope}))
				may(c.SetScopes([]string{scope}))
				may(c.RemoveScopes([]string{scope}), camera.ErrNoScope)
				c.SetDiscoverable(n%2 == 0)
				may(c.CreateUsers([]camera.User{{Name: name, Password: password, Level: camera.LevelUser}}),
					camera.ErrUserExists)
				may(c.SetUsers([]camera.User{admin}))
				may(c.DeleteUsers([]string{name}), camera.ErrNoUser)
				may(c.UpdateNetwork(fillNetwork))
				may(c.SetClock(time.Now().Add(time.Duration(n)*time.Second), camera.Clock{Zone: "CET-1CEST", NTP: n%2 == 0}),
					camera.ErrNoNTPServer)
			})
			loop(func(n int) {
				_, err := c.CreateProfile(name, name)
				may(err, camera.ErrProfileExists)
				gone := []error{camera.ErrNoProfile} // FactoryDefault was there
				may(c.Attach(name, camera.SlotVideoEncoder, "video-encoder-1"), gone...)
				may(c.Detach(name, camera.SlotVideoEncoder), gone...)
				_, err = c.Profile(name)
				may(err, gone...)
				may(c.DeleteProfile(name), gone...)
				video := c.VideoEncoders()[0]
				video.Mode = []camera.VideoMode{large, small}[n%2]
				may(c.SetVideoEncoder(video))
				may(c.SetAudioEncoder(c.AudioEncoders()[0]))
				may(c.SetMetadata(metadata()))
				may(c.SetSourceConfig(camera.SlotVideoSource, c.SourceConfigs(camera.SlotVideoSource)[0]))
			})
			if i < 2 {
				loop(func(int) { c.Reboot() })
				loop(func(n int) { c.FactoryDefault(n%2 == 0) })
			}
		}
		all.Wait()
		time.Sleep(time.Minute)
		stop()
		count := map[camera.ChangeKind]int{}
		for _, change := range seen.take() {
			count[change.Kind]++
			if up, down := count[camera.CameUp], count[camera.WentDown]; up > down || down > up+1 {
				t.Fatalf("WentDown %d times and CameUp %d", down, up)
			}
		}
		for _, kind := range []camera.ChangeKind{
			camera.WentDown, camera.CameUp, camera.ScopesChanged, camera.ProfileChanged, camera.DiscoveryChanged,
		} {
			if count[kind] == 0 {
				t.Errorf("no change of kind %v among %v", kind, slices.Collect(maps.Keys(count)))
			}
		}
		if count[camera.WentDown] != count[camera.CameUp] || c.Down() {
			t.Errorf("WentDown %d times, CameUp %d, Down() = %v", count[camera.WentDown], count[camera.CameUp], c.Down())
		}
	})
}
