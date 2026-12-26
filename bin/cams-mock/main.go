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

// Command cams-mock is a mock ONVIF camera.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/ontavu/cams-go-utils/utils"
	"github.com/ontavu/cams-mock/internal/discovery"
	"github.com/ontavu/cams-mock/internal/service"
	"github.com/ontavu/go-swarm"
	"github.com/rs/zerolog"
	"golang.org/x/net/netutil"
)

const (
	// maxConnections bounds the clients served at once. The next one waits. An
	// agent asks for everything a profile has at the same time, some ten
	// requests a profile.
	maxConnections = 64

	// headerTimeout is also how long a connection that says nothing holds the
	// server up when it stops, so it is well under drainTimeout.
	headerTimeout = 2 * time.Second
	readTimeout   = 10 * time.Second
	writeTimeout  = 10 * time.Second
	idleTimeout   = 30 * time.Second
	maxHeader     = 16 << 10

	// drainTimeout is how long the requests being answered have to end once the
	// mock is told to stop.
	drainTimeout = 5 * time.Second
)

func main() {
	cfg, err := loadConfig(os.Args[1:], os.Getenv, os.Stderr)
	if errors.Is(err, flag.ErrHelp) {
		return
	}
	if err == nil {
		level := zerolog.InfoLevel
		if cfg.debug {
			level = zerolog.DebugLevel
		}
		zerolog.SetGlobalLevel(level)

		ctx, stop := utils.OnSignals(context.Background())
		err = run(ctx, cfg, nil)
		stop()
	}
	if err != nil {
		utils.Logger.Error().Err(err).Msg("cams-mock")
	}
	os.Exit(utils.ExitCode(err, errors.Is(err, errUsage)))
}

// run is the camera, from its first socket to its last, until ctx is done. A
// camera told to stop has not failed. ready, when there is one, is told the
// address the camera answers at.
func run(ctx context.Context, cfg config, ready func(net.Addr)) error {
	listener, err := net.Listen("tcp", cfg.listen)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	var responder *discovery.Responder
	var link *discovery.Link
	if cfg.link != nil {
		if link, err = discovery.OpenLink(cfg.link); err != nil {
			return errors.Join(err, listener.Close())
		}
		defer func() {
			if err := link.Close(); err != nil {
				utils.Logger.Warn().Err(err).Msg("discovery socket")
			}
		}()
		responder = discovery.NewResponder(targetOf(cfg, listener.Addr()), time.Now)
	}
	server := &http.Server{
		Handler:           service.New(cfg.camera, cfg.credentials, time.Now),
		ReadHeaderTimeout: headerTimeout,
		ReadTimeout:       readTimeout,
		WriteTimeout:      writeTimeout,
		IdleTimeout:       idleTimeout,
		MaxHeaderBytes:    maxHeader,
	}

	utils.Logger.Info().
		Str("name", cfg.camera.Name).
		Str("uuid", cfg.camera.UUID).
		Str("address", listener.Addr().String()).
		Bool("auth", cfg.credentials != nil).
		Msg("camera started")
	if ready != nil {
		ready(listener.Addr())
	}

	// Whichever ends first ends the others.
	var served, drained, found error
	members := []swarm.Func{
		func(context.Context) {
			if err := server.Serve(netutil.LimitListener(listener, maxConnections)); !errors.Is(err, http.ErrServerClosed) {
				served = fmt.Errorf("serve: %w", err)
			}
		},
		func(ctx context.Context) {
			<-ctx.Done()
			drain, cancel := context.WithTimeout(context.WithoutCancel(ctx), drainTimeout)
			defer cancel()
			if err := server.Shutdown(drain); err != nil {
				drained = fmt.Errorf("requests cut short: %w", errors.Join(err, server.Close()))
			}
		},
	}
	if responder != nil {
		members = append(members, func(ctx context.Context) { found = responder.Run(ctx, link) })
	}
	swarm.EnsembleRun(ctx, members...)
	utils.Logger.Info().Msg("camera stopped")
	return errors.Join(served, drained, found)
}

// targetOf is what discovery says of the camera, its port being the one it got.
func targetOf(cfg config, at net.Addr) discovery.Target {
	target := discovery.Target{
		EndpointReference: cfg.camera.EndpointReference(),
		Scopes:            cfg.camera.Scopes(),
	}
	if tcp, ok := at.(*net.TCPAddr); ok {
		found := net.TCPAddr{IP: cfg.address, Port: tcp.Port}
		target.XAddrs = []string{"http://" + found.String() + service.DevicePath}
	}
	return target
}
