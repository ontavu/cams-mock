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
	"os/exec"
	"runtime"
	"syscall"
	"testing"
)

// startSelf starts a command of the test binary, which is then cams-mock, so that it ends when
// the binary does, however that is: one that a timeout or a panic of the tests leaves would go
// on for ever, with its ports. It is called by the goroutine of the test, which still ends the
// command and waits for it.
func startSelf(t testing.TB, cmd *exec.Cmd) error {
	// The signal comes when the thread that has started the child ends, not the process: the
	// test keeps its own until it is over.
	runtime.LockOSThread()
	t.Cleanup(runtime.UnlockOSThread)
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	return cmd.Start()
}
