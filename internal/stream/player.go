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
	"context"
	"fmt"
	"sort"
	"sync/atomic"
	"time"

	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/ontavu/cams-mock/internal/media"
	"github.com/pion/rtp"
)

const (
	// maxLate is how late a frame may be for the player to catch up. Later than
	// that, the process was paused or its host slept, and the player goes on from
	// now.
	maxLate = time.Second

	// maxBurst is the most packets that are written without a pause, whatever
	// frames they belong to. A viewer has room for QueueSize of them: a large
	// picture, or a player that catches up, would overflow it.
	maxBurst = QueueSize / 2

	burstPause = time.Millisecond
)

// clock gives the time of the server, as a duration since 1970. The monotonic
// clock carries it from the start on, so that setting the clock of the host
// neither stops the streams nor sends their timestamps back. While the host sleeps
// that one stops, on Linux: the time of the server is then behind, and no burst
// follows.
type clock struct{ start time.Time }

func (c clock) at(t time.Time) time.Duration {
	return time.Duration(c.start.UnixNano()) + t.Sub(c.start)
}

// writer is what a player writes to: *gortsplib.ServerStream.
type writer interface {
	WritePacketRTPWithNTP(media *description.Media, packet *rtp.Packet, ntp time.Time) error
}

// played is what a player asks of a track, from its own goroutine alone: that of a
// clip, or that of the metadata.
type played interface {
	describe() *description.Media
	String() string // what it is, for an error

	begin(at time.Duration)       // goes to what is due at a time or after it, wherever it was
	due() time.Duration           // when the next packets are
	take() ([]*rtp.Packet, error) // gives them, if there are any then, and goes on
	show(at time.Duration)        // goes to what is due at a time that is long after due

	// synchronize has what comes next tell a viewer what there is to know: the metadata give
	// the state of the properties again. With jump it is the synchronization point of ONVIF
	// Media section 5.18.1, and a picture goes to a key frame; without, a clip goes on as it
	// was. The tracks are asked in the order of the player.
	synchronize(now time.Duration, jump bool)

	close() // the player ends, and another may begin
}

// player writes the tracks of a stream, each when its frames are due. One
// goroutine writes them all, since a track takes a single writer.
type player struct {
	clock  clock
	out    writer
	tracks []played // the picture first
	losses *tally

	// What is asked of the player, for its goroutine to take:
	jump atomic.Bool // a synchronization point, of all the tracks
	tell atomic.Bool // the state again, for somebody who comes: the clips go on

	burst int // packets written since the last pause

	cancel context.CancelFunc
	done   chan struct{} // closed when the player has ended
}

// startPlayer starts the player of a stream, once the one before, if any, has
// ended: the tracks are those of the stream, and go on from one player to the
// next. It is told to end with stop. When it ends by itself it calls fail first.
func startPlayer(after *player, c clock, out writer, tracks []played, losses *tally, fail func(error)) *player {
	ctx, cancel := context.WithCancel(context.Background())
	p := &player{clock: c, out: out, tracks: tracks, losses: losses, cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(p.done)
		if after != nil {
			<-after.done // whoever put another in its place stops it
		}
		if err := p.run(ctx); err != nil {
			fail(err)
		}
	}()
	return p
}

// stop ends the player, and waits for it: it writes the rest of a frame it has
// begun, whose packets are numbered already.
func (p *player) stop() {
	p.cancel()
	<-p.done
}

// synchronize makes what comes next in each track something to begin with. It never
// blocks.
func (p *player) synchronize() { p.jump.Store(true) }

// retell has the state of the properties told again, and leaves the picture and the sound
// as they are. It never blocks.
func (p *player) retell() { p.tell.Store(true) }

func (p *player) run(ctx context.Context) error {
	begin := p.clock.at(time.Now())
	for _, t := range p.tracks {
		t.begin(begin)
		defer t.close()
	}
	for {
		if jump, tell := p.jump.Swap(false), p.tell.Swap(false); jump || tell {
			now := p.clock.at(time.Now())
			for _, t := range p.tracks {
				t.synchronize(now, jump)
			}
		}
		t := p.tracks[0]
		for _, other := range p.tracks[1:] {
			if other.due() < t.due() {
				t = other
			}
		}
		wall := time.Now()
		now := p.clock.at(wall)
		if now-t.due() > maxLate {
			t.show(now)
		}
		if wait := t.due() - now; wait > 0 {
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(wait):
			}
			if wait >= burstPause {
				p.burst = 0
			}
			continue
		}
		if ctx.Err() != nil {
			return nil
		}
		// The time of the host at which the frame was due: a packet is never
		// written before it, since the library would tell the next viewer of a
		// timestamp far ahead.
		if err := p.write(t, wall.Add(t.due()-now)); err != nil {
			return err
		}
		p.losses.report(now)
	}
}

// write sends the next frame of a track.
func (p *player) write(t played, ntp time.Time) error {
	packets, err := t.take()
	if err != nil {
		return err
	}
	for _, packet := range packets {
		if p.burst == maxBurst {
			time.Sleep(burstPause)
			p.burst = 0
		}
		p.burst++
		if err := p.out.WritePacketRTPWithNTP(t.describe(), packet, ntp); err != nil {
			return fmt.Errorf("write %s: %w", t, err)
		}
	}
	return nil
}

// track is one media of a stream: the frames of a clip, played in a loop by the
// time of the server. It belongs to the goroutine of the player, which asks of it
// what is due next, and when, and knows nothing of the clip.
type track struct {
	media *description.Media
	rate  int // ticks of its timestamps a second
	pack  packer
	clip  *media.Track

	frames  []media.Frame // of the clip, those that are played
	length  time.Duration // of the loop
	end     time.Duration // of the last frame: silence follows when it is before the length
	follows *track        // the picture that it is the sound of, and jumps with
	offset  time.Duration // the position in the loop is the time plus this

	start time.Duration // of the loop that the next frame is in
	next  int           // the frame due next
	last  int64         // the timestamp of the one before, not cut to 32 bits
}

// newTrack makes the track of a clip, at an offset that depends on the length of
// its loop. That is its own, but for the sound of a user's clip, which is given
// its picture: it is cut at the end of the picture, or silent up to there, else
// the two would drift apart.
func newTrack(clip *media.Track, picture *track, offset func(length time.Duration) time.Duration) (*track, error) {
	f, pack, err := newPacker(clip)
	if err != nil {
		return nil, err
	}
	kind := description.MediaTypeVideo
	if clip.SampleRate > 0 {
		kind = description.MediaTypeAudio
	}
	t := &track{
		media:  &description.Media{Type: kind, Formats: []format.Format{f}},
		rate:   f.ClockRate(),
		pack:   pack,
		clip:   clip,
		frames: clip.Frames,
		length: clip.Length,
		end:    clip.Length,
	}
	if picture != nil {
		t.follows, t.length = picture, picture.length
		t.frames = t.frames[:sort.Search(len(t.frames), func(i int) bool { return t.frames[i].At >= t.length })]
	}
	t.offset = offset(t.length)
	return t, nil
}

func (t *track) describe() *description.Media { return t.media }

func (t *track) String() string { return string(t.clip.Codec) }

// close does nothing: a clip has nothing to give back.
func (t *track) close() {}

// begin goes to the first frame due at a time or after it, wherever the track was.
func (t *track) begin(at time.Duration) {
	t.start = -t.offset
	t.seek(at)
}

// due is the time at which the next frame begins to show.
func (t *track) due() time.Duration { return t.start + t.frames[t.next].At }

// take gives the packets of the next frame, and goes to the one after it.
func (t *track) take() ([]*rtp.Packet, error) {
	frame := t.frames[t.next]
	packets, err := t.pack(t.clip.Payload(t.next), frame.Key)
	if err != nil {
		return nil, fmt.Errorf("frame %d of %s: %w", t.next, t.clip.Codec, err)
	}
	// In whole ticks from the start of the loop, for the sound to have the same
	// step from each frame to the next. The frame that ends a loop may last less
	// than a tick, and the rounding would then send the next one back.
	t.last = max(t.last, ticks(t.start, t.rate, 0)+ticks(frame.At, t.rate, time.Second/2))
	for _, packet := range packets {
		packet.Timestamp += uint32(t.last) // modulo 2^32: RFC 3550 section 5.1
	}
	t.next++
	t.wrap()
	return packets, nil
}

// synchronize, for a jump, puts the next key frame of the picture in the place of its
// next frame, at the time that one was due, so that however many jumps are asked for,
// nothing is sent faster. The sound of the clip jumps with the picture, which comes
// before it. The time goes on for them both, and with it their timestamps. Without a
// jump a clip has nothing to tell.
func (t *track) synchronize(_ time.Duration, jump bool) {
	due := t.due()
	switch {
	case !jump:
	case t.follows != nil:
		t.start = t.follows.start
		t.seek(due)
	case !t.frames[t.next].Key: // every frame of a tone is one
		t.next = t.clip.NextKey(t.next)
		t.start = due - t.frames[t.next].At
	}
}

// ticks is a time in units of a clock rate, rounded down, or to the nearest when
// half a second is added to the product. The seconds are counted apart: those
// since 1970, in nanoseconds and times the rate, are over an int64.
func ticks(d time.Duration, rate int, half time.Duration) int64 {
	whole, rest := d/time.Second, d%time.Second
	return int64(whole)*int64(rate) + int64((rest*time.Duration(rate)+half)/time.Second)
}

// seek goes to the first frame due at a time or after it.
func (t *track) seek(at time.Duration) {
	position := t.enter(at)
	t.next = sort.Search(len(t.frames), func(i int) bool { return t.frames[i].At >= position })
	t.wrap()
}

// show goes to the frame that shows at a time, or in a silence to the next one.
func (t *track) show(at time.Duration) {
	position := t.enter(at)
	t.next = len(t.frames)
	if position < t.end {
		t.next = sort.Search(len(t.frames), func(i int) bool { return t.frames[i].At > position }) - 1
	}
	t.wrap()
}

// enter goes to the loop under way at a time, and gives the position in it.
func (t *track) enter(at time.Duration) time.Duration {
	position := (at - t.start) % t.length
	if position < 0 {
		position += t.length
	}
	t.start = at - position
	return position
}

// wrap goes on with the next loop after the last frame.
func (t *track) wrap() {
	if t.next == len(t.frames) {
		t.next, t.start = 0, t.start+t.length
	}
}
