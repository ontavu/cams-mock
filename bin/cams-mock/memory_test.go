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
	"fmt"
	"runtime"
	"testing"
	"time"

	"github.com/ontavu/cams-mock/internal/config"
)

// inUse is the memory of the heap and of the stacks, in bytes, after two collections: the
// second one frees what was in a sync.Pool.
func inUse() int64 {
	runtime.GC()
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return int64(m.HeapInuse + m.StackInuse)
}

// memory plays cameras that have everything, and gives what is in use once they are used.
func memory(t *testing.T, cameras int, use func(*testing.T, *config.Config)) (bytes int64) {
	t.Helper()
	t.Run(fmt.Sprintf("%d cameras", cameras), func(t *testing.T) {
		cfg := configure(t, "", fmt.Sprintf("lab,count=%d,audio=aac", cameras))
		start(t, cfg)
		use(t, cfg)
		bytes = inUse()
	})
	return bytes
}

func skipUnderRace(t *testing.T) {
	t.Helper()
	if raceDetector {
		t.Skip("the race detector has memory of its own")
	}
}

func TestMemoryIdle(t *testing.T) {
	skipUnderRace(t)
	const most = 512 << 10 // for each camera
	idle := func(*testing.T, *config.Config) {}
	one, all := memory(t, 1, idle), memory(t, config.MaxCameras, idle)
	each := (all - one) / (config.MaxCameras - 1)
	t.Logf("%d KB with one camera, and %d KB for each one more", one>>10, each>>10)
	if each >= most {
		t.Errorf("an idle camera takes %d KB, want under %d", each>>10, most>>10)
	}
}

// The viewers are in this process too, and their part is counted.
func TestMemoryStreaming(t *testing.T) {
	skipUnderRace(t)
	const (
		most  = 40 << 20
		plays = 2 * time.Second
	)
	all := memory(t, config.MaxCameras, func(t *testing.T, cfg *config.Config) {
		var viewers []*viewer
		for _, c := range cfg.Cameras {
			viewers = append(viewers, view(t, streamURL(cfg, c.Name, "main")))
		}
		// They keep nothing of what they are sent.
		packets := make([]int, len(viewers))
		for end := time.Now().Add(plays); time.Now().Before(end); time.Sleep(time.Millisecond) {
			for i, v := range viewers {
				for len(v.packets) > 0 {
					<-v.packets
					packets[i]++
				}
			}
		}
		for i, n := range packets {
			if n < 25 { // pictures a second, and each is a packet at least
				t.Errorf("viewer %d has %d packets in %v", i, n, plays)
			}
		}
	})
	t.Logf("%d KB with %d cameras and a viewer each", all>>10, config.MaxCameras)
	if all >= most {
		t.Errorf("they take %d KB, want under %d", all>>10, most>>10)
	}
}
