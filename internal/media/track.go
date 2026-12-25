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

// Package media holds the clips the cameras play, built into the binary or
// given by the user as MP4 files. Each file is read once into memory, and split
// into frames that are views of its bytes: every camera shares them.
package media

import (
	"fmt"
	"sort"
	"time"

	"github.com/bluenviron/mediacommon/v2/pkg/codecs/mpeg4audio"
)

// Codec is how a track is encoded.
type Codec string

// The codecs of the cameras: the first three of their pictures, the others of
// their sound.
const (
	H264 Codec = "H264"
	H265 Codec = "H265"
	JPEG Codec = "JPEG"
	PCMU Codec = "PCMU" // G.711 mu-law
	PCMA Codec = "PCMA" // G.711 A-law
	AAC  Codec = "AAC"
)

// Frame is the place of a frame in its file, and in time.
type Frame struct {
	Offset, Size uint32
	Key          bool          // a viewer can begin with it
	At           time.Duration // from the start of the loop
}

// Track is one stream of pictures or of sound, played in a loop. It has two
// frames or more, the first a key frame, each later than the one before and all
// before Length. It is never written to: it is shared.
type Track struct {
	Codec         Codec
	Width, Height int                             // of a picture, else zero
	FPS           float64                         // frames a second on average; zero for sound
	Params        [][]byte                        // H.264: SPS, PPS; H.265: VPS, SPS, PPS
	SampleRate    int                             // of sound, else zero
	AAC           *mpeg4audio.AudioSpecificConfig // of AAC, else nil
	Length        time.Duration
	Frames        []Frame

	data []byte // the whole file
}

// Payload is frame i as its file holds it: for H.264 and H.265 an access unit
// in which each NAL unit follows its length on four bytes (AVCC), a whole JPEG,
// a raw access unit of AAC, or 160 bytes of G.711. It is a view of the bytes
// that every camera shares: never write to it.
func (t *Track) Payload(i int) []byte {
	f := t.Frames[i]
	end := f.Offset + f.Size
	// Without room left, so that an append copies it rather than writing over
	// the next frame.
	return t.data[f.Offset:end:end]
}

// FrameAt is the frame that shows at d from the start of the loop, which d may
// be many times over, or before.
func (t *Track) FrameAt(d time.Duration) int {
	d %= t.Length
	if d < 0 {
		d += t.Length
	}
	return sort.Search(len(t.Frames), func(i int) bool { return t.Frames[i].At > d }) - 1
}

// NextKey is the first key frame after frame i, in the next loop when there is
// none left in this one.
func (t *Track) NextKey(i int) int {
	for i++; i < len(t.Frames); i++ {
		if t.Frames[i].Key {
			return i
		}
	}
	return 0 // always a key frame
}

// variant tells the tracks of a clip apart, as in "H264 1280x720".
func variant(t *Track) string {
	return fmt.Sprintf("%s %dx%d", t.Codec, t.Width, t.Height)
}
