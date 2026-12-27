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

package events

import "time"

// Step is the step of the loop, for a test to give it a time of its own.
func (b *Broker) Step(now time.Time) { b.step(now) }

// HostDate is the date that the loop goes by, and LastStep that of its last step.
var HostDate = hostDate

func (b *Broker) LastStep() time.Time { return b.lastStep }

// Held is how many subscriptions the broker holds, one that is over included for as long
// as nothing has closed it.
func (b *Broker) Held() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.subscriptions)
}

// WaitPushes waits for the goroutines of Push to end.
func (b *Broker) WaitPushes() { b.pushes.Wait() }

// Queued is how many events wait, for a subscription that is over too.
func (s *Subscription) Queued() int {
	s.broker.mu.Lock()
	defer s.broker.mu.Unlock()
	return len(s.queue)
}
