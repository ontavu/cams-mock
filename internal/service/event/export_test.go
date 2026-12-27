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

package event

import (
	"net/http"

	"github.com/ontavu/cams-mock/internal/events"
)

// TopicSet is the element for these topics, which are not always those of a policy.
func TopicSet(topics []events.Topic) any { return topicSet(topics) }

// NewClientBy is NewClient, which opens its connections, those of TLS too, by dial.
func NewClientBy(cameras int, dial dial) *http.Client { return newClient(cameras, dial, dial) }

// HasProxy tells whether a client of NewClient may go through a proxy.
func HasProxy(c *http.Client) bool { return c.Transport.(transport).Proxy != nil }
