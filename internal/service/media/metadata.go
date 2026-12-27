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

package media

import (
	"errors"

	"github.com/ontavu/cams-mock/internal/camera"
	"github.com/ontavu/cams-mock/internal/service/filter"
	"github.com/ontavu/cams-mock/internal/soap"
)

type metadata struct {
	entity
	Events    *events `xml:"tt:Events"` // nil when none is wanted
	Analytics bool    `xml:"tt:Analytics"`
	session
}

type events struct {
	Filter any `xml:"tt:Filter"`
}

// metadata are the configurations of the metadata stream, Media 5.10.
func (s *service) metadata() kind[camera.Metadata] {
	const slot = camera.SlotMetadata
	return kind[camera.Metadata]{
		service: s, name: "Metadata", slot: slot,
		all:   s.cam.MetadataConfigs,
		token: func(c camera.Metadata) string { return c.Token },
		element: func(c camera.Metadata) any {
			m := metadata{entity: s.entity(slot, c.Token, c.Name), Analytics: c.Analytics, session: newSession(c.SessionTimeout)}
			if c.Events {
				m.Events = &events{filter.Element("tt:Filter", c.Filter)}
			}
			return m
		},
		options: metadataOptions,
		change:  s.changeMetadata,
		save:    s.cam.SetMetadata,
	}
}

// metadataOptions say that there is no PTZ.
func metadataOptions() any {
	return struct {
		PanTilt bool `xml:"tt:PTZStatusFilterOptions>tt:PanTiltStatusSupported"`
		Zoom    bool `xml:"tt:PTZStatusFilterOptions>tt:ZoomStatusSupported"`
	}{}
}

// changeMetadata wants the events when there is an element Events, those of its filter if it
// has one, and none without, Media 5.23.31. A filter that the stream could not honour is
// refused.
func (s *service) changeMetadata(c *camera.Metadata, in *sent) {
	c.Name = in.text("Name")
	c.SessionTimeout = in.duration("SessionTimeout")
	// Not passed over, as what is unknown is: the client would go on to inflate the stream.
	if by, _ := attributeOf(in.Element, "CompressionType"); by != "" && by != "None" {
		in.refuse("the CompressionType %.64q is wanted, and the stream is plain", by)
	}
	analytics, _, err := soap.Bool(in.Element, "Analytics")
	if err != nil {
		in.fail(err)
	}
	c.Analytics = analytics

	c.Events = in.has("Events")
	c.Filter, err = filter.Read(in.FindElement("Events/Filter"))
	if err == nil {
		err = s.checkFilter(c.Filter)
	}
	var unknown *filter.Unknown
	if errors.As(err, &unknown) {
		in.refuse("%s", unknown.Fault.Reason)
	} else if err != nil {
		in.refuse("the filter of the events: %v", err)
	}

	if !in.has("PTZStatus") {
		return
	}
	for _, name := range []string{"Status", "Position", "FieldOfView"} {
		wanted, present, err := soap.Bool(in.Element, "PTZStatus/"+name)
		switch {
		case err != nil:
			in.fail(err)
		case !present && name != "FieldOfView":
			in.fail(soap.InvalidArgs("there is no PTZStatus/%s", name))
		case wanted:
			in.refuse("the %s of a PTZ is wanted, and there is none", name)
		}
	}
}
