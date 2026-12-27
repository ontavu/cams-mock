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
	"encoding/xml"
	"errors"
	"fmt"
	"time"

	"github.com/beevik/etree"
	"github.com/ontavu/cams-mock/internal/camera"
	"github.com/ontavu/cams-mock/internal/soap"
)

// reply is the answer to an operation on profiles or on configurations. It has one of these
// inside, or nothing.
type reply struct {
	XMLName        xml.Name
	Profiles       []profile `xml:"trt:Profiles"`
	Profile        any       `xml:"trt:Profile"`
	Configurations []any     `xml:"trt:Configurations"`
	Configuration  any       `xml:"trt:Configuration"`
	Options        any       `xml:"trt:Options"`
}

// replyTo names the answer to an operation, whose own name is one of the table.
func replyTo(e *etree.Element) reply {
	return reply{XMLName: xml.Name{Local: "trt:" + e.Tag + "Response"}}
}

// profile is a tt:Profile. Its configurations are nil when it has none in that slot.
type profile struct {
	Token string `xml:"token,attr"`
	Fixed bool   `xml:"fixed,attr"` // said even when it is false, Media 5.2.2
	Name  string `xml:"tt:Name"`

	VideoSource  any `xml:"tt:VideoSourceConfiguration"`
	AudioSource  any `xml:"tt:AudioSourceConfiguration"`
	VideoEncoder any `xml:"tt:VideoEncoderConfiguration"`
	AudioEncoder any `xml:"tt:AudioEncoderConfiguration"`
	Metadata     any `xml:"tt:MetadataConfiguration"`
}

func (s *service) profile(p camera.Profile) profile {
	return profile{
		Token: p.Token, Fixed: p.Fixed, Name: p.Name,
		VideoSource:  s.videoSources().held(p.VideoSource),
		AudioSource:  s.audioSources().held(p.AudioSource),
		VideoEncoder: s.videoEncoders().held(p.VideoEncoder),
		AudioEncoder: s.audioEncoders().held(p.AudioEncoder),
		Metadata:     s.metadata().held(p.Metadata),
	}
}

func (s *service) getProfiles(e *etree.Element) (any, error) {
	r := replyTo(e)
	for _, p := range s.cam.Profiles() {
		r.Profiles = append(r.Profiles, s.profile(p))
	}
	return r, nil
}

func (s *service) getProfile(e *etree.Element) (any, error) {
	token, err := mandatory(e, "ProfileToken")
	if err != nil {
		return nil, err
	}
	p, err := s.cam.Profile(token)
	if err != nil {
		return nil, err
	}
	r := replyTo(e)
	r.Profile = s.profile(p)
	return r, nil
}

// createProfile lets the camera choose the token when there is none, Media 5.2.1.
func (s *service) createProfile(e *etree.Element) (any, error) {
	name, err := mandatory(e, "Name")
	if err != nil {
		return nil, err
	}
	p, err := s.cam.CreateProfile(name, soap.Text(e, "Token"))
	if err != nil {
		return nil, err
	}
	r := replyTo(e)
	r.Profile = s.profile(p)
	return r, nil
}

func (s *service) deleteProfile(e *etree.Element) (any, error) {
	token, err := mandatory(e, "ProfileToken")
	if err != nil {
		return nil, err
	}
	return replyTo(e), s.cam.DeleteProfile(token)
}

// kind is one kind of configuration, and what its seven operations have to know of it. C is
// the configuration as the camera has it.
type kind[C any] struct {
	*service
	name string      // as the operations have it: VideoSource in GetVideoSourceConfiguration
	slot camera.Slot // of a profile

	all     func() []C
	token   func(C) string
	element func(C) any     // as a reply has it, under the name of the field that it is put in
	options func() any      // the same for all of them, and for all the profiles
	change  func(*C, *sent) // sets what is sent; what is wrong with it is left in there
	save    func(C) error   // the camera's, which refuses what it cannot have
}

func (k kind[C]) operations() map[string]soap.Operation {
	return map[string]soap.Operation{
		"Get" + k.name + "Configurations":           operation(soap.ReadMedia, k.getAll),
		"Get" + k.name + "Configuration":            operation(soap.ReadMedia, k.getOne),
		"GetCompatible" + k.name + "Configurations": operation(soap.ReadMedia, k.getCompatible),
		"Get" + k.name + "ConfigurationOptions":     operation(soap.ReadMedia, k.getOptions),
		"Set" + k.name + "Configuration":            operation(soap.Actuate, k.set),
		"Add" + k.name + "Configuration":            operation(soap.Actuate, k.add),
		"Remove" + k.name + "Configuration":         operation(soap.Actuate, k.remove),
	}
}

// find gives the configuration of that token.
func (k kind[C]) find(token string) (C, error) {
	for _, c := range k.all() {
		if k.token(c) == token {
			return c, nil
		}
	}
	var none C
	return none, fmt.Errorf("%w: %.64q", camera.ErrNoConfig, token)
}

// held is the configuration that a profile has in the slot of this kind, or nil.
func (k kind[C]) held(token string) any {
	c, err := k.find(token)
	if errors.Is(err, camera.ErrNoConfig) {
		return nil // the slot is empty
	}
	return k.element(c)
}

func (k kind[C]) getAll(e *etree.Element) (any, error) {
	r := replyTo(e)
	for _, c := range k.all() {
		r.Configurations = append(r.Configurations, k.element(c))
	}
	return r, nil
}

func (k kind[C]) getOne(e *etree.Element) (any, error) {
	token, err := mandatory(e, "ConfigurationToken")
	if err != nil {
		return nil, err
	}
	c, err := k.find(token)
	if err != nil {
		return nil, err
	}
	r := replyTo(e)
	r.Configuration = k.element(c)
	return r, nil
}

// getCompatible gives them all: any configuration goes with any other.
func (k kind[C]) getCompatible(e *etree.Element) (any, error) {
	token, err := mandatory(e, "ProfileToken")
	if err != nil {
		return nil, err
	}
	if _, err := k.cam.Profile(token); err != nil {
		return nil, err
	}
	return k.getAll(e)
}

// getOptions is asked for a configuration, for a profile, for both or for none. A token that
// is empty is none: some clients fill a template, and send it whole.
func (k kind[C]) getOptions(e *etree.Element) (any, error) {
	if token := soap.Text(e, "ConfigurationToken"); token != "" {
		if _, err := k.find(token); err != nil {
			return nil, err
		}
	}
	if token := soap.Text(e, "ProfileToken"); token != "" {
		if _, err := k.cam.Profile(token); err != nil {
			return nil, err
		}
	}
	r := replyTo(e)
	r.Options = k.options()
	return r, nil
}

// set changes what the request names. Nothing is asked of what is not read: the UseCount,
// Multicast, and ForcePersistence, which is obsolete, Media 5.5.5.
func (k kind[C]) set(e *etree.Element) (any, error) {
	in := &sent{Element: e.FindElement("Configuration")}
	if in.Element == nil {
		return nil, soap.InvalidArgs("there is no Configuration")
	}
	token := in.attribute(in.Element, "token")
	if in.err != nil {
		return nil, in.err
	}
	k.setting.Lock()
	defer k.setting.Unlock()
	c, err := k.find(token)
	if err != nil {
		return nil, err
	}
	if k.change(&c, in); in.err != nil {
		return nil, in.err
	}
	return replyTo(e), fault(k.save(c), configModify)
}

func (k kind[C]) add(e *etree.Element) (any, error) {
	profile, err := mandatory(e, "ProfileToken")
	if err != nil {
		return nil, err
	}
	config, err := mandatory(e, "ConfigurationToken")
	if err != nil {
		return nil, err
	}
	return replyTo(e), k.cam.Attach(profile, k.slot, config)
}

func (k kind[C]) remove(e *etree.Element) (any, error) {
	profile, err := mandatory(e, "ProfileToken")
	if err != nil {
		return nil, err
	}
	return replyTo(e), k.cam.Detach(profile, k.slot)
}

// entity is how every configuration starts, tt:ConfigurationEntity.
type entity struct {
	Token    string `xml:"token,attr"`
	Name     string `xml:"tt:Name"`
	UseCount int    `xml:"tt:UseCount"`
}

func (s *service) entity(slot camera.Slot, token, name string) entity {
	return entity{Token: token, Name: name, UseCount: s.cam.UseCount(slot, token)}
}

// session is how the configuration of what is streamed ends. Multicast is mandatory in the
// schema and is not offered: an address of 0 says so, Media 5.23.51.
type session struct {
	Multicast struct {
		Type      string `xml:"tt:Address>tt:Type"`
		Address   string `xml:"tt:Address>tt:IPv4Address"`
		Port      int    `xml:"tt:Port"`
		TTL       int    `xml:"tt:TTL"`
		AutoStart bool   `xml:"tt:AutoStart"`
	} `xml:"tt:Multicast"`
	Timeout string `xml:"tt:SessionTimeout"`
}

func newSession(timeout time.Duration) session {
	var s session
	s.Multicast.Type, s.Multicast.Address = "IPv4", "0.0.0.0"
	s.Timeout = soap.FormatDuration(timeout)
	return s
}
