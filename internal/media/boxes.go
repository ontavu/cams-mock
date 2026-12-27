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

package media

import (
	"encoding/binary"
	"fmt"
	"iter"

	"github.com/bluenviron/mediacommon/v2/pkg/codecs/mpeg4audio"
)

// maxFrames is the most frames that the tracks of a file have together. A table
// of a few bytes can declare any number, and pmp4 makes a sample of each before
// it looks for their sizes.
const maxFrames = 1 << 19

// checkBoxes refuses what the boxes of a file tell before pmp4 reads it. The
// errors of pmp4 for the same faults are told apart by their text alone, and do
// not say which track they are about.
func checkBoxes(data []byte) error {
	// ISO/IEC 14496-12 sections 8.8.1 and 8.8.4: fragments, or their announcement.
	if hasBox(data, "moof") || hasBox(data, "moov", "mvex") {
		return fmt.Errorf("%w: rewrite it with "+
			"ffmpeg -i in.mp4 -c copy -movflags +faststart out.mp4", ErrFragmented)
	}
	frames := uint64(0)
	for table := range boxesAt(data, "moov", "trak", "mdia", "minf", "stbl") {
		// After the version, the flags and the number of entries: section 8.5.2.
		for stsd := range boxesAt(table, "stsd") {
			for name, entry := range boxes(after(stsd, 8)) {
				if err := checkEntry(name, entry); err != nil {
					return err
				}
			}
		}
		// Each entry is a number of frames, and how long each lasts: section 8.6.1.2.
		for stts := range boxesAt(table, "stts") {
			for entries := after(stts, 8); len(entries) >= 8; entries = entries[8:] {
				frames += uint64(binary.BigEndian.Uint32(entries))
			}
		}
	}
	if frames > maxFrames {
		return fmt.Errorf("%w: its tracks have %d frames, want at most %d", ErrTooLong, frames, maxFrames)
	}
	return nil
}

// checkEntry refuses a sample entry, whose name tells how a track is encoded,
// when it is not one that can be played. Some that are, mp4v and mp4a, stand for
// several codecs, which are told apart once pmp4 has read them.
func checkEntry(name string, entry []byte) error {
	switch name {
	case "avc1", "hvc1", "hev1", "mp4v":
		return nil
	case "mp4a":
		config := aacConfig(entry)
		if config == nil {
			return nil
		}
		var parsed mpeg4audio.AudioSpecificConfig
		if err := parsed.Unmarshal(config); err != nil {
			return fmt.Errorf("%w: its sound is not plain AAC-LC: %w: %s", ErrCodec, err, reencodeAudio)
		}
		return nil
	default:
		return fmt.Errorf("%w: it has a track of %q, want %s: %s", ErrCodec, name, acceptedCodecs, rewrite)
	}
}

// aacConfig finds the AudioSpecificConfig in a sample entry mp4a, nil when there
// is none where an MP4 file has it. MP3, in such an entry too, has none.
func aacConfig(entry []byte) []byte {
	// 28 bytes come before the boxes of the entry: ISO/IEC 14496-12 section
	// 12.2.3. Its esds has a version and flags, then descriptors one within the
	// other: ISO/IEC 14496-1 section 7.2.6.
	for esds := range boxesAt(after(entry, 28), "esds") {
		stream := descriptor(after(esds, 4), 3)    // ES_Descriptor: a number and flags first
		decoder := descriptor(after(stream, 3), 4) // DecoderConfigDescriptor: 13 bytes first
		return descriptor(after(decoder, 13), 5)   // DecoderSpecificInfo
	}
	return nil
}

// descriptor gives the content of the descriptor that data starts with, nil when
// it has another tag. Its size takes 7 bits of each byte, up to one without the
// eighth: ISO/IEC 14496-1 section 8.3.3.
func descriptor(data []byte, tag byte) []byte {
	if len(data) == 0 || data[0] != tag {
		return nil
	}
	size := 0
	for i, b := range data[1:min(5, len(data))] { // four bytes at most
		size = size<<7 | int(b&0x7F)
		if b&0x80 == 0 {
			content := data[i+2:]
			return content[:min(size, len(content))]
		}
	}
	return nil
}

// after is data without its n first bytes, or nothing when it has fewer.
func after(data []byte, n int) []byte { return data[min(n, len(data)):] }

// hasBox tells whether there is a box at path in data.
func hasBox(data []byte, path ...string) bool {
	for range boxesAt(data, path...) {
		return true
	}
	return false
}

// boxesAt goes over the contents of the boxes at path in data, as in "moov",
// "trak": of all of them, since a file has a trak for each track.
func boxesAt(data []byte, path ...string) iter.Seq[[]byte] {
	return func(yield func([]byte) bool) {
		for name, content := range boxes(data) {
			if name != path[0] {
				continue
			}
			if len(path) == 1 {
				if !yield(content) {
					return
				}
				continue
			}
			for inner := range boxesAt(content, path[1:]...) {
				if !yield(inner) {
					return
				}
			}
		}
	}
}

// boxes goes over the names and the contents of the boxes that data is made of,
// one after the other, and stops at what is not a box: ISO/IEC 14496-12 section
// 4.2.
func boxes(data []byte) iter.Seq2[string, []byte] {
	return func(yield func(string, []byte) bool) {
		for rest := data; len(rest) >= 8; {
			size, header := uint64(binary.BigEndian.Uint32(rest)), uint64(8)
			if size == 1 && len(rest) >= 16 { // the size is after the name, on 64 bits
				size, header = binary.BigEndian.Uint64(rest[8:]), 16
			}
			if size == 0 { // the last box, up to the end
				size = uint64(len(rest))
			}
			if size < header || size > uint64(len(rest)) {
				return
			}
			if !yield(string(rest[4:8]), rest[header:size]) {
				return
			}
			rest = rest[size:]
		}
	}
}
