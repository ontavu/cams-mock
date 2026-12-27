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

package device_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ontavu/cams-mock/internal/camera"
	"github.com/ontavu/cams-mock/internal/ns"
	"github.com/ontavu/cams-mock/internal/service/device"
	"github.com/ontavu/cams-mock/internal/service/servicetest"
	"github.com/ontavu/cams-mock/internal/soap"
)

// clockTree is the reply of GetSystemDateAndTime. The times are written as
// "2006-01-02 15:04:05".
func clockTree(t testing.TB, kind, daylight, zone, utc, local string) string {
	t.Helper()
	dateTime := func(name, text string) string {
		at, err := time.Parse(time.DateTime, text)
		if err != nil {
			t.Fatal(err)
		}
		return nest("tt:"+name,
			nest("tt:Time", fmt.Sprintf("tt:Hour \"%d\"\ntt:Minute \"%d\"\ntt:Second \"%d\"\n", at.Hour(), at.Minute(), at.Second())),
			nest("tt:Date", fmt.Sprintf("tt:Year \"%d\"\ntt:Month \"%d\"\ntt:Day \"%d\"\n", at.Year(), at.Month(), at.Day())))
	}
	return nest("tds:GetSystemDateAndTimeResponse", nest("tds:SystemDateAndTime",
		"tt:DateTimeType \""+kind+"\"\n", "tt:DaylightSavings \""+daylight+"\"\n", nest("tt:TimeZone", "tt:TZ \""+zone+"\"\n"),
		dateTime("UTCDateTime", utc), dateTime("LocalDateTime", local)))
}

// utcDateTime is the tds:UTCDateTime of a request, its numbers as they are written.
func utcDateTime(year, month, day, hour, minute, second string) string {
	return in("tds:UTCDateTime", in("tt:Time", in("tt:Hour", hour)+in("tt:Minute", minute)+in("tt:Second", second))+
		in("tt:Date", in("tt:Year", year)+in("tt:Month", month)+in("tt:Day", day)))
}

func setDateTime(kind, daylight string, rest ...string) string {
	return request("SetSystemDateAndTime", append([]string{in("tds:DateTimeType", kind), in("tds:DaylightSavings", daylight)}, rest...)...)
}

func timeZone(tz string) string { return in("tds:TimeZone", in("tt:TZ", tz)) }

const cet = "CET-1CEST,M3.5.0,M10.5.0/3"

func TestSystemDateAndTime(t *testing.T) {
	// The host's clock is at midnight on the first day of 2000, and stays there until the
	// test sleeps.
	synctest.Test(t, func(t *testing.T) {
		l := start(t)
		set := func(request, kind, daylight, zone, utc, local string) {
			t.Helper()
			l.accepts(t, request)
			l.answers(t, "<tds:GetSystemDateAndTime/>", clockTree(t, kind, daylight, zone, utc, local))
		}
		// Every value is another than at the start.
		set(setDateTime("Manual", "true", timeZone(cet), utcDateTime("2031", "7", "15", "13", "45", " 27 ")),
			"Manual", "true", cet, "2031-07-15 13:45:27", "2031-07-15 15:45:27")
		// Without the summer time.
		set(setDateTime("Manual", "false"), "Manual", "false", cet, "2031-07-15 13:45:27", "2031-07-15 14:45:27")
		// Without UTCDateTime the time goes on as it did, without TimeZone the zone stays.
		set(setDateTime("Manual", "true", timeZone("&lt;+0545&gt;-5:45")),
			"Manual", "true", "<+0545>-5:45", "2031-07-15 13:45:27", "2031-07-15 19:30:27")
		set(setDateTime("Manual", "false", utcDateTime("2032", "2", "29", "23", "59", "59")),
			"Manual", "false", "<+0545>-5:45", "2032-02-29 23:59:59", "2032-03-01 05:44:59")
		// A TimeZone that is empty throughout is as absent: the zone stays.
		for _, empty := range []string{in("tds:TimeZone", ""), timeZone(""), timeZone(" \n ")} {
			set(setDateTime("Manual", "false", empty),
				"Manual", "false", "<+0545>-5:45", "2032-02-29 23:59:59", "2032-03-01 05:44:59")
		}
		// The first and the last year that a clock can have.
		set(setDateTime("Manual", "false", timeZone("EST5"), utcDateTime("1970", "1", "1", "0", "0", "0")),
			"Manual", "false", "EST5", "1970-01-01 00:00:00", "1969-12-31 19:00:00")
		set(setDateTime("Manual", "false", utcDateTime("2099", "12", "31", "23", "59", "59")),
			"Manual", "false", "EST5", "2099-12-31 23:59:59", "2099-12-31 18:59:59")

		// With NTP the time is the host's, and the date of the request is not read.
		l.refuses(t, setDateTime("NTP", "false"), "Sender ter:InvalidArgVal ter:NtpServerUndefined")
		l.accepts(t, request("SetNTP", in("tds:FromDHCP", "true")))
		set(setDateTime("NTP", "true", timeZone(cet), utcDateTime("x", "13", "32", "24", "60", "60")),
			"NTP", "true", cet, "2000-01-01 00:00:00", "2000-01-01 01:00:00")
		set(setDateTime("NTP", "false", in("tds:UTCDateTime", "")),
			"NTP", "false", cet, "2000-01-01 00:00:00", "2000-01-01 01:00:00")
		// Back to Manual, the time goes on from the host's.
		set(setDateTime("Manual", "false", timeZone("UTC0")),
			"Manual", "false", "UTC0", "2000-01-01 00:00:00", "2000-01-01 00:00:00")

		// A clock that was set goes on, and is told to the second.
		set(setDateTime("Manual", "false", utcDateTime("2040", "3", "3", "10", "0", "0")),
			"Manual", "false", "UTC0", "2040-03-03 10:00:00", "2040-03-03 10:00:00")
		time.Sleep(90*time.Second + 999*time.Millisecond)
		set(setDateTime("Manual", "false", timeZone("EST5")),
			"Manual", "false", "EST5", "2040-03-03 10:01:30", "2040-03-03 05:01:30")
	})
}

// A date that does not exist is refused, never taken for another, ONVIF Core section
// 8.3.7.
func TestSystemDateAndTimeRefused(t *testing.T) {
	l := start(t)
	const date, zone = "Sender ter:InvalidArgVal ter:InvalidDateTime", "Sender ter:InvalidArgVal ter:InvalidTimeZone"
	good := timeZone(cet)
	for _, c := range [][6]string{
		{"2031", "2", "29", "12", "0", "0"},
		{"2031", "2", "31", "12", "0", "0"},
		{"2031", "4", "31", "12", "0", "0"},
		{"2031", "7", "32", "12", "0", "0"},
		{"2031", "7", "0", "12", "0", "0"},
		{"2031", "0", "15", "12", "0", "0"},
		{"2031", "13", "15", "12", "0", "0"},
		{"2031", "7", "15", "24", "0", "0"},
		{"2031", "7", "15", "-1", "0", "0"},
		{"2031", "7", "15", "12", "60", "0"},
		{"2031", "7", "15", "12", "-1", "0"},
		{"2031", "7", "15", "12", "0", "60"},
		{"2031", "7", "15", "12", "0", "-1"},
		{"1969", "12", "31", "23", "59", "59"},
		{"2100", "1", "1", "0", "0", "0"},
		{"-2031", "7", "15", "12", "0", "0"},
		{"2147483647", "7", "15", "12", "0", "0"},
		// The zero time of Go, which the camera takes to mean that the time stays.
		{"1", "1", "1", "0", "0", "0"},
		{"0", "0", "0", "0", "0", "0"},
	} {
		l.refuses(t, setDateTime("Manual", "false", good, utcDateTime(c[0], c[1], c[2], c[3], c[4], c[5])), date)
	}
	now := utcDateTime("2031", "7", "15", "12", "0", "0")
	// A no-break space is no white space of XML, and so no TZ that is empty.
	for _, tz := range []string{"x", "CET", "CET-25", "Europe/Paris", strings.Repeat("a", 65), "&#xA0;"} {
		l.refuses(t, setDateTime("Manual", "true", timeZone(tz), now), zone)
		l.refuses(t, setDateTime("NTP", "true", timeZone(tz)), zone)
	}
	// A TimeZone that says something has to have a TZ, and one that is not empty.
	l.refuses(t, setDateTime("Manual", "true", in("tds:TimeZone", in("tt:TZ", "")+"x"), now), zone)
	l.refuses(t, setDateTime("Manual", "true", in("tds:TimeZone", "x"), now), invalidArgs)
	l.refuses(t, setDateTime("Manual", "true", in("tds:UTCDateTime", ""), good), invalidArgs)
	for _, kind := range []string{"", "Automatic", "manual", "ntp"} {
		l.refuses(t, setDateTime(kind, "true", good, now), invalidValue)
	}
}

// watched is a reply being written, which notes whether the camera is down each time that
// something is.
type watched struct {
	*httptest.ResponseRecorder
	down func() bool
	seen []bool
}

func (w *watched) Write(p []byte) (int, error) {
	w.seen = append(w.seen, w.down())
	return w.ResponseRecorder.Write(p)
}

func (w *watched) Flush() {
	w.seen = append(w.seen, w.down())
	w.ResponseRecorder.Flush()
}

// The answer is on the wire before the camera goes down, ONVIF Core section 8.3.13.
func TestAnswersBeforeItGoesDown(t *testing.T) {
	for _, operation := range []string{
		"<tds:SystemReboot/>",
		request("SetSystemFactoryDefault", in("tds:FactoryDefault", "Hard")),
	} {
		t.Run(nameOf(operation), func(t *testing.T) {
			cam := servicetest.Camera(t)
			if err := cam.AddScopes([]string{labScope}); err != nil {
				t.Fatal(err)
			}
			handler := soap.NewHandler(device.Guard(cam), true, device.New(cam))
			r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(
				`<s:Envelope xmlns:s="`+ns.SOAP+`" xmlns:tds="`+ns.Device+`"><s:Body>`+operation+`</s:Body></s:Envelope>`))
			r.Header.Set("Content-Type", "application/soap+xml")
			// The scopes go at once with a factory default: they are what shows it.
			w := &watched{ResponseRecorder: httptest.NewRecorder(), down: func() bool { return cam.Down() || len(cam.Scopes()) != 5 }}
			handler.ServeHTTP(w, r)
			if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), nameOf(operation)+"Response") {
				t.Fatalf("status %d, %s", w.Code, w.Body)
			}
			if len(w.seen) < 2 { // written, then flushed
				t.Fatalf("the reply was written and flushed %d times", len(w.seen))
			}
			for _, down := range w.seen {
				if down {
					t.Errorf("the camera was down before its answer was sent: %v", w.seen)
				}
			}
			if !cam.Down() {
				t.Error("the camera is not down")
			}
		})
	}
}

// running serves a camera that comes back from its reboots, in the bubble of the test.
func running(t *testing.T) (l *lab, stop func()) {
	t.Helper()
	l = start(t)
	ctx, cancel := context.WithCancel(t.Context())
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		l.cam.Run(ctx)
	}()
	return l, func() {
		cancel()
		<-stopped
	}
}

// goesDown asks for an operation that reboots, reads all of its reply, then waits for the
// camera to be back.
func goesDown(t *testing.T, l *lab, operation, want string) {
	t.Helper()
	l.answers(t, operation, want)
	synctest.Wait()
	if !l.cam.Down() {
		t.Error("the camera is not down")
	}
	if reply := l.post(t, "<tds:GetHostname/>"); reply.Status != http.StatusServiceUnavailable {
		t.Errorf("while the camera is down, the reply is %d, %s", reply.Status, reply.Raw)
	}
	time.Sleep(camera.RebootTime)
	synctest.Wait()
	if l.cam.Down() {
		t.Error("the camera is still down")
	}
}

// change sets what a reboot keeps, and a factory default may not.
func change(t *testing.T, l *lab) {
	t.Helper()
	l.accepts(t, request("SetHostname", in("tds:Name", "changed")))
	l.accepts(t, request("SetScopes", in("tds:Scopes", "urn:changed")))
	l.accepts(t, request("DeleteUsers", in("tds:Username", "viewer")))
	l.accepts(t, request("SetDiscoveryMode", in("tds:DiscoveryMode", "NonDiscoverable")))
	l.accepts(t, setDateTime("Manual", "false", timeZone("EST5")))
}

func TestReboot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l, stop := running(t)
		defer stop()
		change(t, l)
		before := l.state()
		goesDown(t, l, "<tds:SystemReboot/>", "tds:SystemRebootResponse\n  tds:Message \"Rebooting, back in 5 seconds\"\n")
		if after := l.state(); after != before {
			t.Errorf("the camera was\n%s\nand is after its reboot\n%s", before, after)
		}
	})
}

// A soft factory default keeps the network, ONVIF Core section 8.3.8.
func TestFactoryDefault(t *testing.T) {
	for kind, hostname := range map[string]string{"Soft": "changed", "Hard": "lab-1"} {
		t.Run(kind, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				l, stop := running(t)
				defer stop()
				change(t, l)
				goesDown(t, l, request("SetSystemFactoryDefault", in("tds:FactoryDefault", " "+kind+" ")),
					"tds:SetSystemFactoryDefaultResponse\n")
				l.answers(t, "<tds:GetHostname/>", hostnameTree(hostname))
				l.answers(t, "<tds:GetScopes/>", nest("tds:GetScopesResponse",
					strings.TrimSuffix(scopesTree, scopeTree("Configurable", labScope))))
				l.answers(t, "<tds:GetUsers/>", nest("tds:GetUsersResponse", usersTree))
				l.answers(t, "<tds:GetDiscoveryMode/>", "tds:GetDiscoveryModeResponse\n  tds:DiscoveryMode \"Discoverable\"\n")
				if clock := l.cam.Clock(); clock.Zone != "UTC0" {
					t.Errorf("the clock is %+v", clock)
				}
			})
		})
	}
}

func TestFactoryDefaultRefused(t *testing.T) {
	l := start(t)
	for _, kind := range []string{"", "Medium", "hard"} {
		l.refuses(t, request("SetSystemFactoryDefault", in("tds:FactoryDefault", kind)), invalidValue)
	}
}
