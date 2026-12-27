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
	"cmp"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"slices"

	"github.com/ontavu/cams-go-utils/utils"
)

// What NewLibrary refuses a clip of the user's with.
const (
	ErrBadClip    = utils.ConstError("bad clip")
	ErrUnreadable = utils.ConstError("cannot read the file")
	ErrTooLarge   = utils.ConstError("file too large")
	ErrBadMP4     = utils.ConstError("bad MP4 file")
	ErrFragmented = utils.ConstError("fragmented MP4 file")
	ErrCodec      = utils.ConstError("unsupported codec")
	ErrBFrames    = utils.ConstError("the video has B-frames")
	ErrNoKeyFrame = utils.ConstError("the video does not start on a key frame")
	ErrTooShort   = utils.ConstError("too short to be played in a loop")
	ErrTooLong    = utils.ConstError("too long to be played in a loop")
	ErrJPEGSize   = utils.ConstError("MJPEG of a size that RTP cannot carry")
	ErrBadStream  = utils.ConstError("cannot be streamed")
)

// maxFileSize bounds a file of the user's, which is held in memory.
const maxFileSize = 64 << 20

// acceptedCodecs is what an error says that a file may hold.
const acceptedCodecs = "one video track, H.264, H.265 or MJPEG, and at most one audio track, AAC"

// What an error says to do with a file that is refused for what it is made of.
const (
	// rewrite keeps one picture and one sound, without the tracks that ffmpeg
	// makes of subtitles, chapters and time codes. What a copy cannot change, such
	// as the codec or the number of slices, takes the second command.
	rewrite = "rewrite it with ffmpeg -i in.mp4 -sn -map_chapters -1 -write_tmcd 0 -c copy out.mp4, " +
		"or, if that is refused too, " +
		"with -c:v libx264 -pix_fmt yuv420p -bf 0 -c:a aac -ac 2 in place of -c copy"

	reencodeAudio = "encode its sound with ffmpeg -i in.mp4 -c:v copy -c:a aac -ac 2 out.mp4"
)

// Clip is what one camera or more play: a scene, in one variant or more.
type Clip struct {
	Name string

	// Video has H.264 and H.265 first, the largest picture first, then JPEG.
	Video []*Track

	// Audio is the sound of a user's clip, nil when it has none.
	Audio *Track

	// StandInJPEG tells that the clip had no JPEG, and that the one in Video is
	// that of the built-in bars.
	StandInJPEG bool
}

// Library holds the clips and the tones. Nothing changes it once it is made, so
// every camera reads it without a lock.
type Library struct {
	clips map[string]*Clip
	tones map[Codec]*Track
}

// NewLibrary makes the library of the built-in clips and of the user's, each a
// name for a set of MP4 files, one for each variant.
func NewLibrary(user map[string][]string) (*Library, error) {
	l, err := newBuiltins()
	if err != nil {
		return nil, fmt.Errorf("built-in clips: %w", err)
	}
	r, err := newReader(l.clips[standInClip])
	if err != nil {
		return nil, fmt.Errorf("built-in clip %q: %w", standInClip, err)
	}
	// In order, so that the same mistakes give the same message.
	for _, name := range slices.Sorted(maps.Keys(user)) {
		if name == "" {
			return nil, fmt.Errorf("clip %q: %w: it has no name", name, ErrBadClip)
		}
		if _, ok := l.clips[name]; ok {
			return nil, fmt.Errorf("clip %q: %w: a built-in clip has this name", name, ErrBadClip)
		}
		if l.clips[name], err = r.readClip(name, user[name]); err != nil {
			return nil, fmt.Errorf("clip %q: %w", name, err)
		}
	}
	return l, nil
}

// Clip gives a clip by its name.
func (l *Library) Clip(name string) (*Clip, bool) {
	clip, ok := l.clips[name]
	return clip, ok
}

// Names gives the names of the clips, sorted.
func (l *Library) Names() []string { return slices.Sorted(maps.Keys(l.clips)) }

// Tone gives the built-in tone in PCMU, PCMA or AAC, and nil for another codec.
func (l *Library) Tone(c Codec) *Track { return l.tones[c] }

// source is a file of a clip and what it holds.
type source struct {
	path string
	mp4Tracks
}

// newClip makes a clip of its files, in the order of its Video.
func newClip(name string, sources []source) *Clip {
	slices.SortStableFunc(sources, func(a, b source) int { return compareVideo(a.video, b.video) })
	clip := &Clip{Name: name}
	for _, s := range sources {
		clip.Video = append(clip.Video, s.video)
		if clip.Audio == nil {
			clip.Audio = s.audio
		}
	}
	return clip
}

// compareVideo orders the variants of a clip. Zero tells two of one codec, size
// and rate.
func compareVideo(a, b *Track) int {
	last := func(t *Track) int { // JPEG comes after the others
		if t.Codec == JPEG {
			return 1
		}
		return 0
	}
	return cmp.Or(
		cmp.Compare(last(a), last(b)),
		cmp.Compare(b.Width*b.Height, a.Width*a.Height),
		cmp.Compare(a.Codec, b.Codec), // H264 comes before H265
		cmp.Compare(rate(b), rate(a)),
		cmp.Compare(b.Width, a.Width),
	)
}

// rate is the rate of a track in hundredths of a frame a second: two files at
// 25 differ further than that by their lengths alone.
func rate(t *Track) int { return int(math.Round(t.FPS * 100)) }

// reader reads the files of the user's clips, each of them once.
type reader struct {
	files    map[string]mp4Tracks // by path
	standIn  *Track               // the JPEG of a clip that has none
	standard huffmanTables        // the tables of standIn, which are the standard ones
}

func newReader(standIn *Clip) (*reader, error) {
	i := slices.IndexFunc(standIn.Video, func(t *Track) bool { return t.Codec == JPEG })
	if i < 0 {
		return nil, fmt.Errorf("%w: it has no JPEG", ErrBadClip)
	}
	header, err := readJPEG(standIn.Video[i].Payload(0))
	if err != nil {
		return nil, err
	}
	return &reader{files: map[string]mp4Tracks{}, standIn: standIn.Video[i], standard: header.huffman}, nil
}

// readClip makes a clip of the files at paths.
func (r *reader) readClip(name string, paths []string) (*Clip, error) {
	if len(paths) == 0 {
		return nil, fmt.Errorf("%w: it has no file", ErrBadClip)
	}
	if slices.Contains(paths, "") {
		return nil, fmt.Errorf("%w: it has a file of empty path", ErrBadClip)
	}
	var sources []source
	for _, path := range paths {
		tracks, ok := r.files[path]
		if !ok {
			var err error
			if tracks, err = r.load(path); err != nil {
				return nil, fmt.Errorf("%q: %w", path, err)
			}
			r.files[path] = tracks
		}
		sources = append(sources, source{path: path, mp4Tracks: tracks})
	}
	clip := newClip(name, sources) // which puts the sources in order
	for i := 1; i < len(sources); i++ {
		if a, b := sources[i-1], sources[i]; compareVideo(a.video, b.video) == 0 {
			return nil, fmt.Errorf("%w: %q and %q are both %s at %.2f frames a second: the second would never play",
				ErrBadClip, a.path, b.path, variant(a.video), a.video.FPS)
		}
	}
	if !slices.ContainsFunc(clip.Video, func(t *Track) bool { return t.Codec == JPEG }) {
		clip.Video = append(clip.Video, r.standIn)
		clip.StandInJPEG = true
	}
	return clip, nil
}

// load reads the file at path, and checks that it can be streamed.
func (r *reader) load(path string) (mp4Tracks, error) {
	data, err := readFile(path)
	if err != nil {
		return mp4Tracks{}, err
	}
	return loadMP4(data, r.standard)
}

// readFile reads the regular file at path, of a bounded size.
func readFile(path string) (data []byte, err error) {
	// Before it is opened: a FIFO would hold the opening until somebody writes.
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnreadable, err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: it is not a regular file", ErrUnreadable)
	}
	if info.Size() > maxFileSize {
		return nil, fmt.Errorf("%w: it has %d bytes, want at most %d MB", ErrTooLarge, info.Size(), maxFileSize>>20)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnreadable, err)
	}
	defer func() {
		if cerr := f.Close(); cerr != nil {
			err = errors.Join(err, fmt.Errorf("%w: close: %w", ErrUnreadable, cerr))
		}
	}()
	// Just the size that was checked, whatever the file has become since.
	data = make([]byte, info.Size())
	if _, err := io.ReadFull(f, data); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnreadable, err)
	}
	return data, nil
}
