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
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/beevik/etree"
	"github.com/bluenviron/gortsplib/v5"
	"github.com/ontavu/cams-mock/internal/config"
	"github.com/ontavu/cams-mock/internal/uuid"
	"github.com/ontavu/go-wsd/v2/wsd"
	"github.com/ontavu/onvif/v2/device"
	"github.com/ontavu/onvif/v2/event"
	"github.com/ontavu/onvif/v2/media"
	"github.com/ontavu/onvif/v2/networking"
	"github.com/ontavu/onvif/v2/ptz"
	clienterr "github.com/ontavu/onvif/v2/utils"
	"github.com/ontavu/onvif/v2/xsd"
	"github.com/ontavu/onvif/v2/xsd/onvif"
)

// function is a row of a table "Function List for Devices" of ONVIF Profile S v1.3, and what
// shows that the function does what it is for.
type function struct {
	section, name string
	does          func(*testing.T, *lab)
}

// seldom is between two requests to a camera that is down: it closes the connection of each, which
// the kernel keeps for minutes.
const seldom = 50 * time.Millisecond

// lab is the camera of a group of functions, which no other group sees nor changes, and a
// client that has logged in to it.
type lab struct {
	client
	config.Camera
	cfg     *config.Config
	address string // of its device service
	link    *link  // nil where there is no multicast, and silent is why
	silent  error
}

// The functions that the mock has: all those marked M, but for the parts of section 8 that it
// does not support, and one that is optional. A camera has those of a group in this order.
var profileS = []struct {
	group, camera string // the settings of the camera
	functions     []function
}{
	{"login", "audio=aac", []function{
		{"7.1", "WS-Usernametoken Authentication", func(t *testing.T, l *lab) { // the client sends one with each request
			is(t, l.level(t, user), "Administrator")
			stranger, err := login(t, l.address, password+"!")
			if err == nil {
				_, err = device.Call_GetUsers(t.Context(), stranger.calls, device.GetUsers{})
			}
			fails(t, err, clienterr.ErrNotAuthorized)
		}},
		{"7.1", "HTTP Digest", func(t *testing.T, l *lab) { // O. By hand: the client has the token alone
			is(t, digest(t, l.HTTPPort, user, password), http.StatusOK)
			is(t, digest(t, l.HTTPPort, user, password+"!"), http.StatusUnauthorized)
		}},
	}},
	{"capabilities", "audio=aac", []function{
		{"7.2", "GetCapabilities", func(t *testing.T, l *lab) {
			all := l.capabilities(t)
			is(t, all.Device.XAddr, xsd.AnyURI(l.address))
			is(t, all.Media.XAddr, xsd.AnyURI(l.service("media")))
			is(t, all.Events.XAddr, xsd.AnyURI(l.service("event")))
		}},
		{"7.2", "GetWsdlUrl", func(t *testing.T, l *lab) {
			at, err := url.Parse(string(ask(t, l, device.Call_GetWsdlUrl, device.GetWsdlUrl{}).WsdlUrl))
			is(t, err == nil && at.Host != "", true)
		}},
	}},
	{"discovery", "audio=aac", []function{
		{"7.3", "WS-Discovery", func(t *testing.T, l *lab) {
			if l.silent != nil {
				t.Skip(l.silent)
			}
			l.link.hears(t, l.UUID, hello("1", l.address))
			eventually(t, "a Probe finds the camera, alone", func() bool {
				found, err := l.probe(t)
				return err == nil && len(found) == 1 && found[0].DeviceServiceURL == l.address
			})
		}},
		{"7.3", "GetDiscoveryMode", func(t *testing.T, l *lab) {
			is(t, ask(t, l, device.Call_GetDiscoveryMode, device.GetDiscoveryMode{}).DiscoveryMode, "Discoverable")
		}},
		{"7.3", "SetDiscoveryMode", func(t *testing.T, l *lab) {
			ask(t, l, device.Call_SetDiscoveryMode, device.SetDiscoveryMode{DiscoveryMode: "NonDiscoverable"})
			is(t, ask(t, l, device.Call_GetDiscoveryMode, device.GetDiscoveryMode{}).DiscoveryMode, "NonDiscoverable")
			if l.silent == nil {
				found, err := l.probe(t) // which finds it in the row before
				is(t, err, nil)
				is(t, len(found), 0)
			}
		}},
		{"7.3", "GetScopes", func(t *testing.T, l *lab) {
			is(t, l.hasScope(t, "onvif://www.onvif.org/Profile/Streaming"), true)
		}},
		{"7.3", "SetScopes", func(t *testing.T, l *lab) {
			l.addScope(t, "onvif://www.onvif.org/location/attic")
			ask(t, l, device.Call_SetScopes, device.SetScopes{Scopes: "onvif://www.onvif.org/location/hall"})
			is(t, l.hasScope(t, "onvif://www.onvif.org/location/hall"), true)
			is(t, l.hasScope(t, "onvif://www.onvif.org/location/attic"), false)
		}},
		{"7.3", "AddScopes", func(t *testing.T, l *lab) {
			l.addScope(t, "onvif://www.onvif.org/location/hall")
			l.addScope(t, "onvif://www.onvif.org/location/porch")
			is(t, l.hasScope(t, "onvif://www.onvif.org/location/porch"), true)
			is(t, l.hasScope(t, "onvif://www.onvif.org/location/hall"), true)
		}},
		{"7.3", "RemoveScopes", func(t *testing.T, l *lab) {
			const kept, gone = "onvif://www.onvif.org/location/kept", "onvif://www.onvif.org/location/gone"
			l.addScope(t, kept)
			l.addScope(t, gone)
			is(t, ask(t, l, device.Call_RemoveScopes, device.RemoveScopes{ScopeItem: gone}).ScopeItem, gone)
			is(t, l.hasScope(t, gone), false)
			is(t, l.hasScope(t, kept), true)
		}},
	}},
	{"network", "audio=aac", []function{
		{"7.4", "GetHostname", func(t *testing.T, l *lab) {
			is(t, ask(t, l, device.Call_GetHostname, device.GetHostname{}).HostnameInformation.Name, xsd.Token(l.Name))
		}},
		{"7.4", "SetHostname", func(t *testing.T, l *lab) {
			ask(t, l, device.Call_SetHostname, device.SetHostname{Name: "porch"})
			is(t, ask(t, l, device.Call_GetHostname, device.GetHostname{}).HostnameInformation.Name, "porch")
		}},
		{"7.4", "GetDNS", func(t *testing.T, l *lab) {
			is(t, l.says(t, device.GetDNS{}, "DNSInformation/FromDHCP"), "false")
		}},
		{"7.4", "SetDNS", func(t *testing.T, l *lab) {
			ask(t, l, device.Call_SetDNS, device.SetDNS{DNSManual: onvif.IPAddress{Type: "IPv4", IPv4Address: "192.0.2.53"}})
			is(t, ask(t, l, device.Call_GetDNS, device.GetDNS{}).DNSInformation.DNSManual.IPv4Address, "192.0.2.53")
		}},
		{"7.4", "GetNetworkInterfaces", func(t *testing.T, l *lab) {
			is(t, l.eth0(t).IPv4.Config.Manual.Address, "127.0.0.1")
		}},
		{"7.4", "SetNetworkInterfaces", func(t *testing.T, l *lab) {
			ask(t, l, device.Call_SetNetworkInterfaces, device.SetNetworkInterfaces{InterfaceToken: l.eth0(t).Token,
				NetworkInterface: onvif.NetworkInterfaceSetConfiguration{Enabled: true, MTU: 1400,
					IPv4: onvif.IPv4NetworkInterfaceSetConfiguration{Enabled: true,
						Manual: onvif.PrefixedIPv4Address{Address: "192.0.2.7", PrefixLength: 24}},
					// The client writes one of IPv6 too, whatever it is given.
					IPv6: onvif.IPv6NetworkInterfaceSetConfiguration{DHCP: "Off",
						Manual: onvif.PrefixedIPv6Address{Address: "2001:db8::7", PrefixLength: 64}}}})
			is(t, l.eth0(t).Info.MTU, 1400)
			is(t, l.eth0(t).IPv4.Config.Manual.Address, "192.0.2.7")
		}},
		{"7.4", "GetNetworkProtocols", func(t *testing.T, l *lab) {
			is(t, l.portOf(t, "HTTP"), l.HTTPPort)
			is(t, l.portOf(t, "RTSP"), l.cfg.RTSPPort)
		}},
		{"7.4", "SetNetworkProtocols", func(t *testing.T, l *lab) {
			ask(t, l, device.Call_SetNetworkProtocols, device.SetNetworkProtocols{
				NetworkProtocols: []onvif.NetworkProtocol{{Name: "RTSP", Enabled: true, Port: 9554}}})
			is(t, l.portOf(t, "RTSP"), 9554)
		}},
		{"7.4", "GetNetworkDefaultGateway", func(t *testing.T, l *lab) { // there is none yet
			is(t, len(l.element(t, device.GetNetworkDefaultGateway{}, "NetworkGateway").ChildElements()), 0)
		}},
		{"7.4", "SetNetworkDefaultGateway", func(t *testing.T, l *lab) {
			ask(t, l, device.Call_SetNetworkDefaultGateway, device.SetNetworkDefaultGateway{IPv4Address: "192.0.2.1"})
			is(t, ask(t, l, device.Call_GetNetworkDefaultGateway, device.GetNetworkDefaultGateway{}).NetworkGateway.IPv4Address, "192.0.2.1")
		}},
		{"8.14", "GetNTP", func(t *testing.T, l *lab) {
			is(t, l.says(t, device.GetNTP{}, "NTPInformation/FromDHCP"), "false")
		}},
		{"8.14", "SetNTP", func(t *testing.T, l *lab) {
			ask(t, l, device.Call_SetNTP, device.SetNTP{NTPManual: onvif.NetworkHost{Type: "IPv4", IPv4Address: "192.0.2.123"}})
			is(t, ask(t, l, device.Call_GetNTP, device.GetNTP{}).NTPInformation.NTPManual.IPv4Address, "192.0.2.123")
		}},
	}},
	{"system", "audio=aac", []function{
		{"7.5", "GetDeviceInformation", func(t *testing.T, l *lab) {
			is(t, ask(t, l, device.Call_GetDeviceInformation, device.GetDeviceInformation{}).SerialNumber, string(l.UUID))
		}},
		{"7.5", "GetSystemDateAndTime", func(t *testing.T, l *lab) {
			least := time.Now().Truncate(time.Second)
			at := l.now(t)
			is(t, !at.Before(least) && !at.After(time.Now()), true)
		}},
		{"7.5", "SetSystemDateAndTime", func(t *testing.T, l *lab) { // the last, for the tokens of the client are then of the past
			set := device.SetSystemDateAndTime{DateTimeType: "Manual", TimeZone: onvif.TimeZone{TZ: "UTC0"}}
			set.UTCDateTime.Date = onvif.Date{Year: 2040, Month: 2, Day: 3}
			ask(t, l, device.Call_SetSystemDateAndTime, set)
			is(t, l.now(t).Year(), 2040)
		}},
	}},
	{"factory", "audio=aac", []function{
		{"7.5", "SetSystemFactoryDefault", func(t *testing.T, l *lab) {
			ask(t, l, device.Call_SetHostname, device.SetHostname{Name: "porch"})
			ask(t, l, device.Call_SetSystemFactoryDefault, device.SetSystemFactoryDefault{FactoryDefault: "Hard"})
			eventually(t, "the camera answers again, by the name that it had", func() bool {
				time.Sleep(seldom)
				reply, err := device.Call_GetHostname(t.Context(), l.calls, device.GetHostname{})
				return err == nil && reply.HostnameInformation.Name == xsd.Token(l.Name)
			})
		}},
	}},
	{"reboot", "audio=aac", []function{
		{"7.5", "Reboot", func(t *testing.T, l *lab) { // named SystemReboot in ONVIF Core section 8.3.3
			if l.silent == nil {
				l.link.hears(t, l.UUID, hello("1", l.address)) // else it would have no leave to take
			}
			manager := l.pullPoint(t, nil)
			ask(t, l, device.Call_SystemReboot, device.SystemReboot{})
			// No subscription outlives it. While the camera is down there is no fault, but a
			// status of HTTP.
			eventually(t, "the camera answers again, and has forgotten the subscription", func() bool {
				time.Sleep(seldom)
				_, err := event.Call_PullMessages(t.Context(), l.calls, event.PullMessages{To: manager, Timeout: "PT0S", MessageLimit: 1})
				return errors.Is(err, clienterr.ErrSOAPFault)
			})
			if l.silent == nil {
				l.link.hears(t, l.UUID, hello("1", l.address), bye, hello("1", l.address))
			}
		}},
	}},
	{"users", "audio=aac", []function{
		{"7.6", "GetUsers", func(t *testing.T, l *lab) { is(t, l.level(t, user), "Administrator") }},
		{"7.6", "CreateUsers", func(t *testing.T, l *lab) {
			l.createUser(t, "guest")
			is(t, l.level(t, "guest"), "User")
		}},
		{"7.6", "DeleteUsers", func(t *testing.T, l *lab) {
			l.createUser(t, "kept")
			l.createUser(t, "gone")
			ask(t, l, device.Call_DeleteUsers, device.DeleteUsers{Username: []xsd.String{"gone"}})
			is(t, l.level(t, "gone"), "")
			is(t, l.level(t, "kept"), "User")
		}},
		{"7.6", "SetUser", func(t *testing.T, l *lab) {
			l.createUser(t, "promoted")
			ask(t, l, device.Call_SetUser, device.SetUser{User: onvif.User{Username: "promoted", Password: password + "!", UserLevel: "Operator"}})
			is(t, l.level(t, "promoted"), "Operator")
			is(t, digest(t, l.HTTPPort, "promoted", password+"!"), http.StatusOK)
		}},
	}},
	{"events", "audio=aac,events=gate", []function{
		{"7.7", "Notify", func(t *testing.T, l *lab) {
			c := consume(t, nil)
			l.subscribe(t, c)
			is(t, first(t, happenings(t, parse(t, next(t, c.notifies, "notification")))).operation, "Initialized")
		}},
		{"7.7", "Subscribe", func(t *testing.T, l *lab) {
			c := consume(t, nil)
			is(t, strings.HasPrefix(string(l.subscribe(t, c).SubscriptionReference.Address), l.service("subscription")), true)
			next(t, c.notifies, "notification")
		}},
		{"7.7", "Renew", func(t *testing.T, l *lab) {
			const life = time.Second
			manager := l.pullPoint(t, nil) // for a minute
			begun := time.Now()
			ask(t, l, event.Call_Renew, event.Renew{To: manager, TerminationTime: "PT1S"})
			eventually(t, "the end of the subscription", func() bool {
				time.Sleep(10 * time.Millisecond)
				_, err := event.Call_PullMessages(t.Context(), l.calls, event.PullMessages{To: manager, Timeout: "PT0S", MessageLimit: 1})
				return errors.Is(err, clienterr.ErrSOAPFault)
			})
			is(t, time.Since(begun) >= life, true)
		}},
		{"7.7", "Unsubscribe", func(t *testing.T, l *lab) {
			manager := l.pullPoint(t, nil)
			ask(t, l, event.Call_Unsubscribe, event.Unsubscribe{To: manager})
			_, err := event.Call_Renew(t.Context(), l.calls, event.Renew{To: manager, TerminationTime: "PT1M"})
			fails(t, err, clienterr.ErrSOAPFault)
		}},
		{"7.7", "SetSynchronizationPoint", func(t *testing.T, l *lab) {
			manager := l.pullPoint(t, nil)
			l.states(t, manager)
			ask(t, l, event.Call_SetSynchronizationPoint, event.SetSynchronizationPoint{To: manager})
			is(t, l.states(t, manager), alarm+" "+input) // again
		}},
		{"7.7", "CreatePullPointSubscription", func(t *testing.T, l *lab) {
			manager := l.pullPoint(t, nil)
			is(t, strings.HasPrefix(manager, l.service("subscription")), true)
			ask(t, l, event.Call_PullMessages, event.PullMessages{To: manager, Timeout: "PT0S", MessageLimit: 1})
		}},
		{"7.7", "PullMessages", func(t *testing.T, l *lab) {
			is(t, l.states(t, l.pullPoint(t, nil)), alarm+" "+input)
		}},
		{"7.7", "GetEventProperties", func(t *testing.T, l *lab) { // read by hand: the client leaves the topics out
			is(t, l.element(t, event.GetEventProperties{}, "TopicSet/VideoSource/MotionAlarm/MessageDescription/Data/SimpleItemDescription").
				SelectAttrValue("Name", ""), "State")
		}},
		{"7.7", "TopicFilter", func(t *testing.T, l *lab) {
			is(t, l.states(t, l.pullPoint(t, &event.FilterType{TopicExpression: &event.TopicExpressionType{
				Dialect: "http://www.onvif.org/ver10/tev/topicExpression/ConcreteSet", TopicKinds: input}})), input)
		}},
		{"7.7", "MessageContentFilter", func(t *testing.T, l *lab) {
			is(t, l.states(t, l.pullPoint(t, &event.FilterType{MessageContent: &event.QueryExpressionType{
				Dialect:     "http://www.onvif.org/ver10/tev/messageContentFilter/ItemFilter",
				MessageKind: `boolean(//tt:SimpleItem[@Name="State"])`}})), alarm)
		}},
	}},
	{"streams", "audio=pcmu", []function{
		{"7.8", "GetProfiles", func(t *testing.T, l *lab) { // one at least is ready to use
			p := first(t, ask(t, l, media.Call_GetProfiles, media.GetProfiles{}).Profiles)
			is(t, p.VideoSourceConfiguration.Token, "video-source")
			is(t, p.VideoEncoderConfiguration.Token, "video-encoder-1")
		}},
		{"7.8", "GetStreamUri", func(t *testing.T, l *lab) {
			is(t, l.uri(t, "main", "UDP"), streamURL(l.cfg, l.Name, "main"))
			is(t, l.uri(t, "main", "RTSP"), streamURL(l.cfg, l.Name, "main"))
			is(t, l.uri(t, "main", "HTTP"), l.at("/"+l.Name+"/main"))
		}},
		{"7.8", "Media Streaming using RTSP", func(t *testing.T, l *lab) { // and G.711, which section 8.9.1 wants
			l.plays(t, "main", "UDP", "H264", "G711")
			l.plays(t, "main", "RTSP", "H264", "G711")
			l.plays(t, "main", "HTTP", "H264", "G711")
		}},
		{"7.9", "MJPEG Media streaming using RTSP", func(t *testing.T, l *lab) {
			is(t, l.videoOptions(t).JPEG.ResolutionsAvailable.Width > 0, true)
			l.plays(t, "mjpeg", "RTSP", "M-JPEG", "G711")
		}},
	}},
	{"streams of H.264 and AAC", "audio=aac", []function{
		{"8.2", "H264 Media streaming", func(t *testing.T, l *lab) {
			is(t, l.videoOptions(t).H264.ResolutionsAvailable.Width > 0, true)
			view(t, l.uri(t, "sub", "RTSP")).keyFrame(t)
		}},
		{"8.2", "SetSynchronizationPoint", func(t *testing.T, l *lab) {
			// The clip has a key frame a second, by the time of its pictures: one that comes
			// sooner is one that was asked for.
			v := view(t, l.uri(t, "main", "RTSP"))
			at := v.keyFrame(t)
			eventually(t, "a key frame when it is asked for", func() bool {
				ask(t, l, media.Call_SetSynchronizationPoint, media.SetSynchronizationPoint{ProfileToken: "main"})
				before := at
				at = v.keyFrame(t)
				return at-before < uint32(v.format.ClockRate())
			})
		}},
		{"8.11", aac, func(t *testing.T, l *lab) {
			is(t, ask(t, l, media.Call_GetAudioEncoderConfigurationOptions, media.GetAudioEncoderConfigurationOptions{}).Options.Options.Encoding, "AAC")
			l.plays(t, "main", "RTSP", "H264", "MPEG-4 Audio")
		}},
	}},
	{"video encoder", "audio=aac", []function{
		{"7.10", "GetVideoEncoderConfiguration", func(t *testing.T, l *lab) {
			is(t, l.videoEncoder(t, "video-encoder-1").Encoding, "H264")
		}},
		{"7.10", "GetVideoEncoderConfigurations", func(t *testing.T, l *lab) {
			is(t, len(ask(t, l, media.Call_GetVideoEncoderConfigurations, media.GetVideoEncoderConfigurations{}).Configurations), 3)
		}},
		{"7.10", "AddVideoEncoderConfiguration", func(t *testing.T, l *lab) {
			ask(t, l, media.Call_AddVideoSourceConfiguration, media.AddVideoSourceConfiguration{ProfileToken: l.created(t), ConfigurationToken: "video-source"})
			ask(t, l, media.Call_AddVideoEncoderConfiguration, media.AddVideoEncoderConfiguration{ProfileToken: l.created(t), ConfigurationToken: "video-encoder-2"})
			is(t, l.profile(t, l.created(t)).VideoEncoderConfiguration.Token, "video-encoder-2")
		}},
		{"7.10", "RemoveVideoEncoderConfiguration", func(t *testing.T, l *lab) {
			ask(t, l, media.Call_RemoveVideoEncoderConfiguration, media.RemoveVideoEncoderConfiguration{ProfileToken: "main"})
			is(t, l.profile(t, "main").VideoEncoderConfiguration.Token, "")
		}},
		{"7.10", "SetVideoEncoderConfiguration", func(t *testing.T, l *lab) {
			c := l.videoEncoder(t, "video-encoder-1")
			c.Resolution = onvif.VideoResolution{Width: 640, Height: 360}
			ask(t, l, media.Call_SetVideoEncoderConfiguration, media.SetVideoEncoderConfiguration{Configuration: c, ForcePersistence: true})
			is(t, l.videoEncoder(t, "video-encoder-1").Resolution, c.Resolution)
		}},
		{"7.10", "GetCompatibleVideoEncoderConfigurations", func(t *testing.T, l *lab) {
			is(t, len(ask(t, l, media.Call_GetCompatibleVideoEncoderConfigurations,
				media.GetCompatibleVideoEncoderConfigurations{ProfileToken: "sub"}).Configurations), 3)
		}},
		{"7.10", "GetVideoEncoderConfigurationOptions", func(t *testing.T, l *lab) {
			is(t, l.videoOptions(t).H264.FrameRateRange.Max, 25)
		}},
		{"7.10", "GetGuaranteedNumberOfVideoEncoderInstances", func(t *testing.T, l *lab) {
			is(t, ask(t, l, media.Call_GetGuaranteedNumberOfVideoEncoderInstances,
				media.GetGuaranteedNumberOfVideoEncoderInstances{ConfigurationToken: "video-source"}).TotalNumber > 0, true)
		}},
	}},
	{"profiles", "audio=aac", []function{
		{"7.11", "GetProfiles", func(t *testing.T, l *lab) {
			var all []string
			for _, p := range ask(t, l, media.Call_GetProfiles, media.GetProfiles{}).Profiles {
				all = append(all, string(p.Token))
			}
			is(t, strings.Join(all, " "), "main sub mjpeg")
		}},
		{"7.11", "GetProfile", func(t *testing.T, l *lab) { is(t, l.profile(t, "sub").Name, "sub") }},
		{"7.11", "CreateProfile", func(t *testing.T, l *lab) {
			ask(t, l, media.Call_CreateProfile, media.CreateProfile{Name: "Porch", Token: "porch"})
			is(t, l.profile(t, "porch").Name, "Porch")
		}},
		{"7.11", "DeleteProfile", func(t *testing.T, l *lab) {
			const gone = "gone"
			kept := l.created(t)
			ask(t, l, media.Call_CreateProfile, media.CreateProfile{Name: "Gone", Token: gone})
			ask(t, l, media.Call_DeleteProfile, media.DeleteProfile{ProfileToken: gone})
			_, err := media.Call_GetProfile(t.Context(), l.calls, media.GetProfile{ProfileToken: gone})
			fails(t, err, clienterr.ErrSOAPFault)
			is(t, l.profile(t, kept).Name, "Made")
		}},
	}},
	{"video source", "audio=aac", []function{
		{"7.12", "GetVideoSources", func(t *testing.T, l *lab) {
			is(t, first(t, ask(t, l, media.Call_GetVideoSources, media.GetVideoSources{}).VideoSources).Resolution,
				onvif.VideoResolution{Width: 1280, Height: 720})
		}},
		{"7.12", "GetVideoSourceConfiguration", func(t *testing.T, l *lab) { is(t, l.videoSource(t).Bounds.Width, 1280) }},
		{"7.12", "GetVideoSourceConfigurations", func(t *testing.T, l *lab) {
			is(t, first(t, ask(t, l, media.Call_GetVideoSourceConfigurations, media.GetVideoSourceConfigurations{}).Configurations).Token, "video-source")
		}},
		{"7.12", "AddVideoSourceConfiguration", func(t *testing.T, l *lab) {
			ask(t, l, media.Call_AddVideoSourceConfiguration, media.AddVideoSourceConfiguration{ProfileToken: l.created(t), ConfigurationToken: "video-source"})
			is(t, l.profile(t, l.created(t)).VideoSourceConfiguration.Token, "video-source")
		}},
		{"7.12", "RemoveVideoSourceConfiguration", func(t *testing.T, l *lab) {
			ask(t, l, media.Call_RemoveVideoSourceConfiguration, media.RemoveVideoSourceConfiguration{ProfileToken: "sub"})
			is(t, l.profile(t, "sub").VideoSourceConfiguration.Token, "")
		}},
		{"7.12", "SetVideoSourceConfiguration", func(t *testing.T, l *lab) {
			c := l.videoSource(t)
			c.Name = "Porch"
			ask(t, l, media.Call_SetVideoSourceConfiguration, media.SetVideoSourceConfiguration{Configuration: c, ForcePersistence: true})
			is(t, l.videoSource(t).Name, "Porch")
		}},
		{"7.12", "GetCompatibleVideoSourceConfigurations", func(t *testing.T, l *lab) {
			is(t, first(t, ask(t, l, media.Call_GetCompatibleVideoSourceConfigurations,
				media.GetCompatibleVideoSourceConfigurations{ProfileToken: "main"}).Configurations).Token, "video-source")
		}},
		{"7.12", "GetVideoSourceConfigurationOptions", func(t *testing.T, l *lab) {
			is(t, ask(t, l, media.Call_GetVideoSourceConfigurationOptions, media.GetVideoSourceConfigurationOptions{}).Options.VideoSourceTokensAvailable, "video")
		}},
	}},
	{"metadata", "audio=aac", []function{
		{"7.13", "GetMetadataConfiguration", func(t *testing.T, l *lab) { is(t, l.metadata(t).Analytics, true) }},
		{"7.13", "GetMetadataConfigurations", func(t *testing.T, l *lab) {
			is(t, first(t, ask(t, l, media.Call_GetMetadataConfigurations, media.GetMetadataConfigurations{}).Configurations).Token, "metadata")
		}},
		{"7.13", "AddMetadataConfiguration", func(t *testing.T, l *lab) {
			ask(t, l, media.Call_AddMetadataConfiguration, media.AddMetadataConfiguration{ProfileToken: l.created(t), ConfigurationToken: "metadata"})
			is(t, l.profile(t, l.created(t)).MetadataConfiguration.Token, "metadata")
		}},
		{"7.13", "RemoveMetadataConfiguration", func(t *testing.T, l *lab) {
			ask(t, l, media.Call_RemoveMetadataConfiguration, media.RemoveMetadataConfiguration{ProfileToken: "main"})
			is(t, l.profile(t, "main").MetadataConfiguration.Token, "")
		}},
		{"7.13", "SetMetadataConfiguration", func(t *testing.T, l *lab) {
			c := l.metadata(t)
			c.Analytics = false
			ask(t, l, media.Call_SetMetadataConfiguration, media.SetMetadataConfiguration{Configuration: c, ForcePersistence: true})
			is(t, l.metadata(t).Analytics, false)
		}},
		{"7.13", "GetCompatibleMetadataConfigurations", func(t *testing.T, l *lab) {
			is(t, first(t, ask(t, l, media.Call_GetCompatibleMetadataConfigurations,
				media.GetCompatibleMetadataConfigurations{ProfileToken: "sub"}).Configurations).Token, "metadata")
		}},
		{"7.13", "GetMetadataConfigurationOptions", func(t *testing.T, l *lab) { // read by hand, for the client has false without it too
			is(t, l.says(t, media.GetMetadataConfigurationOptions{}, "Options/PTZStatusFilterOptions/PanTiltStatusSupported"), "false")
		}},
	}},
	{"audio", "audio=pcmu", []function{
		{"8.9", "GetAudioSources", func(t *testing.T, l *lab) {
			is(t, first(t, ask(t, l, media.Call_GetAudioSources, media.GetAudioSources{}).AudioSources).Channels, 1)
		}},
		{"8.9", "GetAudioSourceConfiguration", func(t *testing.T, l *lab) { is(t, l.audioSource(t).SourceToken, "audio") }},
		{"8.9", "GetAudioSourceConfigurations", func(t *testing.T, l *lab) {
			is(t, first(t, ask(t, l, media.Call_GetAudioSourceConfigurations, media.GetAudioSourceConfigurations{}).Configurations).Token, "audio-source")
		}},
		{"8.9", "AddAudioSourceConfiguration", func(t *testing.T, l *lab) {
			ask(t, l, media.Call_AddAudioSourceConfiguration, media.AddAudioSourceConfiguration{ProfileToken: l.created(t), ConfigurationToken: "audio-source"})
			is(t, l.profile(t, l.created(t)).AudioSourceConfiguration.Token, "audio-source")
		}},
		{"8.9", "RemoveAudioSourceConfiguration", func(t *testing.T, l *lab) {
			ask(t, l, media.Call_RemoveAudioSourceConfiguration, media.RemoveAudioSourceConfiguration{ProfileToken: "main"})
			is(t, l.profile(t, "main").AudioSourceConfiguration.Token, "")
		}},
		{"8.9", "SetAudioSourceConfiguration", func(t *testing.T, l *lab) {
			c := l.audioSource(t)
			c.Name = "Porch"
			ask(t, l, media.Call_SetAudioSourceConfiguration, media.SetAudioSourceConfiguration{Configuration: c, ForcePersistence: true})
			is(t, l.audioSource(t).Name, "Porch")
		}},
		{"8.9", "GetCompatibleAudioSourceConfigurations", func(t *testing.T, l *lab) {
			is(t, first(t, ask(t, l, media.Call_GetCompatibleAudioSourceConfigurations,
				media.GetCompatibleAudioSourceConfigurations{ProfileToken: "sub"}).Configurations).Token, "audio-source")
		}},
		{"8.9", "GetAudioSourceConfigurationOptions", func(t *testing.T, l *lab) {
			is(t, ask(t, l, media.Call_GetAudioSourceConfigurationOptions, media.GetAudioSourceConfigurationOptions{}).Options.InputTokensAvailable, "audio")
		}},
		{"8.9", "GetAudioEncoderConfiguration", func(t *testing.T, l *lab) { is(t, l.audioEncoder(t).Encoding, "G711") }},
		{"8.9", "GetAudioEncoderConfigurations", func(t *testing.T, l *lab) {
			is(t, first(t, ask(t, l, media.Call_GetAudioEncoderConfigurations, media.GetAudioEncoderConfigurations{}).Configurations).Token, "audio-encoder")
		}},
		{"8.9", "AddAudioEncoderConfiguration", func(t *testing.T, l *lab) {
			ask(t, l, media.Call_AddAudioSourceConfiguration, media.AddAudioSourceConfiguration{ProfileToken: l.created(t), ConfigurationToken: "audio-source"})
			ask(t, l, media.Call_AddAudioEncoderConfiguration, media.AddAudioEncoderConfiguration{ProfileToken: l.created(t), ConfigurationToken: "audio-encoder"})
			is(t, l.profile(t, l.created(t)).AudioEncoderConfiguration.Token, "audio-encoder")
		}},
		{"8.9", "RemoveAudioEncoderConfiguration", func(t *testing.T, l *lab) {
			ask(t, l, media.Call_RemoveAudioEncoderConfiguration, media.RemoveAudioEncoderConfiguration{ProfileToken: "mjpeg"})
			is(t, l.profile(t, "mjpeg").AudioEncoderConfiguration.Token, "")
		}},
		{"8.9", "SetAudioEncoderConfiguration", func(t *testing.T, l *lab) {
			c := l.audioEncoder(t)
			c.Name = "Porch"
			ask(t, l, media.Call_SetAudioEncoderConfiguration, media.SetAudioEncoderConfiguration{Configuration: c, ForcePersistence: true})
			is(t, l.audioEncoder(t).Name, "Porch")
		}},
		{"8.9", "GetCompatibleAudioEncoderConfigurations", func(t *testing.T, l *lab) {
			is(t, first(t, ask(t, l, media.Call_GetCompatibleAudioEncoderConfigurations,
				media.GetCompatibleAudioEncoderConfigurations{ProfileToken: "sub"}).Configurations).Token, "audio-encoder")
		}},
		{"8.9", "GetAudioEncoderConfigurationOptions", func(t *testing.T, l *lab) {
			is(t, ask(t, l, media.Call_GetAudioEncoderConfigurationOptions, media.GetAudioEncoderConfigurationOptions{}).Options.Options.Encoding, "G711")
		}},
	}},
	{missing, "audio=aac", notThere},
}

const (
	missing = "what is not there"

	// aac is no function: section 8.11 has none of its own, but it has a requirement.
	aac = "AAC Media streaming"
)

// The functions that the mock has not: all are of a part of section 8 that is for the devices
// that support it, but for one that is for pictures that no camera has.
var notThere = []function{
	{"7.9", "Media Streaming using RTSP - JPEG RTP header extension", func(t *testing.T, l *lab) {
		// C: for the JPEG that RFC 2435 cannot describe, as that of over 2040 pixels a side.
		c := l.profile(t, "mjpeg").VideoEncoderConfiguration
		is(t, c.Encoding == "JPEG" && max(c.Resolution.Width, c.Resolution.Height) <= 2040, true)
		is(t, view(t, l.uri(t, "mjpeg", "RTSP")).next(t).Extension, false)
	}},
	{"8.1", "MPEG4 Media streaming", func(t *testing.T, l *lab) { // no operation of its own to refuse
		is(t, l.videoOptions(t).MPEG4, onvif.Mpeg4Options{})
		c := l.videoEncoder(t, "video-encoder-1")
		c.Encoding = "MPEG4"
		_, err := media.Call_SetVideoEncoderConfiguration(t.Context(), l.calls, media.SetVideoEncoderConfiguration{Configuration: c})
		fails(t, err, clienterr.ErrSOAPFault)
	}},
	{"8.1", "SetSynchronizationPoint", func(t *testing.T, l *lab) { // that of 8.2, of a profile that would be of MPEG-4
		is(t, slices.ContainsFunc(ask(t, l, media.Call_GetProfiles, media.GetProfiles{}).Profiles,
			func(p onvif.Profile) bool { return p.VideoEncoderConfiguration.Encoding == "MPEG4" }), false)
	}},
	{"8.3", "AddPTZConfiguration", refused(moves, media.Call_AddPTZConfiguration, media.AddPTZConfiguration{ProfileToken: "main", ConfigurationToken: "ptz"})},
	{"8.3", "RemovePTZConfiguration", refused(moves, media.Call_RemovePTZConfiguration, media.RemovePTZConfiguration{ProfileToken: "main"})},
	{"8.3", "GetNodes", refused(moves, ptz.Call_GetNodes, ptz.GetNodes{})},
	{"8.3", "GetNode", refused(moves, ptz.Call_GetNode, ptz.GetNode{NodeToken: "ptz"})},
	{"8.3", "GetConfigurations", refused(moves, ptz.Call_GetConfigurations, ptz.GetConfigurations{})},
	{"8.3", "GetConfiguration", refused(moves, ptz.Call_GetConfiguration, ptz.GetConfiguration{PTZConfigurationToken: "ptz"})},
	{"8.3", "GetConfigurationOptions", refused(moves, ptz.Call_GetConfigurationOptions, ptz.GetConfigurationOptions{ConfigurationToken: "ptz"})},
	{"8.3", "SetConfiguration", refused(moves, ptz.Call_SetConfiguration, ptz.SetConfiguration{})},
	{"8.3", "ContinuousMove", refused(moves, ptz.Call_ContinuousMove, ptz.ContinuousMove{ProfileToken: "main"})},
	{"8.3", "Stop", refused(moves, ptz.Call_Stop, ptz.Stop{ProfileToken: "main"})},
	{"8.3", "GetStatus", refused(moves, ptz.Call_GetStatus, ptz.GetStatus{ProfileToken: "main"})},
	{"8.4", "AbsoluteMove", refused(moves, ptz.Call_AbsoluteMove, ptz.AbsoluteMove{ProfileToken: "main"})},
	{"8.5", "RelativeMove", refused(moves, ptz.Call_RelativeMove, ptz.RelativeMove{ProfileToken: "main"})},
	{"8.6", "SetPreset", refused(moves, ptz.Call_SetPreset, ptz.SetPreset{ProfileToken: "main", PresetName: "door"})},
	{"8.6", "GetPresets", refused(moves, ptz.Call_GetPresets, ptz.GetPresets{ProfileToken: "main"})},
	{"8.6", "GotoPreset", refused(moves, ptz.Call_GotoPreset, ptz.GotoPreset{ProfileToken: "main", PresetToken: "door"})},
	{"8.6", "RemovePreset", refused(moves, ptz.Call_RemovePreset, ptz.RemovePreset{ProfileToken: "main", PresetToken: "door"})},
	{"8.7", "GotoHomePosition", refused(moves, ptz.Call_GotoHomePosition, ptz.GotoHomePosition{ProfileToken: "main"})},
	{"8.7", "SetHomePosition", refused(moves, ptz.Call_SetHomePosition, ptz.SetHomePosition{ProfileToken: "main"})},
	{"8.8", "SendAuxiliaryCommand", refused(moves, ptz.Call_SendAuxiliaryCommand, ptz.SendAuxiliaryCommand{ProfileToken: "main"})},
	{"8.12", "StartMulticastStreaming", refused(multicasts, media.Call_StartMulticastStreaming, media.StartMulticastStreaming{ProfileToken: "main"})},
	{"8.12", "StopMulticastStreaming", refused(multicasts, media.Call_StopMulticastStreaming, media.StopMulticastStreaming{ProfileToken: "main"})},
	{"8.13", "GetRelayOutputs", refused(relays, device.Call_GetRelayOutputs, device.GetRelayOutputs{})},
	{"8.13", "SetRelayOutputSettings", refused(relays, device.Call_SetRelayOutputSettings, device.SetRelayOutputSettings{})},
	{"8.13", "SetRelayOutputState", refused(relays, device.Call_SetRelayOutputState, device.SetRelayOutputState{LogicalState: "active"})},
	{"8.15", "GetDynamicDNS", refused(dynamicDNS, device.Call_GetDynamicDNS, device.GetDynamicDNS{})},
	{"8.15", "SetDynamicDNS", refused(dynamicDNS, device.Call_SetDynamicDNS, device.SetDynamicDNS{Type: "NoUpdate"})},
	{"8.16", "GetZeroConfiguration", refused(zeroConfiguration, device.Call_GetZeroConfiguration, device.GetZeroConfiguration{})},
	{"8.16", "SetZeroConfiguration", refused(zeroConfiguration, device.Call_SetZeroConfiguration, device.SetZeroConfiguration{InterfaceToken: "eth0"})},
	{"8.17", "GetIPAddressFilter", refused(filters, device.Call_GetIPAddressFilter, device.GetIPAddressFilter{})},
	{"8.17", "SetIPAddressFilter", refused(filters, device.Call_SetIPAddressFilter, device.SetIPAddressFilter{})},
	{"8.17", "AddIPAddressFilter", refused(filters, device.Call_AddIPAddressFilter, device.AddIPAddressFilter{})},
	{"8.17", "RemoveIPAddressFilter", refused(filters, device.Call_RemoveIPAddressFilter, device.RemoveIPAddressFilter{})},
}

// What the capabilities would claim with the functions that are not there, as the first
// paragraph of each section has it.
func moves(c onvif.Capabilities) bool             { return c.PTZ.XAddr != "" }
func multicasts(c onvif.Capabilities) bool        { return bool(c.Media.StreamingCapabilities.RTPMulticast) }
func relays(c onvif.Capabilities) bool            { return c.Device.IO.RelayOutputs > 0 }
func dynamicDNS(c onvif.Capabilities) bool        { return bool(c.Device.Network.DynDNS) }
func zeroConfiguration(c onvif.Capabilities) bool { return bool(c.Device.Network.ZeroConfiguration) }
func filters(c onvif.Capabilities) bool           { return bool(c.Device.Network.IPFilter) }

// refused is a function that a camera has not: it answers the fault of ONVIF Core section
// 5.11.2.2 for that, and its capabilities do not claim it.
func refused[Q, A any](claimed func(onvif.Capabilities) bool, call func(context.Context, *networking.Client, Q) (A, error), request Q) func(*testing.T, *lab) {
	return func(t *testing.T, l *lab) {
		is(t, claimed(l.capabilities(t)), false)
		if _, err := call(t.Context(), l.calls, request); !errors.Is(err, clienterr.ErrSOAPFault) || !strings.Contains(err.Error(), "ter:ActionNotSupported") {
			t.Errorf("the answer is %v", err)
		}
	}
}

// Every function of Profile S for a device is there, or says that it is not.
func TestProfileS(t *testing.T) {
	const rows = 126 // of the tables of the text, two functions being in more than one

	link, silent := hear(t)
	by := run
	if silent == nil {
		by = link.onLoopback
	}
	counted, had := 0, map[string]bool{}
	var cameras []string
	for _, g := range profileS {
		// No other camera on this machine has this name, for the discovery.
		cameras = append(cameras, strings.ReplaceAll(g.group, " ", "-")+"-"+string(uuid.V4())[:8]+","+g.camera)
		for _, f := range g.functions {
			if had[f.section+f.name] {
				t.Errorf("%s of section %s is there twice", f.name, f.section)
			}
			had[f.section+f.name] = true
			if f.name != aac {
				counted++
			}
		}
	}
	if counted != rows {
		t.Errorf("there are %d functions, want the %d of the text", counted, rows)
	}
	cfg := configure(t, policies, cameras...)
	addresses := startBy(t, cfg, by)

	// All at once, whatever the number of processors, which bounds t.Parallel: two cameras are
	// away for five seconds.
	var groups sync.WaitGroup
	for i, g := range profileS {
		groups.Go(func() {
			t.Run(g.group, func(t *testing.T) {
				l := &lab{client: connect(t, addresses[i]), Camera: cfg.Cameras[i], cfg: cfg, address: addresses[i], link: link, silent: silent}
				if g.group == missing {
					l.calls.AddEndpoint("ptz", l.address) // a client that looks for one finds no address to ask
				}
				for _, f := range g.functions {
					t.Run(f.section+" "+f.name, func(t *testing.T) { f.does(t, l) })
				}
			})
		})
	}
	groups.Wait()
}

func is[T comparable](t testing.TB, got, want T) {
	t.Helper()
	if got != want {
		t.Errorf("got %v, want %v", got, want)
	}
}

func fails(t testing.TB, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Errorf("got the error %v, want %v", err, want)
	}
}

// first is the first of a list, which has to have one.
func first[T any](t testing.TB, all []T) T {
	t.Helper()
	if len(all) == 0 {
		t.Fatalf("%T is empty", all)
	}
	return all[0]
}

// ask calls a function, which has to be answered.
func ask[Q, A any](t testing.TB, l *lab, call func(context.Context, *networking.Client, Q) (A, error), request Q) A {
	t.Helper()
	answer, err := call(t.Context(), l.calls, request)
	if err != nil {
		t.Fatal(err)
	}
	return answer
}

// element is one of the answer to a request of the client, where it has to be: for what the
// client does not read of it.
func (l *lab) element(t testing.TB, request any, path string) *etree.Element {
	t.Helper()
	reply, err := l.calls.CallMethod(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	document := etree.NewDocument()
	_, err = document.ReadFrom(reply.Body)
	if err := errors.Join(err, reply.Body.Close()); err != nil {
		t.Fatal(err)
	}
	e := document.FindElement("Envelope/Body/*/" + path)
	if e == nil {
		t.Fatalf("there is no %s in the answer, of status %d", path, reply.StatusCode)
	}
	return e
}

// says is the text of that element.
func (l *lab) says(t testing.TB, request any, path string) string {
	t.Helper()
	return l.element(t, request, path).Text()
}

// at is an address on the port of the camera.
func (l *lab) at(path string) string { return "http://" + port{"tcp", l.HTTPPort}.address() + path }

func (l *lab) service(name string) string {
	if name == "subscription" {
		return l.at("/onvif/subscription/")
	}
	return l.at("/onvif/" + name + "_service")
}

func (l *lab) capabilities(t testing.TB) onvif.Capabilities {
	t.Helper()
	return ask(t, l, device.Call_GetCapabilities, device.GetCapabilities{Category: "All"}).Capabilities
}

// probe is what a Probe for the name of the camera finds.
func (l *lab) probe(t testing.TB) ([]wsd.Device, error) {
	return wsd.Discover(t.Context(), l.link.lo.Name,
		wsd.ProbeOptions{Attempts: 1, Timeout: wsd.MatchTimeout, Scopes: []string{"onvif://www.onvif.org/name/" + l.Name}})
}

func (l *lab) addScope(t testing.TB, scope xsd.AnyURI) {
	t.Helper()
	ask(t, l, device.Call_AddScopes, device.AddScopes{ScopeItem: scope})
}

func (l *lab) hasScope(t testing.TB, scope xsd.AnyURI) bool {
	t.Helper()
	return slices.ContainsFunc(ask(t, l, device.Call_GetScopes, device.GetScopes{}).Scopes,
		func(s onvif.Scope) bool { return s.ScopeItem == scope })
}

func (l *lab) eth0(t testing.TB) onvif.NetworkInterface {
	t.Helper()
	return first(t, ask(t, l, device.Call_GetNetworkInterfaces, device.GetNetworkInterfaces{}).NetworkInterfaces)
}

func (l *lab) portOf(t testing.TB, protocol onvif.NetworkProtocolType) int {
	t.Helper()
	for _, p := range ask(t, l, device.Call_GetNetworkProtocols, device.GetNetworkProtocols{}).NetworkProtocols {
		if p.Name == protocol {
			return int(p.Port)
		}
	}
	return 0
}

func (l *lab) now(t testing.TB) time.Time {
	t.Helper()
	at := ask(t, l, device.Call_GetSystemDateAndTime, device.GetSystemDateAndTime{}).SystemDateAndTime.UTCDateTime
	return time.Date(int(at.Date.Year), time.Month(at.Date.Month), int(at.Date.Day),
		int(at.Time.Hour), int(at.Time.Minute), int(at.Time.Second), 0, time.UTC)
}

func (l *lab) createUser(t testing.TB, name string) {
	t.Helper()
	ask(t, l, device.Call_CreateUsers, device.CreateUsers{User: []onvif.User{{Username: name, Password: password, UserLevel: "User"}}})
}

// level is that of a user, empty when there is no such user.
func (l *lab) level(t testing.TB, name string) onvif.UserLevel {
	t.Helper()
	for _, u := range ask(t, l, device.Call_GetUsers, device.GetUsers{}).User {
		if u.Username == name {
			return u.UserLevel
		}
	}
	return ""
}

func (l *lab) subscribe(t testing.TB, c *consumer) event.SubscribeResponse {
	t.Helper()
	return ask(t, l, event.Call_Subscribe, event.Subscribe{ConsumerReference: event.EndpointReferenceType{Address: event.AttributedURIType(c.address)}})
}

func (l *lab) pullPoint(t testing.TB, filter *event.FilterType) (manager string) {
	t.Helper()
	return string(ask(t, l, event.Call_CreatePullPointSubscription, event.CreatePullPointSubscription{Filter: filter}).SubscriptionReference.Address)
}

// states are the topics of the states that wait in a subscription: a new one has all those
// that its filter lets through.
func (l *lab) states(t testing.TB, manager string) string {
	t.Helper()
	var topics []string
	for _, m := range ask(t, l, event.Call_PullMessages, event.PullMessages{To: manager, Timeout: "PT0S", MessageLimit: 100}).NotificationMessage {
		if first(t, m.Message.Message).PropertyOperation == "Initialized" {
			topics = append(topics, string(m.Topic.TopicKinds))
		}
	}
	return strings.Join(topics, " ")
}

func (l *lab) uri(t testing.TB, profile onvif.ReferenceToken, protocol onvif.TransportProtocol) string {
	t.Helper()
	return string(ask(t, l, media.Call_GetStreamUri, media.GetStreamUri{ProfileToken: profile,
		StreamSetup: onvif.StreamSetup{Stream: "RTP-Unicast", Transport: onvif.Transport{Protocol: protocol}}}).MediaUri.Uri)
}

// plays has a packet of each track of a profile.
func (l *lab) plays(t testing.TB, profile onvif.ReferenceToken, protocol onvif.TransportProtocol, pictures, sound string) {
	t.Helper()
	carried := gortsplib.ProtocolTCP
	if protocol == "UDP" {
		carried = gortsplib.ProtocolUDP
	}
	v, err := watch(t, l.uri(t, profile, protocol), password, carried)
	if err != nil {
		t.Fatalf("%s by %s: %v", profile, protocol, err)
	}
	defer v.Close()
	v.next(t)
	is(t, v.format.Codec(), pictures)
	next(t, v.sounds, "sound")
	is(t, v.sound.Codec(), sound)
	next(t, v.documents, "metadata")
}

// created is the profile that a client has created on the camera, once.
func (l *lab) created(t testing.TB) onvif.ReferenceToken {
	t.Helper()
	const token = "made"
	if !slices.ContainsFunc(ask(t, l, media.Call_GetProfiles, media.GetProfiles{}).Profiles,
		func(p onvif.Profile) bool { return p.Token == token }) {
		ask(t, l, media.Call_CreateProfile, media.CreateProfile{Name: "Made", Token: token})
	}
	return token
}

func (l *lab) profile(t testing.TB, token onvif.ReferenceToken) onvif.Profile {
	t.Helper()
	return ask(t, l, media.Call_GetProfile, media.GetProfile{ProfileToken: token}).Profile
}

func (l *lab) videoOptions(t testing.TB) onvif.VideoEncoderConfigurationOptions {
	t.Helper()
	return ask(t, l, media.Call_GetVideoEncoderConfigurationOptions, media.GetVideoEncoderConfigurationOptions{}).Options
}

func (l *lab) videoEncoder(t testing.TB, token onvif.ReferenceToken) onvif.VideoEncoderConfiguration {
	t.Helper()
	return ask(t, l, media.Call_GetVideoEncoderConfiguration, media.GetVideoEncoderConfiguration{ConfigurationToken: token}).Configuration
}

func (l *lab) videoSource(t testing.TB) onvif.VideoSourceConfiguration {
	t.Helper()
	return ask(t, l, media.Call_GetVideoSourceConfiguration, media.GetVideoSourceConfiguration{ConfigurationToken: "video-source"}).Configuration
}

func (l *lab) audioSource(t testing.TB) onvif.AudioSourceConfiguration {
	t.Helper()
	return ask(t, l, media.Call_GetAudioSourceConfiguration, media.GetAudioSourceConfiguration{ConfigurationToken: "audio-source"}).Configuration
}

func (l *lab) audioEncoder(t testing.TB) onvif.AudioEncoderConfiguration {
	t.Helper()
	return ask(t, l, media.Call_GetAudioEncoderConfiguration, media.GetAudioEncoderConfiguration{ConfigurationToken: "audio-encoder"}).Configuration
}

func (l *lab) metadata(t testing.TB) onvif.MetadataConfiguration {
	t.Helper()
	return ask(t, l, media.Call_GetMetadataConfiguration, media.GetMetadataConfiguration{ConfigurationToken: "metadata"}).Configuration
}
