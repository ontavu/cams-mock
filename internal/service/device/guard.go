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

// Package device is the device service of a camera, and what the other services share
// with it: the login of its users, and what it tells of each service.
package device

import (
	"time"

	"github.com/ontavu/cams-mock/internal/camera"
	"github.com/ontavu/cams-mock/internal/soap"
)

// Guard is what a SOAP handler asks of a camera, for soap.NewHandler: its users, with
// their password and level, its clock, and whether it is down. The camera is asked each
// time, so that a change is in force from the next request on.
//
// However it is printed, and whatever holds it, it shows no password.
func Guard(cam *camera.Camera) soap.Device {
	return guard{func() *camera.Camera { return cam }}
}

// guard holds the camera behind a function, of which there is but an address to print.
// The String of a camera would not do: fmt calls none on what is in a field, and for a
// verb that a pointer has not, as %s, it prints all that is behind it.
type guard struct{ camera func() *camera.Camera }

func (g guard) Account(name string) (password string, level soap.Level, ok bool) {
	user, ok := g.camera().User(name)
	return user.Password, soap.Level(user.Level), ok // the levels are the same words
}

func (g guard) At(t time.Time) time.Time { return g.camera().At(t) }

func (g guard) Down() bool { return g.camera().Down() }
