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

package stream

import (
	"bytes"
	"errors"
	"math/big"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bluenviron/gortsplib/v5"
	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"
	"github.com/ontavu/cams-mock/internal/camera"
	"github.com/ontavu/cams-mock/internal/media"
	"github.com/pion/rtp"
)

// builtins is the library without a clip of the user's.
var builtins = sync.OnceValues(func() (*media.Library, error) { return media.NewLibrary(nil) })

// builtin is a track of a built-in clip, the first of its codec.
func builtin(t testing.TB, clip string, codec media.Codec) *media.Track {
	t.Helper()
	library, err := builtins()
	if err != nil {
		t.Fatal(err)
	}
	if tone := library.Tone(codec); tone != nil {
		return tone
	}
	c, _ := library.Clip(clip)
	for _, track := range c.Video {
		if track.Codec == codec {
			return track
		}
	}
	t.Fatalf("clip %s has no %s", clip, codec)
	return nil
}

// units splits a payload of H.264 or H.265.
func units(t testing.TB, payload []byte) [][]byte {
	t.Helper()
	var all h264.AVCC
	if err := all.Unmarshal(payload); err != nil {
		t.Fatal(err)
	}
	return all
}

// unpack is what a client makes of the packets of one access unit.
func unpack(t testing.TB, f format.Format, packets []*rtp.Packet) [][]byte {
	t.Helper()
	var decode func(*rtp.Packet) ([][]byte, error)
	switch f := f.(type) {
	case *format.H264:
		decoder, err := f.CreateDecoder()
		if err != nil {
			t.Fatal(err)
		}
		decode = decoder.Decode
	case *format.H265:
		decoder, err := f.CreateDecoder()
		if err != nil {
			t.Fatal(err)
		}
		decode = decoder.Decode
	}
	for i, packet := range packets {
		got, err := decode(packet)
		if err == nil {
			if i != len(packets)-1 {
				t.Errorf("the access unit ends at packet %d of %d", i+1, len(packets))
			}
			return got
		}
	}
	t.Fatalf("no access unit in %d packets", len(packets))
	return nil
}

// ITU-T H.264 section 7.4.1.2.3 and H.265 section 7.4.2.4.4: a delimiter is the
// first unit of its access unit.
func TestParameterSets(t *testing.T) {
	for _, test := range []struct {
		codec     media.Codec
		delimiter []byte
	}{
		{media.H264, []byte{0x09, 0xf0}},
		{media.H265, []byte{0x46, 0x01, 0x50}},
	} {
		t.Run(string(test.codec), func(t *testing.T) {
			track := builtin(t, "test", test.codec)
			f, pack, err := newPacker(track)
			if err != nil {
				t.Fatal(err)
			}
			key, other := units(t, track.Payload(0)), units(t, track.Payload(1))
			for _, frame := range []struct {
				name  string
				units [][]byte
				key   bool
				want  [][]byte
			}{
				{"key frame", key, true, slices.Concat(track.Params, key)},
				{"key frame after a delimiter", slices.Insert(slices.Clone(key), 0, test.delimiter), true,
					slices.Concat([][]byte{test.delimiter}, track.Params, key)},
				{"key frame that is only a delimiter", [][]byte{test.delimiter}, true,
					slices.Concat([][]byte{test.delimiter}, track.Params)},
				{"another frame", other, false, other},
			} {
				payload, err := h264.AVCC(frame.units).Marshal()
				if err != nil {
					t.Fatal(err)
				}
				packets, err := pack(payload, frame.key)
				if err != nil {
					t.Fatalf("%s: %v", frame.name, err)
				}
				if got := unpack(t, f, packets); !slices.EqualFunc(got, frame.want, bytes.Equal) {
					t.Errorf("%s: units of %d bytes, want %d", frame.name, sizes(got), sizes(frame.want))
				}
			}
		})
	}
}

func sizes(units [][]byte) []int {
	var all []int
	for _, u := range units {
		all = append(all, len(u))
	}
	return all
}

// epoch is a time of the server, as it is on a day of 2026: a duration since
// 1970, which overflows when it is multiplied by a clock rate.
const epoch = 1_798_243_200*time.Second + 123_456_789

// at makes an offset that puts a track at a position of its loop at a time.
func at(position, when time.Duration) func(time.Duration) time.Duration {
	return func(time.Duration) time.Duration { return position - when }
}

// newTestTrack makes a track that is at a position of its loop at epoch.
func newTestTrack(t testing.TB, clip *media.Track, position time.Duration) *track {
	t.Helper()
	track, err := newTrack(clip, nil, at(position, epoch))
	if err != nil {
		t.Fatal(err)
	}
	track.begin(epoch)
	return track
}

// retimed is a clip of the first frames of another, at the times given.
func retimed(clip *media.Track, length time.Duration, times ...time.Duration) *media.Track {
	other := *clip
	other.Length = length
	other.Frames = slices.Clone(clip.Frames[:len(times)])
	for i := range times {
		other.Frames[i].At = times[i]
	}
	return &other
}

// each is n times, from 0, one interval after the other.
func each(interval time.Duration, n int) []time.Duration {
	var all []time.Duration
	for i := range n {
		all = append(all, time.Duration(i)*interval)
	}
	return all
}

// The packets of one frame of G.711 have a timestamp each: RFC 3551 section 4.1.
func TestTimestampsWithinAFrame(t *testing.T) {
	long := retimed(builtin(t, "", media.PCMU), time.Second, 0)
	long.Frames[0].Size *= 20
	track := newTestTrack(t, long, 0)
	packets, err := track.take()
	if err != nil {
		t.Fatal(err)
	}
	want := uint32(epoch / time.Second * 8000 % (1 << 32))
	want += uint32(epoch % time.Second * 8000 / time.Second)
	for i, p := range packets {
		if p.Timestamp != want {
			t.Errorf("packet %d: timestamp %d, want %d", i, p.Timestamp, want)
		}
		want += uint32(len(p.Payload))
	}
	if len(packets) < 2 {
		t.Errorf("%d packet for a frame of 400 ms", len(packets))
	}
}

// The frames of a clip begin at whole nanoseconds, which 1024 samples at 44.1 kHz
// do not last.
func TestTimestampsAreWhole(t *testing.T) {
	var times []time.Duration
	for i := range 100 {
		times = append(times, time.Duration(i)*1024*time.Second/44100)
	}
	clip := retimed(builtin(t, "", media.AAC), 3*time.Second, times...)
	config := *clip.AAC
	config.SampleRate, clip.AAC = 44100, &config
	track := newTestTrack(t, clip, 0)
	var last uint32
	for i := range times {
		packets, err := track.take()
		if err != nil {
			t.Fatal(err)
		}
		if d := packets[0].Timestamp - last; i > 0 && d != 1024 {
			t.Fatalf("frame %d: a step of %d ticks, want 1024", i, d)
		}
		last = packets[0].Timestamp
	}
}

// A timestamp is the time in ticks of the clock rate, modulo 2^32: RFC 3550
// section 5.1. Within a loop, the sound has the steps that its frames last.
func TestTimestamps(t *testing.T) {
	for _, test := range []struct {
		codec      media.Codec
		rate, step int64
	}{
		{media.H264, 90000, 3600},
		{media.H265, 90000, 3600},
		{media.JPEG, 90000, 9000},
		{media.PCMU, 8000, 160},
		{media.PCMA, 8000, 160},
		{media.AAC, 16000, 1024},
	} {
		t.Run(string(test.codec), func(t *testing.T) {
			clip := builtin(t, "test", test.codec)
			track := newTestTrack(t, clip, clip.Length-time.Second)
			if int64(track.rate) != test.rate {
				t.Fatalf("clock rate %d, want %d", track.rate, test.rate)
			}
			var last *rtp.Packet
			for loops := 0; loops < 3; {
				loop, due := track.start, track.due()
				packets, err := track.take()
				if err != nil {
					t.Fatal(err)
				}
				if track.start != loop {
					loops++
				}
				first := packets[0]
				want := new(big.Int).Mul(big.NewInt(int64(due)), big.NewInt(test.rate))
				want.Div(want, big.NewInt(int64(time.Second)))
				if off := int32(first.Timestamp - uint32(want.Uint64())); off < -1 || off > 1 {
					t.Fatalf("the timestamp of the frame due at %d is %d ticks off", due, off)
				}
				if last != nil {
					if first.SequenceNumber != last.SequenceNumber+1 {
						t.Fatalf("sequence number %d after %d", first.SequenceNumber, last.SequenceNumber)
					}
					step := int64(int32(first.Timestamp - last.Timestamp))
					if step <= 0 || (due != loop && step != test.step) {
						t.Fatalf("%v into the loop: a step of %d ticks, want %d", due-loop, step, test.step)
					}
				}
				for i, packet := range packets {
					if packet.Timestamp != first.Timestamp || packet.SequenceNumber != first.SequenceNumber+uint16(i) {
						t.Fatalf("packet %d of a frame is %v, the first %v", i, packet.Header, first.Header)
					}
				}
				last = packets[len(packets)-1]
			}
		})
	}
}

// The last frame of a sound may last less than a tick, when its file counts the
// time in other units.
func TestTimestampsNeverGoBack(t *testing.T) {
	const tick = time.Second / 8000
	clip := retimed(builtin(t, "", media.PCMU), 100*tick+tick*7/10, 0, 100*tick+tick*6/10)
	track := newTestTrack(t, clip, 0)
	last := uint32(0)
	for i := range 100 {
		packets, err := track.take()
		if err != nil {
			t.Fatal(err)
		}
		if got := packets[0].Timestamp; i > 0 && int32(got-last) < 0 {
			t.Fatalf("frame %d: timestamp %d after %d", i, got, last)
		}
		last = packets[0].Timestamp
	}
}

// dues are the times at which the next frames of a track are due, from epoch.
func dues(t testing.TB, track *track, n int) []time.Duration {
	t.Helper()
	var all []time.Duration
	for range n {
		all = append(all, track.due()-epoch)
		if _, err := track.take(); err != nil {
			t.Fatal(err)
		}
	}
	return all
}

const ms = time.Millisecond

func TestPositions(t *testing.T) {
	pictures := retimed(builtin(t, "test", media.H264), 100*ms, 0, 40*ms, 80*ms)
	sound := builtin(t, "", media.PCMU) // 20 ms a frame
	short := retimed(sound, 50*ms, 0, 20*ms, 40*ms)
	begin, show := (*track).begin, (*track).show
	for _, test := range []struct {
		name          string
		clip, picture *media.Track
		position      time.Duration
		move          func(*track, time.Duration)
		want          []time.Duration
	}{
		{"begins on a frame", pictures, nil, 40 * ms, begin, []time.Duration{0, 40 * ms, 60 * ms, 100 * ms}},
		{"begins between two", pictures, nil, 50 * ms, begin, []time.Duration{30 * ms, 50 * ms, 90 * ms}},
		{"begins after the last", pictures, nil, 90 * ms, begin, []time.Duration{10 * ms, 50 * ms}},
		{"many loops away", pictures, nil, 90*ms - 1000*time.Hour, begin, []time.Duration{10 * ms, 50 * ms}},
		{"shows a frame that begins", pictures, nil, 40 * ms, show, []time.Duration{0, 40 * ms}},
		{"shows a frame under way", pictures, nil, 50 * ms, show, []time.Duration{-10 * ms, 30 * ms, 50 * ms}},
		{"shows the last", pictures, nil, 90 * ms, show, []time.Duration{-10 * ms, 10 * ms, 50 * ms}},

		{"a sound longer than the picture", sound, pictures, 70 * ms, begin,
			[]time.Duration{10 * ms, 30 * ms, 50 * ms, 70 * ms, 90 * ms, 110 * ms, 130 * ms}},
		{"a sound cut in a frame", sound, retimed(pictures, 50*ms, 0, 40*ms), 30 * ms, begin,
			[]time.Duration{10 * ms, 20 * ms, 40 * ms, 60 * ms, 70 * ms}},
		{"a sound shorter than the picture", short, pictures, 30 * ms, begin,
			[]time.Duration{10 * ms, 70 * ms, 90 * ms, 110 * ms, 170 * ms}},
		{"shows a sound", short, pictures, 45 * ms, show, []time.Duration{-5 * ms, 55 * ms}},
		{"shows a silence", short, pictures, 50 * ms, show, []time.Duration{50 * ms, 70 * ms}},
	} {
		t.Run(test.name, func(t *testing.T) {
			var picture *track
			if test.picture != nil {
				picture = newTestTrack(t, test.picture, test.position)
			}
			track, err := newTrack(test.clip, picture, at(test.position, epoch))
			if err != nil {
				t.Fatal(err)
			}
			track.begin(epoch)
			test.move(track, epoch)
			if got := dues(t, track, len(test.want)); !slices.Equal(got, test.want) {
				t.Errorf("frames due at %v, want %v", got, test.want)
			}
		})
	}
}

// written is a packet that a player wrote.
type written struct {
	media *description.Media
	*rtp.Packet
	ntp, at time.Time
}

// recorder keeps what a player writes. Its slow, when there is one, is called
// with the number of packets so far, and may sleep or fail.
type recorder struct {
	slow func(n int) error

	mu  sync.Mutex
	all []written
}

func (r *recorder) WritePacketRTPWithNTP(m *description.Media, p *rtp.Packet, ntp time.Time) error {
	r.mu.Lock()
	r.all = append(r.all, written{m, p, ntp, time.Now()})
	n := len(r.all)
	r.mu.Unlock()
	if r.slow == nil {
		return nil
	}
	return r.slow(n)
}

// take gives what was written since the last call.
func (r *recorder) take() []written {
	r.mu.Lock()
	defer r.mu.Unlock()
	all := r.all
	r.all = nil
	return all
}

// of gives the packets of one media, that of a track.
func of(all []written, media *description.Media) []written {
	return slices.DeleteFunc(slices.Clone(all), func(w written) bool { return w.media != media })
}

// asked is tracks as a player has them.
func asked[T played](tracks []T) []played {
	var all []played
	for _, t := range tracks {
		all = append(all, t)
	}
	return all
}

// play starts a player of tracks that are at a position of their loop now, in a
// bubble of synctest, and stops it at the end of the test.
func play(t testing.TB, out writer, tracks ...*track) *player {
	t.Helper()
	p := startPlayer(nil, clock{time.Now()}, out, asked(tracks), &tally{}, func(err error) {
		t.Errorf("the player failed: %v", err)
	})
	t.Cleanup(p.stop)
	return p
}

// tracksAt makes a track of each clip, at a position of its loop now.
func tracksAt(t testing.TB, position time.Duration, clips ...*media.Track) []*track {
	t.Helper()
	var all []*track
	for _, clip := range clips {
		track, err := newTrack(clip, nil, at(position, time.Duration(time.Now().UnixNano())))
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, track)
	}
	return all
}

// checkBursts fails the test when packets follow each other without a pause of a
// millisecond after 32 of them: a viewer has room for 64.
func checkBursts(t testing.TB, all []written) {
	t.Helper()
	burst := 0
	for i, w := range all {
		if i > 0 && w.at.Sub(all[i-1].at) >= time.Millisecond {
			burst = 0
		}
		if burst++; burst > 32 {
			t.Fatalf("packet %d of %d: over 32 without a pause", i, len(all))
		}
	}
}

// checkNumbers fails the test when the packets of a track do not follow each
// other, or when one is written before its time of the host.
func checkNumbers(t testing.TB, all []written) {
	t.Helper()
	for i, w := range all {
		if w.ntp.After(w.at) {
			t.Fatalf("packet %d is written %v before its time", i, w.ntp.Sub(w.at))
		}
		if i == 0 {
			continue
		}
		if before := all[i-1]; w.SequenceNumber != before.SequenceNumber+1 || int32(w.Timestamp-before.Timestamp) < 0 {
			t.Fatalf("packet %d is %v, after %v", i, w.Header, before.Header)
		}
	}
}

func TestPlayerPace(t *testing.T) {
	pictures, sound := builtin(t, "test2", media.H264), builtin(t, "", media.PCMU)
	synctest.Test(t, func(t *testing.T) {
		tracks := tracksAt(t, pictures.Length-time.Second+15*ms, pictures, sound)
		out := &recorder{}
		began := time.Now()
		play(t, out, tracks...)
		time.Sleep(2*time.Second + ms/2)
		all := out.take()
		for i, test := range []struct{ first, every time.Duration }{{25 * ms, 40 * ms}, {5 * ms, 20 * ms}} {
			packets := of(all, tracks[i].media)
			checkNumbers(t, packets)
			var frames []time.Duration
			for j, w := range packets {
				if !w.ntp.Equal(w.at) {
					t.Fatalf("track %d: a packet of %v written at %v", i, w.ntp, w.at)
				}
				if j == 0 || w.Timestamp != packets[j-1].Timestamp {
					frames = append(frames, w.at.Sub(began))
				}
			}
			want := each(test.every, int((2*time.Second-test.first)/test.every)+1)
			for j := range want {
				want[j] += test.first
			}
			if !slices.Equal(frames, want) {
				t.Errorf("track %d: frames at %v, want %v", i, frames, want)
			}
		}
	})
}

// A process that is paused, or whose host sleeps, wakes in the middle of a write.
func TestPlayerAfterPause(t *testing.T) {
	pictures, sound := builtin(t, "test2", media.H264), builtin(t, "", media.PCMU)
	for _, pause := range []time.Duration{1100 * ms, 3*time.Hour + 7*ms} {
		synctest.Test(t, func(t *testing.T) {
			var paused, woke time.Time
			out := &recorder{slow: func(n int) error {
				if n == 100 {
					paused = time.Now()
					time.Sleep(pause)
					woke = time.Now()
				}
				return nil
			}}
			tracks := tracksAt(t, 0, pictures, sound)
			play(t, out, tracks...)
			time.Sleep(pause + 10*time.Second)
			all := out.take()
			checkBursts(t, all)
			for i, lasts := range []time.Duration{40 * ms, 20 * ms} {
				packets := of(all, tracks[i].media)
				checkNumbers(t, packets)
				// The frames that were due after the pause began.
				late := slices.DeleteFunc(packets, func(w written) bool { return !w.ntp.After(paused) })
				late = slices.CompactFunc(late, func(a, b written) bool { return a.Timestamp == b.Timestamp })
				if behind := late[0].at.Sub(late[0].ntp); behind >= lasts || late[0].at.Sub(woke) >= ms {
					t.Fatalf("%v, track %d: the first frame is %v late, %v after the pause",
						pause, i, behind, late[0].at.Sub(woke))
				}
				for j, w := range late[1:] {
					if !w.at.Equal(w.ntp) || w.ntp.Sub(late[j].ntp) != lasts {
						t.Fatalf("%v, track %d: frame %d after the pause is %v late, and due %v after the one before",
							pause, i, j+2, w.at.Sub(w.ntp), w.ntp.Sub(late[j].ntp))
					}
				}
			}
		})
	}
}

// Late by less than a second, a player catches up, without filling the queues.
func TestPlayerCatchesUp(t *testing.T) {
	pictures, sound := builtin(t, "test2", media.H264), builtin(t, "", media.PCMU)
	synctest.Test(t, func(t *testing.T) {
		out := &recorder{slow: func(n int) error {
			if n == 100 {
				time.Sleep(990 * ms)
			}
			return nil
		}}
		tracks := tracksAt(t, 0, pictures, sound)
		play(t, out, tracks...)
		time.Sleep(3 * time.Second)
		all := out.take()
		checkBursts(t, all)
		for i, step := range []uint32{3600, 160} {
			packets := of(all, tracks[i].media)
			checkNumbers(t, packets)
			for j, w := range packets[1:] {
				if d := w.Timestamp - packets[j].Timestamp; d != 0 && d != step {
					t.Fatalf("track %d: a step of %d ticks, want %d: a frame is missing", i, d, step)
				}
			}
		}
	})
}

// largeFrame is a clip of two frames, the first of 50 pictures: the packer takes
// what follows the first one for the rest of it.
func largeFrame(t testing.TB) *media.Track {
	t.Helper()
	clip := builtin(t, "test2", media.JPEG)
	large := retimed(clip, 2*time.Second, 0, time.Second)
	large.Frames[0].Size = clip.Frames[50].Offset - clip.Frames[0].Offset
	return large
}

// Frames that are due less than a millisecond apart leave no time for a queue to
// empty.
func TestPlayerPacesCloseFrames(t *testing.T) {
	clip := builtin(t, "test2", media.JPEG)
	near := retimed(clip, time.Second, each(ms/2, 40)...)
	synctest.Test(t, func(t *testing.T) {
		out := &recorder{}
		play(t, out, tracksAt(t, 0, near)...)
		time.Sleep(900 * ms)
		all := out.take()
		if len(all) < 200 {
			t.Fatalf("%d packets, want more", len(all))
		}
		checkBursts(t, all)
		checkNumbers(t, all)
	})
}

func TestPlayerPacesALargeFrame(t *testing.T) {
	large := largeFrame(t)
	synctest.Test(t, func(t *testing.T) {
		out := &recorder{}
		play(t, out, tracksAt(t, 0, large)...)
		time.Sleep(999 * ms)
		all := out.take()
		if len(all) < 400 {
			t.Fatalf("a frame of %d packets, want a large one", len(all))
		}
		checkBursts(t, all)
		checkNumbers(t, all)
		if took := all[len(all)-1].at.Sub(all[0].at); took > time.Duration(len(all)/32+1)*ms {
			t.Errorf("%d packets took %v", len(all), took)
		}
	})
}

// A frame that lasts more than what makes a player late is not late.
func TestPlayerOfASlowClip(t *testing.T) {
	clip := retimed(builtin(t, "", media.PCMU), 9*time.Second, each(3*time.Second, 3)...)
	synctest.Test(t, func(t *testing.T) {
		out := &recorder{}
		began := time.Now()
		play(t, out, tracksAt(t, 0, clip)...)
		time.Sleep(10 * time.Second)
		var got []time.Duration
		for _, w := range out.take() {
			got = append(got, w.at.Sub(began))
		}
		if want := each(3*time.Second, 4); !slices.Equal(got, want) {
			t.Errorf("frames at %v, want %v", got, want)
		}
	})
}

// whole makes a track send each frame in one packet that is a view of it, for
// frames to tell it.
func whole(t *track) *track {
	n := uint16(0)
	t.pack = func(payload []byte, _ bool) ([]*rtp.Packet, error) {
		n++
		return []*rtp.Packet{{Header: rtp.Header{SequenceNumber: n}, Payload: payload}}, nil
	}
	return t
}

// frames gives the numbers of the frames that a track of whole ones wrote.
func frames(t testing.TB, all []written, track *track) []int {
	t.Helper()
	var numbers []int
	for _, w := range of(all, track.media) {
		i := slices.IndexFunc(track.frames, func(f media.Frame) bool {
			return &track.clip.Payload(slices.Index(track.frames, f))[0] == &w.Payload[0]
		})
		numbers = append(numbers, i)
	}
	return numbers
}

// ONVIF Media section 5.18.1, SetSynchronizationPoint.
func TestPlayerJumpsToAKeyFrame(t *testing.T) {
	pictures, tone := builtin(t, "test", media.H264), builtin(t, "", media.PCMU)
	synctest.Test(t, func(t *testing.T) {
		begin := func(position time.Duration) (*player, *recorder, []*track) {
			now := time.Duration(time.Now().UnixNano())
			picture, err := newTrack(pictures, nil, at(position, now))
			if err != nil {
				t.Fatal(err)
			}
			own, err := newTrack(tone, picture, at(position, now)) // as if it came with the clip
			if err != nil {
				t.Fatal(err)
			}
			builtin, err := newTrack(tone, nil, at(position, now))
			if err != nil {
				t.Fatal(err)
			}
			out := &recorder{}
			tracks := []*track{whole(picture), whole(own), whole(builtin)}
			return play(t, out, tracks...), out, tracks
		}
		for _, test := range []struct {
			name                  string
			position              time.Duration // a key frame is every second, that is 25 frames
			jump                  bool
			picture, own, builtin []int
		}{
			{"no jump", 210 * ms, false,
				[]int{6, 7, 8}, []int{11, 12, 13, 14, 15, 16}, []int{11, 12, 13, 14, 15, 16}},
			{"a jump", 210 * ms, true,
				[]int{25, 26, 27}, []int{49, 50, 51, 52, 53, 54}, []int{11, 12, 13, 14, 15, 16}},
			{"a jump into the next loop", 9210 * ms, true,
				[]int{0, 1, 2}, []int{499, 0, 1, 2, 3, 4}, []int{461, 462, 463, 464, 465, 466}},
			{"the next is a key frame", 970 * ms, true,
				[]int{25, 26, 27}, []int{49, 50, 51, 52, 53, 54}, []int{49, 50, 51, 52, 53, 54}},
		} {
			began := time.Now()
			p, out, tracks := begin(test.position)
			synctest.Wait()
			for range 5 { // a burst makes one jump
				if test.jump {
					p.synchronize()
				}
			}
			time.Sleep(110*ms + ms/2)
			all := out.take()
			p.stop()
			for i, want := range [][]int{test.picture, test.own, test.builtin} {
				if got := frames(t, all, tracks[i]); !slices.Equal(got, want) {
					t.Errorf("%s: track %d wrote the frames %v, want %v", test.name, i, got, want)
				}
				checkNumbers(t, of(all, tracks[i].media))
			}
			if first := of(all, tracks[0].media)[0].at.Sub(began); first != 30*ms {
				t.Errorf("%s: the first picture came after %v, want %v", test.name, first, 30*ms)
			}
		}
	})
}

// The packets go on from one player of a stream to the next: a viewer who comes
// back is told which number follows.
func TestPlayersOfOneStream(t *testing.T) {
	clip := builtin(t, "test2", media.H264)
	synctest.Test(t, func(t *testing.T) {
		out := &recorder{}
		tracks := tracksAt(t, 0, clip)
		clock := clock{time.Now()}
		var last *player
		for range 50 {
			next := startPlayer(last, clock, out, asked(tracks), &tally{}, func(err error) { t.Error(err) })
			time.Sleep(33 * ms)
			// The next one is started while this one ends.
			go next.stop()
			last = next
		}
		<-last.done
		all := out.take()
		checkNumbers(t, all)
		if first, end := all[0], all[len(all)-1]; end.Timestamp-first.Timestamp < 90*1500 {
			t.Errorf("50 players of 33 ms wrote %d ticks", end.Timestamp-first.Timestamp)
		}
	})
}

// The player of a stream begins once the one before has ended, and whoever leaves
// last waits for both.
func TestPlayerOfTheNextViewer(t *testing.T) {
	picture := builtin(t, "test", media.H264)
	synctest.Test(t, func(t *testing.T) {
		s := &Server{clock: clock{time.Now()}, cameras: map[string]*source{}}
		src := &source{losses: tally{camera: "next"}}
		st := &stream{tracks: asked(tracksAt(t, ms, picture)), viewers: map[*viewer]bool{}}
		var spec camera.Spec // the camera is there for its name in the log
		spec.Name, spec.Host, spec.HTTPPort, spec.RTSPPort = "next", "127.0.0.1", 8081, 8554
		spec.UUID = "0f0e0d0c-0b0a-4908-8706-3f12abcdef01"
		spec.Users = []camera.User{{Name: "admin", Password: "pa55word", Level: camera.LevelAdministrator}}
		spec.Modes = []camera.VideoMode{{Codec: camera.H264, Profile: "Main", Width: 640, Height: 360, FPS: 25, GOP: 25}}
		spec.Profiles = []camera.ProfileSpec{{Name: "sd", Mode: spec.Modes[0]}}
		var err error
		if src.Camera, err = camera.New(spec); err != nil {
			t.Fatal(err)
		}
		enter := func() *gortsplib.ServerSession {
			session := &gortsplib.ServerSession{}
			v := &viewer{session: session, source: src, stream: st}
			session.SetUserData(v)
			s.play(v)
			return session
		}
		first := s.leave(enter().UserData().(*viewer)) // and does not stop it yet
		second := enter()
		left := make(chan struct{})
		go func() {
			defer close(left)
			handler{s}.OnSessionClose(&gortsplib.ServerHandlerOnSessionCloseCtx{Session: second})
		}()
		synctest.Wait()
		select {
		case <-left:
			t.Error("the last viewer has left, while the first player goes on")
		default:
		}
		first.stop()
		<-left
	})
}

func TestPlayerStops(t *testing.T) {
	large := largeFrame(t)
	synctest.Test(t, func(t *testing.T) {
		out := &recorder{}
		tracks := tracksAt(t, 0, large)
		p := play(t, out, tracks...)
		time.Sleep(ms / 2)
		if n := len(out.take()); n != 32 {
			t.Fatalf("%d packets at once, want 32", n)
		}
		p.stop()
		rest := out.take()
		if len(rest) == 0 || !rest[len(rest)-1].Marker {
			t.Fatalf("stopped after %d packets more, before the end of the frame", len(rest))
		}
		time.Sleep(time.Minute)
		if n := len(out.take()); n != 0 {
			t.Errorf("%d packets after the player was stopped", n)
		}
	})
	slides := retimed(builtin(t, "test", media.H264), 24*time.Hour, 0, time.Hour)
	for name, test := range map[string]struct {
		clip *media.Track
		slow func(int) error
	}{
		"between two pictures":    {slides, nil},
		"while it is always late": {builtin(t, "test", media.H264), func(int) error { time.Sleep(50 * ms); return nil }},
	} {
		synctest.Test(t, func(t *testing.T) {
			p := play(t, &recorder{slow: test.slow}, tracksAt(t, 0, test.clip)...)
			time.Sleep(time.Minute)
			asked := time.Now()
			p.stop()
			if took := time.Since(asked); took > time.Second {
				t.Errorf("%s: the player takes %v to stop", name, took)
			}
		})
	}
}

func TestPlayerFails(t *testing.T) {
	broken := errors.New("broken")
	clip := builtin(t, "test", media.H264)
	cut := retimed(clip, 80*ms, 0, 40*ms)
	cut.Frames[1].Size = 3
	for _, test := range []struct {
		name string
		clip *media.Track
		slow func(int) error
		want string
	}{
		{"of the stream", clip, func(int) error { return broken }, "write H264: broken"},
		{"of a frame", cut, nil, "frame 1 of H264: access unit: invalid length"},
	} {
		synctest.Test(t, func(t *testing.T) {
			failed := make(chan error, 1)
			p := startPlayer(nil, clock{time.Now()}, &recorder{slow: test.slow}, asked(tracksAt(t, 0, test.clip)),
				&tally{}, func(err error) { failed <- err })
			if err := <-failed; err.Error() != test.want {
				t.Errorf("%s: error %q, want %q", test.name, err, test.want)
			}
			p.stop()
		})
	}
}

func TestTally(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clock := clock{time.Now()}
		losses := &tally{camera: "tally", message: "lost"}
		counts := func() []uint64 {
			var all []uint64
			for _, line := range Log.Of("tally") {
				all = append(all, line.Count)
			}
			return all
		}
		began := len(counts())
		lose := func(n int) {
			for range n {
				losses.add()
			}
			losses.report(clock.at(time.Now()))
		}
		for i, step := range []struct {
			after time.Duration
			lost  int
			want  []uint64
		}{
			{0, 0, nil},
			{time.Second, 1, []uint64{1}},
			{time.Second, 5, []uint64{1}},
			{8*time.Second + 999*ms, 5, []uint64{1}},
			{ms, 5, []uint64{1, 15}},
			{time.Minute, 0, []uint64{1, 15}},
			{0, 3, []uint64{1, 15, 3}},
			{time.Second, 4, []uint64{1, 15, 3}},
		} {
			time.Sleep(step.after)
			lose(step.lost)
			if got := counts()[began:]; !slices.Equal(got, step.want) {
				t.Errorf("step %d: lines of %v, want %v", i, got, step.want)
			}
		}
		losses.flush()
		losses.flush()
		if got, want := counts()[began:], []uint64{1, 15, 3, 4}; !slices.Equal(got, want) {
			t.Errorf("at the end: lines of %v, want %v", got, want)
		}
	})
}
