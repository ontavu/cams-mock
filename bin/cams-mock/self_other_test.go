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

//go:build !linux

package main

import (
	"os/exec"
	"testing"
)

// startSelf starts a command of the test binary, which is then cams-mock. Here nothing ends it
// with the binary: one that a timeout or a panic of the tests leaves is stopped by hand.
func startSelf(_ testing.TB, cmd *exec.Cmd) error { return cmd.Start() }
