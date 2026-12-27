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

package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"testing"

	"github.com/ontavu/cams-go-utils/utils"
)

// runArgs runs cams-mock with args, as main does, and returns its exit status, what
// it printed on stdout, and what it said.
func runArgs(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var out, said bytes.Buffer
	cmd := newCommand()
	cmd.SetArgs(args)
	cmd.SetOut(&out)
	cmd.SetErr(&said)
	status := execute(context.Background(), cmd)
	return status, out.String(), said.String()
}

// The garbage is collected sooner than Go does, unless the user says when.
func TestCollect(t *testing.T) {
	const before = 80
	defer debug.SetGCPercent(debug.SetGCPercent(before))
	for _, tc := range []struct {
		set  bool
		want int
	}{{true, before}, {false, garbage}} {
		collect(func(name string) (string, bool) { return "", tc.set && name == "GOGC" })
		if got := debug.SetGCPercent(before); got != tc.want {
			t.Errorf("with GOGC set, %t: %d, want %d", tc.set, got, tc.want)
		}
	}
}

// What the flags, the file and the login say by themselves exits 2 when it is wrong; what is
// not there, or fails, exits 1.
func TestExitStatus(t *testing.T) {
	file := filepath.Join(t.TempDir(), "cams.json")
	if err := os.WriteFile(file, []byte(`{"policies": {"busy": {"activities": 3}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		args []string
		want int
		says string
	}{
		{"no command", []string{}, utils.ExitUsage, "a command is needed: serve"},
		{"an unknown command", []string{"sevre"}, utils.ExitUsage, `unknown command "sevre"`},
		{"no camera", []string{"serve"}, utils.ExitUsage, "--camera"},
		{"an empty camera", []string{"serve", "--camera", ""}, utils.ExitUsage, "bad camera"},
		{"a bad configuration", []string{"serve", "--camera", "a", "--rtp-port", "8001"},
			utils.ExitUsage, "--rtp-port"},
		{"an unknown flag", []string{"serve", "--camra", "a"}, utils.ExitUsage, "unknown flag"},
		{"a port that is no number", []string{"serve", "--camera", "a", "--http-port", "x"},
			utils.ExitUsage, "invalid argument"},
		{"a word too many", []string{"serve", "--camera", "a", "b"}, utils.ExitUsage, `"b"`},
		{"a file that there is not", []string{"serve", "--camera", "a", "--config", "/nowhere/cams.json"}, utils.ExitUsage, "no such file"},
		{"a clip that there is not", []string{"serve", "--camera", "a,clip=bras"}, utils.ExitFailure, `no clip "bras"`},
		{"a policy that there is not", []string{"serve", "--camera", "a,events=rurl"}, utils.ExitFailure, `no event policy "rurl"`},
		{"a policy that cannot be used", []string{"serve", "--camera", "a", "--config", file}, utils.ExitFailure, `bad event policy "busy"`},
		{"an interface that there is not", []string{"serve", "--camera", "a", "--interface", "eth77"}, utils.ExitFailure, "no such interface"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Whatever the caller's environment holds.
			t.Setenv("CAMS_ONVIF_USER", "")
			t.Setenv("CAMS_ONVIF_PASSWORD", "s3cr3t")
			got, printed, said := runArgs(t, tc.args...)
			if got != tc.want {
				t.Errorf("exit status %d, want %d; it said %q", got, tc.want, said)
			}
			if !strings.Contains(said, tc.says) {
				t.Errorf("it said %q, want %q in it", said, tc.says)
			}
			// The usage goes with a wrong command line, and with nothing else.
			shown := strings.Contains(printed+said, "Usage:")
			if want := tc.want == utils.ExitUsage; shown != want {
				t.Errorf("usage shown: %t, want %t", shown, want)
			}
		})
	}
}

// The credentials are read from the environment: an error on one names its variable, for it is
// of no camera.
func TestServeCredentials(t *testing.T) {
	long := strings.Repeat("a", 129)
	for _, tc := range []struct {
		name           string
		user, password string
		args           []string
		want           int
		says           string // how the error starts
	}{
		{"no password", "", "", []string{"serve", "--camera", "a"}, utils.ExitUsage,
			"no password: set CAMS_ONVIF_PASSWORD, or give --insecure-no-auth\n"},
		// Past the configuration, which would exit 2.
		{"none asked for", "", "", []string{"serve", "--camera", "a,clip=bras", "--insecure-no-auth"}, utils.ExitFailure,
			`camera "a": there is no clip "bras"`},
		{"a user too long", long[:65], "s3cr3t", []string{"serve", "--camera", "a"}, utils.ExitUsage,
			"CAMS_ONVIF_USER: the name of the user is too long: "},
		{"a user that is not allowed", "a\tb", "s3cr3t", []string{"serve", "--camera", "a"}, utils.ExitUsage,
			`CAMS_ONVIF_USER: bad setting: user "a\tb": want a name in UTF-8, without control characters` + "\n"},
		{"a password too long", "", long, []string{"serve", "--camera", "a"}, utils.ExitUsage,
			`CAMS_ONVIF_PASSWORD: the password is too long: user "admin": want at most 128 characters` + "\n"},
		// Were it taken, the clip would end it all the same, with 1.
		{"a password that is not asked for", "", "s3cr3t", []string{"serve", "--camera", "a,clip=bras", "--insecure-no-auth"}, utils.ExitUsage,
			"a password for no login: --insecure-no-auth and CAMS_ONVIF_PASSWORD contradict each other: " +
				"unset the variable, or leave the flag out\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CAMS_ONVIF_USER", tc.user)
			t.Setenv("CAMS_ONVIF_PASSWORD", tc.password)
			got, _, said := runArgs(t, tc.args...)
			if got != tc.want || !strings.HasPrefix(said, "Error: "+tc.says) {
				t.Errorf("exit status %d and %q, want %d and %q", got, said, tc.want, tc.says)
			}
			if tc.password != "" && strings.Contains(said, tc.password) {
				t.Errorf("the password is in %q", said)
			}
		})
	}
}

// The help says how the command ends. A signal is no failure of it, as it is of a client:
// TestProcess sees that.
func TestHelp(t *testing.T) {
	const login = "The login of the cameras is read from the environment: the name of their user from CAMS_ONVIF_USER, " +
		"admin without it, and the password from CAMS_ONVIF_PASSWORD, which is needed unless --insecure-no-auth is given, " +
		"and refused beside it."
	if _, printed, _ := runArgs(t, "serve", "--help"); !strings.Contains(printed, login) {
		t.Errorf("serve --help does not say %q:\n%s", login, printed)
	}
	for _, args := range [][]string{{"--help"}, {"serve", "--help"}} {
		status, printed, said := runArgs(t, args...)
		if status != 0 || said != "" {
			t.Errorf("%v: exit status %d, and it said %q", args, status, said)
		}
		if !strings.Contains(printed, "\n\nserve exits 0 once it is told to stop, by SIGTERM or SIGINT; 1 for a clip, a policy, a profile "+
			"or an interface that is not there or cannot be used, a port that is taken, or a server that fails; and 2 when the flags, "+
			"the file that they name or the login of the environment are refused.\n") || strings.Contains(printed, "130") {
			t.Errorf("%v prints\n%s", args, printed)
		}
	}
}

// The flags of `serve` and their defaults, as the design's table gives them.
func TestServeFlags(t *testing.T) {
	serve, _, err := newCommand().Find([]string{"serve"})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, kind, value string }{
		{"camera", "stringArray", "[]"},
		{"interface", "string", "lo"},
		{"advertise", "string", ""},
		{"http-port", "int", "8081"},
		{"rtsp-port", "int", "8554"},
		{"rtp-port", "int", "8000"},
		{"timezone", "string", "UTC"},
		{"config", "string", ""},
		{"insecure-no-auth", "bool", "false"},
		{"debug", "bool", "false"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := serve.Flags().Lookup(tc.name)
			if f == nil {
				t.Fatal("not declared")
			}
			if f.Value.Type() != tc.kind || f.DefValue != tc.value {
				t.Fatalf("%s %q, want %s %q", f.Value.Type(), f.DefValue, tc.kind, tc.value)
			}
		})
	}
}
