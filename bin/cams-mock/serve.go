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

	"github.com/spf13/cobra"
)

// newServeCommand is `cams-mock serve`, with the flags of the design's section
// "Using it".
func newServeCommand() *cobra.Command {
	var cameras []string
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Play the cameras until told to stop",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if len(cameras) == 0 {
				return errors.New("at least one --camera is needed")
			}
			// The command line was good: what fails now is not its usage.
			cmd.SilenceUsage = true
			return errors.New("serving cameras is not implemented yet")
		},
	}
	flags := cmd.Flags()
	// An array, not a slice: a camera's value holds commas.
	flags.StringArrayVar(&cameras, "camera", nil,
		"a camera, as `NAME[,key=value...]`, with the keys uuid, clip, events, audio and count; "+
			"repeated, at least one is required")
	flags.String("interface", "lo", "the interface to serve and announce on")
	flags.String("advertise", "",
		"the host written in every address the cameras give; "+
			"the interface's first address, IPv4 first, by default")
	flags.Int("http-port", 8081, "the first camera's ONVIF port; the others follow, in order")
	flags.Int("rtsp-port", 8554, "the RTSP port, for all cameras")
	flags.Int("rtp-port", 8000, "the RTP port, an even number, for all cameras; RTCP is the next one")
	flags.String("timezone", "UTC", "the zone of every camera, and of the policies' hours")
	flags.String("config", "", "a JSON `file` of cameras, event policies, profiles and clips")
	flags.Bool("insecure-no-auth", false, "accept any request without a credential")
	return cmd
}
