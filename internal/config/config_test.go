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

package config_test

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/ontavu/cams-mock/internal/camera"
	"github.com/ontavu/cams-mock/internal/config"
	"github.com/ontavu/cams-mock/internal/uuid"
)

const password = "s3cr3t"

// options are the flags' defaults, with the cameras given.
func options(cameras ...string) config.Options {
	return config.Options{
		Cameras:   cameras,
		Interface: "lo",
		HTTPPort:  8081,
		RTSPPort:  8554,
		RTPPort:   8000,
		Timezone:  "UTC",
	}
}

func env(vars map[string]string) func(string) string {
	return func(name string) string { return vars[name] }
}

func withPassword() func(string) string {
	return env(map[string]string{"CAMS_ONVIF_PASSWORD": password})
}

// writeFile writes a configuration file and returns its path. The path holds
// nothing of the test's name: a row's name is its file, which errors must not
// seem to quote by echoing the path.
func writeFile(t *testing.T, content string) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "config")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Error(err)
		}
	})
	path := filepath.Join(dir, "cameras.json")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func load(t *testing.T, opts config.Options) *config.Config {
	t.Helper()
	cfg, err := config.Load(opts, withPassword())
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func names(cfg *config.Config) []string {
	var all []string
	for _, c := range cfg.Cameras {
		all = append(all, c.Name)
	}
	return all
}

// Every way of being refused: the flags, and the file when there is one.
type faulty struct {
	name string
	opts config.Options
	file string
	env  map[string]string // the password alone when nil
	want error

	// The source the message starts with: the value of one --camera, or the
	// file. Neither when the error is of no single one.
	flag     *string
	fromFile bool
	says     []string // looked for after the source, which echoes its input
}

// source is how the message of tc's error has to start.
func (tc faulty) source(opts config.Options) string {
	switch {
	case tc.flag != nil:
		return fmt.Sprintf("--camera %q: ", *tc.flag)
	case tc.fromFile:
		return fmt.Sprintf("--config %q: ", opts.File)
	}
	return ""
}

func with(change func(*config.Options)) config.Options {
	opts := options("a")
	change(&opts)
	return opts
}

func manyCameras(n int) []string {
	all := make([]string, n)
	for i := range all {
		all[i] = fmt.Sprintf("cam%d", i)
	}
	return all
}

func faultyRows() []faulty {
	const allowed = "letters, digits"
	long := strings.Repeat("a", 64)
	camera := func(value string, want error, says ...string) faulty {
		return faulty{
			name: "--camera " + value, opts: options(value), want: want,
			flag: &value, says: says,
		}
	}
	inFile := func(content string, want error, says ...string) faulty {
		return faulty{
			name: "file " + content, opts: options(), file: content, want: want,
			fromFile: true, says: says,
		}
	}
	profile := func(p string, want error, says ...string) faulty {
		return inFile(`{"cameras":[{"name":"porch","profiles":[`+p+`]}]}`, want,
			append(says, "porch")...)
	}
	advertise := func(host string) faulty {
		return faulty{
			name: "--advertise " + host,
			opts: with(func(o *config.Options) { o.Advertise = host }),
			want: config.ErrAdvertise, says: []string{"--advertise", "a host, not a port"},
		}
	}
	zone := func(name string) faulty {
		return faulty{
			name: "--timezone " + name,
			opts: with(func(o *config.Options) { o.Timezone = name }),
			want: config.ErrTimezone, says: []string{"--timezone", `"` + name + `"`},
		}
	}
	ports := func(name string, change func(*config.Options), says ...string) faulty {
		return faulty{name: name, opts: with(change), want: config.ErrPorts, says: says}
	}
	return []faulty{
		camera("lab,count=33", config.ErrTooManyCameras, "second process"),
		camera("lab,count=1000000000", config.ErrTooManyCameras, "second process"),
		{name: "33 cameras in all", opts: options(manyCameras(33)...),
			want: config.ErrTooManyCameras, says: []string{"second process"}},
		{name: "32 in the file and one more", opts: options("extra"),
			file: `{"cameras":[{"name":"lab","count":32}]}`,
			want: config.ErrTooManyCameras, says: []string{"second process"}},
		{name: "two groups in the file", opts: options(),
			file: `{"cameras":[{"name":"a","count":17},{"name":"b","count":17}]}`,
			want: config.ErrTooManyCameras},
		{name: "no camera", opts: options(), want: config.ErrNoCamera, says: []string{"--camera"}},
		{name: "a file with no camera", opts: options(), file: `{}`, want: config.ErrNoCamera},

		camera("lab,count=0", config.ErrBadCamera, "count"),
		camera("lab,count=-1", config.ErrBadCamera, "count"),
		camera("lab,count=two", config.ErrBadCamera, "count"),
		camera("lab,count=2,uuid=00000000-0000-4000-8000-000000000013",
			config.ErrBadCamera, "count", "uuid"),
		camera("lab,count=1,uuid=00000000-0000-4000-8000-000000000013",
			config.ErrBadCamera, "count", "uuid"),
		camera("lab,colour=red", config.ErrBadCamera, "colour"),
		camera("lab,name=other", config.ErrBadCamera, "name"),
		camera("lab,profiles=main", config.ErrBadCamera, "profiles"),
		camera("lab,clip=", config.ErrBadCamera, "clip"),
		camera("lab,events=", config.ErrBadCamera, "events"),
		camera("lab,audio=", config.ErrBadCamera, "audio"),
		camera("lab,uuid=", config.ErrBadCamera, "uuid"),
		camera("lab,count=", config.ErrBadCamera, "count"),
		camera("lab,uuid=1234", config.ErrBadCamera, "uuid", "1234"),
		camera("lab,uuid=1234", uuid.ErrInvalid),
		camera("lab,audio=opus", config.ErrBadCamera, `"opus"`, "pcmu"),
		camera("lab,audio=AAC", config.ErrBadCamera, `"AAC"`),
		camera("lab,clip=a,clip=b", config.ErrBadCamera, "clip", "twice"),
		camera("lab,", config.ErrBadCamera),
		camera("lab,,clip=a", config.ErrBadCamera),
		camera("lab,clip", config.ErrBadCamera, "clip"),
		camera("", config.ErrBadCamera),

		camera("Entrée garage", config.ErrBadName, "Entrée garage", allowed),
		camera("a/b", config.ErrBadName, allowed),
		camera(long, config.ErrBadName, allowed, "63"),
		camera(".hidden", config.ErrBadName, allowed),
		camera(long[:62]+",count=2", config.ErrBadName, allowed),

		{name: "one name twice", opts: options("a", "a"), want: config.ErrDuplicateName,
			flag: new("a"), says: []string{`"a"`}},
		{name: "a name of a group", opts: options("lab,count=2", "lab-2"),
			want: config.ErrDuplicateName, flag: new("lab-2"), says: []string{"lab-2"}},
		inFile(`{"cameras":[{"name":"a"},{"name":"a"}]}`, config.ErrDuplicateName, `"a"`),
		{name: "one UUID twice", want: config.ErrDuplicateUUID,
			says: []string{`"a"`, `"b"`},
			opts: options("a,uuid=ABCDEF00-0000-4000-8000-000000000013",
				"b,uuid=urn:uuid:abcdef00-0000-4000-8000-000000000013")},
		{name: "the UUID of another's name", want: config.ErrDuplicateUUID,
			opts: options("lab-1", "b,uuid=f81ada53-def8-5b53-9543-7d39c333e5eb",
				"lab-32,uuid=f81ada53-def8-5b53-9543-7d39c333e5eb")},

		{name: "the UUID of a file's camera, in another case", want: config.ErrDuplicateUUID,
			opts: options("b,uuid=ABCDEF00-0000-4000-8000-000000000013"),
			file: `{"cameras":[{"name":"a","uuid":"abcdef00-0000-4000-8000-000000000013"}]}`,
			says: []string{`"a"`, `"b"`}},

		inFile(`{"cameras":[{"name":"a"}],"colour":"red"}`, config.ErrBadFile, "colour"),
		inFile(`{"cameras":[{"name":"a","colour":"red"}]}`, config.ErrBadFile, "colour"),
		inFile(`{"cameras":[{"name":"a"}]} {}`, config.ErrBadFile),
		inFile(`{"cameras":[{"name":"a"}]} }`, config.ErrBadFile),
		inFile(" ", config.ErrBadFile),
		inFile(`[]`, config.ErrBadFile),
		inFile(`{"cameras":[{"name":"a","count":"2"}]}`, config.ErrBadFile, "count"),
		inFile(`{"cameras":[{"name":"a","clip":"`+strings.Repeat("x", 1<<20)+`"}]}`,
			config.ErrBadFile, "bytes"),
		{name: "no such file", want: config.ErrBadFile, fromFile: true,
			opts: with(func(o *config.Options) { o.File = "/no/such/file.json" })},
		{name: "no such file, the cause", want: fs.ErrNotExist,
			opts: with(func(o *config.Options) { o.File = "/no/such/file.json" })},

		inFile(`null`, config.ErrBadFile, "null"),
		inFile(" null\n", config.ErrBadFile, "null"),
		inFile(`{"cameras":[{"name":"front","audio":"aac"}],"cameras":[{"name":"back"}]}`,
			config.ErrBadFile, `"cameras"`, "twice"),
		inFile(`{"cameras":[{"name":"a","count":2,"clip":"x"}],"cameras":[{"name":"b"}]}`,
			config.ErrBadFile, `"cameras"`, "twice"),
		inFile(`{"cameras":[{"name":"a","clip":"x","clip":"y"}]}`,
			config.ErrBadFile, `"clip"`, "twice"),
		inFile(`{"cameras":[{"name":"a","profiles":[{"name":"m","codec":"h264",`+
			`"width":640,"height":360}],"profiles":[{"name":"n"}]}]}`,
			config.ErrBadFile, `"profiles"`, "twice"),
		inFile(`{"cameras":[{"name":"a","profiles":[{"name":"m","codec":"h264",`+
			`"width":640,"width":320,"height":360}]}]}`,
			config.ErrBadFile, `"width"`, "twice"),
		inFile(`{"cameras":[{"name":"a"}],"policies":{"mine":{},"mine":{}}}`,
			config.ErrBadFile, `"mine"`, "twice"),
		inFile(`{"cameras":[{"name":"a"}],"policies":{"mine":{"rate":1,"rate":2}}}`,
			config.ErrBadFile, `"rate"`, "twice"),
		inFile(`{"cameras":[{"name":"a"}],"policies":{"mine":{"activities":[{},{"at":1,"at":2}]}}}`,
			config.ErrBadFile, `"at"`, "twice"),
		inFile(`{"cameras":[{"name":"a"}],"clips":{"street":["x"],"street":["y"]}}`,
			config.ErrBadFile, `"street"`, "twice"),
		inFile(`{"cameras":[{"name":"a"}],"clips":{"street":["x"],"Street":["y"]}}`,
			config.ErrBadFile, `"Street"`, "twice"),
		inFile(`{"cameras":[{"name":"a"}],"Cameras":[{"name":"b"}]}`,
			config.ErrBadFile, `"Cameras"`, "twice"),
		// The long s folds to s, and encoding/json matches it to the field.
		inFile(`{"cameras":[{"name":"a"}],"cameraſ":[{"name":"b"}]}`,
			config.ErrBadFile, `"cameraſ"`, "twice"),

		inFile(`{"cameras":[{"name":"a","count":0}]}`, config.ErrBadCamera, "count"),
		inFile(`{"cameras":[{"name":"a","count":2,"uuid":"00000000-0000-4000-8000-000000000013"}]}`,
			config.ErrBadCamera, "count", "uuid"),
		inFile(`{"cameras":[{"name":"a","clip":""}]}`, config.ErrBadCamera, "clip"),
		inFile(`{"cameras":[{"name":"a","events":""}]}`, config.ErrBadCamera, "events"),
		inFile(`{"cameras":[{"name":"a","audio":""}]}`, config.ErrBadCamera, "audio"),
		inFile(`{"cameras":[{"name":"a","uuid":""}]}`, config.ErrBadCamera, "uuid"),
		inFile(`{"cameras":[{"name":"a","audio":"opus"}]}`, config.ErrBadCamera, `"opus"`),
		inFile(`{"cameras":[{"name":"a","profiles":[]}]}`, config.ErrBadCamera, "profiles"),
		inFile(`{"cameras":[{"clip":"bars"}]}`, config.ErrBadName),
		inFile(`{"cameras":[{"name":"a b"}]}`, config.ErrBadName, "a b", allowed),

		profile(`{"name":"a/b","codec":"h264","width":640,"height":360}`, config.ErrBadName,
			"a/b", allowed),
		profile(`{"codec":"h264","width":640,"height":360}`, config.ErrBadName, "profile"),
		profile(`{"name":"main","codec":"H264","width":640,"height":360}`, config.ErrBadCamera,
			"main", `"H264"`),
		profile(`{"name":"main","width":640,"height":360}`, config.ErrBadCamera, "main", "codec"),
		profile(`{"name":"main","codec":"h264","width":0,"height":360}`, config.ErrBadCamera,
			"main", "width"),
		profile(`{"name":"main","codec":"h264","width":640,"height":-1}`, config.ErrBadCamera,
			"main", "height"),
		profile(`{"name":"main","codec":"h264","width":640,"height":360},`+
			`{"name":"main","codec":"jpeg","width":640,"height":360}`, config.ErrBadCamera,
			"main", "twice"),

		ports("ONVIF past 65535", func(o *config.Options) {
			o.HTTPPort, o.Cameras = 65535, []string{"a", "b"}
		}, "--http-port"),
		ports("ONVIF over RTSP", func(o *config.Options) {
			o.HTTPPort, o.Cameras = 8550, []string{"lab,count=8"}
		}, "--http-port", "--rtsp-port"),
		ports("ONVIF over RTP", func(o *config.Options) { o.HTTPPort = 8000 }, "--rtp-port"),
		ports("ONVIF over RTCP", func(o *config.Options) { o.HTTPPort = 8001 }, "RTCP"),
		ports("no ONVIF port", func(o *config.Options) { o.HTTPPort = 0 }, "--http-port"),
		ports("ONVIF port too large", func(o *config.Options) { o.HTTPPort = 65536 },
			"--http-port"),
		ports("no RTSP port", func(o *config.Options) { o.RTSPPort = 0 }, "--rtsp-port"),
		ports("RTSP port too large", func(o *config.Options) { o.RTSPPort = 70000 },
			"--rtsp-port"),
		ports("no RTP port", func(o *config.Options) { o.RTPPort = 0 }, "--rtp-port"),
		ports("negative RTP port", func(o *config.Options) { o.RTPPort = -2 }, "--rtp-port"),
		ports("RTP port too large", func(o *config.Options) { o.RTPPort = 65536 }, "--rtp-port"),
		ports("odd RTP port", func(o *config.Options) { o.RTPPort = 8001 }, "--rtp-port", "even"),

		advertise("10.0.0.1:80"),
		advertise("cams.lan:80"),
		advertise("[fd00::1]:80"),
		advertise("[fd00::1]"),
		advertise("fe80::1%eth0"),
		advertise("http://cams.lan"),
		advertise("cams.lan/onvif"),
		advertise("cams lan"),
		advertise("10.0.0.256"),
		advertise("42"),
		advertise("cams..lan"),
		advertise("cams.lan."),
		advertise("é.lan"),
		advertise(long + ".lan"),
		advertise(strings.Repeat("abc.", 63) + "ab"),

		{name: "--interface empty", want: config.ErrInterface, says: []string{"--interface"},
			opts: with(func(o *config.Options) { o.Interface = "" })},
		zone("Mars"),
		zone(""),
		zone("Local"),
		zone("localtime"),
		zone("posixrules"),

		{name: "no password", opts: options("a"), env: map[string]string{},
			want: config.ErrNoPassword, says: []string{"CAMS_ONVIF_PASSWORD", "--insecure-no-auth"}},
		{name: "an empty password", opts: options("a"),
			env:  map[string]string{"CAMS_ONVIF_PASSWORD": ""},
			want: config.ErrNoPassword},
		{name: "a password, and no login", want: config.ErrUnusedPassword,
			opts: with(func(o *config.Options) { o.InsecureNoAuth = true }),
			says: []string{"--insecure-no-auth and CAMS_ONVIF_PASSWORD contradict each other",
				"unset the variable, or leave the flag out"}},
	}
}

func TestRefused(t *testing.T) {
	for _, tc := range faultyRows() {
		name := tc.name
		if len(name) > 100 {
			name = name[:100]
		}
		t.Run(name, func(t *testing.T) {
			opts := tc.opts
			if tc.file != "" {
				opts.File = writeFile(t, tc.file)
			}
			getenv := withPassword()
			if tc.env != nil {
				getenv = env(tc.env)
			}
			cfg, err := config.Load(opts, getenv)
			if !errors.Is(err, tc.want) {
				t.Fatalf("error %v, want %q", err, tc.want)
			}
			if cfg != nil {
				t.Error("a configuration with an error")
			}
			cause, ok := strings.CutPrefix(err.Error(), tc.source(opts))
			if !ok {
				t.Errorf("it says %q, want it to start with %q", err, tc.source(opts))
			}
			for _, part := range tc.says {
				if !strings.Contains(cause, part) {
					t.Errorf("it says %q, want %q after its source", err, part)
				}
			}
		})
	}
}

// No row of the refusals puts the password in what it says.
func TestPasswordInNoError(t *testing.T) {
	for _, tc := range faultyRows() {
		opts := tc.opts
		if tc.file != "" {
			opts.File = writeFile(t, tc.file)
		}
		getenv := env(map[string]string{"CAMS_ONVIF_USER": "admin", "CAMS_ONVIF_PASSWORD": password})
		// The rows that lack the password are accepted with it.
		if _, err := config.Load(opts, getenv); err != nil && strings.Contains(err.Error(), password) {
			t.Errorf("%.100s: the password is in %q", tc.name, err)
		}
	}
}

func TestGroup(t *testing.T) {
	cfg := load(t, options("lab,count=32,events=city-street"))
	if len(cfg.Cameras) != config.MaxCameras {
		t.Fatalf("%d cameras", len(cfg.Cameras))
	}
	for i, c := range cfg.Cameras {
		want := config.Camera{
			Name: fmt.Sprintf("lab-%d", i+1), UUID: c.UUID,
			Clip: "bars", Events: "city-street", HTTPPort: 8081 + i,
		}
		if !reflect.DeepEqual(c, want) {
			t.Errorf("camera %d is %+v, want %+v", i, c, want)
		}
	}
	if got := cfg.Cameras[0].UUID; got != "f81ada53-def8-5b53-9543-7d39c333e5eb" {
		t.Errorf("lab-1 is %s", got)
	}
	if got := cfg.Cameras[31].UUID; got != "36f91a20-1796-5992-b7d0-04a089366c41" {
		t.Errorf("lab-32 is %s", got)
	}
	// A larger count changes nothing of the first ones.
	eight := load(t, options("lab,count=8,events=city-street"))
	if !reflect.DeepEqual(eight.Cameras, cfg.Cameras[:8]) {
		t.Errorf("the first eight differ: %+v", eight.Cameras)
	}
}

func TestAccepted(t *testing.T) {
	long := strings.Repeat("a", 63)
	for _, tc := range []struct {
		name    string
		cameras []string
		want    []string
	}{
		{"count of one", []string{"lab,count=1"}, []string{"lab-1"}},
		{"63 characters", []string{long}, []string{long}},
		{"the characters of a name", []string{"0.a_B-"}, []string{"0.a_B-"}},
		{"32 in all", manyCameras(32), manyCameras(32)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := names(load(t, options(tc.cameras...))); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("cameras %q, want %q", got, tc.want)
			}
		})
	}
}

func TestKeys(t *testing.T) {
	cfg := load(t, options("porch,clip=test,events=steady,audio=pcma,"+
		"uuid=URN:UUID:ABCDEF00-0000-4000-8000-000000000013"))
	want := []config.Camera{{
		Name: "porch", UUID: "abcdef00-0000-4000-8000-000000000013",
		Clip: "test", Events: "steady", Audio: "pcma", HTTPPort: 8081,
	}}
	if !reflect.DeepEqual(cfg.Cameras, want) {
		t.Errorf("cameras %+v, want %+v", cfg.Cameras, want)
	}
}

func TestFileAndFlags(t *testing.T) {
	opts := options("lab-2,events=steady")
	opts.File = writeFile(t, `{"cameras":[{"name":"lab","count":3,"clip":"test","audio":"aac"}]}`)
	cfg := load(t, opts)
	want := []config.Camera{}
	for i, events := range []string{"quiet", "steady", "quiet"} {
		name := fmt.Sprintf("lab-%d", i+1)
		want = append(want, config.Camera{
			Name: name, UUID: uuid.V5(config.Namespace, name),
			Clip: "test", Events: events, Audio: "aac", HTTPPort: 8081 + i,
		})
	}
	if !reflect.DeepEqual(cfg.Cameras, want) {
		t.Errorf("cameras %+v, want %+v", cfg.Cameras, want)
	}
}

// A flag's uuid replaces the file's, whose one is then free for another.
func TestFlagReplacesUUID(t *testing.T) {
	const first = "00000000-0000-4000-8000-000000000001"
	const second = "00000000-0000-4000-8000-000000000002"
	opts := options("a,uuid="+second, "b,uuid="+first)
	opts.File = writeFile(t, `{"cameras":[{"name":"a","uuid":"`+first+`"}]}`)
	cfg := load(t, opts)
	if got, want := names(cfg), []string{"a", "b"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("cameras %q, want %q", got, want)
	}
	if a, b := cfg.Cameras[0].UUID, cfg.Cameras[1].UUID; a != second || b != first {
		t.Errorf("a is %s and b is %s", a, b)
	}
}

// A flag has no way to give profiles, so it takes none away.
func TestFlagKeepsProfiles(t *testing.T) {
	opts := options("porch,clip=test")
	opts.File = writeFile(t, `{"cameras":[{"name":"porch","clip":"street",
		"profiles":[{"name":"main","codec":"h264","width":640,"height":360}]}]}`)
	c := load(t, opts).Cameras[0]
	want := []config.Profile{{Name: "main", Codec: "h264", Width: 640, Height: 360}}
	if c.Clip != "test" || !reflect.DeepEqual(c.Profiles, want) {
		t.Errorf("porch is %+v", c)
	}
}

// Only a repeat within one object is refused: two objects may share a key, a
// value may read as a key, and one key may be written in any case. A number too
// large for a float64 is the business of whoever reads the policy.
func TestKeysNotRepeated(t *testing.T) {
	opts := options()
	opts.File = writeFile(t, `{
		"Cameras": [{"name": "a", "clip": "name"}, {"name": "b", "clip": "name"}],
		"clips": {"a": ["a", "a"]},
		"policies": {"a": {"rate": 1e400, "next": {"rate": 1}}, "b": {"rate": 1}}
	}`)
	if got, want := names(load(t, opts)), []string{"a", "b"}; !reflect.DeepEqual(got, want) {
		t.Errorf("cameras %q, want %q", got, want)
	}
}

// The file's cameras come first, then those only the flags have, in their order.
func TestOrder(t *testing.T) {
	opts := options("z", "b,clip=test2", "y")
	opts.File = writeFile(t, `{"cameras":[{"name":"c"},{"name":"b","events":"steady"}]}`)
	cfg := load(t, opts)
	if got, want := names(cfg), []string{"c", "b", "z", "y"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("cameras %q, want %q", got, want)
	}
	if b := cfg.Cameras[1]; b.Clip != "test2" || b.Events != "steady" || b.HTTPPort != 8082 {
		t.Errorf("b is %+v", b)
	}
}

// A group of flags over 32 cameras of the file adds none.
func TestFlagsOverAFullFile(t *testing.T) {
	opts := options("lab,count=32,events=steady")
	opts.File = writeFile(t, `{"cameras":[{"name":"lab","count":32}]}`)
	if cfg := load(t, opts); len(cfg.Cameras) != 32 || cfg.Cameras[31].Events != "steady" {
		t.Errorf("cameras %+v", cfg.Cameras)
	}
}

func TestFile(t *testing.T) {
	opts := options()
	opts.File = writeFile(t, `{
		"clips": {"street": ["/clips/720p.mp4", "/clips/360p.mp4"]},
		"policies": {"mine": {"activities": []}},
		"cameras": [{
			"name": "porch", "clip": "street", "events": "mine",
			"uuid": "00000000-0000-4000-8000-000000000013",
			"profiles": [{"name": "main", "codec": "h265", "width": 1280, "height": 720}]
		}]
	}`)
	cfg := load(t, opts)
	want := []config.Camera{{
		Name: "porch", UUID: "00000000-0000-4000-8000-000000000013",
		Clip: "street", Events: "mine", HTTPPort: 8081,
		Profiles: []config.Profile{{Name: "main", Codec: "h265", Width: 1280, Height: 720}},
	}}
	if !reflect.DeepEqual(cfg.Cameras, want) {
		t.Errorf("cameras %+v, want %+v", cfg.Cameras, want)
	}
	clips := map[string][]string{"street": {"/clips/720p.mp4", "/clips/360p.mp4"}}
	if !reflect.DeepEqual(cfg.Clips, clips) {
		t.Errorf("clips %q, want %q", cfg.Clips, clips)
	}
	// The policies stay as written, for scene to read.
	if got := string(cfg.Policies["mine"]); got != `{"activities": []}` {
		t.Errorf("policy %s", got)
	}
}

func TestSettings(t *testing.T) {
	opts := options("a")
	opts.Interface, opts.Timezone = "eth0", "Europe/Paris"
	opts.RTSPPort, opts.RTPPort = 9000, 9000 // TCP and UDP: one number is fine.
	cfg := load(t, opts)
	if cfg.Interface != "eth0" || cfg.Advertise != "" || cfg.RTSPPort != 9000 ||
		cfg.RTPPort != 9000 || cfg.Zone.String() != "Europe/Paris" || cfg.InsecureNoAuth {
		t.Errorf("configuration %+v", cfg)
	}
}

func TestPortLimits(t *testing.T) {
	opts := options("a")
	opts.HTTPPort, opts.RTSPPort, opts.RTPPort = 65533, 1, 65534
	if cfg := load(t, opts); cfg.Cameras[0].HTTPPort != 65533 {
		t.Errorf("port %d", cfg.Cameras[0].HTTPPort)
	}
	opts = options("a", "b")
	opts.HTTPPort = 65534
	if cfg := load(t, opts); cfg.Cameras[1].HTTPPort != 65535 {
		t.Errorf("port %d", cfg.Cameras[1].HTTPPort)
	}
}

func TestAdvertise(t *testing.T) {
	for _, host := range []string{
		"10.0.0.1", "fd00::1", "::ffff:10.0.0.1", "cams.lan", "cams", "a_b-c.1.lan",
		strings.Repeat("a", 63) + ".lan",
		strings.Repeat("abc.", 63) + "a",
	} {
		t.Run(host, func(t *testing.T) {
			opts := options("a")
			opts.Advertise = host
			if got := load(t, opts).Advertise; got != host {
				t.Errorf("advertise %q", got)
			}
		})
	}
}

// A login that no camera would take is refused here, by the name of its variable.
func TestBadCredentials(t *testing.T) {
	long := strings.Repeat("a", 128)
	for _, tc := range []struct {
		name, user, password string
		want                 error
		says                 string // how it starts
	}{
		{"a user too long", long[:65], password, camera.ErrLongName, "CAMS_ONVIF_USER: "},
		{"a user that is not allowed", "a\x00", password, camera.ErrBadSetting, "CAMS_ONVIF_USER: "},
		{"a password too long", "", long + "b", camera.ErrLongPassword, "CAMS_ONVIF_PASSWORD: "},
		{"both as long as they may be", long[:64], long, nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := config.Load(options("a"), env(map[string]string{"CAMS_ONVIF_USER": tc.user, "CAMS_ONVIF_PASSWORD": tc.password}))
			if !errors.Is(err, tc.want) {
				t.Fatalf("error %v, want %v", err, tc.want)
			}
			if err != nil && (!strings.HasPrefix(err.Error(), tc.says) || strings.Contains(err.Error(), tc.password)) {
				t.Errorf("it says %q, want it to start with %q, and no password", err, tc.says)
			}
		})
	}
}

func TestCredentials(t *testing.T) {
	for _, tc := range []struct {
		name     string
		insecure bool
		env      map[string]string
		user     string
		password string
	}{
		{"no user", false, map[string]string{"CAMS_ONVIF_PASSWORD": password}, "admin", password},
		{"a user", false,
			map[string]string{"CAMS_ONVIF_USER": "lab", "CAMS_ONVIF_PASSWORD": password},
			"lab", password},
		{"no password asked for", true, nil, "admin", ""},
		{"an empty password, and none asked for", true,
			map[string]string{"CAMS_ONVIF_PASSWORD": ""}, "admin", ""},
		// It is no secret, and says nothing of a login.
		{"a user, and no password asked for", true,
			map[string]string{"CAMS_ONVIF_USER": "lab"}, "lab", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := options("a")
			opts.InsecureNoAuth = tc.insecure
			cfg, err := config.Load(opts, env(tc.env))
			if err != nil {
				t.Fatal(err)
			}
			if cfg.User != tc.user || cfg.Password != tc.password ||
				cfg.InsecureNoAuth != tc.insecure {
				t.Errorf("user %q, password %q, insecure %t",
					cfg.User, cfg.Password, cfg.InsecureNoAuth)
			}
		})
	}
}
