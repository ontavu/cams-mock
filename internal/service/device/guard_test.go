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

package device_test

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ontavu/cams-mock/internal/camera"
	"github.com/ontavu/cams-mock/internal/service/device"
	"github.com/ontavu/cams-mock/internal/service/servicetest"
	"github.com/ontavu/cams-mock/internal/soap"
)

func TestGuardAccount(t *testing.T) {
	cam := servicetest.Camera(t, func(spec *camera.Spec) {
		spec.Users = []camera.User{
			{Name: "a", Password: "of a", Level: camera.LevelAdministrator},
			{Name: "o", Password: "of o", Level: camera.LevelOperator},
			{Name: "u", Password: "of u", Level: camera.LevelUser},
		}
	})
	guard := device.Guard(cam)
	expect := func(name, password string, level soap.Level, ok bool) {
		t.Helper()
		if p, l, found := guard.Account(name); p != password || l != level || found != ok {
			t.Errorf("Account(%q) = %q, %q, %v, want %q, %q, %v", name, p, l, found, password, level, ok)
		}
	}
	expect("a", "of a", soap.LevelAdministrator, true)
	expect("o", "of o", soap.LevelOperator, true)
	expect("u", "of u", soap.LevelUser, true)
	expect("A", "", "", false)
	expect("", "", "", false)

	// It is the camera that is asked, each time.
	if err := cam.SetUsers([]camera.User{{Name: "u", Password: "new", Level: camera.LevelOperator}}); err != nil {
		t.Fatal(err)
	}
	if err := cam.DeleteUsers([]string{"o"}); err != nil {
		t.Fatal(err)
	}
	expect("u", "new", soap.LevelOperator, true)
	expect("o", "", "", false)
}

func TestGuardClockAndReboot(t *testing.T) {
	cam := servicetest.Camera(t)
	guard := device.Guard(cam)
	if err := cam.SetClock(time.Now().Add(-48*time.Hour), camera.Clock{Zone: "CET-1"}); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if got, want := guard.At(now), cam.At(now); got != want {
		t.Errorf("At gives %v, want %v", got, want)
	}
	if guard.Down() {
		t.Error("the camera is down before it reboots")
	}
	cam.Reboot()
	if !guard.Down() {
		t.Error("the camera is not down while it reboots")
	}
}

// Whatever prints a guard, or what holds it, a password is not in it. The verbs that a
// value has not are the ones that go the deepest.
func TestGuardShowsNoPassword(t *testing.T) {
	guard := device.Guard(servicetest.Camera(t))
	if password, _, _ := guard.Account("admin"); password != servicetest.Password {
		t.Fatal("the guard has not the password of admin")
	}
	holder := struct{ d soap.Device }{guard}
	check := func(how string, v any, text string) {
		t.Helper()
		text = strings.ToLower(text)
		for _, secret := range []string{servicetest.Password, hex.EncodeToString([]byte(servicetest.Password))} {
			if strings.Contains(text, strings.ToLower(secret)) {
				t.Errorf("%s of a %T has the password", how, v)
			}
		}
	}
	for _, v := range []any{guard, &guard, holder, &holder, []soap.Device{guard}, map[string]any{"a": holder}} {
		for _, verb := range "vTtbcdoOqxXUeEfFgGsp" {
			for _, flag := range []string{"%", "%+", "%#"} {
				format := flag + string(verb)
				check(format, v, fmt.Sprintf(format, v))
			}
		}
		text, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		check("the JSON", v, string(text))
	}
}
