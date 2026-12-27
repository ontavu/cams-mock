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

package camera_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/ontavu/cams-mock/internal/camera"
)

// manyUsers are n users, the first an Administrator.
func manyUsers(n int) []camera.User {
	all := []camera.User{admin}
	for i := 1; i < n; i++ {
		all = append(all, camera.User{Name: fmt.Sprintf("u%d", i), Password: password, Level: camera.LevelUser})
	}
	return all
}

func user(name string, level camera.Level) camera.User {
	return camera.User{Name: name, Password: password, Level: level}
}

func TestUsers(t *testing.T) {
	c := newCamera(t)
	want := func(all ...camera.User) {
		t.Helper()
		if got := c.Users(); !slices.Equal(got, all) {
			t.Errorf("Users() = %v, want %v", got, all)
		}
		for _, u := range all {
			if got, ok := c.User(u.Name); !ok || got != u {
				t.Errorf("User(%q) = %v, %v, want %v", u.Name, got, ok, u)
			}
		}
	}
	want(admin)
	a, b := user("a", camera.LevelOperator), user("b", camera.LevelUser)
	must(t, c.CreateUsers([]camera.User{a, b}))
	want(admin, a, b)

	a.Password, a.Level = "other", camera.LevelAdministrator
	must(t, c.SetUsers([]camera.User{a}))
	want(admin, a, b)
	must(t, c.DeleteUsers([]string{"b", "admin"})) // a is an Administrator now
	want(a)
	for _, name := range []string{"admin", "A", ""} {
		if got, ok := c.User(name); ok || got != (camera.User{}) {
			t.Errorf("User(%q) = %v, %v", name, got, ok)
		}
	}
	// A password may hold anything.
	longest := camera.User{Name: strings.Repeat("é ", 32), Password: strings.Repeat("p\n\xff\x00", 32),
		Level: camera.LevelUser}
	must(t, c.CreateUsers([]camera.User{longest}))
	want(a, longest)

	// Nothing asked changes nothing.
	must(t, c.CreateUsers(nil))
	must(t, c.SetUsers(nil))
	must(t, c.DeleteUsers(nil))
	want(a, longest)
}

// The bounds of a name and of a password are in characters, ONVIF Core table 12.
func TestUsers_LengthInCharacters(t *testing.T) {
	c := newCamera(t)
	name, secret := strings.Repeat("é", 64), strings.Repeat("é", 128)
	must(t, c.CreateUsers([]camera.User{{Name: name, Password: secret, Level: camera.LevelUser}}))
	before := snapshot(t, c)
	refused(t, c, before, c.CreateUsers([]camera.User{user(name+"é", camera.LevelUser)}),
		camera.ErrLongName, "64 characters")
	refused(t, c, before, c.SetUsers([]camera.User{{Name: name, Password: secret + "é", Level: camera.LevelUser}}),
		camera.ErrLongPassword, "128 characters")
	// What is not UTF-8 has no characters to count: it is no name, however long.
	refused(t, c, before, c.CreateUsers([]camera.User{user(strings.Repeat("\xff", 65), camera.LevelUser)}),
		camera.ErrBadSetting, "UTF-8")
}

// Each list has a good entry first: a bad one after it changes nothing.
func TestUsers_Refused(t *testing.T) {
	c := newCamera(t)
	must(t, c.CreateUsers([]camera.User{user("guest", camera.LevelUser)}))
	before := snapshot(t, c)
	good, known := user("good", camera.LevelUser), user("guest", camera.LevelOperator)
	bad := func(change func(*camera.User)) camera.User {
		u := user("guest", camera.LevelUser)
		change(&u)
		return u
	}
	for _, tc := range []struct {
		name string
		err  error
		want error
		says string
	}{
		{"create one that exists", c.CreateUsers([]camera.User{good, known}), camera.ErrUserExists, "guest"},
		{"create one twice", c.CreateUsers([]camera.User{good, good}), camera.ErrUserExists, "good"},
		{"set one that does not exist", c.SetUsers([]camera.User{known, good}), camera.ErrNoUser, "good"},
		{"delete one that does not exist", c.DeleteUsers([]string{"guest", "good"}), camera.ErrNoUser, "good"},
		{"delete one twice", c.DeleteUsers([]string{"guest", "guest"}), camera.ErrNoUser, "guest"},
		{"delete the last Administrator", c.DeleteUsers([]string{"guest", "admin"}), camera.ErrLastAdministrator, ""},
		{"demote the last Administrator", c.SetUsers([]camera.User{known, user("admin", camera.LevelOperator)}),
			camera.ErrLastAdministrator, ""},
	} {
		t.Run(tc.name, func(t *testing.T) { refused(t, c, before, tc.err, tc.want, tc.says) })
	}

	for _, tc := range []struct {
		name   string
		change func(*camera.User)
		want   error
	}{
		{"no password", func(u *camera.User) { u.Password = "" }, camera.ErrWeakPassword},
		{"a password too long", func(u *camera.User) { u.Password = strings.Repeat("p", 129) }, camera.ErrLongPassword},
		{"anonymous", func(u *camera.User) { u.Level = camera.LevelAnonymous }, camera.ErrAnonymous},
		{"no level", func(u *camera.User) { u.Level = "" }, camera.ErrBadSetting},
		{"a level in lower case", func(u *camera.User) { u.Level = "administrator" }, camera.ErrBadSetting},
	} {
		t.Run(tc.name, func(t *testing.T) {
			refused(t, c, before, c.SetUsers([]camera.User{known, bad(tc.change)}), tc.want)
			u := bad(tc.change)
			u.Name = "new"
			refused(t, c, before, c.CreateUsers([]camera.User{good, u}), tc.want)
		})
	}
	for name, want := range map[string]error{
		"":                      camera.ErrShortName,
		strings.Repeat("n", 65): camera.ErrLongName,
		"a\nb":                  camera.ErrBadSetting, // as &#10; in a request
		"a\x7f":                 camera.ErrBadSetting,
		"a\u0085":               camera.ErrBadSetting,
		"a\xff":                 camera.ErrBadSetting,
	} {
		t.Run(fmt.Sprintf("the name %.8q", name), func(t *testing.T) {
			refused(t, c, before, c.CreateUsers([]camera.User{good, user(name, camera.LevelUser)}), want)
		})
	}

	// What is quoted of a client's name is bounded.
	err := c.DeleteUsers([]string{strings.Repeat("n", 1<<16)})
	refused(t, c, before, err, camera.ErrNoUser)
	if len(err.Error()) > 200 {
		t.Errorf("an error of %d bytes", len(err.Error()))
	}
}

func TestUsers_Limit(t *testing.T) {
	c := newCamera(t)
	all := manyUsers(33)[1:]
	before := snapshot(t, c)
	refused(t, c, before, c.CreateUsers(all), camera.ErrTooManyUsers, "32")
	must(t, c.CreateUsers(all[:31]))
	before = snapshot(t, c)
	refused(t, c, before, c.CreateUsers(all[31:]), camera.ErrTooManyUsers, "32")
}

// The rule of the last Administrator holds from the moment there is one, and
// looks at what a request comes to.
func TestUsers_LastAdministrator(t *testing.T) {
	c := newCamera(t, func(s *camera.Spec) { s.Users = nil })
	if got := c.Users(); len(got) != 0 {
		t.Fatalf("Users() = %v, want none", got)
	}
	guest := user("guest", camera.LevelUser)
	must(t, c.CreateUsers([]camera.User{guest}))
	guest.Level = camera.LevelOperator
	must(t, c.SetUsers([]camera.User{guest}))
	must(t, c.DeleteUsers([]string{"guest"}))

	must(t, c.CreateUsers([]camera.User{admin, guest}))
	before := snapshot(t, c)
	refused(t, c, before, c.DeleteUsers([]string{"admin"}), camera.ErrLastAdministrator)

	demoted, promoted := user("admin", camera.LevelUser), user("guest", camera.LevelAdministrator)
	must(t, c.SetUsers([]camera.User{demoted, promoted}))
	must(t, c.SetUsers([]camera.User{user("guest", camera.LevelUser), promoted}))
	must(t, c.DeleteUsers([]string{"admin"}))
	refused(t, c, snapshot(t, c), c.DeleteUsers([]string{"guest"}), camera.ErrLastAdministrator)
}

// However it is printed, alone or within something else, a user keeps its
// password: these forms are those of a log.
func TestUser_PasswordIsNotPrinted(t *testing.T) {
	c := newCamera(t)
	for name, value := range map[string]any{
		"a user":              admin,
		"a pointer to a user": &admin,
		"users":               []camera.User{admin},
		"a map":               map[string]camera.User{"a": admin},
		"a Spec":              spec(),
		"a camera":            c,
	} {
		for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q"} {
			got := fmt.Sprintf(verb, value)
			if strings.Contains(got, password) {
				t.Errorf("%s of %s is %s", verb, name, got)
			}
			if want := map[bool]string{true: "lab-1", false: "admin"}[value == any(c)]; !strings.Contains(got, want) {
				t.Errorf("%s of %s is %s, without %q", verb, name, got, want)
			}
		}
	}
	if got := fmt.Sprintf("%#v", admin); !strings.Contains(got, "Administrator") {
		t.Errorf("%%#v of a user is %s, without the level", got)
	}
}

func TestUsers_ErrorsHoldNoPassword(t *testing.T) {
	c := newCamera(t)
	secret := func(change func(*camera.User)) []camera.User {
		u := camera.User{Name: "a", Password: password, Level: camera.LevelUser}
		change(&u)
		return []camera.User{u}
	}
	for _, users := range [][]camera.User{
		secret(func(u *camera.User) { u.Name = "" }),
		secret(func(u *camera.User) { u.Name = "admin" }),
		secret(func(u *camera.User) { u.Name = strings.Repeat("n", 65) }),
		secret(func(u *camera.User) { u.Password = strings.Repeat(password, 20) }),
		secret(func(u *camera.User) { u.Level = "" }),
		secret(func(u *camera.User) { u.Level = camera.LevelAnonymous }),
	} {
		err := c.CreateUsers(users)
		if err == nil {
			t.Errorf("CreateUsers(%v) accepted them", users)
			continue
		}
		if strings.Contains(err.Error(), password) {
			t.Errorf("CreateUsers(%v) = %q, which holds the password", users, err)
		}
	}
}
