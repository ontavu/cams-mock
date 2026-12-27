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
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/beevik/etree"
	"github.com/ontavu/cams-go-utils/utils"
	"github.com/ontavu/cams-mock/internal/camera"
	"github.com/ontavu/cams-mock/internal/ns"
	"github.com/ontavu/cams-mock/internal/service/device"
	"github.com/ontavu/cams-mock/internal/service/servicetest"
	"github.com/ontavu/cams-mock/internal/soap"
	client "github.com/ontavu/onvif/v2/device"
	"github.com/ontavu/onvif/v2/networking"
	"github.com/ontavu/onvif/v2/xsd"
	"github.com/ontavu/onvif/v2/xsd/onvif"
)

const path = "/onvif/device_service"

// labScope is the configurable scope of the camera of start.
const labScope = "onvif://www.onvif.org/location/lab"

// logged is the log of the package under test.
var logged lines

func TestMain(m *testing.M) {
	utils.Logger = utils.Logger.Output(&logged)
	os.Exit(m.Run())
}

type lines struct {
	mu   sync.Mutex
	text bytes.Buffer
}

func (l *lines) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.Write(p)
}

// take empties the log, and gives what was there.
func (l *lines) take() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	defer l.text.Reset()
	return l.text.String()
}

// The media and the events services, as the tests have them: what the device tells of them
// is what they give.
var (
	offeredMedia = device.Offered{
		Namespace: ns.Media, Path: "media_service", Category: "Media",
		Capabilities: mediaCapabilities{SnapshotURI: true},
		Legacy:       func(address string) any { return legacyMedia{Address: address, OverRTSP: true} },
	}
	offeredEvents = device.Offered{
		Namespace: ns.Event, Path: "event_service", Category: "Events",
		Capabilities: eventCapabilities{PullPoint: true},
		Legacy:       func(address string) any { return legacyEvents{Address: address, PullPoint: true} },
	}
)

type mediaCapabilities struct {
	XMLName     xml.Name `xml:"trt:Capabilities"`
	SnapshotURI bool     `xml:"SnapshotUri,attr"`
	Profile     struct{} `xml:"trt:ProfileCapabilities"`
	Streaming   struct{} `xml:"trt:StreamingCapabilities"`
}

type legacyMedia struct {
	XMLName  xml.Name `xml:"tt:Media"`
	Address  string   `xml:"tt:XAddr"`
	OverRTSP bool     `xml:"tt:StreamingCapabilities>tt:RTP_RTSP_TCP"`
}

type eventCapabilities struct {
	XMLName   xml.Name `xml:"tev:Capabilities"`
	PullPoint bool     `xml:"WSPullPointSupport,attr"`
}

type legacyEvents struct {
	XMLName      xml.Name `xml:"tt:Events"`
	Address      string   `xml:"tt:XAddr"`
	Subscription bool     `xml:"tt:WSSubscriptionPolicySupport"`
	PullPoint    bool     `xml:"tt:WSPullPointSupport"`
	Pausable     bool     `xml:"tt:WSPausableSubscriptionManagerInterfaceSupport"`
}

// lab is a camera that is served.
type lab struct {
	cam    *camera.Camera
	server *servicetest.Server
}

// start serves a camera with one configurable scope, labScope, beside the media and the
// events services of the tests.
func start(t testing.TB, change ...func(*camera.Spec)) *lab {
	t.Helper()
	cam := servicetest.Camera(t, change...)
	if err := cam.AddScopes([]string{labScope}); err != nil {
		t.Fatal(err)
	}
	return &lab{cam: cam, server: servicetest.Serve(t, cam, device.New(cam, offeredMedia, offeredEvents))}
}

// state is all that the operations can change, passwords included, which fmt would hide in
// a camera.User.
func (l *lab) state() string {
	var users []string
	for _, u := range l.cam.Users() {
		users = append(users, fmt.Sprintf("%q %q %s", u.Name, u.Password, u.Level))
	}
	return fmt.Sprintf("%q\n%+v\n%+v\n%+v %v\ndiscoverable %v, down %v, metadata %d", users, l.cam.Scopes(),
		l.cam.Network(), l.cam.Clock(), l.cam.At(time.Unix(0, 0)), l.cam.Discoverable(), l.cam.Down(), l.cam.MetadataVersion())
}

// post asks as the administrator.
func (l *lab) post(t testing.TB, operation string) *servicetest.Reply {
	t.Helper()
	return l.server.Post(t, "admin", path, operation)
}

// answers fails the test unless the reply is that tree.
func (l *lab) answers(t testing.TB, operation, want string) {
	t.Helper()
	if got := l.post(t, operation).Tree(); got != want {
		t.Errorf("%s\nis answered\n%swant\n%s", operation, got, want)
	}
}

// accepts fails the test unless the reply is that of an operation that says nothing.
func (l *lab) accepts(t testing.TB, operation string) {
	t.Helper()
	l.answers(t, operation, nameOf(operation)+"Response\n")
}

// nameOf is the element of an operation, as "tds:SetHostname".
func nameOf(operation string) string {
	name, _, _ := strings.Cut(strings.TrimPrefix(operation, "<"), ">")
	name, _, _ = strings.Cut(name, " ")
	return strings.TrimSuffix(name, "/")
}

// refuses fails the test unless the reply is that fault, as "Sender ter:InvalidArgVal
// ter:NoScope", with a reason, and unless all is as it was before.
func (l *lab) refuses(t testing.TB, operation, want string) {
	t.Helper()
	before := l.state()
	reply := l.post(t, operation)
	if got := fault(reply); got != want {
		t.Errorf("%s\nis answered %q, want %q: %s", operation, got, want, reply.Raw)
	}
	reason := soap.Text(reply.Body, "Reason/Text")
	if reason == "" {
		t.Errorf("%s\nis refused without a reason", operation)
	}
	// The words of ONVIF Core table 5.
	if want == invalidArgs && !strings.HasPrefix(reason, "Invalid Args: ") {
		t.Errorf("%s\nis refused for the reason %q", operation, reason)
	}
	if after := l.state(); after != before {
		t.Errorf("%s\nis refused, and changed\n%s\ninto\n%s", operation, before, after)
	}
}

// fault is the role and the subcodes of a fault, "" for a reply that is none.
func fault(reply *servicetest.Reply) string {
	role, subcodes := reply.Fault()
	return strings.Join(append([]string{role}, subcodes...), " ")
}

const (
	invalidArgs   = "Sender ter:InvalidArgs"
	invalidValue  = "Sender ter:InvalidArgVal"
	notAuthorized = "Sender ter:NotAuthorized"
)

// request is the element of an operation of the device, with its content.
func request(operation string, inside ...string) string {
	return "<tds:" + operation + ">" + strings.Join(inside, "") + "</tds:" + operation + ">"
}

// in puts a text in an element, whose name has its prefix.
func in(name, text string) string { return "<" + name + ">" + text + "</" + name + ">" }

// nest is a tree as servicetest writes one: a line, and the blocks that are inside, two
// spaces further in.
func nest(line string, blocks ...string) string {
	var b strings.Builder
	b.WriteString(line + "\n")
	for _, block := range blocks {
		for line := range strings.Lines(block) {
			b.WriteString("  " + line)
		}
	}
	return b.String()
}

// exchange is a request, its answer as a tree, and as the client of onvif/v2 has it.
type exchange struct {
	request, tree string
	call          func(*testing.T, *networking.Client)
}

// call asks through the client of onvif/v2, and looks at what it reads.
func call[Q, R any](ask func(context.Context, *networking.Client, Q) (R, error), request Q, right func(R) bool) func(*testing.T, *networking.Client) {
	return func(t *testing.T, c *networking.Client) {
		t.Helper()
		reply, err := ask(t.Context(), c, request)
		if err != nil {
			t.Fatal(err)
		}
		if !right(reply) {
			t.Errorf("the client reads %+v", reply)
		}
	}
}

func anything[R any](R) bool { return true }

// The trees of the replies of a camera that nobody has changed, at midnight on the first
// day of 2000, which is when a bubble of testing/synctest starts.
const (
	version = `  tds:Version
    tt:Major "19"
    tt:Minor "12"
`
	deviceCapabilities = `tds:Capabilities
  tds:Network DHCPv6="true" DynDNS="false" HostnameFromDHCP="false" IPFilter="false" IPVersion6="true" NTP="8" ZeroConfiguration="false"
  tds:Security DefaultAccessPolicy="true" HttpDigest="true" MaxPasswordLength="128" MaxUserNameLength="64" MaxUsers="32" UsernameToken="true"
  tds:System DiscoveryBye="true" DiscoveryResolve="true" RemoteDiscovery="false"
`
	trtCapabilities = `trt:Capabilities SnapshotUri="true"
  trt:ProfileCapabilities
  trt:StreamingCapabilities
`
	tevCapabilities = `tev:Capabilities WSPullPointSupport="true"
`

	legacyDeviceTree = `tt:Device
  tt:XAddr "http://127.0.0.1:8081/onvif/device_service"
  tt:Network
    tt:IPFilter "false"
    tt:ZeroConfiguration "false"
    tt:IPVersion6 "true"
    tt:DynDNS "false"
  tt:System
    tt:DiscoveryResolve "true"
    tt:DiscoveryBye "true"
    tt:RemoteDiscovery "false"
    tt:SystemBackup "false"
    tt:SystemLogging "false"
    tt:FirmwareUpgrade "false"
    tt:SupportedVersions
      tt:Major "19"
      tt:Minor "12"
  tt:IO
    tt:RelayOutputs "0"
  tt:Security
    tt:TLS1.1 "false"
    tt:TLS1.2 "false"
    tt:OnboardKeyGeneration "false"
    tt:AccessPolicyConfig "false"
    tt:X.509Token "false"
    tt:SAMLToken "false"
    tt:KerberosToken "false"
    tt:RELToken "false"
`
	legacyEventsTree = `tt:Events
  tt:XAddr "http://127.0.0.1:8081/onvif/event_service"
  tt:WSSubscriptionPolicySupport "false"
  tt:WSPullPointSupport "true"
  tt:WSPausableSubscriptionManagerInterfaceSupport "false"
`
	legacyMediaTree = `tt:Media
  tt:XAddr "http://127.0.0.1:8081/onvif/media_service"
  tt:StreamingCapabilities
    tt:RTP_RTSP_TCP "true"
`

	midnight = `  tt:Time
    tt:Hour "0"
    tt:Minute "0"
    tt:Second "0"
  tt:Date
    tt:Year "2000"
    tt:Month "1"
    tt:Day "1"
`

	eth0 = `tds:NetworkInterfaces token="eth0"
  tt:Enabled "true"
  tt:Info
    tt:Name "eth0"
    tt:HwAddress "02:39:c3:33:e5:eb"
    tt:MTU "1500"
  tt:IPv4
    tt:Enabled "true"
    tt:Config
      tt:Manual
        tt:Address "127.0.0.1"
        tt:PrefixLength "24"
      tt:DHCP "false"
  tt:IPv6
    tt:Enabled "false"
    tt:Config
      tt:AcceptRouterAdvert "false"
      tt:DHCP "Off"
`
)

func serviceTree(namespace, path string, capabilities ...string) string {
	blocks := []string{
		`tds:Namespace "` + namespace + "\"\n",
		`tds:XAddr "http://127.0.0.1:8081/onvif/` + path + "\"\n",
	}
	if len(capabilities) > 0 {
		blocks = append(blocks, nest("tds:Capabilities", capabilities...))
	}
	return nest("tds:Service", blocks...) + version
}

func userTree(name, level string) string {
	return nest("tds:User", "tt:Username \""+name+"\"\n", "tt:UserLevel \""+level+"\"\n")
}

func scopeTree(definition, item string) string {
	return nest("tds:Scopes", "tt:ScopeDef \""+definition+"\"\n", "tt:ScopeItem \""+item+"\"\n")
}

func protocolTree(name, enabled string, ports ...string) string {
	blocks := []string{"tt:Name \"" + name + "\"\n", "tt:Enabled \"" + enabled + "\"\n"}
	for _, port := range ports {
		blocks = append(blocks, "tt:Port \""+port+"\"\n")
	}
	return nest("tds:NetworkProtocols", blocks...)
}

var scopesTree = scopeTree("Fixed", "onvif://www.onvif.org/Profile/Streaming") +
	scopeTree("Fixed", "onvif://www.onvif.org/hardware/cams-mock") +
	scopeTree("Fixed", "onvif://www.onvif.org/name/lab-1") +
	scopeTree("Fixed", "onvif://www.onvif.org/type/video_encoder") +
	scopeTree("Configurable", labScope)

var usersTree = userTree("admin", "Administrator") + userTree("operator", "Operator") + userTree("viewer", "User")

// The requests of the operations that change the camera, with every element that their
// schema has a place for and that is read.
var (
	setHostname = request("SetHostname", in("tds:Name", "cam.example.org"))
	setDNS      = request("SetDNS", in("tds:FromDHCP", "true"), in("tds:SearchDomain", "example.org"),
		in("tds:DNSManual", in("tt:Type", "IPv4")+in("tt:IPv4Address", "192.0.2.1")))
	setNTP = request("SetNTP", in("tds:FromDHCP", "false"),
		in("tds:NTPManual", in("tt:Type", "DNS")+in("tt:DNSname", "ntp.example.org")))
	setInterface = request("SetNetworkInterfaces", in("tds:InterfaceToken", "eth0"), in("tds:NetworkInterface",
		in("tt:Enabled", "true")+
			in("tt:Link", in("tt:AutoNegotiation", "true")+in("tt:Speed", "100")+in("tt:Duplex", "Full"))+
			in("tt:MTU", "1500")+
			in("tt:IPv4", in("tt:Enabled", "true")+
				in("tt:Manual", in("tt:Address", "192.0.2.10")+in("tt:PrefixLength", "24"))+
				in("tt:DHCP", "false"))+
			in("tt:IPv6", in("tt:Enabled", "true")+in("tt:AcceptRouterAdvert", "true")+
				in("tt:Manual", in("tt:Address", "2001:db8::10")+in("tt:PrefixLength", "64"))+
				in("tt:DHCP", "Off"))))
	setProtocols = request("SetNetworkProtocols",
		in("tds:NetworkProtocols", in("tt:Name", "HTTP")+in("tt:Enabled", "true")+in("tt:Port", "8000")))
	setGateway = request("SetNetworkDefaultGateway",
		in("tds:IPv4Address", "192.0.2.254"), in("tds:IPv6Address", "2001:db8::fe"))
	setClock = request("SetSystemDateAndTime", in("tds:DateTimeType", "Manual"), in("tds:DaylightSavings", "true"),
		in("tds:TimeZone", in("tt:TZ", "CET-1CEST,M3.5.0,M10.5.0/3")),
		in("tds:UTCDateTime", in("tt:Time", in("tt:Hour", "13")+in("tt:Minute", "45")+in("tt:Second", "27"))+
			in("tt:Date", in("tt:Year", "2031")+in("tt:Month", "7")+in("tt:Day", "15"))))
	createUsers = request("CreateUsers", in("tds:User",
		in("tt:Username", "guest")+in("tt:Password", "of-the-guest")+in("tt:UserLevel", "User")))
	deleteUsers = request("DeleteUsers", in("tds:Username", "viewer"))
	setUser     = request("SetUser", in("tds:User",
		in("tt:Username", "viewer")+in("tt:Password", "another-password")+in("tt:UserLevel", "Operator")))
	setScopes    = request("SetScopes", in("tds:Scopes", "onvif://www.onvif.org/location/roof"))
	addScopes    = request("AddScopes", in("tds:ScopeItem", "onvif://www.onvif.org/location/roof"))
	removeScopes = request("RemoveScopes", in("tds:ScopeItem", labScope))
)

// exchanges has every operation.
func exchanges() map[string]exchange {
	return map[string]exchange{
		"GetWsdlUrl": {"<tds:GetWsdlUrl/>", `tds:GetWsdlUrlResponse
  tds:WsdlUrl "https://www.onvif.org/ver10/device/wsdl/devicemgmt.wsdl"
`, call(client.Call_GetWsdlUrl, client.GetWsdlUrl{}, func(r client.GetWsdlUrlResponse) bool {
			return r.WsdlUrl == "https://www.onvif.org/ver10/device/wsdl/devicemgmt.wsdl"
		})},
		"GetServices": {request("GetServices", in("tds:IncludeCapability", "true")), nest("tds:GetServicesResponse",
			serviceTree(ns.Device, "device_service", deviceCapabilities),
			serviceTree(ns.Media, "media_service", trtCapabilities),
			serviceTree(ns.Event, "event_service", tevCapabilities),
		), call(client.Call_GetServices, client.GetServices{IncludeCapability: true}, func(r client.GetServicesResponse) bool {
			return len(r.Service) == 3 && r.Service[0].Namespace == ns.Device && r.Service[1].XAddr == "http://127.0.0.1:8081/onvif/media_service" &&
				r.Service[2].Version == onvif.OnvifVersion{Major: 19, Minor: 12}
		})},
		"GetServiceCapabilities": {"<tds:GetServiceCapabilities/>",
			nest("tds:GetServiceCapabilitiesResponse", deviceCapabilities),
			call(client.Call_GetServiceCapabilities, client.GetServiceCapabilities{}, func(r client.GetServiceCapabilitiesResponse) bool {
				c := r.Capabilities
				return bool(c.Network.IPVersion6) && c.Network.NTP == 8 && bool(c.Security.HttpDigest) && c.Security.MaxUsers == 32 &&
					c.Security.MaxPasswordLength == 128 && bool(c.System.DiscoveryBye)
			})},
		"GetCapabilities": {request("GetCapabilities", in("tds:Category", "All")), nest("tds:GetCapabilitiesResponse",
			nest("tds:Capabilities", legacyDeviceTree, legacyEventsTree, legacyMediaTree)),
			call(client.Call_GetCapabilities, client.GetCapabilities{Category: "All"}, func(r client.GetCapabilitiesResponse) bool {
				c := r.Capabilities
				return c.Device.XAddr == "http://127.0.0.1:8081/onvif/device_service" && c.Events.XAddr == "http://127.0.0.1:8081/onvif/event_service" &&
					c.Media.XAddr == "http://127.0.0.1:8081/onvif/media_service" && bool(c.Device.Network.IPVersion6)
			})},

		"GetHostname": {"<tds:GetHostname/>", `tds:GetHostnameResponse
  tds:HostnameInformation
    tt:FromDHCP "false"
    tt:Name "lab-1"
`, call(client.Call_GetHostname, client.GetHostname{}, func(r client.GetHostnameResponse) bool {
			return !bool(r.HostnameInformation.FromDHCP) && r.HostnameInformation.Name == "lab-1"
		})},
		"SetHostname": {setHostname, "tds:SetHostnameResponse\n",
			call(client.Call_SetHostname, client.SetHostname{Name: "other"}, anything)},
		"GetDNS": {"<tds:GetDNS/>", `tds:GetDNSResponse
  tds:DNSInformation
    tt:FromDHCP "false"
`, call(client.Call_GetDNS, client.GetDNS{}, func(r client.GetDNSResponse) bool { return !bool(r.DNSInformation.FromDHCP) })},
		"SetDNS": {setDNS, "tds:SetDNSResponse\n", call(client.Call_SetDNS, client.SetDNS{SearchDomain: "example.org",
			DNSManual: onvif.IPAddress{Type: "IPv4", IPv4Address: "192.0.2.1"}}, anything)},
		"GetNTP": {"<tds:GetNTP/>", `tds:GetNTPResponse
  tds:NTPInformation
    tt:FromDHCP "false"
`, call(client.Call_GetNTP, client.GetNTP{}, func(r client.GetNTPResponse) bool { return !bool(r.NTPInformation.FromDHCP) })},
		"SetNTP": {setNTP, "tds:SetNTPResponse\n", call(client.Call_SetNTP,
			client.SetNTP{NTPManual: onvif.NetworkHost{Type: "DNS", DNSname: "ntp.example.org"}}, anything)},
		"GetNetworkInterfaces": {"<tds:GetNetworkInterfaces/>", nest("tds:GetNetworkInterfacesResponse", eth0),
			call(client.Call_GetNetworkInterfaces, client.GetNetworkInterfaces{}, func(r client.GetNetworkInterfacesResponse) bool {
				if len(r.NetworkInterfaces) != 1 {
					return false
				}
				i := r.NetworkInterfaces[0]
				return i.Token == "eth0" && bool(i.Enabled) && i.Info.MTU == 1500 && i.IPv4.Config.Manual.Address == "127.0.0.1"
			})},
		"SetNetworkInterfaces": {setInterface, "tds:SetNetworkInterfacesResponse\n  tds:RebootNeeded \"true\"\n",
			// The client writes every field that it has, those of IEEE 802.11 too, empty.
			call(client.Call_SetNetworkInterfaces, client.SetNetworkInterfaces{InterfaceToken: "eth0",
				NetworkInterface: onvif.NetworkInterfaceSetConfiguration{
					Enabled: true, MTU: 1400,
					IPv4: onvif.IPv4NetworkInterfaceSetConfiguration{Enabled: true,
						Manual: onvif.PrefixedIPv4Address{Address: "192.0.2.10", PrefixLength: 24}},
					IPv6: onvif.IPv6NetworkInterfaceSetConfiguration{Enabled: true, AcceptRouterAdvert: true,
						Manual: onvif.PrefixedIPv6Address{Address: "2001:db8::10", PrefixLength: 64}, DHCP: "Off"},
				}}, func(r client.SetNetworkInterfacesResponse) bool { return bool(r.RebootNeeded) })},
		"GetNetworkProtocols": {"<tds:GetNetworkProtocols/>", nest("tds:GetNetworkProtocolsResponse",
			protocolTree("HTTP", "true", "8081"), protocolTree("RTSP", "true", "8554")),
			call(client.Call_GetNetworkProtocols, client.GetNetworkProtocols{}, func(r client.GetNetworkProtocolsResponse) bool {
				return len(r.NetworkProtocols) == 2 && r.NetworkProtocols[1].Name == "RTSP" && r.NetworkProtocols[1].Port == 8554
			})},
		"SetNetworkProtocols": {setProtocols, "tds:SetNetworkProtocolsResponse\n", call(client.Call_SetNetworkProtocols,
			client.SetNetworkProtocols{NetworkProtocols: []onvif.NetworkProtocol{{Name: "RTSP", Enabled: true, Port: 1554}}}, anything)},
		"GetNetworkDefaultGateway": {"<tds:GetNetworkDefaultGateway/>", `tds:GetNetworkDefaultGatewayResponse
  tds:NetworkGateway
`, call(client.Call_GetNetworkDefaultGateway, client.GetNetworkDefaultGateway{}, func(r client.GetNetworkDefaultGatewayResponse) bool {
			return r.NetworkGateway == onvif.NetworkGateway{}
		})},
		// The client writes both addresses, so it has to be given both.
		"SetNetworkDefaultGateway": {setGateway, "tds:SetNetworkDefaultGatewayResponse\n", call(client.Call_SetNetworkDefaultGateway,
			client.SetNetworkDefaultGateway{IPv4Address: "192.0.2.254", IPv6Address: "2001:db8::fe"}, anything)},

		"GetDeviceInformation": {"<tds:GetDeviceInformation/>", `tds:GetDeviceInformationResponse
  tds:Manufacturer "ontavu"
  tds:Model "cams-mock"
  tds:FirmwareVersion "1.2.3"
  tds:SerialNumber "f81ada53-def8-5b53-9543-7d39c333e5eb"
  tds:HardwareId "cams-mock"
`, call(client.Call_GetDeviceInformation, client.GetDeviceInformation{}, func(r client.GetDeviceInformationResponse) bool {
			return r.Manufacturer == "ontavu" && r.Model == "cams-mock" && r.FirmwareVersion == "1.2.3" && r.HardwareId == "cams-mock"
		})},
		"GetEndpointReference": {"<tds:GetEndpointReference/>", `tds:GetEndpointReferenceResponse
  tds:GUID "urn:uuid:f81ada53-def8-5b53-9543-7d39c333e5eb"
`, call(client.Call_GetEndpointReference, client.GetEndpointReference{}, func(r client.GetEndpointReferenceResponse) bool {
			return r.GUID == "urn:uuid:f81ada53-def8-5b53-9543-7d39c333e5eb"
		})},
		"GetSystemDateAndTime": {"<tds:GetSystemDateAndTime/>", nest("tds:GetSystemDateAndTimeResponse", nest("tds:SystemDateAndTime",
			"tt:DateTimeType \"Manual\"\ntt:DaylightSavings \"false\"\n", "tt:TimeZone\n  tt:TZ \"UTC0\"\n",
			"tt:UTCDateTime\n"+midnight, "tt:LocalDateTime\n"+midnight)),
			call(client.Call_GetSystemDateAndTime, client.GetSystemDateAndTime{}, func(r client.GetSystemDateAndTimeResponse) bool {
				d := r.SystemDateAndTime
				return d.DateTimeType == "Manual" && d.TimeZone.TZ == "UTC0" && d.UTCDateTime.Date.Year == 2000 && d.LocalDateTime.Date.Day == 1
			})},
		"SetSystemDateAndTime": {setClock, "tds:SetSystemDateAndTimeResponse\n", call(client.Call_SetSystemDateAndTime,
			client.SetSystemDateAndTime{DateTimeType: "Manual", TimeZone: onvif.TimeZone{TZ: "EST5"},
				UTCDateTime: onvif.DateTime{Time: onvif.Time{Hour: 1}, Date: onvif.Date{Year: 2030, Month: 2, Day: 3}}}, anything)},
		"SetSystemFactoryDefault": {request("SetSystemFactoryDefault", in("tds:FactoryDefault", "Soft")),
			"tds:SetSystemFactoryDefaultResponse\n",
			call(client.Call_SetSystemFactoryDefault, client.SetSystemFactoryDefault{FactoryDefault: "Hard"}, anything)},
		"SystemReboot": {"<tds:SystemReboot/>", "tds:SystemRebootResponse\n  tds:Message \"Rebooting, back in 5 seconds\"\n",
			call(client.Call_SystemReboot, client.SystemReboot{}, func(r client.SystemRebootResponse) bool {
				return r.Message == "Rebooting, back in 5 seconds"
			})},

		"GetScopes": {"<tds:GetScopes/>", nest("tds:GetScopesResponse", scopesTree),
			call(client.Call_GetScopes, client.GetScopes{}, func(r client.GetScopesResponse) bool {
				return len(r.Scopes) == 5 && r.Scopes[0].ScopeDef == "Fixed" && r.Scopes[4].ScopeDef == "Configurable" &&
					r.Scopes[4].ScopeItem == labScope
			})},
		"SetScopes": {setScopes, "tds:SetScopesResponse\n",
			call(client.Call_SetScopes, client.SetScopes{Scopes: "onvif://www.onvif.org/location/yard"}, anything)},
		"AddScopes": {addScopes, "tds:AddScopesResponse\n",
			call(client.Call_AddScopes, client.AddScopes{ScopeItem: "onvif://www.onvif.org/location/yard"}, anything)},
		"RemoveScopes": {removeScopes, "tds:RemoveScopesResponse\n  tds:ScopeItem \"" + labScope + "\"\n",
			call(client.Call_RemoveScopes, client.RemoveScopes{ScopeItem: labScope}, func(r client.RemoveScopesResponse) bool {
				return r.ScopeItem == labScope
			})},
		"GetDiscoveryMode": {"<tds:GetDiscoveryMode/>", "tds:GetDiscoveryModeResponse\n  tds:DiscoveryMode \"Discoverable\"\n",
			call(client.Call_GetDiscoveryMode, client.GetDiscoveryMode{}, func(r client.GetDiscoveryModeResponse) bool {
				return r.DiscoveryMode == "Discoverable"
			})},
		"SetDiscoveryMode": {request("SetDiscoveryMode", in("tds:DiscoveryMode", "NonDiscoverable")), "tds:SetDiscoveryModeResponse\n",
			call(client.Call_SetDiscoveryMode, client.SetDiscoveryMode{DiscoveryMode: "NonDiscoverable"}, anything)},

		"GetUsers": {"<tds:GetUsers/>", nest("tds:GetUsersResponse", usersTree),
			call(client.Call_GetUsers, client.GetUsers{}, func(r client.GetUsersResponse) bool {
				return len(r.User) == 3 && r.User[0].Username == "admin" && r.User[0].UserLevel == "Administrator" &&
					r.User[0].Password == ""
			})},
		"CreateUsers": {createUsers, "tds:CreateUsersResponse\n", call(client.Call_CreateUsers,
			client.CreateUsers{User: []onvif.User{{Username: "guest", Password: "of-the-guest", UserLevel: "User"}}}, anything)},
		"DeleteUsers": {deleteUsers, "tds:DeleteUsersResponse\n",
			call(client.Call_DeleteUsers, client.DeleteUsers{Username: []xsd.String{"viewer"}}, anything)},
		"SetUser": {setUser, "tds:SetUserResponse\n", call(client.Call_SetUser,
			client.SetUser{User: onvif.User{Username: "viewer", Password: "another-password", UserLevel: "Operator"}}, anything)},
	}
}

// Every operation is answered as the schema has it, and as a client reads it.
func TestReplies(t *testing.T) {
	all := exchanges()
	if got, want := slices.Sorted(maps.Keys(all)), operations(t); !slices.Equal(got, want) {
		t.Fatalf("the exchanges are %q, and the operations %q", got, want)
	}
	for name, x := range all {
		t.Run(name, func(t *testing.T) {
			// The time of a bubble is known, for GetSystemDateAndTime.
			synctest.Test(t, func(t *testing.T) {
				start(t).answers(t, x.request, x.tree)
				// Again on a camera of its own: a user is deleted once.
				x.call(t, start(t).server.Client(t, "admin"))
			})
		})
	}
}

// operations are those of the table, sorted.
func operations(t testing.TB) []string {
	return slices.Sorted(maps.Keys(device.New(servicetest.Camera(t)).Operations))
}

// mandatory has the functions of the device that Profile S v1.3 wants, by section. Reboot
// is SystemReboot, and WS-Discovery is not an operation.
var mandatory = map[string][]string{
	"7.2.3 Capabilities": {"GetCapabilities", "GetWsdlUrl"},
	"7.3.3 Discovery": {
		"GetDiscoveryMode", "SetDiscoveryMode", "GetScopes", "SetScopes", "AddScopes", "RemoveScopes",
	},
	"7.4.3 Network Configuration": {
		"GetHostname", "SetHostname", "GetDNS", "SetDNS", "GetNetworkInterfaces", "SetNetworkInterfaces",
		"GetNetworkProtocols", "SetNetworkProtocols", "GetNetworkDefaultGateway", "SetNetworkDefaultGateway",
	},
	"7.5.3 System": {
		"GetDeviceInformation", "GetSystemDateAndTime", "SetSystemDateAndTime", "SetSystemFactoryDefault", "SystemReboot",
	},
	"7.6.3 User Handling": {"GetUsers", "CreateUsers", "DeleteUsers", "SetUser"},
	"8.14.3 NTP":          {"GetNTP", "SetNTP"},
}

func TestMandatoryFunctions(t *testing.T) {
	// ONVIF Core wants these: sections 8.1.2.2, 8.1.2.3 and 8.4.9.
	wanted := map[string]bool{"GetServices": true, "GetServiceCapabilities": true, "GetEndpointReference": true}
	have := operations(t)
	for section, functions := range mandatory {
		for _, name := range functions {
			wanted[name] = true
			if !slices.Contains(have, name) {
				t.Errorf("section %s: there is no %s", section, name)
			}
		}
	}
	if want := slices.Sorted(maps.Keys(wanted)); !slices.Equal(have, want) {
		t.Errorf("the operations are %q, want %q", have, want)
	}
}

// classes are the access classes of ONVIF Core section 8 for each operation.
var classes = map[soap.Access][]string{
	soap.PreAuth: {
		"GetWsdlUrl", "GetServices", "GetServiceCapabilities", "GetCapabilities", "GetHostname", "GetSystemDateAndTime",
		"GetEndpointReference",
	},
	soap.ReadSystem: {
		"GetDeviceInformation", "GetScopes", "GetDiscoveryMode", "GetDNS", "GetNTP", "GetNetworkInterfaces",
		"GetNetworkProtocols", "GetNetworkDefaultGateway",
	},
	soap.ReadSystemSecret: {"GetUsers"},
	soap.WriteSystem: {
		"SetHostname", "SetDNS", "SetNTP", "SetNetworkInterfaces", "SetNetworkProtocols", "SetNetworkDefaultGateway",
		"SetScopes", "AddScopes", "RemoveScopes", "SetDiscoveryMode", "SetSystemDateAndTime", "CreateUsers", "DeleteUsers",
		"SetUser",
	},
	soap.Unrecoverable: {"SetSystemFactoryDefault", "SystemReboot"},
}

// Each operation is asked by the lowest level that may, by the one below, and by nobody.
func TestAccess(t *testing.T) {
	table := device.New(servicetest.Camera(t)).Operations
	count := 0
	for class, names := range classes {
		for _, name := range names {
			count++
			if got := table[name].Access; got != class {
				t.Errorf("%s: the class is %d, want %d", name, got, class)
			}
			t.Run(name, func(t *testing.T) {
				l := start(t)
				// Without what it needs, an operation that is let through changes nothing, but
				// for those that need nothing: SetNetworkDefaultGateway and SystemReboot.
				ask := func(user string) *servicetest.Reply { return l.server.Post(t, user, path, "<tds:"+name+"/>") }
				denied := func(user string) {
					t.Helper()
					if got := fault(ask(user)); got != notAuthorized {
						t.Errorf("%q is answered %q", user, got)
					}
				}
				challenged := func() {
					t.Helper()
					if reply := ask(""); reply.Status != http.StatusUnauthorized {
						t.Errorf("without a login, the reply is %d, %s", reply.Status, reply.Raw)
					}
				}
				allowed := func(user string) {
					t.Helper()
					if reply := ask(user); reply.Body == nil || fault(reply) == notAuthorized {
						t.Errorf("%q is refused: %d, %s", user, reply.Status, reply.Raw)
					}
				}
				switch class {
				case soap.PreAuth:
					allowed("")
				case soap.ReadSystem:
					challenged()
					allowed("viewer")
				default:
					challenged()
					denied("operator")
					allowed("admin")
				}
			})
		}
	}
	if count != len(table) {
		t.Errorf("%d operations have a class here, and the table has %d", count, len(table))
	}
}

// Each mistake would else show at the first request of a client, or as a service that is
// silently missing.
func TestNewPanics(t *testing.T) {
	cam := servicetest.Camera(t)
	// Each is the good events service, but for one thing.
	with := func(spoil func(*device.Offered)) device.Offered {
		o := offeredEvents
		spoil(&o)
		return o
	}
	category := func(c string) device.Offered { return with(func(o *device.Offered) { o.Category = c }) }
	for name, offered := range map[string]device.Offered{
		"no category":                category(""),
		"the device's category":      category("Device"),
		"a category in another case": category("events"),
		"a category of no service":   category("PTZ"),
		"all the categories":         category("All"),
		"a category given twice":     offeredMedia,
		"no namespace":               with(func(o *device.Offered) { o.Namespace = "" }),
		"no path":                    with(func(o *device.Offered) { o.Path = "" }),
		"no capabilities":            with(func(o *device.Offered) { o.Capabilities = nil }),
		"no Legacy":                  with(func(o *device.Offered) { o.Legacy = nil }),
	} {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Errorf("the service %+v is taken", offered)
				}
			}()
			device.New(cam, offeredMedia, offered)
		})
	}
}

// What is not offered says so, ONVIF Core section 5.11.2.2.
func TestNotSupported(t *testing.T) {
	l := start(t)
	for _, name := range []string{"GetRelayOutputs", "GetZeroConfiguration", "GetDynamicDNS", "GetIPAddressFilter",
		"SetHostnameFromDHCP", "GetSystemLog", "GetRemoteDiscoveryMode"} {
		l.refuses(t, "<tds:"+name+"/>", "Receiver ter:ActionNotSupported")
	}
}

// A camera of which all that its replies show of it is another than that of start: a value
// of that one, written in a reply, would pass every other test.
func TestAnotherCamera(t *testing.T) {
	cam := servicetest.Camera(t, func(spec *camera.Spec) {
		spec.Host, spec.HTTPPort = "2001:db8::2", 8099
		spec.UUID, spec.Version = "0b5e3c1a-7d2f-4a9b-8c6e-1f2a3b4c5d6e", "9.8.7"
	})
	server := servicetest.Serve(t, cam, device.New(cam, offeredMedia, offeredEvents))
	there := strings.NewReplacer("127.0.0.1:8081", "[2001:db8::2]:8099").Replace
	network := interfaceTree{
		enabled: "true", mtu: "1500", ipv4Enabled: "false", ipv4DHCP: "false",
		ipv6Enabled: "true", advert: "false", ipv6DHCP: "Off", ipv6: []string{"2001:db8::2/64"},
	}.String()
	for _, x := range []struct{ request, want string }{
		{"<tds:GetCapabilities/>", there(nest("tds:GetCapabilitiesResponse",
			nest("tds:Capabilities", legacyDeviceTree, legacyEventsTree, legacyMediaTree)))},
		{request("GetServices", in("tds:IncludeCapability", "true")), there(nest("tds:GetServicesResponse",
			serviceTree(ns.Device, "device_service", deviceCapabilities),
			serviceTree(ns.Media, "media_service", trtCapabilities),
			serviceTree(ns.Event, "event_service", tevCapabilities)))},
		{"<tds:GetDeviceInformation/>", `tds:GetDeviceInformationResponse
  tds:Manufacturer "ontavu"
  tds:Model "cams-mock"
  tds:FirmwareVersion "9.8.7"
  tds:SerialNumber "0b5e3c1a-7d2f-4a9b-8c6e-1f2a3b4c5d6e"
  tds:HardwareId "cams-mock"
`},
		{"<tds:GetEndpointReference/>", `tds:GetEndpointReferenceResponse
  tds:GUID "urn:uuid:0b5e3c1a-7d2f-4a9b-8c6e-1f2a3b4c5d6e"
`},
		// The MAC address is of the last five bytes of the UUID.
		{"<tds:GetNetworkInterfaces/>", strings.Replace(network, "02:39:c3:33:e5:eb", "02:2a:3b:4c:5d:6e", 1)},
	} {
		if got := server.Post(t, "admin", path, x.request).Tree(); got != x.want {
			t.Errorf("%s\nis answered\n%swant\n%s", x.request, got, x.want)
		}
	}
}

// The client of onvif/v2 writes every field of its types, the unset ones empty. Where an
// element is optional and empty throughout it is as absent, so that one field can be set.
func TestOneFieldAlone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := start(t)
		c := l.server.Client(t, "admin")

		call(client.Call_SetDNS, client.SetDNS{FromDHCP: true}, anything)(t, c)
		l.answers(t, "<tds:GetDNS/>", dnsTree("true"))
		call(client.Call_SetDNS, client.SetDNS{SearchDomain: "example.org"}, anything)(t, c)
		l.answers(t, "<tds:GetDNS/>", dnsTree("false", "tt:SearchDomain \"example.org\"\n"))
		call(client.Call_SetDNS, client.SetDNS{DNSManual: onvif.IPAddress{Type: "IPv4", IPv4Address: "192.0.2.1"}}, anything)(t, c)
		l.answers(t, "<tds:GetDNS/>", dnsTree("false", manual("DNSManual", "IPv4", "192.0.2.1")))

		call(client.Call_SetNTP, client.SetNTP{FromDHCP: true}, anything)(t, c)
		l.answers(t, "<tds:GetNTP/>", ntpTree("true"))
		call(client.Call_SetNTP, client.SetNTP{NTPManual: onvif.NetworkHost{Type: "IPv4", IPv4Address: "192.0.2.2"}}, anything)(t, c)
		l.answers(t, "<tds:GetNTP/>", ntpTree("false", manual("NTPManual", "IPv4", "192.0.2.2")))

		gateway := func(set client.SetNetworkDefaultGateway, want ...string) {
			t.Helper()
			call(client.Call_SetNetworkDefaultGateway, set, anything)(t, c)
			l.answers(t, "<tds:GetNetworkDefaultGateway/>", gatewayTree(want...))
		}
		gateway(client.SetNetworkDefaultGateway{IPv4Address: "192.0.2.254"}, "tt:IPv4Address \"192.0.2.254\"\n")
		gateway(client.SetNetworkDefaultGateway{IPv6Address: "2001:db8::fe"}, "tt:IPv6Address \"2001:db8::fe\"\n")
		gateway(client.SetNetworkDefaultGateway{})

		call(client.Call_GetCapabilities, client.GetCapabilities{}, func(r client.GetCapabilitiesResponse) bool {
			c := r.Capabilities
			return c.Device.XAddr == "http://127.0.0.1:8081/onvif/device_service" &&
				c.Events.XAddr == "http://127.0.0.1:8081/onvif/event_service" &&
				c.Media.XAddr == "http://127.0.0.1:8081/onvif/media_service"
		})(t, c)

		// Without a zone, the one that was set stays.
		l.accepts(t, setDateTime("Manual", "false", timeZone("EST5")))
		call(client.Call_SetSystemDateAndTime, client.SetSystemDateAndTime{DateTimeType: "Manual",
			UTCDateTime: onvif.DateTime{Time: onvif.Time{Hour: 13, Minute: 45, Second: 27},
				Date: onvif.Date{Year: 2031, Month: 7, Day: 15}}}, anything)(t, l.server.Client(t, "admin"))
		l.answers(t, "<tds:GetSystemDateAndTime/>",
			clockTree(t, "Manual", "false", "EST5", "2031-07-15 13:45:27", "2031-07-15 08:45:27"))
	})
}

// refusedByClient fails the test unless the client is told ter:InvalidArgVal, for a reason
// that has these words, and unless all is as it was before.
func refusedByClient[Q, R any](t *testing.T, l *lab, ask func(context.Context, *networking.Client, Q) (R, error), request Q, words string) {
	t.Helper()
	before := l.state()
	_, err := ask(t.Context(), l.server.Client(t, "admin"), request)
	if err == nil || !strings.Contains(err.Error(), "ter:InvalidArgVal") || !strings.Contains(err.Error(), words) {
		t.Errorf("the client is told %v, want ter:InvalidArgVal and %q", err, words)
	}
	if after := l.state(); after != before {
		t.Errorf("%+v is refused, and changed\n%s\ninto\n%s", request, before, after)
	}
}

// What the client writes for a field that is not set is not always nothing. A 0 is a
// value, and is refused as such. And an Enabled that is not set is false: to take the rest
// of a SetNetworkInterfaces would switch the interface off without a word.
func TestWrittenThoughNotSet(t *testing.T) {
	l := start(t)
	// Without a date, the UTCDateTime is one of zeros.
	refusedByClient(t, l, client.Call_SetSystemDateAndTime,
		client.SetSystemDateAndTime{DateTimeType: "Manual", TimeZone: onvif.TimeZone{TZ: "EST5"}}, "there is no 0-0-0 0:0:0")
	// Without a port, the Port is 0.
	refusedByClient(t, l, client.Call_SetNetworkProtocols,
		client.SetNetworkProtocols{NetworkProtocols: []onvif.NetworkProtocol{{Name: "RTSP", Enabled: true}}}, "port 0")
	refusedByClient(t, l, client.Call_SetNetworkInterfaces, client.SetNetworkInterfaces{InterfaceToken: "eth0",
		NetworkInterface: onvif.NetworkInterfaceSetConfiguration{MTU: 1400}}, "is not an address of IPv4")
}

// missing gives a request without each of its elements in turn, by the path of what is not
// there, as "NetworkInterface/MTU".
func missing(t testing.TB, request string) map[string]string {
	t.Helper()
	all := map[string]string{}
	doc := etree.NewDocument()
	if err := doc.ReadFromString(request); err != nil {
		t.Fatalf("%v: %s", err, request)
	}
	var walk func(e *etree.Element, at string)
	walk = func(e *etree.Element, at string) {
		for _, child := range e.ChildElements() {
			i := child.Index()
			e.RemoveChildAt(i)
			text, err := doc.WriteToString()
			if err != nil {
				t.Fatal(err)
			}
			all[strings.TrimPrefix(at+"/"+child.Tag, "/")] = text
			e.InsertChildAt(i, child)
			walk(child, at+"/"+child.Tag)
		}
	}
	walk(doc.Root(), "")
	return all
}

// What the schema or the specification wants has to be there; without the rest a request is
// good.
func TestMissing(t *testing.T) {
	const i = "SetNetworkInterfaces/NetworkInterface/"
	optional := map[string]bool{
		"GetCapabilities/Category": true,
		"SetDNS/SearchDomain":      true, "SetDNS/DNSManual": true,
		"SetNTP/NTPManual": true,
		i + "Enabled":      true, i + "MTU": true, i + "IPv4": true, i + "IPv4/Enabled": true, i + "IPv4/Manual": true,
		i + "IPv4/DHCP": true, i + "IPv6": true, i + "IPv6/Enabled": true, i + "IPv6/AcceptRouterAdvert": true,
		i + "IPv6/Manual": true, i + "IPv6/DHCP": true,
		"SetNetworkProtocols/NetworkProtocols/Port": true,
		"SetNetworkDefaultGateway/IPv4Address":      true,
		"SetNetworkDefaultGateway/IPv6Address":      true,
		"SetSystemDateAndTime/TimeZone":             true,
		"SetSystemDateAndTime/TimeZone/TZ":          true, // the TimeZone left is empty, and so as absent
		"SetSystemDateAndTime/UTCDateTime":          true,
	}
	other := map[string]string{ // ONVIF Core section 8.4.6
		"CreateUsers/User/Password": "Sender ter:OperationProhibited ter:PasswordTooWeak",
		"SetUser/User/Password":     "Sender ter:OperationProhibited ter:PasswordTooWeak",
	}
	for name, x := range exchanges() {
		for what, request := range missing(t, x.request) {
			t.Run(name+" without "+what, func(t *testing.T) {
				l := start(t)
				what := name + "/" + what
				switch {
				// A Link is read and dropped, whatever it holds.
				case optional[what], strings.HasPrefix(what, i+"Link"):
					if reply := l.post(t, request); reply.Status != http.StatusOK {
						t.Errorf("%s\nis refused: %s", request, reply.Raw)
					}
				case other[what] != "":
					l.refuses(t, request, other[what])
				default:
					l.refuses(t, request, invalidArgs)
				}
			})
		}
	}
}

// What is unknown in a request is passed over: an element and an attribute that the schema
// has no place for, in every element that holds others.
func TestUnknown(t *testing.T) {
	var spoil func(e *etree.Element)
	spoil = func(e *etree.Element) {
		for _, child := range e.ChildElements() {
			if len(child.ChildElements()) > 0 {
				spoil(child)
			}
		}
		e.CreateAttr("unknown", "x")
		e.CreateElement("tds:Unknown").CreateElement("tt:Enabled").SetText("x")
	}
	for name, x := range exchanges() {
		t.Run(name, func(t *testing.T) {
			doc := etree.NewDocument()
			if err := doc.ReadFromString(x.request); err != nil {
				t.Fatal(err)
			}
			spoil(doc.Root())
			request, err := doc.WriteToString()
			if err != nil {
				t.Fatal(err)
			}
			synctest.Test(t, func(t *testing.T) { start(t).answers(t, request, x.tree) })
		})
	}
}

// What cannot be read as its type, wherever it is: each of the values in turn.
func TestUnreadable(t *testing.T) {
	l := start(t)
	for operation, all := range map[string][]string{
		request("GetServices", in("tds:IncludeCapability", "true")): {"IncludeCapability>true"},
		setDNS: {"FromDHCP>true"},
		setNTP: {"FromDHCP>false"},
		setInterface: {
			"Enabled>true", "MTU>1500", "PrefixLength>24", "PrefixLength>64", "DHCP>false", "AcceptRouterAdvert>true",
		},
		setProtocols: {"Enabled>true", "Port>8000"},
		setClock:     {"DaylightSavings>true", "Hour>13", "Minute>45", "Second>27", "Year>2031", "Month>7", "Day>15"},
	} {
		for _, part := range all {
			element, value, _ := strings.Cut(part, ">")
			parts := strings.Split(operation, element+">"+value+"<")
			if len(parts) == 1 {
				t.Fatalf("there is no %s in %s", part, operation)
			}
			for i := 1; i < len(parts); i++ {
				for _, bad := range []string{"", "x", "1.5", "2147483648"} {
					before := strings.Join(parts[:i], element+">"+value+"<")
					after := strings.Join(parts[i:], element+">"+value+"<")
					l.refuses(t, before+element+">"+bad+"<"+after, invalidArgs)
				}
			}
		}
	}
}

// The largest replies that a client can have: the camera is filled to its bounds, with
// what XML has to escape where it can. Each is far under the 256 KB of a request.
func TestLargestReplies(t *testing.T) {
	l := start(t)
	long := func(prefix string, n int) string { return prefix + strings.Repeat("&", n-len(prefix)) }
	var scopes []string
	for n := range camera.MaxScopes {
		scopes = append(scopes, long(fmt.Sprintf("urn:%02d:", n), 256))
	}
	if err := l.cam.SetScopes(scopes); err != nil {
		t.Fatal(err)
	}
	var users []camera.User
	for n := len(l.cam.Users()); n < camera.MaxUsers; n++ {
		name := fmt.Sprintf("%02d", n) + strings.Repeat(`"`, camera.MaxUserNameLen-2)
		users = append(users, camera.User{Name: name, Password: "p", Level: camera.LevelAdministrator})
	}
	if err := l.cam.CreateUsers(users); err != nil {
		t.Fatal(err)
	}
	label := strings.Repeat("a", 63)
	name := strings.Join([]string{label, label, label, label[:61]}, ".") // 253 bytes
	address := netip.MustParseAddr("2001:db8:1111:2222:3333:4444:5555:6666")
	if err := l.cam.UpdateNetwork(func(n *camera.Network) error {
		n.Hostname = name
		n.DNS.Search, n.NTP.Servers = slices.Repeat([]string{name}, 8), slices.Repeat([]string{name}, 8)
		n.DNS.Servers, n.Gateways = slices.Repeat([]netip.Addr{address}, 8), slices.Repeat([]netip.Addr{address}, 8)
		n.Interfaces[0].IPv4.Addresses = slices.Repeat([]netip.Prefix{netip.MustParsePrefix("203.203.203.203/32")}, 8)
		n.Interfaces[0].IPv6.Addresses = slices.Repeat([]netip.Prefix{netip.PrefixFrom(address, 128)}, 8)
		for i := range n.Protocols {
			n.Protocols[i].Ports = []int{65535, 65534, 65533, 65532, 65531, 65530, 65529, 65528}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, operation := range []string{
		"GetScopes", "GetUsers", "GetDNS", "GetNTP", "GetNetworkInterfaces", "GetNetworkProtocols", "GetNetworkDefaultGateway",
		"GetHostname",
	} {
		reply := l.post(t, "<tds:"+operation+"/>")
		t.Logf("%s: %d bytes", operation, len(reply.Raw))
		if reply.Status != http.StatusOK || len(reply.Raw) > 64<<10 {
			t.Errorf("%s: status %d, %d bytes", operation, reply.Status, len(reply.Raw))
		}
	}
}

// awake is a camera that answers while it reboots, for FuzzRequest to ask after it.
type awake struct{ soap.Device }

func (awake) Down() bool { return false }

// FuzzRequest: whatever is asked, there is an answer, which is no failure of ours, and the
// camera still answers after, with a state that it would take.
func FuzzRequest(f *testing.F) {
	names := operations(f)
	for name, x := range exchanges() {
		doc := etree.NewDocument()
		if err := doc.ReadFromString(x.request); err != nil {
			f.Fatal(err)
		}
		_, inside, _ := strings.Cut(strings.TrimSuffix(x.request, "</tds:"+name+">"), ">")
		f.Add(uint(slices.Index(names, name)), inside)
	}
	f.Fuzz(func(t *testing.T, n uint, inside string) {
		logged.take() // the log of the inputs before
		cam := servicetest.Camera(t)
		handler := soap.NewHandler(awake{device.Guard(cam)}, true, device.New(cam, offeredMedia, offeredEvents))
		ask := func(operation string) *servicetest.Reply {
			t.Helper()
			envelope := `<s:Envelope`
			for _, a := range ns.Declarations() {
				envelope += fmt.Sprintf(" %s=%q", a.Name.Local, a.Value)
			}
			r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(envelope+"><s:Body>"+operation+"</s:Body></s:Envelope>"))
			r.Header.Set("Content-Type", "application/soap+xml")
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			doc := etree.NewDocument()
			if err := doc.ReadFromBytes(w.Body.Bytes()); err != nil {
				if w.Code == http.StatusRequestEntityTooLarge {
					return &servicetest.Reply{Status: w.Code}
				}
				t.Fatalf("%v: status %d, %s", err, w.Code, w.Body)
			}
			reply := &servicetest.Reply{Status: w.Code, Body: doc.FindElement("Envelope/Body/*")}
			// What panics, or fails, is answered so, and no refusal of the service is.
			if role, subcodes := reply.Fault(); role == "Receiver" && slices.Equal(subcodes, []string{"ter:Action"}) {
				t.Fatalf("%s\nis answered %s", operation, w.Body)
			}
			return reply
		}
		name := names[n%uint(len(names))]
		ask("<tds:" + name + ">" + inside + "</tds:" + name + ">")
		for _, after := range []string{"GetScopes", "GetUsers", "GetNetworkInterfaces", "GetNetworkProtocols", "GetDNS",
			"GetNTP", "GetSystemDateAndTime", "GetHostname"} {
			if reply := ask("<tds:" + after + "/>"); reply.Status != http.StatusOK {
				t.Fatalf("after %s with %q, %s is answered %d\n%s", name, inside, after, reply.Status, reply.Tree())
			}
		}
		if err := cam.UpdateNetwork(func(*camera.Network) error { return nil }); err != nil {
			t.Errorf("after %s with %q, the network is refused: %v", name, inside, err)
		}
		if !slices.ContainsFunc(cam.Users(), func(u camera.User) bool { return u.Level == camera.LevelAdministrator }) {
			t.Errorf("after %s with %q, there is no Administrator", name, inside)
		}
	})
}
