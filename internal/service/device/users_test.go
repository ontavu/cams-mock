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
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ontavu/cams-mock/internal/camera"
	"github.com/ontavu/cams-mock/internal/ns"
	"github.com/ontavu/cams-mock/internal/service/device"
	"github.com/ontavu/cams-mock/internal/soap"
	client "github.com/ontavu/onvif/v2/device"
	"github.com/ontavu/onvif/v2/networking"
)

// user is a tds:User of CreateUsers and SetUser; without a password when it is "".
func user(name, password, level string) string {
	text := in("tt:Username", name)
	if password != "" {
		text += in("tt:Password", password)
	}
	return in("tds:User", text+in("tt:UserLevel", level))
}

func createRequest(users ...string) string { return request("CreateUsers", users...) }

func setRequest(users ...string) string { return request("SetUser", users...) }

func deleteRequest(names ...string) string {
	var all []string
	for _, name := range names {
		all = append(all, in("tds:Username", name))
	}
	return request("DeleteUsers", all...)
}

func usersReply(users ...string) string { return nest("tds:GetUsersResponse", users...) }

// digestLogin asks for GetDeviceInformation with a login of HTTP Digest, RFC 2617 section
// 3.2.2, and gives the status of the reply.
func digestLogin(t testing.TB, cam *camera.Camera, user, password string) int {
	t.Helper()
	handler := soap.NewHandler(device.Guard(cam), false, device.New(cam))
	ask := func(authorization string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(
			`<s:Envelope xmlns:s="`+ns.SOAP+`" xmlns:tds="`+ns.Device+`"><s:Body><tds:GetDeviceInformation/></s:Body></s:Envelope>`))
		r.Header.Set("Content-Type", "application/soap+xml")
		if authorization != "" {
			r.Header.Set("Authorization", authorization)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}
	challenge := ask("").Header().Get("WWW-Authenticate")
	_, after, found := strings.Cut(challenge, `nonce="`)
	nonce, _, _ := strings.Cut(after, `"`)
	if !found {
		t.Fatalf("no nonce in the challenge %q", challenge)
	}
	hash := func(text string) string {
		sum := md5.Sum([]byte(text))
		return hex.EncodeToString(sum[:])
	}
	response := hash(hash(user+":cams-mock:"+password) + ":" + nonce + ":00000001:c:auth:" + hash("POST:"+path))
	return ask(`Digest username="` + user + `", realm="cams-mock", qop=auth, nc=00000001, cnonce="c", uri="` + path +
		`", nonce="` + nonce + `", response="` + response + `"`).Code
}

// accounts fails the test unless the camera has these users, with their passwords.
func accounts(t testing.TB, l *lab, want ...camera.User) {
	t.Helper()
	text := func(users []camera.User) string {
		var b strings.Builder
		for _, u := range users {
			fmt.Fprintf(&b, "%q %q %s\n", u.Name, u.Password, u.Level)
		}
		return b.String()
	}
	if got := text(l.cam.Users()); got != text(want) {
		t.Errorf("the users are\n%swant\n%s", got, text(want))
	}
}

func TestUsers(t *testing.T) {
	l := start(t)
	admin := camera.User{Name: "admin", Password: "Pa55word-of-the-tests", Level: camera.LevelAdministrator}
	operator := camera.User{Name: "operator", Password: admin.Password, Level: camera.LevelOperator}
	viewer := camera.User{Name: "viewer", Password: admin.Password, Level: camera.LevelUser}

	// A name and a password are taken as they are written, white space included.
	l.accepts(t, createRequest(
		user(" Zoé ", "  two  spaces ", " Operator "),
		user("a&amp;<!-- not of it --><![CDATA[<b>]]>c", "p<![CDATA[<&]]>q", "User")))
	zoe := camera.User{Name: " Zoé ", Password: "  two  spaces ", Level: camera.LevelOperator}
	odd := camera.User{Name: "a&<b>c", Password: "p<&q", Level: camera.LevelUser}
	accounts(t, l, admin, operator, viewer, zoe, odd)
	l.answers(t, "<tds:GetUsers/>", usersReply(usersTree, userTree(" Zoé ", "Operator"), userTree("a&<b>c", "User")))

	// Every user of a request is changed: a level and a password.
	l.accepts(t, setRequest(user("viewer", "of the viewer", "Administrator"), user(" Zoé ", "of Zoé", "User")))
	viewer.Password, viewer.Level = "of the viewer", camera.LevelAdministrator
	zoe.Password, zoe.Level = "of Zoé", camera.LevelUser
	accounts(t, l, admin, operator, viewer, zoe, odd)
	l.answers(t, "<tds:GetUsers/>", usersReply(userTree("admin", "Administrator"), userTree("operator", "Operator"),
		userTree("viewer", "Administrator"), userTree(" Zoé ", "User"), userTree("a&<b>c", "User")))
	// The next request is judged by what is now.
	c := l.server.Client(t, "viewer")
	c.SetAuth(networking.ClientAuth{Username: "viewer", Password: "of the viewer"})
	if reply, err := client.Call_GetUsers(t.Context(), c, client.GetUsers{}); err != nil || len(reply.User) != 5 {
		t.Errorf("with the new password, the reply is %+v, %v", reply, err)
	}

	// The white space of a name is a part of it, to a token as to HTTP Digest: a name is an
	// xs:string, the AttributedString of WS-Security.
	zoes := l.server.Client(t, "viewer")
	zoes.SetAuth(networking.ClientAuth{Username: " Zoé ", Password: "of Zoé"})
	call(client.Call_GetDeviceInformation, client.GetDeviceInformation{}, func(r client.GetDeviceInformationResponse) bool {
		return r.Model == "cams-mock"
	})(t, zoes)
	for name, want := range map[string]int{" Zoé ": http.StatusOK, "Zoé": http.StatusUnauthorized} {
		if got := digestLogin(t, l.cam, name, "of Zoé"); got != want {
			t.Errorf("by HTTP Digest, %q is answered %d, want %d", name, got, want)
		}
	}
	// White space around the name of a user makes it the name of another, which nobody has.
	for _, name := range []string{" operator ", "operator\n", "\toperator"} {
		if got := fault(l.server.Post(t, name, path, "<tds:GetDeviceInformation/>")); got != notAuthorized {
			t.Errorf("by a token, %q is answered %q", name, got)
		}
	}
	if got := digestLogin(t, l.cam, " operator ", operator.Password); got != http.StatusUnauthorized {
		t.Errorf("by HTTP Digest, %q is answered %d", " operator ", got)
	}

	l.accepts(t, deleteRequest("operator", " Zoé ", "a&amp;&lt;b&gt;c"))
	accounts(t, l, admin, viewer)
	l.answers(t, "<tds:GetUsers/>", usersReply(userTree("admin", "Administrator"), userTree("viewer", "Administrator")))
	// Two Administrators: one may go, but not both.
	l.refuses(t, deleteRequest("admin", "viewer"), "Sender ter:InvalidArgVal ter:FixedUser")
	l.accepts(t, deleteRequest("viewer"))
	l.answers(t, "<tds:GetUsers/>", usersReply(userTree("admin", "Administrator")))
}

// The faults of ONVIF Core sections 8.4.4 to 8.4.6. A request has users that are good with
// the one that is not, and nothing of it is done.
func TestUsersRefused(t *testing.T) {
	const (
		missing   = "Sender ter:InvalidArgVal ter:UsernameMissing"
		clash     = "Sender ter:OperationProhibited ter:UsernameClash"
		fixed     = "Sender ter:InvalidArgVal ter:FixedUser"
		weak      = "Sender ter:OperationProhibited ter:PasswordTooWeak"
		long      = "Sender ter:OperationProhibited ter:PasswordTooLong"
		short     = "Sender ter:OperationProhibited ter:UsernameTooShort"
		longName  = "Sender ter:OperationProhibited ter:UsernameTooLong"
		anonymous = "Sender ter:OperationProhibited ter:AnonymousNotAllowed"
		tooMany   = "Receiver ter:Action ter:TooManyUsers"
	)
	l := start(t)
	// The bounds are in characters, ONVIF Core table 12.
	name, password := strings.Repeat("é", camera.MaxUserNameLen+1), strings.Repeat("é", camera.MaxPasswordLen+1)
	for _, c := range []struct{ bad, create, set string }{
		{user("new", "", "User"), weak, ""},
		{user("viewer", "", "User"), "", weak},
		{in("tds:User", in("tt:Username", "viewer")+in("tt:Password", "")+in("tt:UserLevel", "User")), "", weak},
		{user("viewer", "p", "User"), clash, ""},
		{user("none", "p", "User"), "", missing},
		{user("viewer", password, "User"), "", long},
		{user("new", password, "User"), long, ""},
		{user("", "p", "User"), short, missing},
		{user(name, "p", "User"), longName, missing},
		{user("viewer", "p", "Anonymous"), "", anonymous},
		{user("new", "p", "Anonymous"), anonymous, ""},
		{user("new", "p", "Extended"), invalidValue, ""},
		{user("new", "p", ""), invalidValue, ""},
		{user("viewer", "p", "administrator"), "", invalidValue},
		{user("a&#10;b", "p", "User"), invalidValue, ""},
		{user("admin", "p", "Operator"), "", fixed},
		{in("tds:User", in("tt:Password", "p")+in("tt:UserLevel", "User")), invalidArgs, invalidArgs},
		{in("tds:User", in("tt:Username", "viewer")+in("tt:Password", "p")), invalidArgs, invalidArgs},
	} {
		if c.create != "" {
			l.refuses(t, createRequest(user("good", "p", "User"), c.bad), c.create)
		}
		if c.set != "" {
			l.refuses(t, setRequest(user("operator", "new", "User"), c.bad), c.set)
		}
	}
	l.refuses(t, createRequest(user("twice", "p", "User"), user("twice", "p", "User")), clash)
	l.refuses(t, deleteRequest("viewer", "none"), missing)
	l.refuses(t, deleteRequest("viewer", "viewer"), missing)
	l.refuses(t, deleteRequest("viewer", " operator"), missing)
	l.refuses(t, deleteRequest(""), missing)
	l.refuses(t, deleteRequest("operator", "admin"), fixed)
	for _, empty := range []string{"<tds:CreateUsers/>", "<tds:SetUser/>", "<tds:DeleteUsers/>"} {
		l.refuses(t, empty, invalidArgs)
	}

	// The bounds themselves are taken.
	l.accepts(t, createRequest(user(strings.Repeat("é", camera.MaxUserNameLen), strings.Repeat("é", camera.MaxPasswordLen), "User")))
	var many []string
	for n := len(l.cam.Users()); n < camera.MaxUsers; n++ {
		many = append(many, user(fmt.Sprintf("user-%d", n), "p", "User"))
	}
	l.refuses(t, createRequest(append(many, user("one-more", "p", "User"))...), tooMany)
	l.accepts(t, createRequest(many...))
	l.refuses(t, createRequest(user("one-more", "p", "User")), tooMany)
}

// A password is neither in a reply nor in the log, whatever the request comes to.
func TestPasswordsAreNowhere(t *testing.T) {
	l := start(t)
	secret, long := "S3cret-of-a-new-user", strings.Repeat("L0ng-", 30)
	var many []string
	for n := range camera.MaxUsers {
		many = append(many, user(fmt.Sprintf("user-%d", n), secret, "User"))
	}
	logged.take()
	var replies int
	post := func(operation string) {
		t.Helper()
		reply := l.post(t, operation)
		replies++
		for _, hidden := range []string{secret, long[:20]} {
			if strings.Contains(string(reply.Raw), hidden) {
				t.Errorf("%s\nis answered with a password: %s", operation, reply.Raw)
			}
		}
	}
	for _, request := range []func(...string) string{createRequest, setRequest} {
		for _, bad := range []string{
			user("new", secret, "User"), // taken by one, then refused
			user("none", secret, "User"),
			user("viewer", secret, "User"), // refused by one, then taken
			user("new", long, "User"),
			user("new", secret, "Anonymous"),
			user("new", secret, "Extended"),
			user("", secret, "User"),
			user(strings.Repeat("a", 65), secret, "User"),
			user("a&#9;b", secret, "User"),
			user("admin", secret, "User"), // the last Administrator
			in("tds:User", in("tt:Password", secret)+in("tt:UserLevel", "User")),
			in("tds:User", in("tt:Username", "new")+in("tt:Password", secret)),
		} {
			post(request(bad))
		}
		post(request(many...))
	}
	post("<tds:GetUsers/>")
	post(createRequest(in("tds:User", in("tt:Password", secret)))) // and a broken document
	post("<tds:CreateUsers><tds:User><tt:Password>" + secret + "</tds:User></tds:CreateUsers>")
	log := logged.take()
	if got := strings.Count(log, "request refused"); got < 20 {
		t.Errorf("%d refusals in the log, of %d requests: %s", got, replies, log)
	}
	for _, hidden := range []string{secret, long[:20]} {
		if strings.Contains(log, hidden) {
			t.Errorf("the log has a password: %s", log)
		}
	}
}
