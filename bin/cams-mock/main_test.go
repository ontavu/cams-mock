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

// A command line that is wrong, its configuration included, exits 2; what fails once it is good exits 1.
func TestExitStatus(t *testing.T) {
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
		{"a clip that there is not", []string{"serve", "--camera", "a,clip=bras"}, utils.ExitFailure, `no clip "bras"`},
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

// The credentials are read from the environment.
func TestServeCredentials(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want int
		says string
	}{
		{"no password", []string{"serve", "--camera", "a"}, utils.ExitUsage, "CAMS_ONVIF_PASSWORD"},
		// Past the configuration, which would exit 2.
		{"none asked for", []string{"serve", "--camera", "a,clip=bras", "--insecure-no-auth"},
			utils.ExitFailure, `no clip "bras"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CAMS_ONVIF_USER", "")
			t.Setenv("CAMS_ONVIF_PASSWORD", "")
			got, _, said := runArgs(t, tc.args...)
			if got != tc.want || !strings.Contains(said, tc.says) {
				t.Errorf("exit status %d and %q, want %d and %q", got, said, tc.want, tc.says)
			}
		})
	}
}

// The help says how the command ends. A signal is no failure of it, as it is of a client:
// TestProcess sees that.
func TestHelp(t *testing.T) {
	for _, args := range [][]string{{"--help"}, {"serve", "--help"}} {
		status, printed, said := runArgs(t, args...)
		if status != 0 || said != "" {
			t.Errorf("%v: exit status %d, and it said %q", args, status, said)
		}
		if !strings.Contains(printed, "exits 0 once it is told to stop, by SIGTERM or SIGINT") || strings.Contains(printed, "130") {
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
