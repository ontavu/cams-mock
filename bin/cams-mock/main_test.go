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
	"errors"
	"flag"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ontavu/cams-go-utils/utils"
	"github.com/ontavu/onvif/v2/networking"
	"github.com/ontavu/onvif/v2/sdk"
)

const testPassword = "secret-of-a-test"

func environment(pairs ...string) func(string) string {
	return func(name string) string {
		for i := 0; i < len(pairs); i += 2 {
			if pairs[i] == name {
				return pairs[i+1]
			}
		}
		return ""
	}
}

func TestLoadConfigRefuses(t *testing.T) {
	withPassword := environment(envPassword, testPassword)
	for _, tc := range []struct {
		title string
		args  []string
		env   func(string) string
		says  string
	}{
		// A camera anybody may reach is asked for by name, and never by omission.
		{"no password", nil, environment(), envPassword},
		{"a user and no password", nil, environment(envUser, "root"), envPassword},
		{"a password and none wanted", []string{"--no-auth"}, withPassword, "--no-auth"},
		{"a name that is none", []string{"--name", "a b"}, withPassword, "name"},
		{"an identifier that is none", []string{"--uuid", "1"}, withPassword, "uuid"},
		{"an address with no port", []string{"--listen", "127.0.0.1"}, withPassword, "--listen"},
		{"an interface there is not", []string{"--interface", "no-such-link"}, withPassword, "no-such-link"},
		{"a flag there is not", []string{"--password", testPassword}, withPassword, "-password"},
		{"an argument", []string{"front-door"}, withPassword, "front-door"},
	} {
		t.Run(tc.title, func(t *testing.T) {
			_, err := loadConfig(tc.args, tc.env, new(bytes.Buffer))
			if !errors.Is(err, errUsage) || !strings.Contains(err.Error(), tc.says) {
				t.Fatalf("%v, want %q", err, tc.says)
			}
			if strings.Contains(err.Error(), testPassword) {
				t.Fatalf("the password is in %q", err)
			}
			if got := utils.ExitCode(err, true); got != utils.ExitUsage {
				t.Fatalf("exit status %d", got)
			}
		})
	}
}

func TestLoadConfig(t *testing.T) {
	cfg, err := loadConfig(nil, environment(envPassword, testPassword), new(bytes.Buffer))
	if err != nil {
		t.Fatal(err)
	}
	// Loopback, and nowhere to be found, unless told otherwise.
	if cfg.listen != "127.0.0.1:8080" || cfg.link != nil {
		t.Errorf("listens at %s, found on %v", cfg.listen, cfg.link)
	}
	if c := cfg.credentials; c == nil || c.Username != "admin" || c.Password != testPassword {
		t.Error("not the account of the environment")
	}

	cfg, err = loadConfig([]string{"--name", "garden", "--no-auth"}, environment(envUser, "root"), new(bytes.Buffer))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.credentials != nil || cfg.camera.Name != "garden" {
		t.Errorf("%+v", cfg)
	}
}

func TestHelp(t *testing.T) {
	var out bytes.Buffer
	if _, err := loadConfig([]string{"--help"}, environment(), &out); !errors.Is(err, flag.ErrHelp) {
		t.Fatal(err)
	}
	for _, want := range []string{envUser, envPassword, "-name", "-uuid", "-listen", "-interface", "-no-auth"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("no %s in %s", want, out.String())
		}
	}
}

// The camera as it runs: a client reaches it, and it leaves when it is told to.
func TestRun(t *testing.T) {
	cfg, err := loadConfig([]string{"--listen", "127.0.0.1:0"}, environment(envPassword, testPassword), new(bytes.Buffer))
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	ready := make(chan net.Addr, 1)
	done := make(chan error, 1)
	go func() { done <- run(ctx, cfg, func(at net.Addr) { ready <- at }) }()

	var at net.Addr
	select {
	case at = <-ready:
	case err := <-done:
		t.Fatal(err)
	}
	client := &http.Client{Timeout: 10 * time.Second}
	defer client.CloseIdleConnections()
	camera, err := sdk.NewDevice(t.Context(), networking.ClientInfo{Xaddr: at.String()},
		networking.ClientAuth{Username: "admin", Password: testPassword}, client)
	if err != nil {
		t.Fatal(err)
	}
	profileS, ok := camera.ProfileS()
	if !ok {
		t.Fatal("no Profile S client")
	}
	if n := len(profileS.FetchMediaProfiles(t.Context()).Profiles); n != 2 {
		t.Fatalf("%d profiles", n)
	}

	stop()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * drainTimeout):
		t.Fatal("it does not stop")
	}
	if conn, err := net.DialTimeout("tcp", at.String(), time.Second); err == nil {
		t.Fatal("it still listens", conn.Close())
	}
}

// A client that connects and says nothing, as an HTTP client does with the
// connections it opened for nothing, does not keep the camera from stopping
// within its deadline.
func TestStopWithASilentClient(t *testing.T) {
	cfg, err := loadConfig([]string{"--listen", "127.0.0.1:0", "--no-auth"}, environment(), new(bytes.Buffer))
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	ready := make(chan net.Addr, 1)
	done := make(chan error, 1)
	go func() { done <- run(ctx, cfg, func(at net.Addr) { ready <- at }) }()

	silent, err := net.Dial("tcp", (<-ready).String())
	if err != nil {
		t.Fatal(err)
	}
	defer silent.Close()
	// Stopped once the server holds the connection, or there is nothing to test.
	time.Sleep(100 * time.Millisecond)
	stop()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// An address already taken is a failure that says so, and leaves nothing behind.
func TestRunWhereAnotherListens(t *testing.T) {
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	cfg, err := loadConfig([]string{"--listen", taken.Addr().String(), "--no-auth"}, environment(), new(bytes.Buffer))
	if err != nil {
		t.Fatal(err)
	}
	if err := run(t.Context(), cfg, nil); err == nil || !strings.Contains(err.Error(), "listen") {
		t.Fatalf("run = %v", err)
	}
}
