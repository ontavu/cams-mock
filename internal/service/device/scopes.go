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

package device

import (
	"encoding/xml"

	"github.com/beevik/etree"
)

// The scopes and the discovery mode of the camera, ONVIF Core sections 8.3.14 to 8.3.19.

const (
	discoverable    = "Discoverable"
	nonDiscoverable = "NonDiscoverable"
)

func (s *service) getScopes(*etree.Element) (any, error) {
	type scope struct {
		Definition string `xml:"tt:ScopeDef"`
		Item       string `xml:"tt:ScopeItem"`
	}
	reply := struct {
		XMLName xml.Name `xml:"tds:GetScopesResponse"`
		Scopes  []scope  `xml:"tds:Scopes"`
	}{}
	for _, held := range s.cam.Scopes() {
		definition := "Configurable"
		if held.Fixed {
			definition = "Fixed"
		}
		reply.Scopes = append(reply.Scopes, scope{definition, held.URI})
	}
	return reply, nil
}

// uris reads the scopes that a request lists, in elements of that name.
func uris(request *etree.Element, name string) ([]string, error) {
	all, err := list(request, name)
	if err != nil {
		return nil, err
	}
	var scopes []string
	for _, e := range all {
		scopes = append(scopes, value(e))
	}
	return scopes, nil
}

// setScopes replaces the configurable scopes, section 8.3.15.
func (s *service) setScopes(request *etree.Element) (any, error) {
	scopes, err := uris(request, "Scopes")
	if err != nil {
		return nil, err
	}
	return changed(request, s.cam.SetScopes(scopes))
}

// addScopes: section 8.3.16.
func (s *service) addScopes(request *etree.Element) (any, error) {
	scopes, err := uris(request, "ScopeItem")
	if err != nil {
		return nil, err
	}
	return changed(request, s.cam.AddScopes(scopes))
}

// removeScopes: section 8.3.17. All of them are removed, or none, so the reply has those
// of the request.
func (s *service) removeScopes(request *etree.Element) (any, error) {
	scopes, err := uris(request, "ScopeItem")
	if err != nil {
		return nil, err
	}
	if err := s.cam.RemoveScopes(scopes); err != nil {
		return nil, err
	}
	return struct {
		XMLName xml.Name `xml:"tds:RemoveScopesResponse"`
		Scopes  []string `xml:"tds:ScopeItem"`
	}{Scopes: scopes}, nil
}

func (s *service) getDiscoveryMode(*etree.Element) (any, error) {
	mode := discoverable
	if !s.cam.Discoverable() {
		mode = nonDiscoverable
	}
	return struct {
		XMLName xml.Name `xml:"tds:GetDiscoveryModeResponse"`
		Mode    string   `xml:"tds:DiscoveryMode"`
	}{Mode: mode}, nil
}

func (s *service) setDiscoveryMode(request *etree.Element) (any, error) {
	mode, err := word(request, "DiscoveryMode")
	if err != nil {
		return nil, err
	}
	if mode != discoverable && mode != nonDiscoverable {
		return nil, badValue("the DiscoveryMode %.64q: want %s or %s", mode, discoverable, nonDiscoverable)
	}
	s.cam.SetDiscoverable(mode == discoverable)
	return done(request), nil
}
