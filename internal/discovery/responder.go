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
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"net/netip"
	"slices"
	"sync"
	"time"

	"github.com/ontavu/cams-go-utils/utils"
	"github.com/ontavu/cams-mock/internal/uuid"
	"github.com/ontavu/go-wsd/v2/wsd/transport"
)

// ErrNoSocket is what Run fails with when it can neither hear nor speak.
const ErrNoSocket = utils.ConstError("no socket for discovery")

const (
	// maxDelay is the longest that a camera waits before it answers or says Hello, so
	// that they do not all speak at once.
	maxDelay = 500 * time.Millisecond

	// The second copy of a message leaves that long after the first.
	minRepeat = 50 * time.Millisecond
	maxRepeat = 250 * time.Millisecond

	// sendTime is how long a datagram waits for room in its socket before it is
	// dropped, enough for a few to leave. What is sent to hosts that do not exist
	// fills the socket for seconds, while the kernel looks for them, and whatever is
	// due waits behind it: a second at most, for two copies of maxAnswers.
	sendTime = time.Millisecond

	// A request is known for that long, and as one of that many.
	seenTime = 10 * time.Second
	maxSeen  = 256

	// A source has that many requests answered at once, then one each time that
	// refill has passed. That many sources are known.
	burst      = 8
	refill     = 500 * time.Millisecond
	maxSources = 1024

	// maxAnswers is how many answers wait, each until both of its copies have left.
	maxAnswers = 512

	// networksTime is how long the networks of the link are taken for what they were.
	networksTime = 10 * time.Second

	// readPause follows an error of reading, which may well come again at once.
	readPause = time.Second

	// logTime is the least between two lines about what is dropped.
	logTime = time.Minute

	// hopLimit keeps what is said to the group on the link.
	hopLimit = 1

	// requestQueue is how many requests wait for the goroutine of Run. When it is
	// full the readers wait, and the kernel drops what their sockets cannot hold.
	requestQueue = 4

	// wakeQueue is room for one signal: it says that there is something to look at,
	// not how many times.
	wakeQueue = 1
)

// Target is a camera, as discovery sees it. Its methods may be called at any time
// between New and the end of Run, by a goroutine that holds no lock.
type Target interface {
	UUID() uuid.UUID // always the same
	XAddr() string   // the address of its device service
	ScopeURIs() []string
	MetadataVersion() uint32
	Discoverable() bool // its discovery mode, ONVIF Core section 7.2
	Down() bool         // it is rebooting
}

// conn is a socket.
type conn interface {
	ReadFrom([]byte) (int, net.Addr, error)
	WriteTo([]byte, net.Addr) (int, error)
	SetWriteDeadline(time.Time) error
	Close() error
}

// family is the sockets of an IP family.
type family struct {
	in    conn // bound to the port of discovery: it hears the group, and answers
	out   conn // it speaks to the group
	group net.Addr
}

// Responder does the discovery of the cameras of a process.
type Responder struct {
	iface    *net.Interface
	targets  []Target
	places   map[uuid.UUID]int // of the targets
	open     []func() (family, error)
	networks func() ([]netip.Prefix, error)
	draw     func(most time.Duration) time.Duration
	instance int64

	wake   chan struct{} // there is something in wanted
	mu     sync.Mutex    // for wanted alone
	wanted []kind        // for each target, the last of Hello and Bye that was asked for, or empty
}

// New makes the Responder of cameras that are reached by an interface. It does not
// look at whether the interface is fit for it, but Run fails when there is none.
func New(iface *net.Interface, targets []Target) *Responder {
	var open []func() (family, error)
	for _, t := range transport.TargetsFor(iface) {
		open = append(open, func() (family, error) { return openFamily(iface, t) })
	}
	networks := func() ([]netip.Prefix, error) { return networksOf(iface) }
	return newResponder(iface, targets, open, networks, rand.N[time.Duration])
}

func newResponder(iface *net.Interface, targets []Target, open []func() (family, error),
	networks func() ([]netip.Prefix, error), draw func(time.Duration) time.Duration) *Responder {
	r := &Responder{
		iface:    iface,
		targets:  targets,
		places:   map[uuid.UUID]int{},
		open:     open,
		networks: networks,
		draw:     draw,
		instance: time.Now().Unix(),
		wake:     make(chan struct{}, wakeQueue),
		wanted:   make([]kind, len(targets)),
	}
	for i, t := range targets {
		r.places[t.UUID()] = i
	}
	return r
}

// Hello announces a camera, or what has changed of it. It may be called by any
// goroutine, at any time, and does not wait: Run sends the message within half a
// second, and it says what the camera is then. Of the calls that nothing has come of
// yet, the last one for each camera counts. But a camera that is down when Run takes
// the call has no Hello to say, and the call then counts as one of Bye. Those before
// Run add nothing to it.
func (r *Responder) Hello(t Target) { r.want(t, hello) }

// Bye takes leave of a camera that goes down, unless no Hello of it has left. It is
// called as Hello is.
func (r *Responder) Bye(t Target) { r.want(t, bye) }

func (r *Responder) want(t Target, k kind) {
	i, ok := r.places[t.UUID()]
	if !ok {
		return // New was not given it
	}
	r.mu.Lock()
	r.wanted[i] = k
	r.mu.Unlock()
	select {
	case r.wake <- struct{}{}:
	default: // the signal of another call is there already
	}
}

// Run says Hello for every camera, then answers, until ctx ends. It then says Bye
// for each, which takes a second at most, and returns nil once its sockets are
// closed and its goroutines have ended. It is called once. A family of addresses
// that cannot be opened is done without, and when none can be, Run fails with
// ErrNoSocket.
func (r *Responder) Run(ctx context.Context) error {
	if r.iface == nil {
		// Package net would take the default one, a network that nobody named.
		return fmt.Errorf("%w: no interface was given", ErrNoSocket)
	}
	families, err := r.openAll()
	if err != nil {
		return err
	}
	// The sockets are closed first, which is what releases the readers.
	var readers sync.WaitGroup
	defer readers.Wait()
	defer closeAll(families)

	s := &session{
		Responder: r,
		families:  families,
		link:      link{read: r.networks, zone: r.iface.Name},
		requests:  make(chan received, requestQueue),
		scopes:    make([]scopeList, len(r.targets)),
		said:      make([]bool, len(r.targets)),
		seen:      map[identity]time.Time{},
		sources:   map[netip.Addr]allowance{},
	}
	for _, f := range families {
		readers.Go(func() { s.read(ctx, f.in) })
	}
	s.run(ctx)
	s.farewell()
	return nil
}

func (r *Responder) openAll() ([]family, error) {
	var families []family
	var failed error = ErrNoSocket
	for _, open := range r.open {
		f, err := open()
		if err != nil {
			utils.Logger.Warn().Err(err).Msg("discovery: a family of addresses is left out")
			failed = fmt.Errorf("%w: %w", failed, err)
			continue
		}
		families = append(families, f)
	}
	if len(families) == 0 {
		return nil, failed
	}
	return families, nil
}

func closeAll(families []family) {
	for _, f := range families {
		for _, c := range []conn{f.in, f.out} {
			if err := c.Close(); err != nil {
				// Nothing more can be done of it, and nothing more is sent.
				utils.Logger.Warn().Err(err).Msg("discovery: close a socket")
			}
		}
	}
}

// session is what Run knows. A goroutine for each family reads its socket, and hands
// over the requests; the one that called Run does all the rest, and alone sends.
type session struct {
	*Responder
	families []family

	// For both sorts of goroutines:
	link     link
	requests chan received

	// For that of Run alone:
	scopes        []scopeList              // for each target
	answers       queue                    // at most maxAnswers
	announcements queue                    // at most one for each target
	said          []bool                   // for each target, whether its Hello has left since its last Bye
	seen          map[identity]time.Time   // when a request came first; at most maxSeen
	sources       map[netip.Addr]allowance // at most maxSources
	lost          losses
	number        uint64 // of the last message
}

// received is a request, and where it came from.
type received struct {
	request
	source netip.AddrPort
	from   net.Addr // the same, for via
	via    conn
}

// identity is what the copies of a request have in common. A client may send one
// request over IPv4 and over IPv6, and wait for answers to both.
type identity struct {
	messageID string
	source    netip.AddrPort
}

// message is one that waits for its time to leave.
type message struct {
	due    time.Time
	kind   kind
	target int    // its place
	data   []byte // nil until the first copy has left, then the second is the same
	// Of an answer alone:
	relatesTo string
	via       conn
	to        net.Addr
}

// queue is messages in the order in which they leave.
type queue []message

func (q *queue) add(m message) {
	i, _ := slices.BinarySearchFunc(*q, m.due, func(have message, due time.Time) int {
		if have.due.After(due) {
			return 1
		}
		return -1 // after those of the same instant
	})
	*q = slices.Insert(*q, i, m)
}

func (q *queue) take() message {
	m := (*q)[0]
	*q = slices.Delete(*q, 0, 1)
	return m
}

// run sends what is due, and takes what comes in, until ctx ends.
func (s *session) run(ctx context.Context) {
	s.mu.Lock()
	clear(s.wanted) // every camera says Hello, whatever was asked for before
	s.mu.Unlock()
	for i := range s.targets {
		s.announce(i, hello)
	}
	for ctx.Err() == nil {
		// Looked at before anything leaves: a Bye takes away a Hello that is due.
		select {
		case <-s.wake:
			s.collect()
		default:
		}
		var alarm <-chan time.Time
		if due, act := s.next(); act != nil {
			wait := time.Until(due)
			if wait <= 0 {
				act()
				continue
			}
			alarm = time.After(wait)
		}
		select {
		case <-ctx.Done():
		case <-s.wake:
			s.collect()
		case q := <-s.requests:
			s.accept(q)
		case <-alarm:
		}
	}
}

// next gives what there is to do first, and when: nil for nothing.
func (s *session) next() (due time.Time, act func()) {
	for _, q := range []*queue{&s.answers, &s.announcements} {
		if len(*q) > 0 && (act == nil || (*q)[0].due.Before(due)) {
			due, act = (*q)[0].due, func() { s.deliver(q.take()) }
		}
	}
	if at, ok := s.lost.due(); ok && (act == nil || at.Before(due)) {
		due, act = at, s.lost.log
	}
	return due, act
}

// farewell says Bye for each camera whose Hello has left. The last copy leaves within
// maxRepeat, or later by sendTime for each that finds no room: for 32 cameras and two
// families of addresses, that is less than half a second.
func (s *session) farewell() {
	for i := range s.targets {
		s.announce(i, bye)
	}
	for len(s.announcements) > 0 {
		m := s.announcements.take()
		time.Sleep(time.Until(m.due))
		s.deliver(m)
	}
	if at, ok := s.lost.due(); ok && !at.After(time.Now()) {
		s.lost.log()
	}
}

// collect announces what Hello and Bye were called for.
func (s *session) collect() {
	s.mu.Lock()
	wanted := slices.Clone(s.wanted)
	clear(s.wanted)
	s.mu.Unlock()
	for i, k := range wanted {
		if k != "" {
			s.announce(i, k)
		}
	}
}

// announce makes a Hello or a Bye wait for its time, in place of the one that
// waits for the same target.
//
// A Hello of a camera that is down is a Bye. Something of it may change just as it goes
// down: a Hello would then take the place of a Bye that has not left, and be dropped
// itself, for a camera that is down says none. It would go without a word.
func (s *session) announce(target int, k kind) {
	if k == hello && s.targets[target].Down() {
		k = bye
	}
	if i := slices.IndexFunc(s.announcements, func(m message) bool { return m.target == target }); i >= 0 {
		// A Hello that has not left will say what there is to say, and any Bye does.
		if m := s.announcements[i]; m.kind == k && (k == bye || m.data == nil) {
			return
		}
		s.announcements = slices.Delete(s.announcements, i, i+1)
	}
	due := time.Now()
	if k == hello {
		due = due.Add(s.draw(maxDelay))
	}
	s.announcements.add(message{due: due, kind: k, target: target})
}

// accept makes the answers to a request wait for their times, each after a delay
// of its own. A request that brings none leaves no trace: nothing is remembered of it,
// and nothing taken from the allowance of its source. Otherwise a flood of requests for
// no camera would have what is known of the others forgotten.
//
// The allowance is looked at before the match, which may take several times as long as the
// reading, and taken from after it. So a source that has nothing left is refused at once,
// whatever it asks for, or its flood would keep this goroutine from the requests of others.
// One that only asks for what no camera has keeps its allowance, and is matched each time: its
// flood still keeps this goroutine from the others. This is accepted: to stop it takes
// remembering who asks for nothing, which a flood would turn against the others, as above.
//
// Those that are answered hold places in the queue, which bounds how many there are, but
// one that a single camera answers holds a single place. So 32 sources on the link that ask
// for one camera, eight times each, still have the copies of a Probe forgotten, and its
// client is sent its answers twice. A thousand have the allowances forgotten, and an address
// is sent more than its own. This is accepted: it takes that many sources on the link, and
// what it brings goes through the queue as well.
func (s *session) accept(q received) {
	now := time.Now()
	id := identity{messageID: q.messageID, source: q.source}
	if first, ok := s.seen[id]; ok && now.Sub(first) < seenTime {
		return
	}
	left, ok := s.allowanceOf(q.source.Addr(), now)
	if !ok {
		s.lost.limited++
		s.lost.source = q.source
		return
	}
	found := q.matching(s.targets, s.scopes)
	if len(found) == 0 {
		return
	}
	if len(s.answers)+len(found) > maxAnswers {
		// Not one of them, for half of the cameras would look like all of them. The next
		// copy of the request may do better.
		s.lost.full++
		s.lost.source = q.source
		return
	}
	s.charge(q.source.Addr(), left)
	remember(s.seen, maxSeen, id, now, func(first time.Time) time.Time { return first })
	answer := probeMatches
	if q.kind == resolve {
		answer = resolveMatches
	}
	for _, i := range found {
		s.answers.add(message{due: now.Add(s.draw(maxDelay)), kind: answer, target: i,
			relatesTo: q.messageID, via: q.via, to: q.from})
	}
}

// deliver sends a copy of a message that is due, if its target is to be heard. The
// first copy is made now, and brings the second.
func (s *session) deliver(m message) {
	first := m.data == nil
	if !s.speaks(m, first) {
		return
	}
	if first {
		s.number++
		data, err := compose(m.kind, s.targets[m.target], m.relatesTo, uuid.V4(),
			sequence{InstanceID: s.instance, MessageNumber: s.number})
		if err != nil {
			s.lost.fail(err)
			return
		}
		m.data = data
	}
	waiting := &s.announcements
	left := false
	if m.via != nil {
		waiting = &s.answers
		left = s.send(m.via, m.data, m.to)
	} else {
		for _, f := range s.families {
			left = s.send(f.out, m.data, f.group) || left
		}
	}
	switch {
	case m.kind == hello && left:
		s.said[m.target] = true
	case m.kind == bye:
		s.said[m.target] = false
	}
	if first {
		m.due = time.Now().Add(minRepeat + s.draw(maxRepeat-minRepeat))
		waiting.add(m)
	}
}

// speaks tells whether a copy of m may leave now: ONVIF Core section 7.2 wants a
// camera that is not discoverable silent, and one that is down is not there.
func (s *session) speaks(m message, first bool) bool {
	t := s.targets[m.target]
	if !t.Discoverable() {
		return false
	}
	if m.kind == bye {
		return s.said[m.target] || !first
	}
	return !t.Down()
}

// send sends a datagram, and counts it when it does not leave: whoever asks from an
// address that cannot be answered decides how often that is.
func (s *session) send(c conn, data []byte, to net.Addr) bool {
	err := c.SetWriteDeadline(time.Now().Add(sendTime))
	if err == nil {
		_, err = c.WriteTo(data, to)
	}
	if err != nil {
		s.lost.fail(err)
	}
	return err == nil
}

// losses counts what is dropped. It is logged now and then, and not each time: a
// flood is not to fill the log as well.
type losses struct {
	limited int            // requests of sources that ask too often
	full    int            // requests whose answers found no room
	source  netip.AddrPort // of the last of them
	unsent  int            // datagrams that could not be sent
	err     error          // why the last could not
	logged  time.Time
}

func (l *losses) fail(err error) {
	l.unsent++
	l.err = err
}

// due is when to log what there is, and false when there is nothing.
func (l *losses) due() (time.Time, bool) {
	return l.logged.Add(logTime), l.limited+l.full+l.unsent > 0
}

func (l *losses) log() {
	line := utils.Logger.Warn().Int("limited", l.limited).Int("full", l.full).Int("unsent", l.unsent)
	if l.source.IsValid() {
		line = line.Stringer("source", l.source) // 63 characters at most
	}
	line.Err(l.err).Msg("discovery: requests over the limits, and datagrams that could not be sent")
	*l = losses{logged: time.Now()}
}

// read hands the requests that a socket receives to the goroutine of Run, until
// the socket is closed or ctx ends.
func (s *session) read(ctx context.Context, c conn) {
	// No datagram is longer, and what would be cut short does not parse.
	buf := make([]byte, maxDatagram)
	for {
		n, from, err := c.ReadFrom(buf)
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil {
			utils.Logger.Warn().Err(err).Msg("discovery: read a socket")
			select {
			case <-ctx.Done():
				return
			case <-time.After(readPause):
			}
			continue
		}
		// The source comes first: nobody else than the link has a datagram parsed.
		source := sourceOf(from)
		if !s.link.has(source.Addr()) {
			continue
		}
		q, ok := parse(buf[:n])
		if !ok {
			continue
		}
		select {
		case <-ctx.Done():
			return
		case s.requests <- received{request: q, source: source, from: from, via: c}:
		}
	}
}

// openFamily opens the sockets of a family on an interface.
func openFamily(iface *net.Interface, t transport.Target) (family, error) {
	in, err := t.ListenMulticast(iface)
	if err != nil {
		return family{}, fmt.Errorf("listen on %s to %s: %w", iface.Name, t.GroupAddr(), err)
	}
	dialed, err := t.Dial(iface, hopLimit)
	if err != nil {
		return family{}, errors.Join(fmt.Errorf("speak on %s to %s: %w", iface.Name, t.GroupAddr(), err), in.Close())
	}
	// It is a socket of the net package underneath, though its interface does not say
	// all that it does.
	out, ok := dialed.(conn)
	if !ok {
		return family{}, errors.Join(fmt.Errorf("%T: %w", dialed, errors.ErrUnsupported), in.Close(), dialed.Close())
	}
	return family{in: in, out: out, group: t.GroupAddr()}, nil
}
