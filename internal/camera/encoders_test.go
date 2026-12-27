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
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ontavu/cams-mock/internal/camera"
)

func TestMaxFrameRate(t *testing.T) {
	for fps, want := range map[float64]int{
		25: 25, 29.97: 30, 12.4: 12, 12.5: 13, 0.6: 1, 0.4: 1, 1.0 / 3600: 1,
	} {
		if got := (camera.VideoMode{FPS: fps}).MaxFrameRate(); got != want {
			t.Errorf("MaxFrameRate() at %v = %d, want %d", fps, got, want)
		}
	}
}

func TestProfilesOfH264(t *testing.T) {
	var modes []camera.VideoMode
	for _, profile := range []string{"Baseline", "Main", "Extended", "High"} {
		mode := small
		mode.Profile = profile
		modes = append(modes, mode)
	}
	c := newCamera(t, func(s *camera.Spec) { s.Modes = modes })
	if got := c.VideoModes(); !slices.Equal(got, modes) {
		t.Errorf("VideoModes() = %+v, want %+v", got, modes)
	}
}

func TestVideoEncoders(t *testing.T) {
	slow := camera.VideoMode{Codec: camera.H264, Profile: "Main", Width: 640, Height: 360, FPS: 0.001, GOP: 2}
	c := newCamera(t, func(s *camera.Spec) { s.Modes = []camera.VideoMode{large, slow, jpeg} })
	encoder := func(token string, mode camera.VideoMode, rate int) camera.VideoEncoder {
		return camera.VideoEncoder{Token: token, Name: token, Mode: mode, Quality: 3, FrameRate: rate,
			Interval: 1, Bitrate: 2048, SessionTimeout: time.Minute}
	}
	want := []camera.VideoEncoder{
		encoder("video-encoder-1", large, 25),
		encoder("video-encoder-2", slow, 1),
		encoder("video-encoder-3", jpeg, 13),
	}
	if got := c.VideoEncoders(); !slices.Equal(got, want) {
		t.Errorf("VideoEncoders() = %+v, want %+v", got, want)
	}
}

func TestSetVideoEncoder(t *testing.T) {
	c := newCamera(t)
	must(t, c.Attach("sub", camera.SlotVideoEncoder, "video-encoder-1"))
	if _, err := c.CreateProfile("", "unused"); err != nil {
		t.Fatal(err)
	}
	seen := watch(c)
	set := func(v camera.VideoEncoder) {
		t.Helper()
		must(t, c.SetVideoEncoder(v))
		if got := c.VideoEncoders(); got[0] != v || got[1].Mode != small || got[2].Mode != jpeg {
			t.Errorf("VideoEncoders() = %+v after setting %+v", got, v)
		}
	}
	v := c.VideoEncoders()[0]
	set(v)
	v.Name, v.Quality, v.FrameRate, v.Bitrate, v.SessionTimeout = "é", 1, 1, 64, 0
	set(v)
	v.Name, v.Quality, v.FrameRate, v.Bitrate, v.SessionTimeout = "", 5, 25, 8192, time.Hour
	set(v)
	v.Quality = 2.5
	set(v)
	seen.want(t)
	v.Mode = small
	set(v)
	seen.want(t, profileChanged("main"), profileChanged("sub"))
	v.Mode, v.FrameRate = jpeg, 13
	set(v)
	seen.want(t, profileChanged("main"), profileChanged("sub"))
	set(v)
	seen.want(t)

	// Of an encoder that no profile uses, nobody is told.
	other := c.VideoEncoders()[1]
	other.Mode = large
	must(t, c.SetVideoEncoder(other))
	seen.want(t)
}

func TestSetVideoEncoder_Refused(t *testing.T) {
	c := newCamera(t)
	seen, before := watch(c), snapshot(t, c)
	for _, tc := range []struct {
		name   string
		change func(*camera.VideoEncoder)
		want   error
		says   string
	}{
		{"another token", func(v *camera.VideoEncoder) { v.Token = "other" }, camera.ErrNoConfig, "other"},
		{"the token of another kind", func(v *camera.VideoEncoder) { v.Token = "metadata" }, camera.ErrNoConfig, "metadata"},
		{"a mode that is none", func(v *camera.VideoEncoder) { v.Mode = hevc }, camera.ErrBadSetting, "H265 640x360"},
		{"a mode of another GOP", func(v *camera.VideoEncoder) { v.Mode.GOP = 50 }, camera.ErrBadSetting, "H264 1280x720"},
		{"a mode of another profile", func(v *camera.VideoEncoder) { v.Mode.Profile = "High" }, camera.ErrBadSetting, "H264 1280x720 High"},
		{"a mode of another rate", func(v *camera.VideoEncoder) { v.Mode.FPS = 15 }, camera.ErrBadSetting, "H264 1280x720"},
		{"a name too long", func(v *camera.VideoEncoder) { v.Name = strings.Repeat("a", 65) }, camera.ErrBadSetting, "name"},
		{"no quality", func(v *camera.VideoEncoder) { v.Quality = 0.9 }, camera.ErrBadSetting, "quality"},
		{"too much quality", func(v *camera.VideoEncoder) { v.Quality = 5.1 }, camera.ErrBadSetting, "quality"},
		{"a quality that is no number", func(v *camera.VideoEncoder) { v.Quality = math.NaN() },
			camera.ErrBadSetting, "quality"},
		{"no frame rate", func(v *camera.VideoEncoder) { v.FrameRate = 0 }, camera.ErrBadSetting, "frame rate"},
		{"over the rate of the mode", func(v *camera.VideoEncoder) { v.FrameRate = 26 }, camera.ErrBadSetting, "frame rate"},
		{"over the rate of the new mode", func(v *camera.VideoEncoder) { v.Mode, v.FrameRate = jpeg, 14 },
			camera.ErrBadSetting, "frame rate"},
		{"no interval", func(v *camera.VideoEncoder) { v.Interval = 0 }, camera.ErrBadSetting, "interval"},
		{"another interval", func(v *camera.VideoEncoder) { v.Interval = 2 }, camera.ErrBadSetting, "interval"},
		{"too low a bitrate", func(v *camera.VideoEncoder) { v.Bitrate = 63 }, camera.ErrBadSetting, "bitrate"},
		{"too high a bitrate", func(v *camera.VideoEncoder) { v.Bitrate = 8193 }, camera.ErrBadSetting, "bitrate"},
		{"a negative timeout", func(v *camera.VideoEncoder) { v.SessionTimeout = -1 }, camera.ErrBadSetting, "timeout"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := c.VideoEncoders()[0]
			tc.change(&v)
			refused(t, c, before, c.SetVideoEncoder(v), tc.want, tc.says)
		})
	}
	seen.want(t)
}

func TestSetAudioEncoder(t *testing.T) {
	if got := newCamera(t).AudioEncoders(); len(got) != 0 {
		t.Errorf("without audio, AudioEncoders() = %+v", got)
	}

	c := newCamera(t, withAudio)
	seen := watch(c)
	a := camera.AudioEncoder{Token: "audio-encoder", Name: "audio-encoder", Mode: tone, SessionTimeout: time.Minute}
	if got := c.AudioEncoders(); len(got) != 1 || got[0] != a {
		t.Errorf("AudioEncoders() = %+v, want %+v", got, a)
	}
	a.Name, a.SessionTimeout = "é", 0
	must(t, c.SetAudioEncoder(a))
	if got := c.AudioEncoders(); len(got) != 1 || got[0] != a {
		t.Errorf("AudioEncoders() = %+v, want %+v", got, a)
	}

	before := snapshot(t, c)
	for _, tc := range []struct {
		change func(*camera.AudioEncoder)
		want   error
		says   string
	}{
		{func(a *camera.AudioEncoder) { a.Token = "other" }, camera.ErrNoConfig, "other"},
		{func(a *camera.AudioEncoder) { a.Mode.Codec = camera.PCMU }, camera.ErrBadSetting, "AAC"},
		{func(a *camera.AudioEncoder) { a.Mode.SampleRate = 8000 }, camera.ErrBadSetting, "16000"},
		{func(a *camera.AudioEncoder) { a.Mode.Channels = 2 }, camera.ErrBadSetting, "AAC"},
		{func(a *camera.AudioEncoder) { a.Mode.Bitrate = 128 }, camera.ErrBadSetting, "64"},
		{func(a *camera.AudioEncoder) { a.Name = strings.Repeat("a", 65) }, camera.ErrBadSetting, "name"},
		{func(a *camera.AudioEncoder) { a.SessionTimeout = -time.Second }, camera.ErrBadSetting, "timeout"},
	} {
		wrong := a
		tc.change(&wrong)
		refused(t, c, before, c.SetAudioEncoder(wrong), tc.want, tc.says)
	}
	seen.want(t)
}

func TestSetMetadata(t *testing.T) {
	c := newCamera(t)
	seen := watch(c)
	// The objects of the scene, and no event until a client asks for them.
	first := camera.Metadata{Token: "metadata", Name: "metadata", Analytics: true, SessionTimeout: time.Minute}
	if got := c.MetadataConfigs(); len(got) != 1 || !reflect.DeepEqual(got[0], first) {
		t.Errorf("MetadataConfigs() = %+v, want %+v", got, first)
	}

	// At both limits: 16 expressions, and 8192 bytes of all that is in them. What is not an
	// expression of any dialect is for others to refuse.
	largest := func() camera.Metadata {
		m := metadata()
		m.Filter = camera.FilterSpec{
			Topics: []camera.Expression{{Dialect: strings.Repeat("d", 1000), Text: strings.Repeat("é", 1000),
				Prefixes: map[string]string{strings.Repeat("p", 1000): strings.Repeat("n", 1000), "q": strings.Repeat("n", 999)}}},
			Contents: append(make([]camera.Expression, 14), camera.Expression{Dialect: strings.Repeat("d", 500), Text: strings.Repeat("(", 1000),
				Prefixes: map[string]string{"p": strings.Repeat("n", 691)}}),
		}
		return m
	}
	oneMore := func(change func(*camera.FilterSpec)) func(*camera.Metadata) {
		return func(m *camera.Metadata) {
			*m = largest()
			change(&m.Filter)
		}
	}
	const over = "a filter of 8193 bytes: want at most 8192"
	for _, m := range []camera.Metadata{metadata(), largest(), {Token: "metadata"}} {
		must(t, c.SetMetadata(m))
		if got := c.MetadataConfigs(); len(got) != 1 || !reflect.DeepEqual(got[0], m) {
			t.Errorf("MetadataConfigs() = %.500v, want %.500v", got, m)
		}
	}

	before := snapshot(t, c)
	for _, tc := range []struct {
		name   string
		change func(*camera.Metadata)
		want   error
		says   string
	}{
		{"another token", func(m *camera.Metadata) { m.Token = "other" }, camera.ErrNoConfig, "other"},
		{"a name too long", func(m *camera.Metadata) { m.Name = strings.Repeat("a", 65) }, camera.ErrBadSetting, "name"},
		{"a negative timeout", func(m *camera.Metadata) { m.SessionTimeout = -1 }, camera.ErrBadSetting, "timeout"},
		{"17 expressions", oneMore(func(f *camera.FilterSpec) { f.Topics = append(f.Topics, camera.Expression{}) }),
			camera.ErrBadSetting, "17 expressions: want at most 16"},
		{"a byte more in a topic", oneMore(func(f *camera.FilterSpec) { f.Topics[0].Text += "a" }), camera.ErrBadSetting, over},
		{"a byte more in a content", oneMore(func(f *camera.FilterSpec) { f.Contents[0].Text = "a" }), camera.ErrBadSetting, over},
		{"a byte more in a dialect", oneMore(func(f *camera.FilterSpec) { f.Contents[0].Dialect = "d" }), camera.ErrBadSetting, over},
		{"a byte more in a prefix", oneMore(func(f *camera.FilterSpec) { f.Contents[0].Prefixes = map[string]string{"p": ""} }),
			camera.ErrBadSetting, over},
		{"a byte more in a namespace", oneMore(func(f *camera.FilterSpec) { f.Topics[0].Prefixes["q"] += "n" }),
			camera.ErrBadSetting, over},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := metadata()
			tc.change(&m)
			err := c.SetMetadata(m)
			refused(t, c, before, err, tc.want, tc.says)
			if len(err.Error()) > 300 {
				t.Errorf("an error of %d bytes", len(err.Error()))
			}
		})
	}
	seen.want(t)
}
