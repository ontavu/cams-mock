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

package camera

import (
	"fmt"
	"net/url"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/ontavu/cams-go-utils/utils"
)

// What a change of the scopes is refused with.
const (
	ErrFixedScope    = utils.ConstError("a fixed scope cannot be removed")
	ErrNoScope       = utils.ConstError("no such scope")
	ErrTooManyScopes = utils.ConstError("too many scopes")
)

// MaxScopes is the most configurable scopes a camera has, beside the fixed ones.
const MaxScopes = 32

const (
	maxScopeLen = 256 // bytes
	scopePrefix = "onvif://www.onvif.org/"
)

// Scope is a property of the camera that a client can look for: ONVIF Core
// section 7.3.2.2.
type Scope struct {
	URI   string
	Fixed bool // it cannot be removed
}

// fixedScopes has the entries that ONVIF Core section 7.3.2.2.1 asks to be
// fixed, the profile, the hardware and the name, and the type of the device.
func (c *Camera) fixedScopes() []string {
	return []string{
		scopePrefix + "Profile/Streaming",
		scopePrefix + "hardware/cams-mock",
		scopePrefix + "name/" + c.spec.Name,
		scopePrefix + "type/video_encoder",
	}
}

// Scopes are the fixed scopes, then the configurable ones in the order they came.
func (c *Camera) Scopes() []Scope {
	c.mu.Lock()
	defer c.mu.Unlock()
	var all []Scope
	for _, uri := range c.fixedScopes() {
		all = append(all, Scope{URI: uri, Fixed: true})
	}
	for _, uri := range c.state.scopes {
		all = append(all, Scope{URI: uri})
	}
	return all
}

// SetScopes replaces the configurable scopes. A client may send back the whole
// list it read: the fixed ones in it are skipped, and so is one given twice.
func (c *Camera) SetScopes(uris []string) error {
	return c.setScopes(func([]string) ([]string, error) { return c.addScopes(nil, uris) })
}

// AddScopes adds configurable scopes, and skips those that are there already.
func (c *Camera) AddScopes(uris []string) error {
	return c.setScopes(func(have []string) ([]string, error) { return c.addScopes(have, uris) })
}

// RemoveScopes removes configurable scopes: all of them, or none.
func (c *Camera) RemoveScopes(uris []string) error {
	return c.setScopes(func(have []string) ([]string, error) {
		for _, uri := range uris {
			if slices.Contains(c.fixedScopes(), uri) {
				return nil, fmt.Errorf("%w: %s", ErrFixedScope, quote(uri))
			}
			i := slices.Index(have, uri)
			if i < 0 {
				return nil, fmt.Errorf("%w: %s", ErrNoScope, quote(uri))
			}
			have = slices.Delete(have, i, i+1)
		}
		return have, nil
	})
}

// setScopes keeps what change makes of a copy of the configurable scopes. They
// are a set: when it is the same, in another order even, nothing has changed.
func (c *Camera) setScopes(change func(have []string) ([]string, error)) error {
	return c.update(func(s *state) ([]Change, error) {
		scopes, err := change(slices.Clone(s.scopes))
		if err != nil || sameSet(scopes, s.scopes) {
			return nil, err
		}
		s.scopes = scopes
		c.metadataVersion++
		return []Change{{Kind: ScopesChanged}}, nil
	})
}

// addScopes appends to have the scopes that are new.
func (c *Camera) addScopes(have, uris []string) ([]string, error) {
	fixed := c.fixedScopes()
	for _, uri := range uris {
		if err := checkScope(uri); err != nil {
			return nil, err
		}
		if slices.Contains(fixed, uri) || slices.Contains(have, uri) {
			continue
		}
		if len(have) >= MaxScopes {
			return nil, fmt.Errorf("%w: want at most %d", ErrTooManyScopes, MaxScopes)
		}
		have = append(have, uri)
	}
	return have, nil
}

// checkScope takes an absolute URI. A ProbeMatch lists the scopes separated by
// spaces, so one with a space in it would read as two.
func checkScope(uri string) error {
	separates := func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }
	bad := len(uri) > maxScopeLen || !utf8.ValidString(uri) || strings.ContainsFunc(uri, separates)
	if !bad {
		u, err := url.Parse(uri)
		bad = err != nil || !u.IsAbs()
	}
	if bad {
		return fmt.Errorf("%w: scope %s: want an absolute URI of at most %d bytes, without white space",
			ErrBadSetting, quote(uri), maxScopeLen)
	}
	return nil
}

// sameSet compares two lists in which nothing is twice.
func sameSet(a, b []string) bool {
	return slices.Equal(slices.Sorted(slices.Values(a)), slices.Sorted(slices.Values(b)))
}

// MetadataVersion goes up by one whenever the scopes change: a client that
// remembers the camera then knows that it has to ask again (WS-Discovery, April
// 2005, section 4.1).
func (c *Camera) MetadataVersion() uint32 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.metadataVersion
}

// Discoverable tells whether the camera answers discovery, ONVIF Core section
// 7.2.
func (c *Camera) Discoverable() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.state.discoverable
}

// SetDiscoverable is SetDiscoveryMode. A camera that is discoverable again is to say Hello,
// ONVIF Core section 7.2, so DiscoveryChanged tells of a mode that is not what it was.
func (c *Camera) SetDiscoverable(on bool) {
	c.mu.Lock()
	changed := c.state.discoverable != on
	c.state.discoverable = on
	c.mu.Unlock()
	if changed {
		c.emit(Change{Kind: DiscoveryChanged})
	}
}
