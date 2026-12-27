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
	"bytes"
	"encoding/binary"
	"image"
	"image/jpeg"
	"math"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bluenviron/mediacommon/v2/pkg/codecs/mpeg4audio"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4/seekablebuffer"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/mp4/codecs"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/pmp4"
)

// builtinTrack is a track of the built-in clip bars, the source of the fixtures.
func builtinTrack(t testing.TB, codec Codec, height int) *Track {
	t.Helper()
	clip, ok := newLibrary(t, nil).Clip("bars")
	if !ok {
		t.Fatal("there is no clip bars")
	}
	for _, track := range clip.Video {
		if track.Codec == codec && track.Height == height {
			return track
		}
	}
	t.Fatalf("bars has no %s of %d lines", codec, height)
	return nil
}

func newLibrary(t testing.TB, user map[string][]string) *Library {
	t.Helper()
	l, err := NewLibrary(user)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// fixtureScale is the timescale of the fixtures: milliseconds, which the
// frames of every built-in clip last a whole number of.
const fixtureScale = 1000

// take gives the frames from first to last, not included, of a track.
func take(track *Track, first, last int) *pmp4.Track {
	out := &pmp4.Track{TimeScale: fixtureScale}
	switch track.Codec {
	case H264:
		out.Codec = &codecs.H264{SPS: track.Params[0], PPS: track.Params[1]}
	case H265:
		out.Codec = &codecs.H265{VPS: track.Params[0], SPS: track.Params[1], PPS: track.Params[2]}
	case JPEG:
		out.Codec = &codecs.MJPEG{Width: track.Width, Height: track.Height}
	case AAC:
		out.Codec = &codecs.MPEG4Audio{Config: *track.AAC}
	}
	each := uint32(track.Frames[1].At / time.Millisecond)
	for i := first; i < last; i++ {
		s := sample(track.Payload(i), each)
		s.IsNonSyncSample = !track.Frames[i].Key
		out.Samples = append(out.Samples, s)
	}
	return out
}

func sample(payload []byte, duration uint32) *pmp4.Sample {
	return &pmp4.Sample{
		Duration:    duration,
		PayloadSize: uint32(len(payload)),
		GetPayload:  func() ([]byte, error) { return payload, nil },
	}
}

// payload is what sample was given.
func payload(t testing.TB, s *pmp4.Sample) []byte {
	t.Helper()
	b, err := s.GetPayload()
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// setPayloads gives track the payloads change makes of its own.
func setPayloads(t testing.TB, track *pmp4.Track, change func(i int, payload []byte) []byte) *pmp4.Track {
	t.Helper()
	for i, s := range track.Samples {
		track.Samples[i] = sample(change(i, slices.Clone(payload(t, s))), s.Duration)
	}
	return track
}

// setDurations gives every frame of track one duration.
func setDurations(track *pmp4.Track, duration uint32) *pmp4.Track {
	for _, s := range track.Samples {
		s.Duration = duration
	}
	return track
}

// mp4File is the MP4 file of tracks.
func mp4File(t testing.TB, tracks ...*pmp4.Track) []byte {
	t.Helper()
	for i, track := range tracks {
		track.ID = i + 1
	}
	var buf bytes.Buffer
	if err := (pmp4.Presentation{Tracks: tracks}).Marshal(&buf); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// fragmented is a fragmented MP4 file of the samples of track.
func fragmented(t testing.TB, track *pmp4.Track) []byte {
	t.Helper()
	part := &fmp4.PartTrack{ID: 1}
	for _, s := range track.Samples {
		part.Samples = append(part.Samples, &fmp4.Sample{
			Duration: s.Duration, IsNonSyncSample: s.IsNonSyncSample, Payload: payload(t, s),
		})
	}
	var init, fragment seekablebuffer.Buffer
	header := fmp4.Init{Tracks: []*fmp4.InitTrack{{ID: 1, TimeScale: track.TimeScale, Codec: track.Codec}}}
	if err := header.Marshal(&init); err != nil {
		t.Fatal(err)
	}
	if err := (fmp4.Part{Tracks: []*fmp4.PartTrack{part}}).Marshal(&fragment); err != nil {
		t.Fatal(err)
	}
	return slices.Concat(init.Bytes(), fragment.Bytes())
}

// table is a box of the table of samples: its version and flags, then values.
func table(name string, values ...uint32) []byte {
	box := binary.BigEndian.AppendUint32(nil, uint32(12+4*len(values)))
	box = append(box, name...)
	box = append(box, 0, 0, 0, 0)
	for _, v := range values {
		box = binary.BigEndian.AppendUint32(box, v)
	}
	return box
}

// withTable gives file, of a single track, with boxes in the place of its box
// called name, and the size of each box around it set right.
func withTable(t testing.TB, file []byte, name string, boxes ...[]byte) []byte {
	t.Helper()
	start := func(file []byte, name string) int {
		i := bytes.Index(file, []byte(name))
		if i < 4 {
			t.Fatalf("there is no box %q", name)
		}
		return i - 4
	}
	at := start(file, name)
	end := at + int(binary.BigEndian.Uint32(file[at:]))
	with := slices.Concat(boxes...)
	out := slices.Concat(file[:at], with, file[end:])
	for _, parent := range []string{"moov", "trak", "mdia", "minf", "stbl"} {
		size := out[start(out, parent):]
		binary.BigEndian.PutUint32(size, binary.BigEndian.Uint32(size)+uint32(len(with)-(end-at)))
	}
	return out
}

// renamed gives file with another name for the last of its boxes called old.
func renamed(t testing.TB, file []byte, old, name string) []byte {
	t.Helper()
	at := bytes.LastIndex(file, []byte(old))
	if at < 0 || len(name) != len(old) {
		t.Fatalf("cannot call a box %q in the place of %q", name, old)
	}
	return slices.Concat(file[:at], []byte(name), file[at+len(old):])
}

// frameCounts gives file with other numbers of frames, one for each track, in
// tables that keep their one entry: ISO/IEC 14496-12 section 8.6.1.2.
func frameCounts(t testing.TB, file []byte, counts ...uint32) []byte {
	t.Helper()
	file, at := slices.Clone(file), 0
	for _, n := range counts {
		next := bytes.Index(file[at:], []byte("stts"))
		if next < 0 {
			t.Fatal("there are more counts than tracks")
		}
		at += next + 12 // the name, its version and flags, how many entries there are
		binary.BigEndian.PutUint32(file[at:], n)
	}
	return file
}

// aacTrack is the units of the tone, declared to be of another configuration.
func aacTrack(t testing.TB, config mpeg4audio.AudioSpecificConfig) *pmp4.Track {
	t.Helper()
	track := take(newLibrary(t, nil).Tone(AAC), 0, 10)
	track.Codec = &codecs.MPEG4Audio{Config: config}
	return track
}

// configAt is where file, with a track of AAC, holds its configuration.
func configAt(t testing.TB, file []byte, config mpeg4audio.AudioSpecificConfig) int {
	t.Helper()
	b, err := config.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	at := bytes.Index(file, []byte("esds"))
	if at < 0 || !bytes.Contains(file[at:], b) {
		t.Fatal("the configuration is not there")
	}
	return at + bytes.Index(file[at:], b)
}

// picture is a grey JPEG as Go writes it: 4:2:0, with the standard Huffman
// tables.
func picture(t testing.TB, width, height int) []byte {
	t.Helper()
	img := image.NewYCbCr(image.Rect(0, 0, width, height), image.YCbCrSubsampleRatio420)
	for i := range img.Y {
		img.Y[i] = byte(i)
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, nil); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// jpegTrack is a track of the pictures given, ten a second.
func jpegTrack(pictures ...[]byte) *pmp4.Track {
	track := &pmp4.Track{TimeScale: fixtureScale, Codec: &codecs.MJPEG{Width: 16, Height: 16}}
	for _, p := range pictures {
		track.Samples = append(track.Samples, sample(p, 100))
	}
	return track
}

// segment is a segment of a JPEG.
func segment(marker byte, body ...byte) []byte {
	head := binary.BigEndian.AppendUint16([]byte{0xFF, marker}, uint16(2+len(body)))
	return append(head, body...)
}

// withSegment gives a JPEG with what change makes of its segment of a marker,
// which it holds once.
func withSegment(t testing.TB, picture []byte, marker byte, change func([]byte) []byte) []byte {
	t.Helper()
	at := bytes.Index(picture, []byte{0xFF, marker})
	if at < 0 {
		t.Fatalf("there is no segment 0x%X", marker)
	}
	end := at + 2 + int(binary.BigEndian.Uint16(picture[at+2:]))
	return slices.Concat(picture[:at], change(slices.Clone(picture[at:end])), picture[end:])
}

// h264Size is an H.264 track whose SPS declares width macroblocks, less crop
// times two pixels. ITU-T H.264 section 7.3.2.1.1.
func h264Size(t testing.TB, track *pmp4.Track, width, crop int) *pmp4.Track {
	t.Helper()
	golomb := func(v int) string { // section 9.1
		s := strconv.FormatInt(int64(v+1), 2)
		return strings.Repeat("0", len(s)-1) + s
	}
	bits := golomb(0) + golomb(0) + golomb(2) + golomb(1) + "0" +
		golomb(width-1) + golomb(9) + "11" +
		"1" + golomb(0) + golomb(crop) + golomb(0) + golomb(0) +
		"0" + "1"
	sps := []byte{0x67, 66, 0, 30} // the unit's type, then the profile and the level
	for len(bits) > 0 {
		n := min(8, len(bits))
		b, err := strconv.ParseUint(bits[:n]+strings.Repeat("0", 8-n), 2, 8)
		if err != nil {
			t.Fatal(err)
		}
		sps, bits = append(sps, byte(b)), bits[n:]
	}
	track.Codec = &codecs.H264{SPS: sps, PPS: track.Codec.(*codecs.H264).PPS}
	return track
}

// A frame of a user's file is, to the byte, the sample the file was made of,
// whose place pmp4 does not tell. The samples of two tracks are interleaved.
func TestPayload(t *testing.T) {
	tone := newLibrary(t, nil).Tone(AAC)
	for _, codec := range []Codec{H264, H265, JPEG} {
		t.Run(string(codec), func(t *testing.T) {
			video := builtinTrack(t, codec, 360)
			clip := clipOf(t, writeFile(t, mp4File(t, take(video, 0, 30), take(tone, 0, 20))))
			checkPayloads(t, clip.Video[0], video, 30)
			checkPayloads(t, clip.Audio, tone, 20)
		})
	}
}

// checkPayloads compares the frames of a track with the n first of its source.
func checkPayloads(t *testing.T, got, source *Track, n int) {
	t.Helper()
	if len(got.Frames) != n {
		t.Fatalf("%s: %d frames, want %d", got.Codec, len(got.Frames), n)
	}
	for i := range got.Frames {
		p := got.Payload(i)
		if !bytes.Equal(p, source.Payload(i)) {
			t.Fatalf("%s: frame %d is not what the file was made of", got.Codec, i)
		}
		if cap(p) != len(p) {
			t.Fatalf("%s: frame %d: an append would write into the next one", got.Codec, i)
		}
	}
}

// A frame is as far as the file says, however many come before it: at 30000/1001
// a second, adding rounded durations is off by a third of a nanosecond a frame.
func TestFrameTimes(t *testing.T) {
	track := take(builtinTrack(t, H264, 360), 0, 250)
	track.TimeScale = 30000
	got := clipOf(t, writeFile(t, mp4File(t, setDurations(track, 1001)))).Video[0]
	at := func(i int64) time.Duration { return time.Duration(i * 1001 * int64(time.Second) / 30000) }
	for i, f := range got.Frames {
		if f.At != at(int64(i)) {
			t.Fatalf("frame %d is at %d ns, want %d", i, f.At, at(int64(i)))
		}
	}
	if got.Length != at(250) {
		t.Errorf("it lasts %d ns, want %d", got.Length, at(250))
	}
	if math.Abs(got.FPS-30000.0/1001) > 1e-6 {
		t.Errorf("%v frames a second, want 29.97", got.FPS)
	}
}

// The payload tells a key frame, and not the file, which without its table
// declares every frame one.
func TestKeyFrames(t *testing.T) {
	for _, codec := range []Codec{H264, H265} {
		t.Run(string(codec), func(t *testing.T) {
			track := take(builtinTrack(t, codec, 360), 0, 60)
			for _, s := range track.Samples {
				s.IsNonSyncSample = false
			}
			got := clipOf(t, writeFile(t, mp4File(t, track))).Video[0]
			for i, f := range got.Frames {
				if want := i%25 == 0; f.Key != want {
					t.Errorf("frame %d: key is %v, want %v", i, f.Key, want)
				}
			}
		})
	}
}

// What stands beside a refused file, and is accepted.
func TestLoadAccepts(t *testing.T) {
	video := builtinTrack(t, H264, 360)
	late := take(video, 0, 10)
	for _, s := range late.Samples {
		s.PTSOffset = 80 // the same for all: no B-frame, a late start
	}
	bare := picture(t, 16, 16)
	bare = withSegment(t, bare, 0xC4, func([]byte) []byte { return nil })
	tone := newLibrary(t, nil).Tone(AAC)
	aac := take(tone, 0, 4)
	beforeScan := func(segment []byte) *pmp4.Track {
		p := withSegment(t, picture(t, 16, 16), 0xDA, func(scan []byte) []byte { return append(segment, scan...) })
		return jpegTrack(p, p)
	}
	uneven := take(video, 0, 10)
	uneven.TimeScale = 600
	for i, s := range uneven.Samples {
		s.Duration = 2 + uint32(i%2)
	}
	brief := take(video, 0, 10)
	brief.Samples[4].Duration = 1
	cut := take(tone, 0, 10)
	cut.Samples[9].Duration = 1

	for _, tc := range []struct {
		name string
		file []byte
	}{
		{"H.265 in an hev1", renamed(t, mp4File(t, take(builtinTrack(t, H265, 360), 0, 10)), "hvc1", "hev1")},
		{"one offset for every frame", mp4File(t, late)},
		{"a JPEG without Huffman tables: the standard ones", mp4File(t, jpegTrack(bare, bare))},
		{"the largest JPEG", mp4File(t, jpegTrack(picture(t, 2040, 16), picture(t, 2040, 16)))},
		{"240 frames a second", mp4File(t, func() *pmp4.Track {
			track := setDurations(take(video, 0, 10), 1)
			track.TimeScale = 240
			return track
		}())},
		{"the largest unit of AAC", mp4File(t, take(video, 0, 10),
			setPayloads(t, aac, func(int, []byte) []byte { return make([]byte, 8191) }))},
		{"240 frames a second of 2 and 3 units of 600", mp4File(t, uneven)},
		{"a picture of a millisecond", mp4File(t, brief)},
		{"a last unit of sound of one tick", mp4File(t, take(video, 0, 10), cut)},
		{"AAC of 7.1 channels", mp4File(t, take(video, 0, 10), aacTrack(t, mpeg4audio.AudioSpecificConfig{
			Type: mpeg4audio.ObjectTypeAACLC, SampleRate: 48000, ChannelConfig: 7, ChannelCount: 8,
		}))},
		{"a JPEG with a restart interval", mp4File(t, beforeScan(segment(0xDD, 0, 1)))},
		{"a JPEG with an APP1", mp4File(t, beforeScan(segment(0xE1, []byte("Exif\x00\x00")...)))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clipOf(t, writeFile(t, tc.file))
		})
	}
}

func TestFrameAt(t *testing.T) {
	video := builtinTrack(t, H264, 360) // 250 frames of 40 ms
	for _, tc := range []struct {
		d    time.Duration
		want int
	}{
		{0, 0},
		{40*time.Millisecond - 1, 0},
		{40 * time.Millisecond, 1},
		{video.Length - 1, 249},
		{video.Length, 0},
		{3*video.Length + video.Length/2, 125},
		{-1, 249},
		{-video.Length, 0},
		{-3*video.Length - video.Length/2, 125},
	} {
		if got := video.FrameAt(tc.d); got != tc.want {
			t.Errorf("at %v: frame %d, want %d", tc.d, got, tc.want)
		}
	}
}

func TestNextKey(t *testing.T) {
	video := builtinTrack(t, H264, 360)
	single := clipOf(t, writeFile(t, mp4File(t, take(video, 0, 10)))).Video[0]
	for _, tc := range []struct {
		name    string
		track   *Track
		i, want int
	}{
		{"after a key frame", video, 0, 25},
		{"just before one", video, 24, 25},
		{"after the last one", video, 225, 0},
		{"the last frame", video, 249, 0},
		{"a single key frame, from itself", single, 0, 0},
		{"a single key frame, from another", single, 5, 0},
	} {
		if got := tc.track.NextKey(tc.i); got != tc.want {
			t.Errorf("%s: NextKey(%d) is %d, want %d", tc.name, tc.i, got, tc.want)
		}
	}
}

// FuzzLoad gives any bytes to all that a user's file goes through, the packers
// included. Nothing may panic, but for pmp4, and what is accepted can be played.
func FuzzLoad(f *testing.F) {
	tone := newLibrary(f, nil).Tone(AAC)
	small := picture(f, 16, 16)
	video := builtinTrack(f, H264, 360)
	stopped := take(video, 0, 3)
	stopped.Samples[2].Duration = 0
	for _, seed := range [][]byte{
		mp4File(f, take(video, 0, 3), take(tone, 0, 2)),
		mp4File(f, stopped),
		mp4File(f, take(video, 0, 3), aacTrack(f, mpeg4audio.AudioSpecificConfig{
			Type: 4, SampleRate: 48000, ChannelConfig: 2,
		})),
		mp4File(f, take(builtinTrack(f, H265, 360), 0, 3)),
		mp4File(f, jpegTrack(small, small)),
		fragmented(f, jpegTrack(small, small)),
		twoTablesOfChunks(f),
		{},
	} {
		f.Add(seed)
	}
	reference := standardHuffman(f)

	f.Fuzz(func(t *testing.T, data []byte) {
		got, err := loadMP4(data, reference)
		if err != nil {
			if strings.Contains(err.Error(), panicked) && !pmp4Panics(t, data) {
				t.Fatal(err)
			}
			return
		}
		for _, track := range []*Track{got.video, got.audio} {
			if track == nil {
				continue
			}
			for i, frame := range track.Frames {
				if len(track.Payload(i)) == 0 {
					t.Fatalf("frame %d is empty", i)
				}
				if at := track.FrameAt(frame.At); at != i {
					t.Fatalf("at %v: frame %d, want %d", frame.At, at, i)
				}
			}
			if next := track.NextKey(0); !track.Frames[next].Key {
				t.Fatalf("frame %d is not a key frame", next)
			}
		}
		if got.video == nil || got.video.Width <= 0 || got.video.Height <= 0 {
			t.Fatal("it was accepted with no picture")
		}
	})
}

// pmp4Panics tells whether pmp4 alone panics on data, with none of our code.
func pmp4Panics(t *testing.T, data []byte) (panics bool) {
	defer func() { panics = recover() != nil }()
	var file pmp4.Presentation
	t.Logf("pmp4 alone returns: %v", file.Unmarshal(bytes.NewReader(data)))
	return false
}

// twoTablesOfChunks is a file that makes pmp4 panic: it adds the chunks of a
// second stsc box to those of the first, and so counts more samples than there
// are sizes.
func twoTablesOfChunks(t testing.TB) []byte {
	t.Helper()
	small := picture(t, 16, 16)
	file := mp4File(t, jpegTrack(small, small))
	stsc := table("stsc", 1, 1, 2, 1) // one entry: from chunk 1 on, two samples each
	file = withTable(t, file, "stsc", stsc, stsc)
	return withTable(t, file, "stco", table("stco", 2, 0, 0))
}
