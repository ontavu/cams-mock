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

// Command cams-mock plays ONVIF cameras, so that their clients can be tested
// without hardware.
package main

import (
	"context"
	"errors"
	"os"
	// The zones are in the binary, for an image that has no database of them.
	_ "time/tzdata"

	"github.com/ontavu/cams-go-utils/utils"
	"github.com/spf13/cobra"
)

func main() {
	ctx, stop := utils.OnSignals(context.Background())
	status := execute(ctx, newCommand())
	stop()
	os.Exit(status)
}

// execute runs cmd, whose commands stop when ctx is done, and returns the exit
// status. cobra prints the error, once: with the usage when the command line is
// wrong, and alone when what it asked for failed. A command sets SilenceUsage
// once its command line is good.
func execute(ctx context.Context, cmd *cobra.Command) int {
	c, err := cmd.ExecuteContextC(ctx)
	return utils.ExitCode(err, c != nil && !c.SilenceUsage)
}

// newCommand is the command line of cams-mock.
func newCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "cams-mock",
		Short: "Mock ONVIF cameras, to test their clients without hardware",
		Long:  "Mock ONVIF cameras, to test their clients without hardware.\n\n" + utils.ExitStatusHelp,
		// Runnable, so that a command line naming no command is refused rather
		// than answered with the help and a success.
		Args: cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			return errors.New("a command is needed: serve")
		},
	}
	cmd.AddCommand(newServeCommand())
	return cmd
}
