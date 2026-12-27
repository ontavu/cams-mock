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
	"bytes"
	"context"
	"errors"
	"log"
	"os"
	"runtime/debug"
	// The zones are in the binary, for an image that has no database of them.
	_ "time/tzdata"

	"github.com/ontavu/cams-go-utils/utils"
	"github.com/spf13/cobra"
)

// The levels of the log, zerolog.DebugLevel and zerolog.InfoLevel. What a client does wrong is
// logged at debug, which --debug asks for: one that is not trusted could else write to the log
// for as long as it likes.
const (
	debugLevel = 0
	infoLevel  = 1
)

// garbage is how much memory may wait to be collected, in percent of what is in use, where Go
// has 100. It takes a fifth off the most memory that the program has with all the clients that
// there may be, for a few percent of one processor.
const garbage = 50

func main() {
	utils.Logger = utils.Logger.Level(infoLevel)
	log.SetFlags(0)
	log.SetOutput(libraryLog{})
	collect(os.LookupEnv)
	ctx, stop := utils.OnSignals(context.Background())
	status := execute(ctx, newCommand())
	stop()
	os.Exit(status)
}

// collect sets how much garbage may wait, unless the user has, by the variable of Go for it.
func collect(lookup func(string) (string, bool)) {
	if _, set := lookup("GOGC"); !set {
		debug.SetGCPercent(garbage)
	}
}

// libraryLog has what the libraries print, by the logger of the standard library, go to ours
// at debug: net/http repeats there what the consumer of a Subscribe says out of turn.
type libraryLog struct{}

func (libraryLog) Write(line []byte) (int, error) {
	utils.Logger.Debug().Msg(string(bytes.TrimSpace(line)))
	return len(line), nil
}

// execute runs cmd, whose commands stop when ctx is done, and returns the exit
// status. cobra prints the error, once: with the usage when the command line is
// wrong, and alone when what it asked for failed. A command sets SilenceUsage
// once its command line is good.
func execute(ctx context.Context, cmd *cobra.Command) int {
	c, err := cmd.ExecuteContextC(ctx)
	return utils.ExitCode(err, c != nil && !c.SilenceUsage)
}

// exitStatus is for the help. It is not utils.ExitStatusHelp, which is that of a client: a
// signal stops one before it is done, and here it is how the command ends. What config.Load
// refuses gives 2, and what run finds gives 1.
const exitStatus = "serve exits 0 once it is told to stop, by SIGTERM or SIGINT; 1 for a clip, a policy, a profile or " +
	"an interface that is not there or cannot be used, a port that is taken, or a server that fails; and 2 when the flags, " +
	"the file that they name or the login of the environment are refused."

// newCommand is the command line of cams-mock.
func newCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "cams-mock",
		Short: "Mock ONVIF cameras, to test their clients without hardware",
		Long:  "Mock ONVIF cameras, to test their clients without hardware.\n\n" + exitStatus,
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
