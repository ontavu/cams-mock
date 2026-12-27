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
	"context"
	"fmt"
	"io"
	"maps"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/ontavu/cams-go-utils/utils"
	"github.com/ontavu/cams-mock/internal/camera"
	"github.com/ontavu/cams-mock/internal/config"
	"github.com/ontavu/cams-mock/internal/events"
	"github.com/ontavu/cams-mock/internal/media"
	"github.com/ontavu/cams-mock/internal/scene"
	"github.com/ontavu/cams-mock/internal/service/device"
	"github.com/ontavu/cams-mock/internal/service/event"
	mediaservice "github.com/ontavu/cams-mock/internal/service/media"
	"github.com/ontavu/cams-mock/internal/soap"
	"github.com/ontavu/cams-mock/internal/stream"
	"github.com/ontavu/cams-mock/internal/web"
	"github.com/ontavu/go-swarm"
)

// run plays the cameras of a configuration until ctx ends, and then gives nil, or until one
// of its parts fails: it stops them all, and gives the first failure. It writes to out where
// each camera is, once they can all be reached. When it returns, nothing that it started is
// left.
func run(ctx context.Context, cfg *config.Config, out io.Writer) error {
	host, err := hostOf(cfg.Interface)
	if err != nil {
		return err
	}
	iface, err := net.InterfaceByName(cfg.Interface)
	if err != nil {
		return fmt.Errorf("--interface %q: %w", cfg.Interface, err)
	}
	return play(ctx, cfg, host, announceOn(iface), out)
}

// play is run, once it is known where: host is the address that everything listens on, and
// iface the interface that the cameras are announced on, nil for none.
func play(ctx context.Context, cfg *config.Config, host string, iface *net.Interface, out io.Writer) error {
	library, err := media.NewLibrary(cfg.Clips)
	if err != nil {
		return err
	}
	policies, err := policiesOf(cfg)
	if err != nil {
		return err
	}
	sources := make([]stream.Source, len(cfg.Cameras))
	for i, c := range cfg.Cameras {
		if sources[i], err = newSource(cfg, c, host, library); err != nil {
			return err
		}
		sources[i].Policy = policies[c.Events]
		sources[i].Events = events.New(sources[i].Camera, sources[i].Policy)
	}
	streams, err := stream.New(stream.Options{
		Host: host, RTSPPort: cfg.RTSPPort, RTPPort: cfg.RTPPort, NoAuth: cfg.InsecureNoAuth,
	}, sources)
	if err != nil {
		return err
	}

	consumers := event.NewClient(len(sources))
	defer consumers.CloseIdleConnections() // the brokers have returned: nobody is called any more

	// All the ports are open before anything is served: a client that finds a camera finds
	// them all, and one port that is taken leaves none open.
	requests, connections := soap.NewLimits(), new(web.Limits)
	servers := make([]*web.Server, len(sources))
	for i, s := range sources {
		checkFilter := func(spec camera.FilterSpec) error {
			_, err := events.ParseFilter(spec, s.Events.Topics())
			return err
		}
		services := append(event.New(s.Camera, s.Events, consumers),
			device.New(s.Camera, mediaservice.Offered(), event.Offered()),
			mediaservice.New(s.Camera, streams, checkFilter))
		handler := requests.NewHandler(device.Guard(s.Camera), cfg.InsecureNoAuth, services...)
		address := net.JoinHostPort(host, strconv.Itoa(cfg.Cameras[i].HTTPPort))
		if servers[i], err = connections.Listen(address, streams.Tunnel(handler)); err != nil {
			return fmt.Errorf("camera %q: web server: %w: want a port that can be listened on: "+
				"--http-port is that of the first camera, and the others follow", s.Camera.Name(), err)
		}
		defer servers[i].Close()
	}
	if err := streams.Start(); err != nil {
		return fmt.Errorf("%w: want ports that can be listened on, by --rtsp-port and --rtp-port", err)
	}
	defer streams.Close()
	warn(cfg, host, sources)

	// The parts: as soon as one ends, for whatever reason, all are told to.
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	parts := swarm.NewEnsemble(ctx)
	var once sync.Once
	var failure error // the first: the others may come from it
	fail := func(err error) {
		once.Do(func() { failure = err })
		stop()
	}
	if iface == nil {
		utils.Logger.Warn().Str("interface", cfg.Interface).
			Msg("this interface has no multicast: nobody can discover the cameras, and a client needs their addresses")
	} else {
		responder := newResponder(iface, sources)
		parts.Run(func(ctx context.Context) {
			if err := responder.Run(ctx); err != nil { // it ends once the Byes have left
				fail(fmt.Errorf("%w: want the port 3702/udp, which another program may hold for itself", err))
			}
		})
	}
	for i, s := range sources {
		parts.Run(s.Camera.Run)
		parts.Run(s.Events.Run)
		parts.Run(func(ctx context.Context) {
			<-ctx.Done()
			servers[i].Close()
		})
		parts.Run(func(context.Context) {
			if err := servers[i].Serve(); err != nil {
				fail(fmt.Errorf("camera %q: %w", s.Camera.Name(), err))
			}
		})
	}
	parts.Run(func(ctx context.Context) {
		<-ctx.Done()
		streams.Close()
	})
	parts.Run(func(context.Context) {
		if err := streams.Wait(); err != nil {
			fail(err)
		}
	})
	if ctx.Err() == nil { // or they answer no more: it is over already, or a part has failed
		if _, err := io.WriteString(out, lines(sources)); err != nil {
			fail(fmt.Errorf("write the lines of the cameras: %w", err))
		}
	}
	parts.Wait()
	return failure
}

// policiesOf gives the policy of each name that a camera has. It reads every one of the file
// too, so that a mistake is told of before anybody waits for its events.
func policiesOf(cfg *config.Config) (map[string]*scene.Policy, error) {
	all := map[string]*scene.Policy{}
	own := slices.Sorted(maps.Keys(cfg.Policies)) // so that the same mistakes give the same error
	for _, name := range own {
		policy, err := scene.Parse(name, cfg.Policies[name], cfg.Zone)
		if err != nil {
			return nil, err
		}
		all[name] = policy
	}
	for _, c := range cfg.Cameras {
		if all[c.Events] != nil {
			continue
		}
		policy, ok := scene.Builtin(c.Events, cfg.Zone)
		if !ok {
			return nil, fmt.Errorf("camera %q: there is no event policy %q: want one of %s",
				c.Name, c.Events, strings.Join(slices.Concat(scene.Builtins(), own), ", "))
		}
		all[c.Events] = policy
	}
	return all, nil
}

// lines says where each camera is, in the order of their ports: its name, its UUID, its
// address for ONVIF, and that of the stream of its first profile.
func lines(sources []stream.Source) string {
	var b strings.Builder
	for _, s := range sources {
		cam := s.Camera
		fmt.Fprintln(&b, cam.Name(), cam.UUID(), cam.ServiceURL("device_service"), cam.StreamURL(cam.Profiles()[0].Token, false))
	}
	return b.String()
}

// warn tells of what may surprise, though it was asked for.
func warn(cfg *config.Config, host string, sources []stream.Source) {
	if cfg.InsecureNoAuth {
		message := "--insecure-no-auth: every request is accepted, without a login"
		if !net.ParseIP(host).IsLoopback() {
			message += ", from whoever can reach " + host + ": it is not a loopback address"
		}
		utils.Logger.Warn().Msg(message)
	}
	told := map[string]bool{}
	for _, s := range sources {
		if s.Clip.StandInJPEG && !told[s.Clip.Name] {
			told[s.Clip.Name] = true
			utils.Logger.Warn().Str("clip", s.Clip.Name).
				Msg("this clip has no MJPEG, which Profile S asks of a camera: the profile in JPEG plays the built-in bars")
		}
	}
}
