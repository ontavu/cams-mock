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
	"math"
	"runtime/debug"
	"slices"
	"strings"

	"github.com/ontavu/cams-mock/internal/camera"
	"github.com/ontavu/cams-mock/internal/config"
	"github.com/ontavu/cams-mock/internal/media"
	"github.com/ontavu/cams-mock/internal/stream"
)

// newSource makes a camera from its configuration, with the clip and the sound that it
// plays. The host is the address that everything listens on.
func newSource(cfg *config.Config, c config.Camera, host string, library *media.Library) (stream.Source, error) {
	clip, ok := library.Clip(c.Clip)
	if !ok {
		return stream.Source{}, fmt.Errorf("camera %q: there is no clip %q: want one of %s",
			c.Name, c.Clip, strings.Join(library.Names(), ", "))
	}
	spec := camera.Spec{
		Name: c.Name, Host: host, UUID: c.UUID, HTTPPort: c.HTTPPort, RTSPPort: cfg.RTSPPort,
		Zone: cfg.Zone, Version: version(debug.ReadBuildInfo()),
	}
	if cfg.Advertise != "" {
		spec.Host = cfg.Advertise
	}
	if cfg.Password != "" { // or nobody logs in, which config wants asked for by name
		spec.Users = []camera.User{{Name: cfg.User, Password: cfg.Password, Level: camera.LevelAdministrator}}
	}
	var err error
	if spec.Modes, err = videoModes(clip); err != nil {
		return stream.Source{}, fmt.Errorf("camera %q: %w", c.Name, err)
	}
	if spec.Profiles, err = profiles(c, spec.Modes); err != nil {
		return stream.Source{}, fmt.Errorf("camera %q: %w", c.Name, err)
	}
	// The built-in clips are in H.265 for whoever asks for it by name. A client that does not
	// know it would else find it among what it can set.
	_, given := cfg.Clips[c.Clip]
	if !given && !slices.ContainsFunc(spec.Profiles, func(p camera.ProfileSpec) bool { return isH265(p.Mode) }) {
		spec.Modes = slices.DeleteFunc(spec.Modes, isH265)
	}
	tone := toneOf(c, clip, library)
	if tone != nil {
		spec.Audio = audioMode(tone)
	}
	cam, err := camera.New(spec)
	if err != nil {
		return stream.Source{}, err // which names the camera
	}
	return stream.Source{Camera: cam, Clip: clip, Tone: tone}, nil
}

func isH265(m camera.VideoMode) bool { return m.Codec == camera.H265 }

// videoModes says how the pictures of a clip are encoded, a mode for each of its tracks.
func videoModes(clip *media.Clip) ([]camera.VideoMode, error) {
	modes := make([]camera.VideoMode, 0, len(clip.Video))
	for _, t := range clip.Video {
		mode := camera.VideoMode{Codec: camera.Codec(t.Codec), Width: t.Width, Height: t.Height, FPS: t.FPS, GOP: t.NextKey(0)}
		if mode.GOP == 0 { // its one key frame comes again with the next loop
			mode.GOP = len(t.Frames)
		}
		if t.Codec == media.H264 {
			var err error
			if mode.Profile, err = h264Profile(t.Params[0]); err != nil {
				return nil, fmt.Errorf("clip %q: %v: %w", clip.Name, mode, err)
			}
		}
		modes = append(modes, mode)
	}
	return modes, nil
}

// h264Profile gives the word of ONVIF, tt:H264Profile, for the profile_idc of a sequence
// parameter set: its second byte, ITU-T H.264 section 7.3.2.1.1.
func h264Profile(sps []byte) (string, error) {
	switch number := sps[1]; number {
	case 66:
		return "Baseline", nil
	case 77:
		return "Main", nil
	case 88:
		return "Extended", nil
	case 100:
		return "High", nil
	default:
		return "", fmt.Errorf("it has the profile %d of H.264, and a camera of ONVIF can only tell of 66 (Baseline), 77 (Main), "+
			"88 (Extended) and 100 (High): encode its pictures with ffmpeg -i in.mp4 -c:a copy -c:v libx264 -pix_fmt yuv420p "+
			"-bf 0 -profile:v high out.mp4", number)
	}
}

// profiles are those of the configuration file, none if it has none: the camera then makes
// its own.
func profiles(c config.Camera, modes []camera.VideoMode) (all []camera.ProfileSpec, err error) {
	for _, p := range c.Profiles {
		i := slices.IndexFunc(modes, func(m camera.VideoMode) bool {
			return strings.EqualFold(string(m.Codec), p.Codec) && m.Width == p.Width && m.Height == p.Height
		})
		if i < 0 {
			there := make([]string, len(modes))
			for i, m := range modes {
				there[i] = strings.ToLower(m.String())
			}
			return nil, fmt.Errorf("profile %q: the clip %q has no %s %dx%d: want one of %s",
				p.Name, c.Clip, p.Codec, p.Width, p.Height, strings.Join(there, ", "))
		}
		all = append(all, camera.ProfileSpec{Name: p.Name, Mode: modes[i]})
	}
	return all, nil
}

// toneOf is the sound that a camera plays, nil for none: that of its clip when it is in
// the codec, else the built-in tone.
func toneOf(c config.Camera, clip *media.Clip, library *media.Library) *media.Track {
	codec := media.Codec(strings.ToUpper(c.Audio))
	if clip.Audio != nil && clip.Audio.Codec == codec {
		return clip.Audio
	}
	return library.Tone(codec)
}

// audioMode says how a sound is encoded. Its bitrate is the average, which for G.711 is the
// one it has at all times.
func audioMode(t *media.Track) camera.AudioMode {
	mode := camera.AudioMode{Codec: camera.Codec(t.Codec), SampleRate: t.SampleRate, Channels: 1}
	if t.AAC != nil {
		mode.Channels = int(t.AAC.ChannelConfig)
		if mode.Channels == 7 { // the one that is not their number, ISO/IEC 14496-3 table 1.19
			mode.Channels = 8
		}
	}
	size := 0
	for _, f := range t.Frames {
		size += int(f.Size)
	}
	mode.Bitrate = max(1, int(math.Round(float64(size)*8/1000/t.Length.Seconds()))) // 0 is no bitrate
	return mode
}

// version is that of the firmware: this program's, which it has when it was built from a
// tag or in a clone.
func version(info *debug.BuildInfo, ok bool) string {
	if !ok || info.Main.Version == "" || info.Main.Version == "(devel)" {
		return "devel"
	}
	return info.Main.Version
}
