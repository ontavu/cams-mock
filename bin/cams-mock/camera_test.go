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
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4/seekablebuffer"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/mp4/codecs"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/pmp4"
	"github.com/ontavu/cams-mock/internal/camera"
	"github.com/ontavu/cams-mock/internal/config"
	"github.com/ontavu/cams-mock/internal/media"
	"github.com/ontavu/cams-mock/internal/stream"
)

var builtins = sync.OnceValues(func() (*media.Library, error) { return media.NewLibrary(nil) })

func builtin(t testing.TB) *media.Library {
	t.Helper()
	library, err := builtins()
	if err != nil {
		t.Fatal(err)
	}
	return library
}

// source makes the first camera of a configuration.
func source(t testing.TB, cfg *config.Config) (stream.Source, *media.Library) {
	t.Helper()
	library, err := media.NewLibrary(cfg.Clips)
	if err != nil {
		t.Fatal(err)
	}
	src, err := newSource(cfg, cfg.Cameras[0], "192.0.2.7", library)
	if err != nil {
		t.Fatal(err)
	}
	return src, library
}

// clipsOf is a configuration file with a clip of the user's, "mine", of these files.
func clipsOf(files ...string) string {
	quoted := make([]string, len(files))
	for i, f := range files {
		quoted[i] = strconv.Quote(f)
	}
	return `{"clips": {"mine": [` + strings.Join(quoted, ", ") + `]}`
}

func TestModesAndProfiles(t *testing.T) {
	file := func(name string) string { return filepath.Join(clips, name) }
	large := camera.VideoMode{Codec: camera.H264, Profile: "Main", Width: 1280, Height: 720, FPS: 25, GOP: 25}
	small := camera.VideoMode{Codec: camera.H264, Profile: "Main", Width: 640, Height: 360, FPS: 25, GOP: 25}
	hevc := camera.VideoMode{Codec: camera.H265, Width: 640, Height: 360, FPS: 25, GOP: 25}
	jpeg := camera.VideoMode{Codec: camera.JPEG, Width: 640, Height: 360, FPS: 10, GOP: 1}
	for name, tc := range map[string]struct {
		file, camera string
		modes        []camera.VideoMode
		profiles     string
	}{
		"a built-in clip": {"", "front",
			[]camera.VideoMode{large, small, jpeg}, "main H264 1280x720, sub H264 640x360, mjpeg JPEG 640x360"},
		"a built-in clip, with H.265 in the file": {
			`{"cameras": [{"name": "front", "profiles": [{"name": "tiny", "codec": "h265", "width": 640, "height": 360}]}]}`, "",
			[]camera.VideoMode{large, small, hevc, jpeg}, "tiny H265 640x360, mjpeg JPEG 640x360"},
		"a built-in clip, with others in the file": {
			`{"cameras": [{"name": "front", "clip": "test2", "profiles": [{"name": "still", "codec": "jpeg", "width": 640, "height": 360},
				{"name": "b", "codec": "h264", "width": 640, "height": 360}, {"name": "a", "codec": "h264", "width": 1280, "height": 720}]}]}`, "",
			[]camera.VideoMode{large, small, jpeg}, "still JPEG 640x360, b H264 640x360, a H264 1280x720"},
		"one file of H.265": {clipsOf(file("bars-h265-360p.mp4")) + "}", "front,clip=mine",
			[]camera.VideoMode{hevc, jpeg}, "main H265 640x360, mjpeg JPEG 640x360"},
		"two files": {clipsOf(file("bars-h265-360p.mp4"), file("test-h264-720p.mp4")) + "}", "front,clip=mine",
			[]camera.VideoMode{large, hevc, jpeg}, "main H264 1280x720, sub H265 640x360, mjpeg JPEG 640x360"},
		"MJPEG alone": {clipsOf(file("test-mjpeg-360p.mp4")) + "}", "front,clip=mine",
			[]camera.VideoMode{jpeg}, "mjpeg JPEG 640x360"},
	} {
		t.Run(name, func(t *testing.T) {
			var cameras []string
			if tc.camera != "" {
				cameras = append(cameras, tc.camera)
			}
			src, _ := source(t, configure(t, tc.file, cameras...))
			if got := src.Camera.VideoModes(); !slices.Equal(got, tc.modes) {
				t.Errorf("the modes are\n%+v, want\n%+v", got, tc.modes)
			}
			var profiles []string
			for i, p := range src.Camera.Profiles() {
				profiles = append(profiles, fmt.Sprintf("%s %v", p.Token, src.Camera.VideoEncoders()[i].Mode))
			}
			if got := strings.Join(profiles, ", "); got != tc.profiles {
				t.Errorf("the profiles are %q, want %q", got, tc.profiles)
			}
		})
	}
}

// track is a track of H.264 at 10 pictures a second, whose key frames are these, from the
// SPS that it is given.
func track(frames int, sps []byte, keys ...int) *media.Track {
	made := &media.Track{Codec: media.H264, Width: 640, Height: 360, FPS: 10, Params: [][]byte{sps, {0x68}}}
	for i := range frames {
		made.Frames = append(made.Frames, media.Frame{Key: slices.Contains(keys, i), At: time.Duration(i) * 100 * time.Millisecond})
	}
	made.Length = time.Duration(frames) * 100 * time.Millisecond
	return made
}

func TestGOP(t *testing.T) {
	sps := []byte{0x67, 77, 0, 30}
	for want, track := range map[int]*media.Track{
		3:  track(20, sps, 0, 3, 13), // from the first to the second, whatever comes after
		19: track(20, sps, 0, 19),
		20: track(20, sps, 0), // the next one is that of the next loop
		1:  track(20, sps, 0, 1, 2),
	} {
		modes, err := videoModes(&media.Clip{Name: "mine", Video: []*media.Track{track}})
		if err != nil || len(modes) != 1 || modes[0].GOP != want {
			t.Errorf("the modes are %+v, %v, want one with a GOP of %d", modes, err, want)
		}
	}
}

// The profile of H.264 is the second byte of the SPS: ITU-T H.264 section 7.3.2.1.1.
func TestH264Profile(t *testing.T) {
	for number, want := range map[byte]string{66: "Baseline", 77: "Main", 88: "Extended", 100: "High", 110: "", 44: "", 0: ""} {
		clip := &media.Clip{Name: "mine", Video: []*media.Track{track(20, []byte{0x67, number, 0xc0, 30}, 0)}}
		modes, err := videoModes(clip)
		if want != "" {
			if err != nil || len(modes) != 1 || modes[0].Profile != want {
				t.Errorf("%d is %+v, %v, want %s", number, modes, err, want)
			}
			continue
		}
		if err == nil {
			t.Errorf("%d is taken, as %+v", number, modes)
			continue
		}
		says(t, err, `clip "mine"`, "H264 640x360", fmt.Sprintf("the profile %d", number), "100 (High)", "-profile:v high")
	}
}

// withSound writes a file of the user's, which has the pictures of a built-in clip, and as
// its sound the first part of the tone.
func withSound(t testing.TB, samples int) (path string) {
	t.Helper()
	read := func(name string) *pmp4.Track {
		data, err := os.ReadFile(filepath.Join(clips, name))
		if err != nil {
			t.Fatal(err)
		}
		var file pmp4.Presentation
		if err := file.Unmarshal(bytes.NewReader(data)); err != nil {
			t.Fatal(err)
		}
		return file.Tracks[0]
	}
	picture, sound := read("bars-h264-360p.mp4"), read("tone.mp4")
	picture.ID, sound.ID = 1, 2
	if _, ok := sound.Codec.(*codecs.MPEG4Audio); !ok {
		t.Fatalf("the tone is %T", sound.Codec)
	}
	sound.Samples = sound.Samples[:samples]
	var file seekablebuffer.Buffer
	if err := (pmp4.Presentation{Tracks: []*pmp4.Track{picture, sound}}).Marshal(&file); err != nil {
		t.Fatal(err)
	}
	path = filepath.Join(t.TempDir(), "sound.mp4")
	if err := os.WriteFile(path, file.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestAudio(t *testing.T) {
	sound := clipsOf(withSound(t, 100)) + "}"
	still := clipsOf(filepath.Join(clips, "bars-h264-360p.mp4")) + "}"
	aac := camera.AudioMode{Codec: camera.AAC, SampleRate: 16000, Channels: 1, Bitrate: 32}
	for name, tc := range map[string]struct {
		file, camera string
		mode         camera.AudioMode
		plays        func(*media.Library) *media.Track
	}{
		"none":                                  {"", "a", camera.AudioMode{}, nil},
		"none, of a clip that has some":         {sound, "a,clip=mine", camera.AudioMode{}, nil},
		"G.711 mu-law":                          {"", "a,audio=pcmu", camera.AudioMode{Codec: camera.PCMU, SampleRate: 8000, Channels: 1, Bitrate: 64}, tone(media.PCMU)},
		"G.711 A-law, of a clip that has sound": {sound, "a,clip=mine,audio=pcma", camera.AudioMode{Codec: camera.PCMA, SampleRate: 8000, Channels: 1, Bitrate: 64}, tone(media.PCMA)},
		"AAC":                                   {"", "a,audio=aac", aac, tone(media.AAC)},
		"AAC, of a clip that has no sound":      {still, "a,clip=mine,audio=aac", aac, tone(media.AAC)},
		"AAC, of a clip that has sound":         {sound, "a,clip=mine,audio=aac", aac, func(l *media.Library) *media.Track { c, _ := l.Clip("mine"); return c.Audio }},
	} {
		t.Run(name, func(t *testing.T) {
			src, library := source(t, configure(t, tc.file, tc.camera))
			var got camera.AudioMode
			for _, e := range src.Camera.AudioEncoders() {
				got = e.Mode
			}
			// The average of the tone is not to be known here to a kbit/s.
			if got.Codec == camera.AAC && got.Bitrate >= 25 && got.Bitrate <= 40 {
				got.Bitrate = 32
			}
			if got != tc.mode {
				t.Errorf("the sound is %+v, want %+v", got, tc.mode)
			}
			var want *media.Track
			if tc.plays != nil {
				if want = tc.plays(library); want == nil {
					t.Fatal("there is no such track")
				}
			}
			if src.Tone != want {
				t.Error("it plays another track")
			}
		})
	}
}

func tone(c media.Codec) func(*media.Library) *media.Track {
	return func(l *media.Library) *media.Track { return l.Tone(c) }
}

// What a clip has is said, whatever that is.
func TestAudioMode(t *testing.T) {
	aac := *builtin(t).Tone(media.AAC)
	config := *aac.AAC
	aac.AAC, aac.SampleRate = &config, 48000
	aac.Length = 2 * time.Second
	for _, tc := range []struct {
		channels      uint8
		sizes         []uint32 // of the frames, in two seconds
		want, bitrate int
	}{
		{2, []uint32{16000, 16124}, 2, 128}, // 128.496
		{2, []uint32{16000, 16126}, 2, 129}, // 128.504
		{6, []uint32{1, 1}, 6, 1},           // 0.008
		{7, []uint32{25000, 25000}, 8, 200},
	} {
		config.ChannelConfig, aac.Frames = tc.channels, nil
		for _, size := range tc.sizes {
			aac.Frames = append(aac.Frames, media.Frame{Size: size, Key: true})
		}
		want := camera.AudioMode{Codec: camera.AAC, SampleRate: 48000, Channels: tc.want, Bitrate: tc.bitrate}
		if got := audioMode(&aac); got != want {
			t.Errorf("of %d in %v bytes: %+v, want %+v", tc.channels, tc.sizes, got, want)
		}
	}
}

// What a camera says of itself comes from the configuration.
func TestIdentity(t *testing.T) {
	cfg := configure(t, "", "front")
	cfg.Cameras[0].HTTPPort, cfg.RTSPPort = 8099, 8555
	src, _ := source(t, cfg)
	if got := src.Camera.ServiceURL("device_service") + " " + src.Camera.StreamURL("main", false); got !=
		"http://192.0.2.7:8099/onvif/device_service rtsp://192.0.2.7:8555/front/main" {
		t.Errorf("it is at %s", got)
	}
	if got, want := src.Camera.Users(), []camera.User{{Name: user, Password: password, Level: camera.LevelAdministrator}}; !slices.Equal(got, want) {
		t.Errorf("the users are %v, want %v", got, want)
	}
	if src.Camera.UUID() != cfg.Cameras[0].UUID || src.Camera.Version() == "" {
		t.Errorf("it is %s, of version %q", src.Camera.UUID(), src.Camera.Version())
	}
	cfg.Advertise, cfg.Password, cfg.InsecureNoAuth = "cams.example.org", "", true
	src, _ = source(t, cfg)
	if got := src.Camera.ServiceURL("device_service"); got != "http://cams.example.org:8099/onvif/device_service" {
		t.Errorf("it is at %s", got)
	}
	if got := src.Camera.Users(); len(got) != 0 {
		t.Errorf("without a password, the users are %v", got)
	}
	paris, err := time.LoadLocation("Europe/Paris")
	if err != nil {
		t.Fatal(err)
	}
	cfg.Zone = paris
	src, _ = source(t, cfg)
	if got := src.Camera.Clock().Zone; got != "CET-1CEST,M3.5.0,M10.5.0/3" {
		t.Errorf("its zone is %s", got)
	}
}

func TestVersion(t *testing.T) {
	of := func(v string) *debug.BuildInfo { return &debug.BuildInfo{Main: debug.Module{Version: v}} }
	for _, tc := range []struct {
		info *debug.BuildInfo
		ok   bool
		want string
	}{
		{of("v1.2.3"), true, "v1.2.3"},
		{of("v0.0.0-20261227010203-a3128b21f9dd+dirty"), true, "v0.0.0-20261227010203-a3128b21f9dd+dirty"},
		{of("(devel)"), true, "devel"},
		{of(""), true, "devel"},
		{nil, false, "devel"},
	} {
		if got := version(tc.info, tc.ok); got != tc.want {
			t.Errorf("of %+v the version is %q, want %q", tc.info, got, tc.want)
		}
	}
}
