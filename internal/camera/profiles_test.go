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
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/ontavu/cams-mock/internal/camera"
)

// manyProfiles are n profiles in one mode.
func manyProfiles(n int, mode camera.VideoMode) []camera.ProfileSpec {
	all := make([]camera.ProfileSpec, n)
	for i := range all {
		all[i] = camera.ProfileSpec{Name: fmt.Sprintf("p%d", i), Mode: mode}
	}
	return all
}

// played are the profiles of c with the mode of each, as "main H264 1280x720".
func played(t testing.TB, c *camera.Camera) []string {
	t.Helper()
	encoders := c.VideoEncoders()
	var all []string
	for _, p := range c.Profiles() {
		i := slices.IndexFunc(encoders, func(e camera.VideoEncoder) bool { return e.Token == p.VideoEncoder })
		if i < 0 {
			t.Fatalf("the profile %q has the encoder %q, which is none", p.Token, p.VideoEncoder)
		}
		m := encoders[i].Mode
		all = append(all, fmt.Sprintf("%s %s %dx%d", p.Token, m.Codec, m.Width, m.Height))
	}
	return all
}

func TestInitialProfiles(t *testing.T) {
	mode := func(codec camera.Codec, width, height int) camera.VideoMode {
		m := camera.VideoMode{Codec: codec, Width: width, Height: height, FPS: 25, GOP: 25}
		if codec == camera.H264 {
			m.Profile = "Main"
		}
		return m
	}
	modes := func(all ...camera.VideoMode) []camera.VideoMode { return all }
	for _, tc := range []struct {
		name     string
		modes    []camera.VideoMode
		profiles []camera.ProfileSpec
		want     []string
	}{
		{"H.264 twice, and JPEG", modes(large, small, jpeg), nil,
			[]string{"main H264 1280x720", "sub H264 640x360", "mjpeg JPEG 640x360"}},
		{"in another order", modes(jpeg, small, large), nil,
			[]string{"main H264 1280x720", "sub H264 640x360", "mjpeg JPEG 640x360"}},
		{"H.265 and JPEG", modes(hevc, jpeg), nil, []string{"main H265 640x360", "mjpeg JPEG 640x360"}},
		{"H.265 larger", modes(small, mode(camera.H265, 1920, 1080), jpeg), nil,
			[]string{"main H265 1920x1080", "sub H264 640x360", "mjpeg JPEG 640x360"}},
		{"H.265 of the size of H.264", modes(hevc, small, jpeg), nil,
			[]string{"main H264 640x360", "sub H265 640x360", "mjpeg JPEG 640x360"}},
		{"by pixels, not by width", modes(mode(camera.H264, 1000, 100), mode(camera.H264, 640, 480)), nil,
			[]string{"main H264 640x480", "sub H264 1000x100"}},
		{"equal sizes stay in order", modes(mode(camera.H264, 360, 640), small, mode(camera.H264, 480, 480)), nil,
			[]string{"main H264 360x640", "sub H264 640x360"}},
		{"three sizes", modes(small, large, mode(camera.H264, 1920, 1080), jpeg), nil,
			[]string{"main H264 1920x1080", "sub H264 1280x720", "mjpeg JPEG 640x360"}},
		{"JPEG alone", modes(jpeg), nil, []string{"mjpeg JPEG 640x360"}},
		{"the largest JPEG", modes(jpeg, mode(camera.JPEG, 1280, 720), mode(camera.JPEG, 320, 180)), nil,
			[]string{"mjpeg JPEG 1280x720"}},
		{"no JPEG", modes(large), nil, []string{"main H264 1280x720"}},

		{"given, without JPEG", modes(large, small, hevc, jpeg),
			[]camera.ProfileSpec{{Name: "a", Mode: hevc}, {Name: "b", Mode: small}, {Name: "c", Mode: small}},
			[]string{"a H265 640x360", "b H264 640x360", "c H264 640x360", "mjpeg JPEG 640x360"}},
		{"given, with JPEG", modes(large, small, jpeg),
			[]camera.ProfileSpec{{Name: "a", Mode: jpeg}, {Name: "b", Mode: large}},
			[]string{"a JPEG 640x360", "b H264 1280x720"}},
		{"given, JPEG under its usual name", modes(large, jpeg),
			[]camera.ProfileSpec{{Name: "mjpeg", Mode: jpeg}}, []string{"mjpeg JPEG 640x360"}},
		{"given, of a clip without JPEG", modes(large, small),
			[]camera.ProfileSpec{{Name: "mjpeg", Mode: small}}, []string{"mjpeg H264 640x360"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCamera(t, func(s *camera.Spec) { s.Modes, s.Profiles = tc.modes, tc.profiles })
			if got := played(t, c); !slices.Equal(got, tc.want) {
				t.Errorf("profiles %q, want %q", got, tc.want)
			}
			if got := c.VideoModes(); !slices.Equal(got, tc.modes) {
				t.Errorf("VideoModes() = %v, want %v", got, tc.modes)
			}
		})
	}
}

func TestInitialProfiles_Configurations(t *testing.T) {
	want := func(audioSource, audioEncoder string) []camera.Profile {
		all := []camera.Profile{{Token: "main"}, {Token: "sub"}, {Token: "mjpeg"}}
		for i := range all {
			all[i] = camera.Profile{
				Token: all[i].Token, Name: all[i].Token, Fixed: true,
				VideoSource: "video-source", VideoEncoder: fmt.Sprintf("video-encoder-%d", i+1),
				AudioSource: audioSource, AudioEncoder: audioEncoder, Metadata: "metadata",
			}
		}
		return all
	}
	if got, want := newCamera(t).Profiles(), want("", ""); !slices.Equal(got, want) {
		t.Errorf("without audio, Profiles() = %+v, want %+v", got, want)
	}
	if got, want := newCamera(t, withAudio).Profiles(), want("audio-source", "audio-encoder"); !slices.Equal(got, want) {
		t.Errorf("with audio, Profiles() = %+v, want %+v", got, want)
	}
}

func TestProfile(t *testing.T) {
	c := newCamera(t)
	for _, want := range c.Profiles() {
		if got, err := c.Profile(want.Token); err != nil || got != want {
			t.Errorf("Profile(%q) = %+v, %v, want %+v", want.Token, got, err, want)
		}
	}
	if got, err := c.Profile("other"); !errors.Is(err, camera.ErrNoProfile) || got != (camera.Profile{}) {
		t.Errorf("Profile() of none = %+v, %v", got, err)
	}
}

func TestPlays(t *testing.T) {
	both := camera.Profile{VideoSource: "v", VideoEncoder: "ve", AudioSource: "a", AudioEncoder: "ae", Metadata: "m"}
	for _, tc := range []struct {
		name            string
		lacks           func(*camera.Profile)
		pictures, sound bool
	}{
		{"all", func(*camera.Profile) {}, true, true},
		{"no video source", func(p *camera.Profile) { p.VideoSource = "" }, false, false},
		{"no video encoder", func(p *camera.Profile) { p.VideoEncoder = "" }, false, false},
		{"no audio source", func(p *camera.Profile) { p.AudioSource = "" }, true, false},
		{"no audio encoder", func(p *camera.Profile) { p.AudioEncoder = "" }, true, false},
		{"no metadata", func(p *camera.Profile) { p.Metadata = "" }, true, true},
		{"nothing", func(p *camera.Profile) { *p = camera.Profile{} }, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := both
			tc.lacks(&p)
			if pictures, sound := p.Plays(); pictures != tc.pictures || sound != tc.sound {
				t.Errorf("Plays() = %t, %t, want %t, %t", pictures, sound, tc.pictures, tc.sound)
			}
		})
	}
}

func TestCreateProfile(t *testing.T) {
	c := newCamera(t, withAudio)
	seen := watch(c)
	create := func(name, token, want string) {
		t.Helper()
		got, err := c.CreateProfile(name, token)
		if err != nil {
			t.Fatal(err)
		}
		if made := (camera.Profile{Token: want, Name: name}); got != made {
			t.Errorf("CreateProfile() = %+v, want %+v", got, made)
		}
		if read, err := c.Profile(want); err != nil || read != got {
			t.Errorf("Profile(%q) = %+v, %v, want %+v", want, read, err, got)
		}
	}
	create("Jardin, côté rue", "", "profile-1")
	create("", "profile-3", "profile-3")
	create("again", "", "profile-2")
	create("again", "", "profile-4")
	must(t, c.DeleteProfile("profile-2"))
	seen.want(t, profileChanged("profile-2"))
	create(strings.Repeat("é", 64), "", "profile-2")
	create("", strings.Repeat("a", 64), strings.Repeat("a", 64))
	create("", "A.b_c-9", "A.b_c-9")
	seen.want(t)

	before := snapshot(t, c)
	for _, tc := range []struct {
		about, name, token string
		want               error
	}{
		{"a token taken at the start", "", "main", camera.ErrProfileExists},
		{"a token taken since", "", "profile-3", camera.ErrProfileExists},
		{"a token with a slash", "", "a/b", camera.ErrBadSetting},
		{"a token with a space", "", "a b", camera.ErrBadSetting},
		{"a token that starts with a dot", "", "..", camera.ErrBadSetting},
		{"a token of two lines", "", "a\n", camera.ErrBadSetting},
		{"a token of 65 letters", "", strings.Repeat("a", 65), camera.ErrBadSetting},
		{"a name of 65 letters", strings.Repeat("a", 65), "x", camera.ErrBadSetting},
		{"a name that is no UTF-8", "a\xff", "x", camera.ErrBadSetting},
	} {
		t.Run(tc.about, func(t *testing.T) {
			got, err := c.CreateProfile(tc.name, tc.token)
			refused(t, c, before, err, tc.want)
			if got != (camera.Profile{}) {
				t.Errorf("CreateProfile() = %+v with an error", got)
			}
		})
	}
	seen.want(t)
}

func TestCreateProfile_Limit(t *testing.T) {
	c := newCamera(t)
	for len(c.Profiles()) < 16 {
		if _, err := c.CreateProfile("", ""); err != nil {
			t.Fatalf("with %d profiles: %v", len(c.Profiles()), err)
		}
	}
	before := snapshot(t, c)
	_, err := c.CreateProfile("", "")
	refused(t, c, before, err, camera.ErrTooManyProfiles, "16")
	// A token that is taken is told as such, though no other would do either.
	_, err = c.CreateProfile("", "main")
	refused(t, c, before, err, camera.ErrProfileExists, "main")
	must(t, c.DeleteProfile("profile-7"))
	if _, err := c.CreateProfile("", ""); err != nil {
		t.Error(err)
	}
}

func TestDeleteProfile(t *testing.T) {
	c := newCamera(t)
	if _, err := c.CreateProfile("", "mine"); err != nil {
		t.Fatal(err)
	}
	seen, before := watch(c), snapshot(t, c)
	refused(t, c, before, c.DeleteProfile("main"), camera.ErrFixedProfile, "main")
	refused(t, c, before, c.DeleteProfile("other"), camera.ErrNoProfile, "other")
	seen.want(t)
	must(t, c.DeleteProfile("mine"))
	seen.want(t, profileChanged("mine"))
	refused(t, c, snapshot(t, c), c.DeleteProfile("mine"), camera.ErrNoProfile)
	if got := len(c.Profiles()); got != 3 {
		t.Errorf("%d profiles left, want 3", got)
	}
}

func TestAttach(t *testing.T) {
	for _, tc := range []struct {
		name   string
		slot   camera.Slot
		config string
		held   func(camera.Profile) string
	}{
		{"video source", camera.SlotVideoSource, "video-source",
			func(p camera.Profile) string { return p.VideoSource }},
		{"video encoder", camera.SlotVideoEncoder, "video-encoder-2",
			func(p camera.Profile) string { return p.VideoEncoder }},
		{"audio source", camera.SlotAudioSource, "audio-source",
			func(p camera.Profile) string { return p.AudioSource }},
		{"audio encoder", camera.SlotAudioEncoder, "audio-encoder",
			func(p camera.Profile) string { return p.AudioEncoder }},
		{"metadata", camera.SlotMetadata, "metadata",
			func(p camera.Profile) string { return p.Metadata }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCamera(t, withAudio)
			// Empty, so that the order of the slots is seen to be free.
			if _, err := c.CreateProfile("", "mine"); err != nil {
				t.Fatal(err)
			}
			seen := watch(c)
			check := func(want string, count int) {
				t.Helper()
				p, err := c.Profile("mine")
				if err != nil {
					t.Fatal(err)
				}
				if got := tc.held(p); got != want {
					t.Errorf("the profile holds %q, want %q", got, want)
				}
				if got := c.UseCount(tc.slot, tc.config); got != count {
					t.Errorf("UseCount() = %d, want %d", got, count)
				}
			}
			used := c.UseCount(tc.slot, tc.config)
			if want := map[bool]int{true: 1, false: 3}[tc.slot == camera.SlotVideoEncoder]; used != want {
				t.Errorf("UseCount() = %d at the start, want %d", used, want)
			}

			must(t, c.Detach("mine", tc.slot)) // of an empty slot
			seen.want(t)
			must(t, c.Attach("mine", tc.slot, tc.config))
			seen.want(t, profileChanged("mine"))
			check(tc.config, used+1)
			must(t, c.Attach("mine", tc.slot, tc.config))
			seen.want(t)
			check(tc.config, used+1)

			before := snapshot(t, c)
			refused(t, c, before, c.Attach("mine", tc.slot, "other"), camera.ErrNoConfig, "other")
			refused(t, c, before, c.Attach("mine", tc.slot, ""), camera.ErrNoConfig)
			refused(t, c, before, c.Attach("other", tc.slot, tc.config), camera.ErrNoProfile, "other")
			refused(t, c, before, c.Attach("other", tc.slot, "other"), camera.ErrNoProfile)
			refused(t, c, before, c.Detach("other", tc.slot), camera.ErrNoProfile, "other")
			seen.want(t)

			must(t, c.Detach("mine", tc.slot))
			seen.want(t, profileChanged("mine"))
			check("", used)
			if got, err := c.Profile("mine"); err != nil || got != (camera.Profile{Token: "mine"}) {
				t.Errorf("Profile() = %+v, %v, want an empty one", got, err)
			}
			if got := c.UseCount(tc.slot, ""); got != 0 {
				t.Errorf("UseCount() of no configuration = %d", got)
			}
		})
	}
}

// A profile that is fixed cannot be deleted, but it is changed as any other.
func TestAttach_Replaces(t *testing.T) {
	c := newCamera(t)
	seen := watch(c)
	must(t, c.Attach("main", camera.SlotVideoEncoder, "video-encoder-3"))
	seen.want(t, profileChanged("main"))
	want := []string{"main JPEG 640x360", "sub H264 640x360", "mjpeg JPEG 640x360"}
	if got := played(t, c); !slices.Equal(got, want) {
		t.Errorf("profiles %q, want %q", got, want)
	}
	for config, want := range map[string]int{"video-encoder-1": 0, "video-encoder-2": 1, "video-encoder-3": 2} {
		if got := c.UseCount(camera.SlotVideoEncoder, config); got != want {
			t.Errorf("UseCount(%q) = %d, want %d", config, got, want)
		}
	}
}

// A configuration of one kind does not go into the slot of another, nor any into
// a slot that does not exist.
func TestAttach_WrongSlot(t *testing.T) {
	c := newCamera(t)
	before := snapshot(t, c)
	refused(t, c, before, c.Attach("main", camera.SlotVideoEncoder, "metadata"), camera.ErrNoConfig)
	refused(t, c, before, c.Attach("main", camera.SlotAudioSource, "audio-source"), camera.ErrNoConfig)
	refused(t, c, before, c.Attach("main", camera.SlotAudioEncoder, "audio-encoder"), camera.ErrNoConfig)
	refused(t, c, before, c.Attach("main", camera.Slot(9), "metadata"), camera.ErrBadSetting)
	refused(t, c, before, c.Detach("main", camera.Slot(-1)), camera.ErrBadSetting)
	if got := c.UseCount(camera.Slot(9), "metadata"); got != 0 {
		t.Errorf("UseCount() in no slot = %d", got)
	}
}

func TestSources(t *testing.T) {
	c := newCamera(t)
	if token, mode := c.VideoSource(); token != "video" || mode != large {
		t.Errorf("VideoSource() = %q, %v", token, mode)
	}
	if token, ok := c.AudioSource(); token != "" || ok {
		t.Errorf("without audio, AudioSource() = %q, %v", token, ok)
	}
	if got := c.SourceConfigs(camera.SlotAudioSource); len(got) != 0 {
		t.Errorf("without audio, SourceConfigs() = %v", got)
	}

	// At one size, H.264 goes before H.265, and both before JPEG.
	for _, tc := range []struct {
		modes []camera.VideoMode
		want  camera.VideoMode
	}{
		{[]camera.VideoMode{jpeg, hevc, small}, small},
		{[]camera.VideoMode{jpeg, hevc}, hevc},
	} {
		c := newCamera(t, func(s *camera.Spec) { s.Modes = tc.modes })
		if _, mode := c.VideoSource(); mode != tc.want {
			t.Errorf("VideoSource() of %v = %v, want %v", tc.modes, mode, tc.want)
		}
	}

	// The largest may be a JPEG.
	jpegLarge := camera.VideoMode{Codec: camera.JPEG, Width: 1920, Height: 1080, FPS: 5, GOP: 1}
	c = newCamera(t, withAudio, func(s *camera.Spec) { s.Modes = append(s.Modes, jpegLarge) })
	if token, mode := c.VideoSource(); token != "video" || mode != jpegLarge {
		t.Errorf("VideoSource() = %q, %v", token, mode)
	}
	if token, ok := c.AudioSource(); token != "audio" || !ok {
		t.Errorf("AudioSource() = %q, %v", token, ok)
	}
	for slot, want := range map[camera.Slot][]camera.SourceConfig{
		camera.SlotVideoSource: {{Token: "video-source", Name: "video-source", Source: "video", Width: 1920, Height: 1080}},
		camera.SlotAudioSource: {{Token: "audio-source", Name: "audio-source", Source: "audio"}},
		camera.SlotMetadata:    nil,
	} {
		if got := c.SourceConfigs(slot); !slices.Equal(got, want) {
			t.Errorf("SourceConfigs(%v) = %+v, want %+v", slot, got, want)
		}
	}
}

func TestSetSourceConfig(t *testing.T) {
	c := newCamera(t, withAudio)
	seen := watch(c)
	for _, slot := range []camera.Slot{camera.SlotVideoSource, camera.SlotAudioSource} {
		source := c.SourceConfigs(slot)[0]
		source.Name = "Côté rue"
		must(t, c.SetSourceConfig(slot, source))
		if got := c.SourceConfigs(slot); len(got) != 1 || got[0] != source {
			t.Errorf("SourceConfigs() = %+v, want %+v", got, source)
		}
		source.Name = ""
		must(t, c.SetSourceConfig(slot, source))

		before := snapshot(t, c)
		for _, tc := range []struct {
			change func(*camera.SourceConfig)
			want   error
		}{
			{func(s *camera.SourceConfig) { s.Token = "other" }, camera.ErrNoConfig},
			{func(s *camera.SourceConfig) { s.Token = "" }, camera.ErrNoConfig},
			{func(s *camera.SourceConfig) { s.Source = "other" }, camera.ErrBadSetting},
			{func(s *camera.SourceConfig) { s.Width++ }, camera.ErrBadSetting},
			{func(s *camera.SourceConfig) { s.Height-- }, camera.ErrBadSetting},
			{func(s *camera.SourceConfig) { s.Name = strings.Repeat("a", 65) }, camera.ErrBadSetting},
		} {
			wrong := source
			tc.change(&wrong)
			refused(t, c, before, c.SetSourceConfig(slot, wrong), tc.want)
		}
		refused(t, c, before, c.SetSourceConfig(camera.SlotMetadata, source), camera.ErrBadSetting)
	}
	seen.want(t)
}
