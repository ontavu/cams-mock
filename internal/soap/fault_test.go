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

package soap_test

import (
	"errors"
	"fmt"
	"reflect"
	"testing"

	"github.com/ontavu/cams-mock/internal/soap"
)

func TestFault(t *testing.T) {
	for _, tc := range []struct {
		name  string
		fault *soap.Fault
		want  soap.Fault
		text  string
	}{
		{"invalid", soap.Invalid("ter:NoProfile", "no profile %q", "main"),
			soap.Fault{Subcodes: []string{"ter:InvalidArgVal", "ter:NoProfile"}, Reason: `no profile "main"`},
			`s:Sender ter:InvalidArgVal ter:NoProfile: no profile "main"`},
		{"not supported", soap.NotSupported("GetRelayOutputs"),
			soap.Fault{Receiver: true, Subcodes: []string{"ter:ActionNotSupported"},
				Reason: "Optional Action Not Implemented: GetRelayOutputs"},
			"s:Receiver ter:ActionNotSupported: Optional Action Not Implemented: GetRelayOutputs"},
		{"no subcode", &soap.Fault{Receiver: true, Reason: "busy"},
			soap.Fault{Receiver: true, Reason: "busy"}, "s:Receiver: busy"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !reflect.DeepEqual(*tc.fault, tc.want) {
				t.Errorf("fault is %#v, want %#v", *tc.fault, tc.want)
			}
			err := fmt.Errorf("set the profile: %w", tc.fault)
			if got := err.Error(); got != "set the profile: "+tc.text {
				t.Errorf("text is %q, want %q", got, tc.text)
			}
			var fault *soap.Fault
			if !errors.As(err, &fault) || fault != tc.fault {
				t.Errorf("errors.As gives %v", fault)
			}
		})
	}
}
