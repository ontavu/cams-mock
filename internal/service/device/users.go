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
	"strings"

	"github.com/beevik/etree"
	"github.com/ontavu/cams-mock/internal/camera"
)

// The users of the camera, ONVIF Core sections 8.4.3 to 8.4.6. A password goes in and
// never comes out: no reply has a place for one, and nothing here logs.

// getUsers: section 8.4.3.
func (s *service) getUsers(*etree.Element) (any, error) {
	type user struct {
		Name  string       `xml:"tt:Username"`
		Level camera.Level `xml:"tt:UserLevel"`
	}
	reply := struct {
		XMLName xml.Name `xml:"tds:GetUsersResponse"`
		Users   []user   `xml:"tds:User"`
	}{}
	for _, held := range s.cam.Users() {
		reply.Users = append(reply.Users, user{held.Name, held.Level})
	}
	return reply, nil
}

// exact is the text of e as it is written, white space included, which a name and a
// password may have. It is copied, so that what keeps it does not keep the request.
func exact(e *etree.Element) string { return strings.Clone(e.Text()) }

// readUsers reads the tds:User of CreateUsers and SetUser. Without a Password it is an
// empty one, which the camera refuses as too weak.
func readUsers(request *etree.Element) ([]camera.User, error) {
	all, err := list(request, "User")
	if err != nil {
		return nil, err
	}
	var users []camera.User
	for _, e := range all {
		name, err := child(e, "Username")
		if err != nil {
			return nil, err
		}
		level, err := word(e, "UserLevel")
		if err != nil {
			return nil, err
		}
		u := camera.User{Name: exact(name), Level: camera.Level(level)}
		if password := e.SelectElement("Password"); password != nil {
			u.Password = exact(password)
		}
		users = append(users, u)
	}
	return users, nil
}

// createUsers: section 8.4.4.
func (s *service) createUsers(request *etree.Element) (any, error) {
	users, err := readUsers(request)
	if err != nil {
		return nil, err
	}
	return changed(request, s.cam.CreateUsers(users))
}

// setUser: section 8.4.6.
func (s *service) setUser(request *etree.Element) (any, error) {
	users, err := readUsers(request)
	if err != nil {
		return nil, err
	}
	return changed(request, s.cam.SetUsers(users))
}

// deleteUsers: section 8.4.5.
func (s *service) deleteUsers(request *etree.Element) (any, error) {
	all, err := list(request, "Username")
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range all {
		names = append(names, exact(e))
	}
	return changed(request, s.cam.DeleteUsers(names))
}
