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

package soap

import (
	"fmt"
	"net/http"

	"github.com/beevik/etree"
)

// Access is the class of an operation, ONVIF Core section 5.12.2.3. The zero
// value is none of them, and NewHandler panics on it: an operation is not open to
// all because its class was forgotten.
type Access int

const (
	PreAuth Access = iota + 1
	ReadSystem
	ReadSystemSensitive
	ReadSystemSecret
	WriteSystem
	Unrecoverable
	ReadMedia
	Actuate
)

// Level is what a user may do, ONVIF Core section 5.12.2.2.
type Level string

const (
	LevelAdministrator Level = "Administrator"
	LevelOperator      Level = "Operator"
	LevelUser          Level = "User"
	LevelAnonymous     Level = "Anonymous" // who gives no credential
)

// known tells whether a is one of the classes above.
func (a Access) known() bool { return a >= PreAuth && a <= Actuate }

// allows is table 7 of ONVIF Core section 5.12.2.3.
func (a Access) allows(level Level) bool {
	switch a {
	case PreAuth:
		return true
	case ReadSystem, ReadMedia:
		return level == LevelAdministrator || level == LevelOperator || level == LevelUser
	case ReadSystemSensitive, Actuate:
		return level == LevelAdministrator || level == LevelOperator
	case ReadSystemSecret, WriteSystem, Unrecoverable:
		return level == LevelAdministrator
	default:
		return false
	}
}

// identity is a user whose password was proved.
type identity struct {
	name  string
	level Level
}

// authorize gives an error unless the sender of a request may ask for an
// operation. Of two credentials, that of HTTP is judged first, and it is the user
// of the token who asks: figure 4 of ONVIF Core section 5.12.1.
func (h *handler) authorize(r *http.Request, security []*etree.Element, access Access) error {
	if h.noAuth {
		return nil
	}
	if access.allows(LevelAnonymous) {
		h.remember(security)
		return nil
	}
	var who identity
	parameters, hasDigest := digestCredential(r.Header.Get("Authorization"))
	if hasDigest {
		var err error
		if who, err = h.checkDigest(r, parameters); err != nil {
			return err
		}
	}
	token, err := findToken(security)
	if err != nil {
		return denied("", err.Error(), notAuthorized())
	}
	if token != nil {
		if who, err = h.checkToken(token, false); err != nil {
			return err
		}
	}
	if !hasDigest && token == nil {
		return fmt.Errorf("no credential: %w", h.challenge(false))
	}
	if !access.allows(who.level) {
		return denied(who.name, "the level is not enough", notAuthorized())
	}
	return nil
}

// remember has a right token good no more, when no credential was asked for: many clients
// send one with every request, and whoever overhears it could use it for an operation of
// their choice. What the token is worth is told to nobody, neither the client nor the log.
func (h *handler) remember(security []*etree.Element) {
	if h.noAuth {
		return
	}
	if token, err := findToken(security); err == nil && token != nil {
		h.checkToken(token, true)
	}
}

// account gives what the password of a user is compared with. For an unknown one,
// it is a secret that nobody has, so that the same work is done, and known is
// false. So it is for an account without a password: anybody would have that. No
// name is that of nobody, and the camera is not asked.
func (h *handler) account(name string) (password string, level Level, known bool) {
	if name != "" {
		password, level, known = h.device.Account(name)
	}
	if !known || password == "" {
		return h.decoy, LevelAnonymous, false
	}
	return password, level, true
}

// denied says why a login is refused, for the log. The client is told the same
// whatever the reason.
func denied(user, reason string, answer error) error {
	return fmt.Errorf("user %.*q: %s: %w", maxQuoted, user, reason, answer)
}

func notAuthorized() *Fault {
	return &Fault{Subcodes: []string{"ter:NotAuthorized"}, Reason: "Sender not Authorized"}
}
