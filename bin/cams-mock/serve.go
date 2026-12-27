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
	"os"

	"github.com/ontavu/cams-go-utils/utils"
	"github.com/ontavu/cams-mock/internal/config"
	"github.com/spf13/cobra"
)

// newServeCommand is `cams-mock serve`, with the flags of the design's section
// "Using it".
func newServeCommand() *cobra.Command {
	var opts config.Options
	var debug bool
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Play the cameras until told to stop",
		Long: "Play the cameras until told to stop.\n\n" +
			"Once they can all be reached, it prints a line for each, in the order of their ports: its name, its UUID, " +
			"its address for ONVIF, and that of the stream of its first profile. The log is on the standard error.\n\n" +
			"The login of the cameras is read from the environment: the name of their user from CAMS_ONVIF_USER, admin without it, " +
			"and the password from CAMS_ONVIF_PASSWORD, which is needed unless --insecure-no-auth is given, and refused beside it.\n\n" + exitStatus,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			// A configuration refused is a usage error: the flags and what
			// they name are what was asked for.
			cfg, err := config.Load(opts, os.Getenv)
			if err != nil {
				return err
			}
			// The command line was good: what fails now is not its usage.
			cmd.SilenceUsage = true
			if debug {
				utils.Logger = utils.Logger.Level(debugLevel)
			}
			return run(cmd.Context(), cfg, cmd.OutOrStdout())
		},
	}
	flags := cmd.Flags()
	// An array, not a slice: a camera's value holds commas.
	flags.StringArrayVar(&opts.Cameras, "camera", nil,
		"a camera, as `NAME[,key=value...]`, with the keys uuid, clip, events, audio and count; "+
			"repeated, at least one is required, here or in the --config file")
	flags.StringVar(&opts.Interface, "interface", "lo", "the interface `NAME` to serve and announce on")
	flags.StringVar(&opts.Advertise, "advertise", "",
		"the `HOST` written in every address the cameras give; "+
			"by default, the address of the interface, IPv4 first")
	flags.IntVar(&opts.HTTPPort, "http-port", 8081,
		"the first camera's ONVIF port `N`; the others follow, in order")
	flags.IntVar(&opts.RTSPPort, "rtsp-port", 8554, "the RTSP port `N`, for all cameras")
	flags.IntVar(&opts.RTPPort, "rtp-port", 8000,
		"the RTP port `N`, an even number, for all cameras; RTCP is the next one")
	flags.StringVar(&opts.Timezone, "timezone", "UTC",
		"the `ZONE` of every camera, and of the policies' hours")
	flags.StringVar(&opts.File, "config", "",
		"a JSON `FILE` of cameras, event policies, profiles and clips")
	flags.BoolVar(&opts.InsecureNoAuth, "insecure-no-auth", false,
		"accept any request without a credential")
	flags.BoolVar(&debug, "debug", false,
		"have the log tell of each request that is refused, and why")
	return cmd
}
