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
	"errors"
	"image"
	"image/jpeg"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/bluenviron/gortsplib/v5/pkg/format/rtpmjpeg"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/mpeg4audio"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/mp4/codecs"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/pmp4"
)

// newDir makes a directory whose path holds nothing of the test's name: an
// error echoes the path, which must not pass for what the error says.
func newDir(t testing.TB) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "media")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Error(err)
		}
	})
	return dir
}

// writeFile writes a file of its own directory, and returns its path.
func writeFile(t testing.TB, data []byte) string {
	t.Helper()
	path := filepath.Join(newDir(t), "a.mp4")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// emptyFile writes a file of size zero bytes, which take no room on the disk.
func emptyFile(t testing.TB, size int64) string {
	t.Helper()
	path := writeFile(t, nil)
	if err := os.Truncate(path, size); err != nil {
		t.Fatal(err)
	}
	return path
}

// clipOf is the clip of the user's made of files.
func clipOf(t testing.TB, files ...string) *Clip {
	t.Helper()
	clip, ok := newLibrary(t, map[string][]string{"street": files}).Clip("street")
	if !ok {
		t.Fatal("the clip is not in the library")
	}
	return clip
}

// variants are the tracks of a clip, as "H264 1280x720".
func variants(clip *Clip) []string {
	var all []string
	for _, v := range clip.Video {
		all = append(all, variant(v))
	}
	return all
}

// packets counts the RTP packets of each frame of a track, made as a server
// makes them.
func packets(t testing.TB, track *Track) []int {
	t.Helper()
	var encode func(payload []byte) (int, error)
	switch track.Codec {
	case H264:
		e, err := (&format.H264{PayloadTyp: 96, PacketizationMode: 1}).CreateEncoder()
		if err != nil {
			t.Fatal(err)
		}
		encode = func(b []byte) (int, error) {
			var au h264.AVCC
			if err := au.Unmarshal(b); err != nil {
				return 0, err
			}
			all, err := e.Encode(au)
			return len(all), err
		}
	case H265:
		e, err := (&format.H265{PayloadTyp: 96}).CreateEncoder()
		if err != nil {
			t.Fatal(err)
		}
		encode = func(b []byte) (int, error) {
			var au h264.AVCC
			if err := au.Unmarshal(b); err != nil {
				return 0, err
			}
			all, err := e.Encode(au)
			return len(all), err
		}
	case JPEG:
		e, err := (&format.MJPEG{}).CreateEncoder()
		if err != nil {
			t.Fatal(err)
		}
		encode = func(b []byte) (int, error) { all, err := e.Encode(b); return len(all), err }
	case AAC:
		e, err := (&format.MPEG4Audio{
			PayloadTyp: 96, Config: track.AAC, SizeLength: 13, IndexLength: 3, IndexDeltaLength: 3,
		}).CreateEncoder()
		if err != nil {
			t.Fatal(err)
		}
		encode = func(b []byte) (int, error) { all, err := e.Encode([][]byte{b}); return len(all), err }
	default:
		t.Fatalf("no packer for %s", track.Codec)
	}
	counts := make([]int, len(track.Frames))
	for i := range track.Frames {
		n, err := encode(track.Payload(i))
		if err != nil || n == 0 {
			t.Fatalf("%s, frame %d: %d packets, %v", variant(track), i, n, err)
		}
		counts[i] = n
	}
	return counts
}

func TestBuiltin(t *testing.T) {
	l := newLibrary(t, nil)
	want := []string{"H264 1280x720", "H264 640x360", "H265 640x360", "JPEG 640x360"}
	for _, name := range []string{"bars", "test", "test2"} {
		clip, ok := l.Clip(name)
		if !ok {
			t.Fatalf("there is no clip %s", name)
		}
		if got := variants(clip); !slices.Equal(got, want) {
			t.Fatalf("%s holds %q, want %q", name, got, want)
		}
		if clip.Name != name || clip.Audio != nil || clip.StandInJPEG {
			t.Errorf("%s: name %q, audio %v, stand-in %v", name, clip.Name, clip.Audio != nil, clip.StandInJPEG)
		}
		for _, v := range clip.Video {
			t.Run(name+" "+variant(v), func(t *testing.T) { checkBuiltin(t, v) })
		}
	}
	if _, ok := l.Clip("street"); ok {
		t.Error("there is a clip nobody declared")
	}
}

func checkBuiltin(t *testing.T, v *Track) {
	frames, gop := 250, 25
	if v.Codec == JPEG {
		frames, gop = 100, 1
	}
	if v.Length != 10*time.Second || len(v.Frames) != frames || v.FPS != float64(frames)/10 {
		t.Errorf("%v, %d frames, %v a second", v.Length, len(v.Frames), v.FPS)
	}
	if v.SampleRate != 0 || v.AAC != nil {
		t.Errorf("sound at %d Hz, %v", v.SampleRate, v.AAC)
	}
	// In the order the RTSP server takes them: ITU-T H.264 table 7-1, H.265 table 7-1.
	want := map[Codec][]byte{H264: {7, 8}, H265: {32, 33, 34}}[v.Codec]
	var got []byte
	for _, unit := range v.Params {
		if v.Codec == H264 {
			got = append(got, unit[0]&0x1F)
		} else {
			got = append(got, unit[0]>>1&0x3F)
		}
	}
	if !slices.Equal(got, want) {
		t.Errorf("parameter sets of types %d, want %d", got, want)
	}
	for i, f := range v.Frames {
		if f.Key != (i%gop == 0) {
			t.Fatalf("frame %d: key is %v", i, f.Key)
		}
	}
	largest := slices.MaxFunc(v.Frames, func(a, b Frame) int { return int(a.Size) - int(b.Size) })
	t.Logf("the largest frame has %d bytes; at most %d packets", largest.Size, slices.Max(packets(t, v)))
}

func TestTones(t *testing.T) {
	l := newLibrary(t, nil)
	for _, codec := range []Codec{PCMU, PCMA} {
		tone := l.Tone(codec)
		if tone == nil {
			t.Fatalf("there is no tone in %s", codec)
		}
		if tone.Codec != codec || tone.SampleRate != 8000 || tone.Length != 10*time.Second || len(tone.Frames) != 500 {
			t.Fatalf("%s at %d Hz, %v, %d frames", tone.Codec, tone.SampleRate, tone.Length, len(tone.Frames))
		}
		for i, f := range tone.Frames {
			if len(tone.Payload(i)) != 160 || f.At != time.Duration(i)*20*time.Millisecond || !f.Key {
				t.Fatalf("%s, frame %d: %d bytes, %+v", codec, i, len(tone.Payload(i)), f)
			}
		}
	}
	// 440 Hz crosses zero 880 times a second. The two laws are not each other's.
	if bytes.Equal(l.Tone(PCMU).Payload(0), l.Tone(PCMA).Payload(0)) {
		t.Error("the two laws of G.711 give one tone")
	}

	aac := l.Tone(AAC)
	if aac == nil || aac.AAC == nil {
		t.Fatal("there is no tone in AAC")
	}
	if aac.Codec != AAC || aac.SampleRate != 16000 || aac.AAC.SampleRate != 16000 || aac.AAC.ChannelConfig != 1 {
		t.Errorf("%s at %d Hz, %+v", aac.Codec, aac.SampleRate, aac.AAC)
	}
	if off := (aac.Length - 10*time.Second).Abs(); off > 100*time.Millisecond {
		t.Errorf("the tone in AAC lasts %v", aac.Length)
	}
	if n := slices.Max(packets(t, aac)); n != 1 {
		t.Errorf("a frame of the tone in AAC takes %d packets", n)
	}
	for _, codec := range []Codec{H264, "", "pcmu"} {
		if l.Tone(codec) != nil {
			t.Errorf("there is a tone in %q", codec)
		}
	}
}

func TestEmbeddedSize(t *testing.T) {
	const most = 10 << 20
	total := int64(0)
	for _, pattern := range []string{"clips/*.mp4", "clips/*.ulaw", "clips/*.alaw"} {
		files, err := filepath.Glob(pattern)
		if err != nil || len(files) == 0 {
			t.Fatalf("%s: %d files, %v", pattern, len(files), err)
		}
		for _, file := range files {
			info, err := os.Stat(file)
			if err != nil {
				t.Fatal(err)
			}
			total += info.Size()
		}
	}
	if total >= most {
		t.Errorf("the built-in clips take %d bytes, want under %d", total, most)
	}
}

func TestPayloadIsShared(t *testing.T) {
	first, second := newLibrary(t, nil), newLibrary(t, nil)
	a, _ := first.Clip("bars")
	b, _ := second.Clip("bars")
	for i := range a.Video {
		if &a.Video[i].Payload(0)[0] != &b.Video[i].Payload(0)[0] {
			t.Errorf("%s was copied", variant(a.Video[i]))
		}
	}
	for _, codec := range []Codec{PCMU, PCMA, AAC} {
		if &first.Tone(codec).Payload(0)[0] != &second.Tone(codec).Payload(0)[0] {
			t.Errorf("the tone in %s was copied", codec)
		}
	}
}

// RTP leaves the Huffman tables of a JPEG out, and the viewer takes the
// standard ones. That a frame of bars is the same picture on both sides proves
// its tables to be those, and so fit to compare a user's with.
func TestHuffmanReference(t *testing.T) {
	decode := func(b []byte) *image.YCbCr {
		img, err := jpeg.Decode(bytes.NewReader(b))
		if err != nil {
			t.Fatal(err)
		}
		return img.(*image.YCbCr)
	}
	track := builtinTrack(t, JPEG, 360)
	encoder, err := (&format.MJPEG{}).CreateEncoder()
	if err != nil {
		t.Fatal(err)
	}
	sent, err := encoder.Encode(track.Payload(0))
	if err != nil {
		t.Fatal(err)
	}
	decoder, err := (&format.MJPEG{}).CreateDecoder()
	if err != nil {
		t.Fatal(err)
	}
	var received []byte
	for _, packet := range sent {
		received, err = decoder.Decode(packet)
		if err != nil && !errors.Is(err, rtpmjpeg.ErrMorePacketsNeeded) {
			t.Fatal(err)
		}
	}
	want, got := decode(track.Payload(0)), decode(received)
	if !bytes.Equal(want.Y, got.Y) || !bytes.Equal(want.Cb, got.Cb) || !bytes.Equal(want.Cr, got.Cr) {
		t.Error("the viewer sees another picture: the tables of bars are not the standard ones")
	}
	standard := standardHuffman(t)
	if n := len(standard); n != 4 { // two classes, for luminance and chrominance
		t.Errorf("bars has %d Huffman tables, want 4", n)
	}
	l := newLibrary(t, nil)
	for _, name := range []string{"bars", "test", "test2"} {
		clip, _ := l.Clip(name)
		if err := checkPackets(clip.Video[3], standard); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// standardHuffman is what a user's JPEG is compared with.
func standardHuffman(t testing.TB) huffmanTables {
	t.Helper()
	header, err := readJPEG(builtinTrack(t, JPEG, 360).Payload(0))
	if err != nil {
		t.Fatal(err)
	}
	return header.huffman
}

func TestUserClip(t *testing.T) {
	test, _ := newLibrary(t, nil).Clip("test")
	small := writeFile(t, mp4File(t, take(test.Video[1], 0, 50)))
	large := writeFile(t, mp4File(t, take(test.Video[0], 0, 50)))
	l := newLibrary(t, map[string][]string{"street": {small, large}})
	clip, ok := l.Clip("street")
	if !ok {
		t.Fatal("there is no clip street")
	}
	want := []string{"H264 1280x720", "H264 640x360", "JPEG 640x360"}
	if got := variants(clip); !slices.Equal(got, want) {
		t.Fatalf("it holds %q, want %q", got, want)
	}
	if !clip.StandInJPEG || clip.Audio != nil || clip.Name != "street" {
		t.Errorf("name %q, stand-in %v, audio %v", clip.Name, clip.StandInJPEG, clip.Audio != nil)
	}
	bars, ok := l.Clip("bars")
	if !ok {
		t.Fatal("the built-in clips are gone")
	}
	if got := l.Names(); !slices.Equal(got, []string{"bars", "street", "test", "test2"}) {
		t.Errorf("the clips are %q", got)
	}
	if clip.Video[2] != bars.Video[3] {
		t.Error("its JPEG is not that of bars")
	}
	if v := clip.Video[0]; v.Length != 2*time.Second || v.FPS != 25 || !v.Frames[25].Key || len(v.Params) != 2 {
		t.Errorf("%v, %v frames a second, %d parameter sets", v.Length, v.FPS, len(v.Params))
	}
}

// Codec, then area, then rate: whatever the order of the files.
func TestVideoOrder(t *testing.T) {
	test, _ := newLibrary(t, nil).Clip("test")
	slow := take(test.Video[1], 0, 10)
	setDurations(slow, 100)
	files := []string{
		writeFile(t, mp4File(t, jpegTrack(picture(t, 16, 16), picture(t, 16, 16)))),
		writeFile(t, mp4File(t, jpegTrack(picture(t, 128, 128), picture(t, 128, 128)))),
		writeFile(t, mp4File(t, h264Size(t, take(test.Video[1], 0, 10), 4, 0))),
		writeFile(t, mp4File(t, slow)),
		writeFile(t, mp4File(t, take(test.Video[2], 0, 10))),
		writeFile(t, mp4File(t, take(test.Video[1], 0, 10))),
		writeFile(t, mp4File(t, take(test.Video[0], 0, 10))),
	}
	want := []string{ // the small H.264 is smaller than the H.265 before it, and the JPEG after it
		"H264 1280x720", "H264 640x360", "H264 640x360", "H265 640x360", "H264 64x160", "JPEG 128x128", "JPEG 16x16",
	}
	for range 2 {
		clip := clipOf(t, files...)
		if got := variants(clip); !slices.Equal(got, want) {
			t.Errorf("it holds %q, want %q", got, want)
		}
		if clip.Video[1].FPS != 25 || clip.Video[2].FPS != 10 {
			t.Errorf("the rates of one size are %v then %v, want the higher first", clip.Video[1].FPS, clip.Video[2].FPS)
		}
		if clip.StandInJPEG {
			t.Error("the pattern stands in for a JPEG that is there")
		}
		slices.Reverse(files)
	}
}

func TestJPEGAlone(t *testing.T) {
	clip := clipOf(t, writeFile(t, mp4File(t, jpegTrack(picture(t, 16, 16), picture(t, 16, 16)))))
	if got := variants(clip); !slices.Equal(got, []string{"JPEG 16x16"}) || clip.StandInJPEG {
		t.Errorf("it holds %q, stand-in %v", got, clip.StandInJPEG)
	}
}

// The sound is that of the largest file that has one.
func TestUserAudio(t *testing.T) {
	l := newLibrary(t, nil)
	test, _ := l.Clip("test")
	tone := l.Tone(AAC)
	silent := writeFile(t, mp4File(t, take(test.Video[0], 0, 10)))
	long := writeFile(t, mp4File(t, take(test.Video[1], 0, 10), take(tone, 0, 6)))
	short := writeFile(t, mp4File(t, take(test.Video[2], 0, 10), take(tone, 0, 3)))

	clip := clipOf(t, short, long, silent)
	if clip.Audio == nil || len(clip.Audio.Frames) != 6 {
		t.Fatal("the sound is not that of the second file by size")
	}
	a := clip.Audio
	if a.Codec != AAC || a.SampleRate != 16000 || a.AAC == nil || a.Width != 0 || a.Height != 0 || a.FPS != 0 {
		t.Errorf("%s at %d Hz, %dx%d, %v frames a second", a.Codec, a.SampleRate, a.Width, a.Height, a.FPS)
	}
	if !bytes.Equal(a.Payload(5), tone.Payload(5)) || a.Frames[5].At != 320*time.Millisecond || !a.Frames[5].Key {
		t.Errorf("its last frame is %+v", a.Frames[5])
	}
}

// One file, however many clips name it.
func TestFileIsReadOnce(t *testing.T) {
	file := writeFile(t, mp4File(t, take(builtinTrack(t, H264, 360), 0, 10)))
	l := newLibrary(t, map[string][]string{"a": {file}, "b": {file}})
	a, _ := l.Clip("a")
	b, _ := l.Clip("b")
	if &a.Video[0].Payload(0)[0] != &b.Video[0].Payload(0)[0] {
		t.Error("it is in memory twice")
	}
}

// refused is a set of files that is refused.
type refused struct {
	name  string
	files []string
	want  error
	says  []string // looked for after the clip and the file, which echo the input
}

func refusedRows(t *testing.T) []refused {
	video, hevc := builtinTrack(t, H264, 360), builtinTrack(t, H265, 360)
	tone := newLibrary(t, nil).Tone(AAC)
	dir := newDir(t)
	small := picture(t, 16, 16)

	var rows []refused
	add := func(name string, want error, path string, says ...string) {
		rows = append(rows, refused{name: name, files: []string{path}, want: want, says: says})
	}
	file := func(name string, want error, data []byte, says ...string) {
		add(name, want, writeFile(t, data), says...)
	}
	tracks := func(name string, want error, all []*pmp4.Track, says ...string) {
		file(name, want, mp4File(t, all...), says...)
	}
	video10 := func() *pmp4.Track { return take(video, 0, 10) }
	one := func(track *pmp4.Track) []*pmp4.Track { return []*pmp4.Track{track} }

	// The file itself.
	add("a missing file", ErrUnreadable, filepath.Join(dir, "b.mp4"), "no such file")
	add("a directory", ErrUnreadable, dir, "not a regular file")
	add("over 64 MB", ErrTooLarge, emptyFile(t, 64<<20+1), "64 MB")
	add("just 64 MB, of zeros", ErrBadMP4, emptyFile(t, 64<<20))
	file("no byte", ErrBadMP4, nil)
	file("not an MP4", ErrBadMP4, []byte("GIF89a, or anything else"))
	pieces := fragmented(t, video10())
	moof := bytes.Index(pieces, []byte("moof")) - 4
	file("fragmented", ErrFragmented, pieces, "ffmpeg", "-c copy")
	// ffmpeg -movflags frag_keyframe makes no moof for a clip of one key frame.
	file("fragmented, by its moov alone", ErrFragmented, pieces[:moof], "ffmpeg", "-c copy")
	file("fragmented, by a moof alone", ErrFragmented, pieces[moof:], "ffmpeg", "-c copy")
	long := append([]byte{0, 0, 0, 1, 'f', 'r', 'e', 'e', 0, 0, 0, 0, 0, 0, 0, 20}, 1, 2, 3, 4)
	file("fragmented, after a box with a size of 64 bits", ErrFragmented, slices.Concat(long, pieces[moof:]))
	toTheEnd := slices.Clone(pieces[moof:])
	binary.BigEndian.PutUint32(toTheEnd, 0)
	file("fragmented, by a moof of size 0, up to the end", ErrFragmented, toTheEnd)
	advised := func(words ...string) []string {
		return append(words, "ffmpeg -i in.mp4", "-c copy", "-c:v libx264", "-c:a aac")
	}
	file("two tables of chunks, on which pmp4 panics", ErrBadMP4, twoTablesOfChunks(t), advised(panicked)...)

	// What the file says of its samples.
	noPlace := withTable(t, mp4File(t, video10()), "stsc", table("stsc", 0))
	file("samples in no chunk", ErrBadMP4, withTable(t, noPlace, "stco", table("stco", 0)), "sample")
	pair := mp4File(t, take(video, 0, 2))
	most := uint32(len(pair)) * 3 / 4
	overlap := withTable(t, pair, "stsc", table("stsc", 1, 1, 1, 1))
	overlap = withTable(t, overlap, "stsz", table("stsz", 0, 2, most, most))
	overlap = withTable(t, overlap, "stco", table("stco", 2, 0, 0))
	file("samples that overlap", ErrBadMP4, overlap, "more than the file")

	const bound = 1 << 19 // the most frames in a file
	file("more frames than are read, in two entries", ErrTooLong,
		withTable(t, mp4File(t, video10()), "stts", table("stts", 2, bound/2, 40, bound/2+1, 40)), "524289", "524288")
	file("more frames than are read, in two tracks", ErrTooLong,
		frameCounts(t, mp4File(t, video10(), take(tone, 0, 10)), bound/2, bound/2+1), "524289", "524288")
	file("as many frames as are read, and not there", ErrBadMP4, frameCounts(t, mp4File(t, video10()), bound))

	// What a sample entry is called, and what pmp4 cannot read of one.
	file("a track of time code beside the picture", ErrCodec,
		renamed(t, mp4File(t, video10(), video10()), "avc1", "tmcd"), advised(`"tmcd"`)...)
	file("a picture in an entry that is not known, alone", ErrCodec,
		renamed(t, mp4File(t, video10()), "avc1", "avc3"), advised(`"avc3"`)...)
	file("an entry with a name that would spoil the log", ErrCodec,
		renamed(t, mp4File(t, video10()), "avc1", "\x1b[2\n"), advised(`"\x1b[2\n"`)...)
	file("a sound described where only QuickTime looks", ErrBadMP4,
		renamed(t, mp4File(t, video10(), take(tone, 0, 10)), "esds", "wave"), advised()...)

	// What the tracks are.
	accepted := []string{"H.264", "H.265", "MJPEG", "AAC"}
	vp9 := video10()
	vp9.Codec = &codecs.VP9{Width: 640, Height: 360, BitDepth: 8}
	tracks("VP9", ErrCodec, one(vp9), advised(append(accepted, `"vp09"`)...)...)
	opus := take(tone, 0, 10)
	opus.Codec = &codecs.Opus{ChannelCount: 1}
	tracks("Opus", ErrCodec, []*pmp4.Track{video10(), opus}, advised(append(accepted, `"Opus"`)...)...)
	mp3 := take(tone, 0, 10)
	mp3.Codec = &codecs.MPEG1Audio{SampleRate: 48000, ChannelCount: 2} // in an mp4a too
	tracks("MP3", ErrCodec, []*pmp4.Track{video10(), mp3}, advised(append(accepted, "MPEG1Audio")...)...)
	tracks("two pictures", ErrCodec, []*pmp4.Track{video10(), video10()}, advised("second video")...)
	tracks("two sounds", ErrCodec,
		[]*pmp4.Track{video10(), take(tone, 0, 10), take(tone, 0, 10)}, advised("second audio")...)
	tracks("sound alone", ErrCodec, one(take(tone, 0, 10)), "no video")

	// AAC of another kind than LC with 1 to 7 as its channels, which the SDP
	// would describe wrongly.
	stereo := mpeg4audio.AudioSpecificConfig{Type: 2, SampleRate: 48000, ChannelConfig: 2, ChannelCount: 2}
	unlaid := mp4File(t, video10(), aacTrack(t, stereo))
	unlaid[configAt(t, unlaid, stereo)+1] &^= 0x78 // the channels: ISO/IEC 14496-3 section 1.6.2.1
	file("AAC of channels laid out by its stream", ErrCodec, unlaid, "channel", "-c:a aac -ac 2")
	ltp := mpeg4audio.AudioSpecificConfig{Type: 4, SampleRate: 48000, ChannelConfig: 2, ChannelCount: 2}
	untold := mp4File(t, video10(), aacTrack(t, ltp))
	untold[configAt(t, untold, ltp)-5] = 0x14 // the tag of its descriptor, before a size of four bytes
	file("AAC of a configuration under another tag", ErrBadMP4, untold, advised()...)
	for name, bad := range map[string]struct {
		config mpeg4audio.AudioSpecificConfig
		says   string
	}{
		"SBR": {mpeg4audio.AudioSpecificConfig{
			Type: 2, SampleRate: 22050, ChannelConfig: 2, ChannelCount: 2, ExtensionType: 5, ExtensionSampleRate: 44100,
		}, "HE-AAC"},
		"PS": {mpeg4audio.AudioSpecificConfig{
			Type: 2, SampleRate: 22050, ChannelConfig: 1, ChannelCount: 1, ExtensionType: 29, ExtensionSampleRate: 44100,
		}, "HE-AAC"},
		"another object type": {ltp, "object type: 4"},
	} {
		tracks("AAC of "+name, ErrCodec, []*pmp4.Track{video10(), aacTrack(t, bad.config)}, bad.says, "-c:a aac -ac 2")
	}

	// Order and times.
	reordered := video10()
	reordered.Samples[3].PTSOffset = 40
	tracks("B-frames", ErrBFrames, one(reordered), "-bf 0")
	midway := take(video, 5, 20)
	for _, s := range midway.Samples {
		s.IsNonSyncSample = false // as the file would have it
	}
	tracks("H.264 from between two key frames", ErrNoKeyFrame, one(midway))
	tracks("H.265 from between two key frames", ErrNoKeyFrame, one(take(hevc, 5, 20)))
	tracks("one picture", ErrTooShort, one(take(video, 0, 1)), "1 frame")
	tracks("no duration", ErrTooShort, one(setDurations(video10(), 0)))
	tracks("over 240 frames a second", ErrTooShort, one(setDurations(video10(), 4)), "240")
	lasting := func(track *pmp4.Track, scale, others, duration uint32, frames ...int) *pmp4.Track {
		track.TimeScale = scale
		setDurations(track, others)
		for _, i := range frames {
			track.Samples[i].Duration = duration
		}
		return track
	}
	tracks("a last picture of no duration", ErrTooShort,
		one(lasting(video10(), 1000, 40, 0, 9)), "frame 9", "0s", "1ms", "-r 25")
	tracks("a burst of pictures of no duration", ErrTooShort,
		one(lasting(video10(), 1000, 40, 0, 4, 5, 6)), "frame 4", "0s", "1ms", "-r 25")
	tracks("a picture of less than a millisecond", ErrTooShort,
		one(lasting(video10(), 4000, 160, 3, 4)), "frame 4", "750µs", "1ms", "-r 25")
	tracks("a unit of sound of no duration", ErrTooShort,
		[]*pmp4.Track{video10(), lasting(take(tone, 0, 10), 1000, 64, 0, 4)}, "audio", "frame 4", "0s")
	tracks("a unit of sound that rounds to no duration", ErrTooShort,
		[]*pmp4.Track{video10(), lasting(take(tone, 0, 10), 4e9, 256e6, 1, 4)}, "audio", "frame 4", "0s")
	tracks("one unit of sound", ErrTooShort, []*pmp4.Track{video10(), take(tone, 0, 1)}, "1 frame")
	tracks("sound of no duration", ErrTooShort,
		[]*pmp4.Track{video10(), setDurations(take(tone, 0, 10), 0)})
	endless := setDurations(video10(), math.MaxUint32)
	endless.TimeScale = 1
	tracks("136 years a frame, more than a Duration holds", ErrTooLong, one(endless))
	day := setDurations(video10(), 8641*fixtureScale)
	tracks("a day and ten seconds", ErrTooLong, one(day))
	tracks("a day to the second", ErrTooLong, one(setDurations(video10(), 8640*fixtureScale)))

	// Pictures.
	tracks("H.264 cropped to less than nothing", ErrBadStream, one(h264Size(t, video10(), 1, 9)), "SPS")
	tracks("H.264 cropped to nothing", ErrBadStream, one(h264Size(t, video10(), 1, 8)), "SPS")
	for name, bad := range map[string][]byte{
		"wider than 2040":     picture(t, 2048, 16),
		"higher than 2040":    picture(t, 16, 2048),
		"width not in 8":      picture(t, 20, 16),
		"height not in 8":     picture(t, 16, 20),
		"no width in its SOF": withSegment(t, small, 0xC0, func(s []byte) []byte { s[7], s[8] = 0, 0; return s }),
	} {
		tracks("a JPEG "+name, ErrJPEGSize, one(jpegTrack(bad, bad)), "2040", "multiple of 8")
	}
	tracks("JPEGs of two sizes", ErrJPEGSize, one(jpegTrack(small, picture(t, 32, 16))), "16x16", "32x16")

	huffman := withSegment(t, small, 0xC4, func(s []byte) []byte {
		s[len(s)-1], s[len(s)-2] = s[len(s)-2], s[len(s)-1]
		return s
	})
	tracks("a JPEG with Huffman tables of its own", ErrBadStream, one(jpegTrack(small, huffman)), "-huffman default")

	edit := func(marker byte, change func([]byte) []byte) []byte { return withSegment(t, small, marker, change) }
	sos := bytes.Index(small, []byte{0xFF, 0xDA})
	for _, bad := range []struct {
		name  string
		bytes []byte
		says  string
	}{
		{"of one byte", []byte{0xFF}, "start"},
		{"with no start", small[2:], "start"},
		{"with no scan", small[:sos], "ends"},
		{"that is progressive", edit(0xC0, func(s []byte) []byte { s[1] = 0xC2; return s }), "progressive"},
		{"with a segment RTP has no place for", edit(0xC0, func(s []byte) []byte {
			return append(segment(0xEE, make([]byte, 12)...), s...)
		}), "0xFFEE"},
		{"with a segment longer than the frame", edit(0xDA, func(s []byte) []byte {
			return slices.Concat([]byte{0xFF, 0xFE, 0xFF, 0xFF}, s)
		}), "length"},
		{"with a segment shorter than its length", edit(0xDA, func(s []byte) []byte {
			return slices.Concat([]byte{0xFF, 0xFE, 0, 1}, s)
		}), "length"},
		{"with no marker where one is due", edit(0xDA, func(s []byte) []byte {
			return slices.Concat([]byte{0, 0xFE, 0, 2}, s)
		}), "marker"},
		{"with its scan before its size", edit(0xC0, func([]byte) []byte { return nil }), "SOF0"},
		{"with nothing in its scan", small[:sos+14], "empty"},
		{"with half a Huffman table", edit(0xC4, func(s []byte) []byte {
			return segment(0xC4, s[4:40]...)
		}), "Huffman"},
		{"with a Huffman table of ten bytes", edit(0xC4, func(s []byte) []byte {
			return segment(0xC4, s[4:14]...)
		}), "Huffman"},
		{"with 4:4:4 colours", edit(0xC0, func(s []byte) []byte { s[11] = 0x11; return s }), "-pix_fmt yuvj420p"},
		{"whose luminance takes the tables of the colours", edit(0xDA, func(s []byte) []byte {
			s[6] = 0x11
			return s
		}), "Huffman"},
		{"whose Cb takes the tables of the luminance", edit(0xDA, func(s []byte) []byte {
			s[8] = 0
			return s
		}), "Huffman"},
		{"whose Cr takes the tables of the luminance", edit(0xDA, func(s []byte) []byte {
			s[10] = 0
			return s
		}), "Huffman"},
		{"over 8 MB", append(slices.Clone(small), make([]byte, 8<<20)...), "bytes"},
		// Nothing but the packer looks for it.
		{"with a quantization table missing", edit(0xC0, func(s []byte) []byte {
			s[12] = 3
			return s
		}), "quantization table 3"},
	} {
		tracks("a JPEG "+bad.name, ErrBadStream, one(jpegTrack(small, bad.bytes)), "frame 1", bad.says)
	}

	// The other streams.
	broken := setPayloads(t, video10(), func(i int, b []byte) []byte { return b[:len(b)-min(i, 1)] })
	tracks("an H.264 unit cut short", ErrBadStream, one(broken), "frame 1", "invalid length")
	empty := setPayloads(t, video10(), func(i int, b []byte) []byte {
		if i == 1 {
			return make([]byte, 8) // two units of no length
		}
		return b
	})
	tracks("a frame of empty units", ErrBadStream, one(empty), "frame 1")
	sliced := setPayloads(t, video10(), func(i int, b []byte) []byte {
		if i == 1 {
			return bytes.Repeat([]byte{0, 0, 0, 1, 0x41}, 60)
		}
		return b
	})
	tracks("a frame of sixty slices", ErrBadStream, one(sliced), advised("frame 1", "60")...)
	stub := setPayloads(t, take(hevc, 0, 10), func(i int, b []byte) []byte {
		if i == 1 {
			b = append(b, 0, 0, 0, 1, 0x40) // nothing but the packer looks for it
		}
		return b
	})
	tracks("an H.265 unit of one byte", ErrBadStream, one(stub), "frame 1", "NALU")
	wide := setPayloads(t, take(tone, 0, 3), func(int, []byte) []byte { return make([]byte, 8192) })
	tracks("a unit of AAC over 13 bits", ErrBadStream, []*pmp4.Track{video10(), wide}, "8191")

	// The set.
	good := writeFile(t, mp4File(t, video10()))
	same := writeFile(t, mp4File(t, take(video, 0, 20)))
	rows = append(rows,
		refused{name: "no file", files: []string{}, want: ErrBadClip, says: []string{"no file"}},
		refused{name: "null", files: nil, want: ErrBadClip, says: []string{"no file"}},
		refused{name: "an empty path", files: []string{good, ""}, want: ErrBadClip, says: []string{"empty path"}},
		refused{name: "two files of one variant", files: []string{good, same}, want: ErrBadClip,
			says: []string{"H264 640x360", good, same}},
	)
	return rows
}

func TestLoadRefuses(t *testing.T) {
	for _, tc := range refusedRows(t) {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := NewLibrary(map[string][]string{"street": tc.files})
			if !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
			said, ok := strings.CutPrefix(err.Error(), `clip "street": `)
			if !ok {
				t.Fatalf("%q does not name the clip", err)
			}
			if len(tc.files) == 1 {
				if said, ok = strings.CutPrefix(said, strconv.Quote(tc.files[0])+": "); !ok {
					t.Fatalf("%q does not name the file", err)
				}
			}
			for _, word := range tc.says {
				if !strings.Contains(said, word) {
					t.Errorf("%q does not say %q", said, word)
				}
			}
		})
	}
}

// The cause is kept, for who wants to tell a missing file from another fault.
func TestMissingFile(t *testing.T) {
	_, err := NewLibrary(map[string][]string{"street": {filepath.Join(newDir(t), "b.mp4")}})
	if !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("%v does not wrap fs.ErrNotExist", err)
	}
}

func TestRefusedNames(t *testing.T) {
	good := writeFile(t, mp4File(t, take(builtinTrack(t, H264, 360), 0, 10)))
	for _, name := range []string{"", "bars", "test", "test2"} {
		if _, err := NewLibrary(map[string][]string{name: {good}}); !errors.Is(err, ErrBadClip) {
			t.Errorf("a clip named %q: got %v, want %v", name, err, ErrBadClip)
		}
	}
	if _, ok := newLibrary(t, map[string][]string{"Bars": {good}}).Clip("Bars"); !ok {
		t.Error("a clip whose name is not exactly a built-in one is refused")
	}
}

// The same mistakes give the same message, whatever the order of a map.
func TestFirstErrorIsStable(t *testing.T) {
	for range 5 {
		_, err := NewLibrary(map[string][]string{"d": nil, "c": nil, "b": nil, "a": nil})
		if err == nil || !strings.HasPrefix(err.Error(), `clip "a": `) {
			t.Fatalf("got %v, want the error of the clip a", err)
		}
	}
}

func TestRelativePath(t *testing.T) {
	file := writeFile(t, mp4File(t, take(builtinTrack(t, H264, 360), 0, 10)))
	t.Chdir(filepath.Dir(file))
	clipOf(t, filepath.Base(file))
}
