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

package discovery

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"hash/fnv"
	"net/netip"
	"sync/atomic"
	"time"

	"github.com/ontavu/cams-go-utils/utils"
	"github.com/ontavu/cams-mock/internal/soap"
	"github.com/ontavu/go-swarm"
)

const (
	// maxDatagram is the largest datagram read: a longer one is cut, is then no
	// XML, and is dropped.
	maxDatagram = 8 << 10

	// maxPending bounds the answers that wait for their time. Beyond it a Probe
	// is dropped: a client sends each of its own several times over.
	maxPending = 32

	// maxAnswers is how many Probes are answered in a second, all clients taken
	// together. A Probe says itself where its answer goes, and the answer is the
	// longer of the two: without a limit, whoever forges an address could have
	// the camera flood it.
	maxAnswers = 20

	// maxDelay is APP_MAX_DELAY, WS-Discovery section 2.4: a camera waits up to
	// that before it answers a multicast message, or says Hello, so that those of
	// a link do not all speak at once.
	maxDelay = 500 * time.Millisecond

	// maxReadErrors is how many reads may fail in a row before the socket is
	// taken for broken. One that fails now and then is not: some systems report
	// on it that an earlier answer found nobody.
	maxReadErrors = 8
)

// Conn is what the responder needs of a UDP socket. SetReadDeadline is safe to
// call while a read is under way, and ends it.
type Conn interface {
	ReadFromUDPAddrPort([]byte) (int, netip.AddrPort, error)
	WriteToUDPAddrPort([]byte, netip.AddrPort) (int, error)
	SetReadDeadline(time.Time) error
}

// Responder speaks for one camera.
type Responder struct {
	target   Target
	now      func() time.Time
	newID    func() string
	delay    time.Duration
	instance int64
	number   atomic.Uint64
}

// NewResponder speaks for a camera that starts now.
func NewResponder(target Target, now func() time.Time) *Responder {
	return &Responder{
		target:   target,
		now:      now,
		newID:    newMessageID,
		delay:    delayOf(target.EndpointReference),
		instance: now().Unix(),
	}
}

// delayOf spreads the cameras of a link over maxDelay. WS-Discovery asks for a
// random wait; this one is drawn from the camera's identifier, so that it is the
// same at every run.
func delayOf(id string) time.Duration {
	h := fnv.New32a()
	h.Write([]byte(id)) // never fails: hash.Hash
	return time.Duration(h.Sum32()%uint32(maxDelay/time.Millisecond)) * time.Millisecond
}

// newMessageID is a URN:UUID, version 4: ONVIF Core section 7.1.
func newMessageID() string {
	var b [16]byte
	rand.Read(b[:]) // never fails: crypto/rand ends the program instead
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b[:])
	return "urn:uuid:" + h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

func (r *Responder) marshal(action, to, relatesTo string, body any) ([]byte, error) {
	h := header{MessageID: r.newID(), RelatesTo: relatesTo, To: to, Action: action}
	h.Sequence.Instance = r.instance
	h.Sequence.Number = r.number.Add(1)
	return soap.Marshal(namespaces, h, body)
}

func (r *Responder) hello() ([]byte, error) {
	return r.marshal(actionHello, toEverybody, "", r.target.describe("d:Hello"))
}

// bye says which camera leaves, and nothing else of it.
func (r *Responder) bye() ([]byte, error) {
	leaving := Target{EndpointReference: r.target.EndpointReference}.describe("d:Bye")
	leaving.Types, leaving.Metadata = "", 0
	return r.marshal(actionBye, toEverybody, "", leaving)
}

func (r *Responder) probeMatches(relatesTo string) ([]byte, error) {
	return r.marshal(actionProbeMatches, toTheSender, relatesTo, struct {
		XMLName xml.Name `xml:"d:ProbeMatches"`
		Match   description
	}{Match: r.target.describe("d:ProbeMatch")})
}

// answer is a datagram that waits for its time.
type answer struct {
	to   netip.AddrPort
	data []byte
	due  time.Time
}

// Serve answers the Probes a socket receives until ctx is done, which is no
// error.
func (r *Responder) Serve(ctx context.Context, conn Conn) error {
	pending := make(chan answer, maxPending)
	var failed error
	swarm.EnsembleRun(ctx,
		func(ctx context.Context) { failed = r.receive(ctx, conn, pending) },
		func(ctx context.Context) { r.send(ctx, conn, pending) },
		// A read knows nothing of ctx: moving its deadline is what ends it.
		func(ctx context.Context) {
			<-ctx.Done()
			if err := conn.SetReadDeadline(time.Unix(1, 0)); err != nil {
				utils.Logger.Warn().Err(err).Msg("discovery socket")
			}
		})
	return failed
}

// receive reads the Probes, and queues what they are answered.
func (r *Responder) receive(ctx context.Context, conn Conn, pending chan<- answer) error {
	buf := make([]byte, maxDatagram)
	limit := limiter{most: maxAnswers}
	var dropped, failures int
	defer func() {
		if dropped > 0 {
			utils.Logger.Warn().Int("probes", dropped).Msg("dropped, too many at once")
		}
	}()
	for {
		n, from, err := conn.ReadFromUDPAddrPort(buf)
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			if failures++; failures >= maxReadErrors {
				return fmt.Errorf("discovery socket: %w", err)
			}
			utils.Logger.Debug().Err(err).Msg("discovery socket")
			continue
		}
		failures = 0

		// ONVIF Core section 7.3.6: a message that cannot be read is dropped in
		// silence, and so is one that is not for this camera.
		p, err := parseProbe(buf[:n])
		if err != nil {
			if !errors.Is(err, errNotAProbe) {
				utils.Logger.Debug().Err(err).Stringer("from", from).Msg("datagram dropped")
			}
			continue
		}
		if !r.target.matches(p) {
			continue
		}
		now := r.now()
		if !limit.allow(now) {
			dropped++
			continue
		}
		data, err := r.probeMatches(p.messageID)
		if err != nil {
			return err
		}
		select {
		case pending <- answer{to: from, data: data, due: now.Add(r.delay)}:
		default:
			dropped++
		}
	}
}

// send writes each answer when its time has come. They all wait as long, so the
// first one queued is the first one due.
func (r *Responder) send(ctx context.Context, conn Conn, pending <-chan answer) {
	for {
		select {
		case <-ctx.Done():
			return
		case a := <-pending:
			if !wait(ctx, a.due.Sub(r.now())) {
				return
			}
			if _, err := conn.WriteToUDPAddrPort(a.data, a.to); err != nil {
				utils.Logger.Debug().Err(err).Stringer("to", a.to).Msg("probe not answered")
				continue
			}
			utils.Logger.Debug().Stringer("to", a.to).Msg("probe answered")
		}
	}
}

// wait returns false when ctx is done first.
func wait(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// limiter allows so many events in each second.
type limiter struct {
	most  int
	since time.Time
	count int
}

func (l *limiter) allow(now time.Time) bool {
	if now.Sub(l.since) >= time.Second || now.Before(l.since) {
		l.since, l.count = now, 0
	}
	if l.count >= l.most {
		return false
	}
	l.count++
	return true
}
