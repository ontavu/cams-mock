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
	"errors"
	"flag"
	"fmt"
	"io"
	"net"

	"github.com/ontavu/cams-go-utils/utils"
	"github.com/ontavu/cams-mock/internal/camera"
	"github.com/ontavu/cams-mock/internal/discovery"
	"github.com/ontavu/cams-mock/internal/soap"
)

// The environment gives the account the camera is reached with, under the names
// cams-agent reads the same account from. A password is never a flag's value,
// which ps shows.
const (
	envUser     = "CAMS_ONVIF_USER"
	envPassword = "CAMS_ONVIF_PASSWORD"

	defaultUser = "admin"
)

// errUsage is wrapped by whatever is wrong with how the command was called.
const errUsage = utils.ConstError("wrong configuration")

// config is what the command was told, checked in full.
type config struct {
	camera      camera.Camera
	credentials *soap.Credentials // nil with --no-auth
	listen      string
	// link is the interface the camera is found on, and address where on it; nil
	// for a camera that is not to be found, but has to be named.
	link    *net.Interface
	address net.IP
	debug   bool
}

const usage = `cams-mock is a mock ONVIF camera: it answers as a camera would, with no hardware.

Its account comes from the environment: %s, %q by default, and %s,
which has no default.

`

// loadConfig reads the command line and the environment. Its error is
// flag.ErrHelp when it was asked for help, which it has then written to out.
func loadConfig(args []string, getenv func(string) string, out io.Writer) (config, error) {
	flags := flag.NewFlagSet("cams-mock", flag.ContinueOnError)
	flags.SetOutput(out)
	flags.Usage = func() {
		fmt.Fprintf(out, usage, envUser, defaultUser, envPassword)
		flags.PrintDefaults()
	}
	name := flags.String("name", "cams-mock", "the camera's `name`, which its identifier is made from")
	uuid := flags.String("uuid", "", "the camera's identifier, a `UUID`, in place of the one its name makes")
	listen := flags.String("listen", "127.0.0.1:8080",
		"the `address` it answers ONVIF at, host:port; an empty host is every interface")
	link := flags.String("interface", "",
		"the network `interface` it is found on, by WS-Discovery; none when empty")
	noAuth := flags.Bool("no-auth", false, "answer anybody, with no user and no password")
	debug := flags.Bool("debug", false, "log every request")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return config{}, err
		}
		return config{}, fmt.Errorf("%w: %w", errUsage, err)
	}
	if flags.NArg() > 0 {
		return config{}, fmt.Errorf("%w: unexpected argument %q", errUsage, flags.Arg(0))
	}

	cfg := config{listen: *listen, debug: *debug}
	var err error
	if cfg.camera, err = camera.New(*name, *uuid); err != nil {
		return config{}, fmt.Errorf("%w: %w", errUsage, err)
	}
	at, err := net.ResolveTCPAddr("tcp", cfg.listen)
	if err != nil {
		return config{}, fmt.Errorf("%w: --listen: %w", errUsage, err)
	}
	if *link != "" {
		if cfg.link, err = net.InterfaceByName(*link); err != nil {
			return config{}, fmt.Errorf("%w: --interface %q: %w", errUsage, *link, err)
		}
		if cfg.address, err = discovery.AddressOn(cfg.link, at.IP); err != nil {
			return config{}, fmt.Errorf("%w: --listen %s: %w", errUsage, cfg.listen, err)
		}
	}
	if cfg.credentials, err = credentialsOf(*noAuth, getenv); err != nil {
		return config{}, fmt.Errorf("%w: %w", errUsage, err)
	}
	return cfg, nil
}

// credentialsOf is the account of the environment. That there is no password is
// an error and never an open camera, which --no-auth alone asks for.
func credentialsOf(noAuth bool, getenv func(string) string) (*soap.Credentials, error) {
	password := getenv(envPassword)
	switch {
	case noAuth && password != "":
		return nil, fmt.Errorf("--no-auth, and yet a password in %s", envPassword)
	case noAuth:
		return nil, nil
	case password == "":
		return nil, fmt.Errorf("no password in %s: --no-auth is a camera without one", envPassword)
	}
	user := getenv(envUser)
	if user == "" {
		user = defaultUser
	}
	return &soap.Credentials{Username: user, Password: password}, nil
}
