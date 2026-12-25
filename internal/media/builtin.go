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

// Package uuid makes and reads the UUIDs of RFC 9562.
package media

import (
	_ "embed" // for the clips
	"fmt"
	"time"
)

// The files of clips/, made by clips/make.sh. Each is a slice of its own, which
// is the memory of the binary: an embed.FS copies a file each time it is read.
var (
	//go:embed clips/bars-h264-720p.mp4
	barsH264Large []byte
	//go:embed clips/bars-h264-360p.mp4
	barsH264Small []byte
	//go:embed clips/bars-h265-360p.mp4
	barsH265 []byte
	//go:embed clips/bars-mjpeg-360p.mp4
	barsJPEG []byte

	//go:embed clips/test-h264-720p.mp4
	testH264Large []byte
	//go:embed clips/test-h264-360p.mp4
	testH264Small []byte
	//go:embed clips/test-h265-360p.mp4
	testH265 []byte
	//go:embed clips/test-mjpeg-360p.mp4
	testJPEG []byte

	//go:embed clips/test2-h264-720p.mp4
	test2H264Large []byte
	//go:embed clips/test2-h264-360p.mp4
	test2H264Small []byte
	//go:embed clips/test2-h265-360p.mp4
	test2H265 []byte
	//go:embed clips/test2-mjpeg-360p.mp4
	test2JPEG []byte

	//go:embed clips/tone.mp4
	toneAAC []byte
	//go:embed clips/tone.ulaw
	tonePCMU []byte
	//go:embed clips/tone.alaw
	tonePCMA []byte
)

// standInClip is the clip whose JPEG a user's clip gets when it has none, since
// ONVIF Profile S asks MJPEG of every camera.
const standInClip = "bars"

// G.711 has one byte for each sample, at 8 kHz. A packet of 20 ms is the
// default of RFC 3551 section 4.2.
const (
	g711Rate      = 8000
	g711Frame     = 20 * time.Millisecond
	g711FrameSize = g711Rate / 50
)

// newBuiltins makes the library of the built-in clips and tones. Their frames
// do not go through the packers here: a test does it, once for all.
func newBuiltins() (*Library, error) {
	l := &Library{clips: map[string]*Clip{}, tones: map[Codec]*Track{
		PCMU: g711Track(PCMU, tonePCMU),
		PCMA: g711Track(PCMA, tonePCMA),
	}}
	for _, clip := range []struct {
		name  string
		files [][]byte
	}{
		{standInClip, [][]byte{barsH264Large, barsH264Small, barsH265, barsJPEG}},
		{"test", [][]byte{testH264Large, testH264Small, testH265, testJPEG}},
		{"test2", [][]byte{test2H264Large, test2H264Small, test2H265, test2JPEG}},
	} {
		var sources []source
		for i, file := range clip.files {
			tracks, err := parseMP4(file)
			if err != nil {
				return nil, fmt.Errorf("%s, file %d: %w", clip.name, i, err)
			}
			sources = append(sources, source{mp4Tracks: tracks})
		}
		l.clips[clip.name] = newClip(clip.name, sources)
	}
	tone, err := parseMP4(toneAAC)
	if err != nil {
		return nil, fmt.Errorf("tone: %w", err)
	}
	l.tones[AAC] = tone.audio
	return l, nil
}

// g711Track splits a raw file of G.711 into frames of 20 ms.
func g711Track(codec Codec, data []byte) *Track {
	track := &Track{Codec: codec, SampleRate: g711Rate, data: data}
	for at := 0; at+g711FrameSize <= len(data); at += g711FrameSize {
		track.Frames = append(track.Frames, Frame{
			Offset: uint32(at), Size: g711FrameSize, Key: true, At: track.Length,
		})
		track.Length += g711Frame
	}
	return track
}
