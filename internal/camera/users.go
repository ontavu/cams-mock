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
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/ontavu/cams-go-utils/utils"
)

// What a change of the users is refused with. No message holds a password.
const (
	ErrNoUser            = utils.ConstError("no such user")
	ErrUserExists        = utils.ConstError("the user exists already")
	ErrTooManyUsers      = utils.ConstError("too many users")
	ErrLastAdministrator = utils.ConstError("the last Administrator has to stay")
	ErrWeakPassword      = utils.ConstError("the password is too weak")
	ErrLongPassword      = utils.ConstError("the password is too long")
	ErrShortName         = utils.ConstError("the name of the user is too short")
	ErrLongName          = utils.ConstError("the name of the user is too long")
	ErrAnonymous         = utils.ConstError("no user can be Anonymous")
)

// The limits of the users, for a client to be told.
const (
	MaxUsers       = 32
	MaxUserNameLen = 64  // characters, as ONVIF Core table 12 counts
	MaxPasswordLen = 128 // characters
)

// Level is what a user may do, ONVIF Core section 5.12.2.
type Level string

// The levels. LevelAnonymous is that of a request without a credential, and is
// given to no user.
const (
	LevelAdministrator Level = "Administrator"
	LevelOperator      Level = "Operator"
	LevelUser          Level = "User"
	LevelAnonymous     Level = "Anonymous"
)

// User is an account of the camera. Printed, it does not show its password.
type User struct {
	Name, Password string
	Level          Level
}

func (u User) String() string { return fmt.Sprintf("%s (%s)", quote(u.Name), u.Level) }

// GoString is what %#v prints.
func (u User) GoString() string {
	return fmt.Sprintf("camera.User{Name:%s, Level:%q}", quote(u.Name), string(u.Level))
}

// Check gives an error when no camera would take the account.
func (u User) Check() error {
	switch {
	case u.Name == "":
		return fmt.Errorf("%w: it is empty", ErrShortName)
	case !utf8.ValidString(u.Name) || strings.ContainsFunc(u.Name, unicode.IsControl): // before it is counted
		return fmt.Errorf("%w: user %s: want a name in UTF-8, without control characters", ErrBadSetting, quote(u.Name))
	case utf8.RuneCountInString(u.Name) > MaxUserNameLen:
		return fmt.Errorf("%w: %s: want at most %d characters", ErrLongName, quote(u.Name), MaxUserNameLen)
	case u.Level == LevelAnonymous:
		return fmt.Errorf("%w: %s", ErrAnonymous, quote(u.Name))
	case u.Level != LevelAdministrator && u.Level != LevelOperator && u.Level != LevelUser:
		return fmt.Errorf("%w: user %s: level %s: want Administrator, Operator or User",
			ErrBadSetting, quote(u.Name), quote(string(u.Level)))
	case u.Password == "":
		return fmt.Errorf("%w: user %s: it is empty", ErrWeakPassword, quote(u.Name))
	case utf8.RuneCountInString(u.Password) > MaxPasswordLen:
		return fmt.Errorf("%w: user %s: want at most %d characters", ErrLongPassword, quote(u.Name), MaxPasswordLen)
	}
	return nil
}

// Users are the accounts of the camera, passwords included.
func (c *Camera) Users() []User {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.state.users)
}

// User gives an account by its name.
func (c *Camera) User(name string) (User, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	i := findUser(c.state.users, name)
	if i < 0 {
		return User{}, false
	}
	return c.state.users[i], true
}

// CreateUsers adds accounts: all of them, or none (ONVIF Core section 8.4.4).
func (c *Camera) CreateUsers(users []User) error {
	return c.setUsers(func(have []User) ([]User, error) { return addUsers(have, users) })
}

// SetUsers gives accounts another password and level: all of them, or none
// (ONVIF Core section 8.4.6).
func (c *Camera) SetUsers(users []User) error {
	return c.setUsers(func(have []User) ([]User, error) {
		for _, u := range users {
			if err := u.Check(); err != nil {
				return nil, err
			}
			i := findUser(have, u.Name)
			if i < 0 {
				return nil, fmt.Errorf("%w: %s", ErrNoUser, quote(u.Name))
			}
			have[i] = u
		}
		return have, nil
	})
}

// DeleteUsers deletes accounts: all of them, or none (ONVIF Core section 8.4.5).
func (c *Camera) DeleteUsers(names []string) error {
	return c.setUsers(func(have []User) ([]User, error) {
		for _, name := range names {
			i := findUser(have, name)
			if i < 0 {
				return nil, fmt.Errorf("%w: %s", ErrNoUser, quote(name))
			}
			have = slices.Delete(have, i, i+1)
		}
		return have, nil
	})
}

// setUsers keeps what change makes of a copy of the users. An Administrator has
// to stay from the moment there is one, or nobody could manage the camera again;
// only what the whole request comes to counts.
func (c *Camera) setUsers(change func(have []User) ([]User, error)) error {
	return c.update(func(s *state) ([]Change, error) {
		users, err := change(slices.Clone(s.users))
		if err != nil {
			return nil, err
		}
		if slices.ContainsFunc(s.users, isAdministrator) && !slices.ContainsFunc(users, isAdministrator) {
			return nil, ErrLastAdministrator
		}
		s.users = users
		return nil, nil
	})
}

// addUsers appends new accounts to have, one after the other.
func addUsers(have, users []User) ([]User, error) {
	for _, u := range users {
		if err := u.Check(); err != nil {
			return nil, err
		}
		if findUser(have, u.Name) >= 0 {
			return nil, fmt.Errorf("%w: %s", ErrUserExists, quote(u.Name))
		}
		if len(have) >= MaxUsers {
			return nil, fmt.Errorf("%w: want at most %d", ErrTooManyUsers, MaxUsers)
		}
		have = append(have, u)
	}
	return have, nil
}

func isAdministrator(u User) bool { return u.Level == LevelAdministrator }

// findUser is the place of a user, -1 for none.
func findUser(users []User, name string) int {
	return slices.IndexFunc(users, func(u User) bool { return u.Name == name })
}
