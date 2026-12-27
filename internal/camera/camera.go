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

// Package camera is the model of a camera: its identity, scopes, users,
// network, clock and media profiles. It is the one owner of that state, and
// knows nothing of the protocols that show it and change it.
//
// Every method may be called by several goroutines at once. What a camera
// gives is a copy, and what it is given is copied.
package camera

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/ontavu/cams-go-utils/utils"
	"github.com/ontavu/cams-mock/internal/uuid"
)

// ErrBadSetting refuses a value that no sentinel of its own names.
const ErrBadSetting = utils.ConstError("bad setting")

// RebootTime is how long a camera is down when it reboots.
const RebootTime = 5 * time.Second

const (
	maxPort     = 65535
	maxLabelLen = 64 // characters of a display name, as tt:Name of the ONVIF schema

	// rebootQueue is room for the one reboot that a camera can be in.
	rebootQueue = 1
)

// The same as in config: a name is a segment of a path, and part of a scope.
var namePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`)

const nameRule = "want 1 to 63 characters among the letters, digits, '.', '_' and '-' of ASCII, " +
	"the first a letter or a digit"

// Spec is what a camera is made from, and what FactoryDefault restores: a soft one keeps the
// network.
type Spec struct {
	Name, Host         string // Host is a name, or an address without brackets
	UUID               uuid.UUID
	HTTPPort, RTSPPort int
	Modes              []VideoMode    // what the clip can feed
	Profiles           []ProfileSpec  // empty: main, sub and mjpeg, from Modes
	Audio              AudioMode      // of no Codec for a camera without sound
	Users              []User         // may be empty, without authentication
	Zone               *time.Location // nil for UTC
	Version            string         // of the firmware
}

// ChangeKind is what a Change is about.
type ChangeKind int

// The changes a camera tells of.
const (
	ScopesChanged    ChangeKind = iota
	DiscoveryChanged            // whether it is Discoverable
	ProfileChanged              // its configurations, or their video mode; or it was deleted
	WentDown
	CameUp
)

// Change is something that happened to a camera.
type Change struct {
	Kind    ChangeKind
	Profile string // the token of the profile, for ProfileChanged
}

// Camera is one camera.
type Camera struct {
	spec    Spec // checked, and never written to
	home    zone // of the Spec
	reboots chan time.Time

	mu              sync.Mutex
	callbacks       []func(Change)
	down            bool
	metadataVersion uint32 // it never goes back
	state           state
}

// state is all that a hard FactoryDefault restores.
type state struct {
	scopes        []string // the configurable ones
	discoverable  bool
	users         []User
	network       Network
	clock         clock
	profiles      []Profile
	videoSources  []SourceConfig
	videoEncoders []VideoEncoder
	audioSources  []SourceConfig
	audioEncoders []AudioEncoder
	metadata      []Metadata
}

// New makes a camera, once all of its Spec is checked.
func New(spec Spec) (*Camera, error) {
	checked, err := spec.check()
	if err != nil {
		return nil, fmt.Errorf("camera %s: %w", quote(spec.Name), err)
	}
	home, err := homeZone(checked.Zone, time.Now())
	if err != nil {
		return nil, fmt.Errorf("camera %s: %w", quote(spec.Name), err)
	}
	return &Camera{
		spec:            checked,
		home:            home,
		reboots:         make(chan time.Time, rebootQueue),
		metadataVersion: 1,
		state:           initialState(checked, home),
	}, nil
}

// check gives the Spec that the camera keeps: slices of its own, and nothing
// left to be guessed.
func (spec Spec) check() (Spec, error) {
	if !namePattern.MatchString(spec.Name) {
		return Spec{}, fmt.Errorf("%w: name: %s", ErrBadSetting, nameRule)
	}
	if spec.Host == "" {
		return Spec{}, fmt.Errorf("%w: no host", ErrBadSetting)
	}
	var err error
	if spec.UUID, err = uuid.Parse(string(spec.UUID)); err != nil {
		return Spec{}, fmt.Errorf("%w: UUID: %w", ErrBadSetting, err)
	}
	if err := checkPort(spec.HTTPPort); err != nil {
		return Spec{}, fmt.Errorf("HTTP: %w", err)
	}
	if err := checkPort(spec.RTSPPort); err != nil {
		return Spec{}, fmt.Errorf("RTSP: %w", err)
	}
	if len(spec.Modes) == 0 {
		return Spec{}, fmt.Errorf("%w: no video mode", ErrBadSetting)
	}
	for _, m := range spec.Modes {
		if err := m.check(); err != nil {
			return Spec{}, err
		}
	}
	spec.Modes = slices.Clone(spec.Modes)
	if err := spec.Audio.check(); err != nil {
		return Spec{}, err
	}
	if spec.Profiles, err = initialProfiles(spec.Profiles, spec.Modes); err != nil {
		return Spec{}, err
	}
	if spec.Users, err = addUsers(nil, spec.Users); err != nil {
		return Spec{}, err
	}
	if spec.Zone == nil {
		spec.Zone = time.UTC
	}
	return spec, nil
}

// initialState makes the state of a camera that nobody has changed. It shares
// nothing with the Spec, nor with what an earlier call gave.
func initialState(spec Spec, home zone) state {
	s := state{
		discoverable: true,
		users:        slices.Clone(spec.Users),
		network:      initialNetwork(spec),
		clock:        clock{zone: home, daylight: home.summer},
	}
	s.setMedia(spec)
	return s
}

// Name is the name of the camera, a segment of its addresses.
func (c *Camera) Name() string { return c.spec.Name }

// UUID identifies the camera.
func (c *Camera) UUID() uuid.UUID { return c.spec.UUID }

// Version is that of the firmware.
func (c *Camera) Version() string { return c.spec.Version }

// String is what a log shows of a camera. Without it, the fmt package would
// print its fields, the passwords of the users among them.
func (c *Camera) String() string { return "camera " + c.spec.Name }

// GoString is String, for %#v.
func (c *Camera) GoString() string { return c.String() }

// ServiceURL is the address of an ONVIF service: http://host:port/onvif/service.
func (c *Camera) ServiceURL(service string) string {
	return c.address("http", c.spec.HTTPPort, ServicePath(service))
}

// ServicePath is the path of a ServiceURL, which is the same for every camera.
func ServicePath(service string) string { return "/onvif/" + service }

// StreamURL is the address of a profile's stream: rtsp://host:port/camera/profile,
// or the same under http for RTSP tunnelled through HTTP, on the port of the web
// service, as ONVIF Media section 5.15.1 wants.
func (c *Camera) StreamURL(profile string, tunnel bool) string {
	scheme, port := "rtsp", c.spec.RTSPPort
	if tunnel {
		scheme, port = "http", c.spec.HTTPPort
	}
	return c.address(scheme, port, "/"+c.spec.Name+"/"+profile)
}

func (c *Camera) address(scheme string, port int, path string) string {
	u := url.URL{Scheme: scheme, Host: net.JoinHostPort(c.spec.Host, strconv.Itoa(port)), Path: path}
	return u.String()
}

// OnChange registers a function that is told of every change. It is called
// before Run, and before anything changes the camera. The functions are called
// in the order they were registered, with no lock held, so that they may call
// any method of the camera.
//
// WentDown and CameUp come from the goroutine of Run, one after the other. The
// others come from the goroutine that made the change, before its call returns,
// so a function may be called by several goroutines at once.
func (c *Camera) OnChange(f func(Change)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.callbacks = append(c.callbacks, f)
}

// emit tells of changes, with the lock released.
func (c *Camera) emit(changes ...Change) {
	c.mu.Lock()
	callbacks := c.callbacks
	c.mu.Unlock()
	for _, change := range changes {
		for _, f := range callbacks {
			f(change)
		}
	}
}

// update lets f change the state with the lock held, then tells of the changes
// that f gives, with the lock released. When f fails, it has changed nothing.
func (c *Camera) update(f func(s *state) ([]Change, error)) error {
	changes, err := c.locked(f)
	if err != nil {
		return err
	}
	c.emit(changes...)
	return nil
}

// locked releases the lock even if f panics: the HTTP server recovers from it,
// and the camera has to go on.
func (c *Camera) locked(f func(s *state) ([]Change, error)) ([]Change, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return f(&c.state)
}

// Reboot takes the camera down for RebootTime, after which it is as it was. It
// does nothing to a camera that is down already.
//
// It is Run that brings the camera back. Without it, or once it has returned, a
// camera that went down stays down.
func (c *Camera) Reboot() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.reboot()
}

// reboot is Reboot, with the lock held.
func (c *Camera) reboot() {
	if c.down {
		return
	}
	c.down = true
	// It never blocks: Run takes one reboot out before it ends it, and there is no
	// other until then.
	c.reboots <- time.Now().Add(RebootTime)
}

// FactoryDefault restores what the Spec gave, then reboots. Unless it is hard, it
// keeps the network as it is: the camera has to be reachable at the same address
// after it, ONVIF Core section 8.3.8.
//
// Of all that it changes, only WentDown and CameUp tell: they close and announce
// everything. A camera that is down already comes back when it was to.
func (c *Camera) FactoryDefault(hard bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	restored := initialState(c.spec, c.home)
	if !hard {
		restored.network = c.state.network
	}
	if !sameSet(c.state.scopes, restored.scopes) {
		c.metadataVersion++
	}
	c.state = restored
	c.reboot()
}

// Down tells whether the camera is rebooting: nobody is to be answered then.
func (c *Camera) Down() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.down
}

// Run sees the reboots through until ctx ends. WentDown and CameUp are emitted
// from here alone, so that they stay in order however long a function that is
// told of them takes: a Bye sent after the Hello would lose the camera.
func (c *Camera) Run(ctx context.Context) {
	for {
		var until time.Time
		select {
		case <-ctx.Done():
		case until = <-c.reboots:
		}
		// Asked again here and below, since select draws among what is ready.
		if ctx.Err() != nil {
			return
		}
		c.emit(Change{Kind: WentDown})
		select {
		case <-ctx.Done():
		case <-time.After(time.Until(until)):
		}
		if ctx.Err() != nil {
			return
		}
		c.mu.Lock()
		c.down = false
		c.mu.Unlock()
		c.emit(Change{Kind: CameUp})
	}
}

// quote is what an error quotes of a client's string, which has any length.
func quote(s string) string { return fmt.Sprintf("%.64q", s) }

// checkLabel checks a display name, which may be empty.
func checkLabel(name string) error {
	if !utf8.ValidString(name) || utf8.RuneCountInString(name) > maxLabelLen {
		return fmt.Errorf("%w: name %s: want at most %d characters of UTF-8", ErrBadSetting, quote(name), maxLabelLen)
	}
	return nil
}

func checkPort(port int) error {
	if port < 1 || port > maxPort {
		return fmt.Errorf("%w: port %d: want 1 to %d", ErrBadSetting, port, maxPort)
	}
	return nil
}

func checkRange(what string, value, least, most int) error {
	if value < least || value > most {
		return fmt.Errorf("%w: %s %d: want %d to %d", ErrBadSetting, what, value, least, most)
	}
	return nil
}
