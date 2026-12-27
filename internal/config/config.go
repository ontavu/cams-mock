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

// Package config turns the flags, the file and the environment into one
// validated configuration, before anything listens.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"time"

	"github.com/ontavu/cams-go-utils/utils"
	"github.com/ontavu/cams-mock/internal/camera"
	"github.com/ontavu/cams-mock/internal/tz"
	"github.com/ontavu/cams-mock/internal/uuid"
)

// MaxCameras is the most cameras one process plays.
const MaxCameras = 32

// Namespace is the one the cameras' UUIDs are made in, from their names. It
// never changes: a camera would become another to its clients.
const Namespace uuid.UUID = "31a05be6-179b-4cab-83e9-7d548d6c3a30"

// What Load refuses a configuration with.
const (
	ErrNoCamera       = utils.ConstError("no camera: give --camera, or cameras in the --config file")
	ErrTooManyCameras = utils.ConstError("too many cameras")
	ErrBadCamera      = utils.ConstError("bad camera")
	ErrBadName        = utils.ConstError("bad name")
	ErrDuplicateName  = utils.ConstError("two cameras with one name")
	ErrDuplicateUUID  = utils.ConstError("two cameras with one UUID")
	ErrBadFile        = utils.ConstError("bad configuration file")
	ErrPorts          = utils.ConstError("bad ports")
	ErrAdvertise      = utils.ConstError("bad --advertise")
	ErrInterface      = utils.ConstError("bad --interface")
	ErrTimezone       = utils.ConstError("bad --timezone")
	ErrNoPassword     = utils.ConstError("no password")
	ErrUnusedPassword = utils.ConstError("a password for no login")
)

// The environment gives the login.
const (
	userVariable     = "CAMS_ONVIF_USER"
	passwordVariable = "CAMS_ONVIF_PASSWORD"
)

const (
	defaultUser = "admin"
	maxPort     = 65535
	maxHostLen  = 253 // RFC 1035 section 2.3.4, written without the last dot
	maxLabelLen = 63  // RFC 1035 section 2.3.4
)

// Options are the flags of `serve`, as given.
type Options struct {
	Cameras                     []string
	Interface, Advertise        string
	HTTPPort, RTSPPort, RTPPort int
	Timezone, File              string
	InsecureNoAuth              bool
}

// Config is what the cameras are played from.
type Config struct {
	Cameras              []Camera
	Interface, Advertise string // Advertise is "" when the flag is absent
	RTSPPort, RTPPort    int
	Zone                 *time.Location
	User, Password       string
	InsecureNoAuth       bool
	Policies             map[string]json.RawMessage
	Clips                map[string][]string
}

// Camera is one camera to play.
type Camera struct {
	Name                string
	UUID                uuid.UUID
	Clip, Events, Audio string // defaults "bars", "quiet", ""
	HTTPPort            int
	Profiles            []Profile // empty: those the clip gives
}

// Profile is a media profile the file asks of a camera.
type Profile struct {
	Name   string `json:"name"`
	Codec  string `json:"codec"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
}

// Load reads the file opts names and the credentials of the environment, and
// validates them with the flags. No error it returns holds the password.
func Load(opts Options, getenv func(string) string) (*Config, error) {
	var file fileContent
	if opts.File != "" {
		var err error
		if file, err = readFile(opts.File); err != nil {
			return nil, fmt.Errorf("--config %q: %w", opts.File, err)
		}
	}
	cameras, err := buildCameras(opts, file.Cameras)
	if err != nil {
		return nil, err
	}
	if err := checkPorts(opts, len(cameras)); err != nil {
		return nil, err
	}
	if err := checkAdvertise(opts.Advertise); err != nil {
		return nil, err
	}
	if opts.Interface == "" {
		return nil, fmt.Errorf("%w: it is empty, name an interface, as lo or eth0", ErrInterface)
	}
	zone, err := tz.Load(opts.Timezone)
	if err != nil {
		return nil, fmt.Errorf("%w %w", ErrTimezone, err)
	}
	cfg := &Config{
		Cameras:        cameras,
		Interface:      opts.Interface,
		Advertise:      opts.Advertise,
		RTSPPort:       opts.RTSPPort,
		RTPPort:        opts.RTPPort,
		Zone:           zone,
		User:           getenv(userVariable),
		Password:       getenv(passwordVariable),
		InsecureNoAuth: opts.InsecureNoAuth,
		Policies:       file.Policies,
		Clips:          file.Clips,
	}
	if cfg.User == "" {
		cfg.User = defaultUser
	}
	switch {
	case cfg.Password == "" && !cfg.InsecureNoAuth:
		return nil, fmt.Errorf("%w: set %s, or give --insecure-no-auth", ErrNoPassword, passwordVariable)
	case cfg.Password == "":
		return cfg, nil // nobody logs in
	case cfg.InsecureNoAuth:
		// Whoever set it counts on a login, and there would be none.
		return nil, fmt.Errorf("%w: --insecure-no-auth and %s contradict each other: unset the variable, or leave the flag out",
			ErrUnusedPassword, passwordVariable)
	}
	// Every camera would refuse it, and the first one be named, which has nothing to do with it.
	if err := (camera.User{Name: cfg.User, Password: cfg.Password, Level: camera.LevelAdministrator}).Check(); err != nil {
		variable := userVariable
		if errors.Is(err, camera.ErrLongPassword) {
			variable = passwordVariable
		}
		return nil, fmt.Errorf("%s: %w", variable, err)
	}
	return cfg, nil
}

// checkPorts checks the ports of a process that plays n cameras.
func checkPorts(opts Options, n int) error {
	for _, p := range []struct {
		flag string
		port int
	}{
		{"--http-port", opts.HTTPPort},
		{"--rtsp-port", opts.RTSPPort},
		{"--rtp-port", opts.RTPPort},
	} {
		if p.port < 1 || p.port > maxPort {
			return fmt.Errorf("%w: %s %d: want 1 to %d", ErrPorts, p.flag, p.port, maxPort)
		}
	}
	// RTP takes the even port of a pair, and RTCP the next: RFC 3550 section 11.
	if opts.RTPPort%2 != 0 {
		return fmt.Errorf("%w: --rtp-port %d: it must be even, RTCP takes the next one",
			ErrPorts, opts.RTPPort)
	}
	first, last := opts.HTTPPort, opts.HTTPPort+n-1
	if last > maxPort {
		return fmt.Errorf("%w: --http-port %d: %d cameras would need ports up to %d, over %d",
			ErrPorts, first, n, last, maxPort)
	}
	for _, p := range []struct {
		use  string
		port int
	}{
		{"of --rtsp-port", opts.RTSPPort},
		{"of --rtp-port", opts.RTPPort},
		{"of RTCP, one over --rtp-port", opts.RTPPort + 1},
	} {
		if p.port >= first && p.port <= last {
			return fmt.Errorf("%w: --http-port %d: the ONVIF ports %d to %d hold %d, the port %s",
				ErrPorts, first, first, last, p.port, p.use)
		}
	}
	return nil
}

// checkAdvertise accepts what can be written as the host of a URL once an IPv6
// address is put in brackets, and an empty host, which is the flag's absence.
func checkAdvertise(host string) error {
	if host == "" {
		return nil
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		if addr.Zone() == "" {
			return nil
		}
	} else if isHostName(host) {
		return nil
	}
	return fmt.Errorf("%w %q: want a host, not a port or a URL: "+
		"a host name, or an IP address without brackets or zone", ErrAdvertise, host)
}

func isHostName(host string) bool {
	if len(host) > maxHostLen {
		return false
	}
	labels := strings.Split(host, ".")
	for _, label := range labels {
		if label == "" || len(label) > maxLabelLen || strings.ContainsFunc(label, notInLabel) {
			return false
		}
	}
	// A name ending in a number is a mistyped IPv4 address.
	return strings.ContainsFunc(labels[len(labels)-1], func(r rune) bool { return r < '0' || r > '9' })
}

func notInLabel(r rune) bool {
	return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_')
}
