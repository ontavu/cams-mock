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
	"bytes"
	"encoding/binary"
	"fmt"
	"strings"
	"time"

	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h265"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/mp4/codecs"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/pmp4"
)

const (
	// maxLength is the longest loop. It keeps the sums of a hostile file within
	// a time.Duration, and is beyond what 64 MB of pictures last.
	maxLength = 24 * time.Hour

	// maxRate is the most frames a second, on average: more is a loop without
	// pause, not a clip.
	maxRate = 240

	// maxSide is the longest side of a picture at the highest level of H.265,
	// 6.2 (ITU-T H.265 table A.8), and more than that of H.264. An SPS that crops
	// more than there is gives a size near 2^32.
	maxSide = 16888

	// maxAACUnit is what the size of a unit, of 13 bits, can tell: RFC 3640
	// section 3.3.6. The packer does not check it.
	maxAACUnit = 1<<13 - 1

	// payloadType is any dynamic one: the packets of the check go nowhere.
	payloadType = 96

	// panicked is what the error of a file says when a library panicked on it.
	panicked = "reading it failed"
)

// mp4Tracks are the tracks of a file: at most one of each.
type mp4Tracks struct {
	video, audio *Track
}

// loadMP4 splits a file of the user's into its tracks, and passes each frame
// through the packer that will send it, so that what cannot be streamed is
// refused before anything listens.
func loadMP4(data []byte, standard huffmanTables) (tracks mp4Tracks, err error) {
	// pmp4 panics on a file with two stsc boxes in one track: it adds the chunks
	// of the second to those of the first, and then looks past the last of the
	// sizes. Only reading the boxes as it does would tell such a file.
	defer func() {
		if r := recover(); r != nil {
			tracks, err = mp4Tracks{}, fmt.Errorf("%w: %s: %v", ErrBadMP4, panicked, r)
		}
	}()
	if tracks, err = parseMP4(data); err != nil {
		return mp4Tracks{}, err
	}
	if tracks.video == nil {
		return mp4Tracks{}, fmt.Errorf("%w: it has no video track that is known, want %s", ErrCodec, acceptedCodecs)
	}
	if err := checkPackets(tracks.video, standard); err != nil {
		return mp4Tracks{}, fmt.Errorf("video track: %w", err)
	}
	if tracks.audio != nil {
		if err := checkPackets(tracks.audio, standard); err != nil {
			return mp4Tracks{}, fmt.Errorf("audio track: %w", err)
		}
	}
	return tracks, nil
}

// parseMP4 splits a file into its tracks, which are views of data.
func parseMP4(data []byte) (mp4Tracks, error) {
	var tracks mp4Tracks
	if isFragmented(data) {
		return tracks, fmt.Errorf("%w: rewrite it with "+
			"ffmpeg -i in.mp4 -c copy -movflags +faststart out.mp4", ErrFragmented)
	}
	src := &locator{Reader: bytes.NewReader(data)}
	var file pmp4.Presentation
	if err := file.Unmarshal(src); err != nil {
		return tracks, fmt.Errorf("%w: %w", ErrBadMP4, err)
	}
	for _, in := range file.Tracks {
		place, kind := &tracks.audio, "audio"
		if in.Codec.IsVideo() {
			place, kind = &tracks.video, "video"
		}
		if *place != nil {
			return tracks, fmt.Errorf("%w: it has a second %s track, want %s", ErrCodec, kind, acceptedCodecs)
		}
		track, err := newTrack(data, src, in)
		if err != nil {
			return tracks, fmt.Errorf("%s track: %w", kind, err)
		}
		*place = track
	}
	return tracks, nil
}

// isFragmented looks for what makes a file a fragmented one: a moof among its
// outer boxes, or an mvex in its moov, which announces them. ISO/IEC 14496-12
// sections 8.8.1 and 8.8.4. The error of pmp4 for such a file is told from its
// others by the text alone.
func isFragmented(data []byte) bool {
	return hasBox(data, "moof") || hasBox(findBox(data, "moov"), "mvex")
}

func hasBox(data []byte, name string) bool { return findBox(data, name) != nil }

// findBox gives the content of the first box called name among those that data
// is made of, one after the other, and nil when there is none: ISO/IEC 14496-12
// section 4.2.
func findBox(data []byte, name string) []byte {
	for len(data) >= 8 {
		size, header := uint64(binary.BigEndian.Uint32(data)), uint64(8)
		if size == 1 && len(data) >= 16 { // the size is after the name, on 64 bits
			size, header = binary.BigEndian.Uint64(data[8:]), 16
		}
		if size == 0 { // the last box, up to the end
			size = uint64(len(data))
		}
		if size < header || size > uint64(len(data)) {
			return nil // not a box
		}
		if string(data[4:8]) == name {
			return data[header:size]
		}
		data = data[size:]
	}
	return nil
}

// locator is a reader that remembers where it was last sent. pmp4 seeks to each
// sample to read it, and does not tell its place otherwise.
type locator struct {
	*bytes.Reader
	last int64
}

func (l *locator) Seek(offset int64, whence int) (int64, error) {
	at, err := l.Reader.Seek(offset, whence)
	l.last = at
	return at, err
}

// newTrack makes a track of what pmp4 read of data through src.
func newTrack(data []byte, src *locator, in *pmp4.Track) (*Track, error) {
	track := &Track{data: data}
	switch c := in.Codec.(type) {
	case *codecs.H264:
		var sps h264.SPS
		if err := sps.Unmarshal(c.SPS); err != nil {
			return nil, fmt.Errorf("%w: SPS: %w", ErrBadStream, err)
		}
		track.Codec, track.Params = H264, [][]byte{c.SPS, c.PPS}
		track.Width, track.Height = sps.Width(), sps.Height()
	case *codecs.H265:
		var sps h265.SPS
		if err := sps.Unmarshal(c.SPS); err != nil {
			return nil, fmt.Errorf("%w: SPS: %w", ErrBadStream, err)
		}
		track.Codec, track.Params = H265, [][]byte{c.VPS, c.SPS, c.PPS}
		track.Width, track.Height = sps.Width(), sps.Height()
	case *codecs.MJPEG:
		track.Codec = JPEG // its frames tell its size
	case *codecs.MPEG4Audio:
		track.Codec, track.SampleRate, track.AAC = AAC, c.Config.SampleRate, &c.Config
	default:
		return nil, fmt.Errorf("%w: it is %s, want %s", ErrCodec,
			strings.TrimPrefix(fmt.Sprintf("%T", c), "*codecs."), acceptedCodecs)
	}
	if err := track.readFrames(src, in); err != nil {
		return nil, err
	}
	for i := range track.Frames {
		if err := track.inspect(i); err != nil {
			return nil, fmt.Errorf("frame %d: %w", i, err)
		}
	}
	if !track.Frames[0].Key {
		return nil, ErrNoKeyFrame
	}
	if in.Codec.IsVideo() {
		if !isSide(track.Width) || !isSide(track.Height) {
			return nil, fmt.Errorf("%w: its SPS says %dx%d", ErrBadStream, track.Width, track.Height)
		}
		track.FPS = float64(len(track.Frames)) / track.Length.Seconds()
	}
	return track, nil
}

func isSide(n int) bool { return n > 0 && n <= maxSide }

// readFrames finds the place and the time of each frame.
func (t *Track) readFrames(src *locator, in *pmp4.Track) error {
	if len(in.Samples) < 2 {
		return fmt.Errorf("%w: it has %d frame(s), want two or more", ErrTooShort, len(in.Samples))
	}
	t.Frames = make([]Frame, len(in.Samples))
	size, ticks := uint64(0), uint64(0) // running sums, the second in units of the timescale
	for i, s := range in.Samples {
		if in.Codec.IsVideo() && s.PTSOffset != in.Samples[0].PTSOffset {
			return fmt.Errorf("%w: encode it without, as ffmpeg does with -bf 0", ErrBFrames)
		}
		if s.GetPayload == nil {
			return fmt.Errorf("%w: it does not tell where sample %d is", ErrBadMP4, i)
		}
		// Samples may overlap, and a few bytes then describe gigabytes to read.
		if size += uint64(s.PayloadSize); size > uint64(len(t.data)) {
			return fmt.Errorf("%w: its samples overlap, they add up to more than the file", ErrBadMP4)
		}
		if _, err := s.GetPayload(); err != nil {
			return fmt.Errorf("%w: sample %d: %w", ErrBadMP4, i, err)
		}
		t.Frames[i] = Frame{Offset: uint32(src.last), Size: s.PayloadSize, At: fromTicks(ticks, in.TimeScale)}
		if ticks += uint64(s.Duration); ticks/uint64(in.TimeScale) >= uint64(maxLength/time.Second) {
			return fmt.Errorf("%w: it lasts %v or more", ErrTooLong, maxLength)
		}
	}
	t.Length = fromTicks(ticks, in.TimeScale)
	if uint64(len(t.Frames))*uint64(in.TimeScale) > maxRate*ticks {
		return fmt.Errorf("%w: it has %d frames in %v, want at most %d a second",
			ErrTooShort, len(t.Frames), t.Length, maxRate)
	}
	return nil
}

// fromTicks is n units of a timescale, a number of them a second, as a time. It
// is computed from the start each time: durations that are rounded and then
// added drift away.
func fromTicks(n uint64, scale uint32) time.Duration {
	s := uint64(scale)
	return time.Duration(n/s)*time.Second + time.Duration(n%s*uint64(time.Second)/s)
}

// inspect reads in frame i what only its payload tells: whether it is a key
// frame, since a file without stss declares them all so, and the size of a JPEG.
func (t *Track) inspect(i int) error {
	frame := &t.Frames[i]
	switch t.Codec {
	case H264, H265:
		units, err := accessUnit(t.Payload(i))
		if err != nil {
			return err
		}
		if t.Codec == H264 {
			frame.Key = h264.IsRandomAccess(units)
		} else {
			frame.Key = h265.IsRandomAccess(units)
		}
	case JPEG:
		frame.Key = true
		header, err := readJPEG(t.Payload(i))
		if err != nil {
			return err
		}
		if i == 0 {
			t.Width, t.Height = header.width, header.height
		}
		if header.width != t.Width || header.height != t.Height {
			return fmt.Errorf("%w: %dx%d, after frames of %dx%d",
				ErrJPEGSize, header.width, header.height, t.Width, t.Height)
		}
	default: // AAC, the only sound in a file
		frame.Key = true
		if frame.Size > maxAACUnit {
			return fmt.Errorf("%w: a unit of AAC of %d bytes, want at most %d", ErrBadStream, frame.Size, maxAACUnit)
		}
	}
	return nil
}

// accessUnit splits a payload of H.264 or H.265 into its NAL units, of which
// there is one or more, none empty: the packers panic otherwise.
func accessUnit(payload []byte) ([][]byte, error) {
	var units h264.AVCC
	if err := units.Unmarshal(payload); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrBadStream, err)
	}
	return units, nil
}

// checkPackets passes each frame of a track through its packer.
func checkPackets(t *Track, standard huffmanTables) error {
	pack, err := newPacker(t, standard)
	if err != nil {
		return fmt.Errorf("packer of %s: %w", t.Codec, err)
	}
	for i := range t.Frames {
		if err := pack(t.Payload(i)); err != nil {
			return fmt.Errorf("frame %d: %w", i, err)
		}
	}
	return nil
}

// newPacker gives what packs the payloads of a track, with the settings its
// stream has, and drops the packets.
func newPacker(t *Track, standard huffmanTables) (func(payload []byte) error, error) {
	switch t.Codec {
	case H264:
		encoder, err := (&format.H264{PayloadTyp: payloadType, PacketizationMode: 1}).CreateEncoder()
		if err != nil {
			return nil, err
		}
		return unitPacker(dropPackets(encoder.Encode)), nil
	case H265:
		encoder, err := (&format.H265{PayloadTyp: payloadType}).CreateEncoder()
		if err != nil {
			return nil, err
		}
		return unitPacker(dropPackets(encoder.Encode)), nil
	case JPEG:
		encoder, err := (&format.MJPEG{}).CreateEncoder()
		if err != nil {
			return nil, err
		}
		pack := dropPackets(encoder.Encode)
		return func(payload []byte) error {
			header, err := readJPEG(payload)
			if err != nil {
				return err
			}
			if err := header.checkHuffman(standard); err != nil {
				return err
			}
			return pack(payload)
		}, nil
	default: // AAC, the only sound in a file. The three lengths: RFC 3640 section 3.3.6.
		encoder, err := (&format.MPEG4Audio{
			PayloadTyp: payloadType, Config: t.AAC, SizeLength: 13, IndexLength: 3, IndexDeltaLength: 3,
		}).CreateEncoder()
		if err != nil {
			return nil, err
		}
		pack := dropPackets(encoder.Encode)
		return func(payload []byte) error { return pack([][]byte{payload}) }, nil
	}
}

// unitPacker makes a packer of access units one of payloads.
func unitPacker(pack func(units [][]byte) error) func(payload []byte) error {
	return func(payload []byte) error {
		units, err := accessUnit(payload)
		if err != nil {
			return err
		}
		return pack(units)
	}
}

// dropPackets keeps of an encoder of gortsplib its error alone.
func dropPackets[In, Packet any](encode func(In) ([]Packet, error)) func(In) error {
	return func(in In) error {
		if _, err := encode(in); err != nil {
			return fmt.Errorf("%w: %w", ErrBadStream, err)
		}
		return nil
	}
}
