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
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/bluenviron/gortsplib/v5"
	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"
	"github.com/ontavu/cams-go-utils/utils"
	"github.com/ontavu/cams-mock/internal/config"
	"github.com/ontavu/onvif/v2/networking"
	"github.com/ontavu/onvif/v2/sdk"
	"github.com/pion/rtp"
)

const (
	user     = "admin"
	password = "Pa55word-that-nothing-else-has"

	// patience is how long a test waits for what has to come.
	patience = 20 * time.Second

	// asMain has the test binary be cams-mock itself, when it is set in its environment.
	asMain = "CAMS_MOCK_TEST_AS_MAIN"
)

// logged is what the program logs, a line of JSON for each entry, at any level, and what the
// libraries print by the standard logger.
var logged text

func TestMain(m *testing.M) {
	if os.Getenv(asMain) != "" {
		main() // which exits
	}
	utils.Logger = utils.Logger.Output(&logged)
	log.SetOutput(&logged)
	sdk.Logger = sdk.Logger.Output(io.Discard) // what a camera does not have
	os.Exit(m.Run())
}

// text is what is written to it, by any goroutine.
type text struct {
	mu   sync.Mutex
	text bytes.Buffer
}

func (l *text) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.Write(p)
}

func (l *text) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.String()
}

// take empties it, and gives what was there.
func (l *text) take() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	defer l.text.Reset()
	return l.text.String()
}

// warnings are the entries of the log at warn, without their time, that take removes with
// all the others.
func warnings(t testing.TB) (all []string) {
	t.Helper()
	for line := range strings.Lines(logged.take()) {
		entry := map[string]any{}
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("log line %q: %v", line, err)
		}
		if entry["level"] != "warn" {
			continue
		}
		delete(entry, "level")
		delete(entry, "time")
		all = append(all, fmt.Sprint(entry))
	}
	return all
}

// configure is the configuration of `serve` for these cameras, as --camera has them, with
// that file, in JSON, unless it is empty. Its ports are given by draw.
func configure(t testing.TB, file string, cameras ...string) *config.Config {
	t.Helper()
	opts := config.Options{Cameras: cameras, Interface: "lo", HTTPPort: 8081, RTSPPort: 8554, RTPPort: 8000, Timezone: "UTC"}
	if file != "" {
		opts.File = filepath.Join(t.TempDir(), "cams.json")
		if err := os.WriteFile(opts.File, []byte(file), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cfg, err := config.Load(opts, func(name string) string {
		return map[string]string{"CAMS_ONVIF_USER": user, "CAMS_ONVIF_PASSWORD": password}[name]
	})
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// draws is how often a test tries other ports when one is taken: other tests run on the
// machine at the same time.
const draws = 10

// draw gives ports to a configuration. They are below those that the system gives to
// whoever asks for any, of which clients and other tests take many.
func draw(cfg *config.Config) {
	first := 10_000 + 2*rand.IntN(10_000)
	for i := range cfg.Cameras {
		cfg.Cameras[i].HTTPPort = first + i
	}
	cfg.RTSPPort = first + config.MaxCameras
	cfg.RTPPort = cfg.RTSPPort + 2
}

// port is one that run listens on.
type port struct {
	network string
	number  int
}

func (p port) address() string { return net.JoinHostPort("127.0.0.1", strconv.Itoa(p.number)) }

// take listens on a port, until free is called.
func (p port) take() (free func() error, err error) {
	if p.network == "udp" {
		c, err := net.ListenPacket(p.network, p.address())
		if err != nil {
			return nil, err
		}
		return c.Close, nil
	}
	c, err := net.Listen(p.network, p.address())
	if err != nil {
		return nil, err
	}
	return c.Close, nil
}

// portsOf are the ports of a configuration: those of the web, that of RTSP, that of RTP and
// that of RTCP.
func portsOf(cfg *config.Config) (all []port) {
	for _, c := range cfg.Cameras {
		all = append(all, port{"tcp", c.HTTPPort})
	}
	return append(all, port{"tcp", cfg.RTSPPort}, port{"udp", cfg.RTPPort}, port{"udp", cfg.RTPPort + 1})
}

// allFree fails the test unless a configuration's ports are all free, but for those that are
// given. Another run on this machine may have one for a moment: it is tried again for a while.
func allFree(t testing.TB, cfg *config.Config, but ...port) {
	t.Helper()
	for _, p := range portsOf(cfg) {
		if slices.Contains(but, p) {
			continue
		}
		free, err := p.take()
		for end := time.Now().Add(patience); err != nil && time.Now().Before(end); free, err = p.take() {
			time.Sleep(time.Millisecond)
		}
		if err != nil {
			t.Errorf("a port is not free again: %v", err)
			continue
		}
		if err := free(); err != nil {
			t.Error(err)
		}
	}
}

// eventually waits until a condition is true.
func eventually(t testing.TB, what string, condition func() bool) {
	t.Helper()
	for end := time.Now().Add(patience); !condition(); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("not after %v: %s", patience, what)
		}
	}
}

// noneLeft fails the test unless there are no more goroutines than there were before.
func noneLeft(t testing.TB, before int) {
	t.Helper()
	for end := time.Now().Add(patience); runtime.NumGoroutine() > before; time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			stacks := make([]byte, 1<<20)
			t.Fatalf("%d goroutines are left, there were %d before:\n%s", runtime.NumGoroutine(), before,
				stacks[:runtime.Stack(stacks, true)])
		}
	}
}

// running is a run that has written its lines.
type running struct {
	cfg    *config.Config
	lines  []string
	stop   context.CancelFunc
	ended  chan error // what run gives, once
	before int        // the goroutines there were
}

// needsLinux skips a test elsewhere.
func needsLinux(t testing.TB, why string) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("needs Linux: " + why)
	}
}

// player is run, or what a test has in its place.
type player func(context.Context, *config.Config, io.Writer) error

// launch runs a configuration, on ports that are free, and waits for its lines.
func launch(t testing.TB, cfg *config.Config) *running {
	t.Helper()
	return launchBy(t, cfg, run)
}

// serveDebug is `cams-mock serve --debug` for a configuration that has one camera, the
// login of the tests, and nothing else but its ports.
func serveDebug(ctx context.Context, cfg *config.Config, out io.Writer) error {
	cmd := newCommand()
	cmd.SetArgs([]string{"serve", "--debug", "--camera", cfg.Cameras[0].Name, "--http-port", strconv.Itoa(cfg.Cameras[0].HTTPPort),
		"--rtsp-port", strconv.Itoa(cfg.RTSPPort), "--rtp-port", strconv.Itoa(cfg.RTPPort)})
	cmd.SetOut(out)
	cmd.SetErr(&logged)
	return cmd.ExecuteContext(ctx)
}

// launchBy is launch, by run or by what calls it.
func launchBy(t testing.TB, cfg *config.Config, run player) *running {
	t.Helper()
	r := &running{cfg: cfg, before: runtime.NumGoroutine()}
	for range draws {
		draw(cfg)
		var ctx context.Context
		ctx, r.stop = context.WithCancel(context.Background())
		t.Cleanup(r.stop)
		r.ended = make(chan error, 1)
		var out text
		go func() { r.ended <- run(ctx, cfg, &out) }()
		for end := time.Now().Add(patience); ; time.Sleep(time.Millisecond) {
			if r.lines = strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n"); len(r.lines) == len(cfg.Cameras) && r.lines[0] != "" {
				return r
			}
			if len(r.ended) > 0 {
				break
			}
			if time.Now().After(end) {
				t.Fatalf("after %v the output is %q", patience, out.String())
			}
		}
		if err := <-r.ended; !errors.Is(err, syscall.EADDRINUSE) {
			t.Fatalf("run gives %v", err)
		}
		noneLeft(t, r.before)
	}
	t.Fatalf("one of the ports was taken, %d times", draws)
	return nil
}

// end waits for run to end, and gives what it gives.
func (r *running) end(t testing.TB) error {
	t.Helper()
	select {
	case err := <-r.ended:
		return err
	case <-time.After(patience):
		t.Fatalf("run goes on after %v", patience)
		return nil
	}
}

// start plays the cameras of a configuration, on ports that are free and that it is given,
// and returns the ONVIF address of each, in order. At the end of the test it has run stop,
// and checks that it does, without an error, and leaves no goroutine.
func start(t testing.TB, cfg *config.Config) (addresses []string) {
	t.Helper()
	return startBy(t, cfg, run)
}

// startBy is start, by run or by what calls it.
func startBy(t testing.TB, cfg *config.Config, run player) (addresses []string) {
	t.Helper()
	return launchBy(t, cfg, run).untilTheEnd(t)
}

// untilTheEnd is what start does with a run.
func (r *running) untilTheEnd(t testing.TB) (addresses []string) {
	t.Helper()
	t.Cleanup(func() {
		r.stop()
		if err := r.end(t); err != nil {
			t.Errorf("run, told to stop, gives %v", err)
		}
		noneLeft(t, r.before)
	})
	for _, line := range r.lines {
		addresses = append(addresses, strings.Fields(line)[2])
	}
	return addresses
}

// process is cams-mock in a process of its own, which is this test binary.
type process struct {
	*exec.Cmd
	cfg   *config.Config
	lines []string
	logs  text
}

// launchSelf starts `cams-mock serve` for what --camera has, on ports that are free, and waits
// for its lines. The process ends with the test at the latest.
func launchSelf(t testing.TB, camera string) *process {
	t.Helper()
	cfg := configure(t, "", camera)
	for range draws {
		draw(cfg)
		p := &process{cfg: cfg, Cmd: exec.Command(os.Args[0], "serve", "--camera", camera, "--http-port", strconv.Itoa(cfg.Cameras[0].HTTPPort),
			"--rtsp-port", strconv.Itoa(cfg.RTSPPort), "--rtp-port", strconv.Itoa(cfg.RTPPort))}
		p.Env = append(os.Environ(), asMain+"=1", "CAMS_ONVIF_USER="+user, "CAMS_ONVIF_PASSWORD="+password)
		p.Stderr = &p.logs
		out, err := p.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := startSelf(t, p.Cmd); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { // a test that fails leaves no process behind
			if p.ProcessState == nil {
				t.Logf("the process is killed: %v, %v", p.Process.Kill(), p.Wait())
			}
		})
		// Until its lines are there, or its end.
		for lines := bufio.NewScanner(out); len(p.lines) < len(cfg.Cameras) && lines.Scan(); {
			p.lines = append(p.lines, lines.Text())
		}
		if len(p.lines) == len(cfg.Cameras) {
			return p
		}
		if err := p.Wait(); err == nil || !strings.Contains(p.logs.String(), "address already in use") {
			t.Fatalf("it ends with %v, and says %s", err, p.logs.String())
		}
	}
	t.Fatalf("one of the ports was taken, %d times", draws)
	return nil
}

// stop tells the process to stop, and waits until it has.
func (p *process) stop(t testing.TB) {
	t.Helper()
	if err := p.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := p.Wait(); err != nil {
		t.Errorf("after SIGTERM: %v", err)
	}
}

// client is a client of ONVIF that has logged in.
type client struct {
	*sdk.ProfileS
	calls *networking.Client // for the operations that ProfileS has not
}

// login connects a client to a camera, until the end of the test.
func login(t testing.TB, address, password string) (client, error) {
	t.Helper()
	at, err := url.Parse(address)
	if err != nil {
		t.Fatal(err)
	}
	transport := new(http.Transport)
	t.Cleanup(transport.CloseIdleConnections)
	calls, err := networking.NewClient(networking.ClientInfo{Xaddr: at.Host}, &http.Client{Transport: transport, Timeout: patience})
	if err != nil {
		t.Fatal(err)
	}
	appliance, err := sdk.WrapClient(t.Context(), calls, networking.ClientAuth{Username: user, Password: password})
	if err != nil {
		return client{}, err
	}
	profile, _ := appliance.ProfileS()
	return client{profile, calls}, nil
}

func connect(t testing.TB, address string) client {
	t.Helper()
	c, err := login(t, address, password)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// streamURL is the RTSP address of a profile, with no login in it.
func streamURL(cfg *config.Config, camera, profile string) string {
	return "rtsp://" + port{"tcp", cfg.RTSPPort}.address() + "/" + camera + "/" + profile
}

// tunnelURL is the address of a profile for RTSP through HTTP, on the port of the web of a
// camera, by its number.
func tunnelURL(cfg *config.Config, camera int, profile string) string {
	c := cfg.Cameras[camera]
	return "http://" + port{"tcp", c.HTTPPort}.address() + "/" + c.Name + "/" + profile
}

// viewer plays a stream.
type viewer struct {
	*gortsplib.Client
	format    format.Format    // of its pictures
	packets   chan *rtp.Packet // of its pictures
	sound     format.Format    // nil without sound
	sounds    chan *rtp.Packet
	documents chan string  // of its metadata, each whole
	lost      atomic.Int64 // the packets that have not come, of all its tracks
}

// watch plays a stream, all of its tracks, until the test ends. Its address may be one for
// RTSP through HTTP, which has no scheme of its own.
func watch(t testing.TB, address, password string, protocol gortsplib.Protocol) (*viewer, error) {
	t.Helper()
	var tunnel gortsplib.Tunnel
	if rest, ok := strings.CutPrefix(address, "http://"); ok {
		tunnel, address = gortsplib.TunnelHTTP, "rtsp://"+rest
	}
	u, err := base.ParseURL(address)
	if err != nil {
		t.Fatal(err)
	}
	u.User = url.UserPassword(user, password)
	v := &viewer{
		Client:    &gortsplib.Client{Scheme: u.Scheme, Host: u.Host, Protocol: &protocol, Tunnel: tunnel},
		packets:   make(chan *rtp.Packet, 1<<10),
		sounds:    make(chan *rtp.Packet, 1<<10),
		documents: make(chan string, 1<<10),
	}
	if err := v.Start(); err != nil {
		return nil, err
	}
	t.Cleanup(v.Close)
	desc, _, err := v.Describe(u)
	if err != nil {
		return nil, fmt.Errorf("DESCRIBE: %w", err)
	}
	if err := v.SetupAll(desc.BaseURL, desc.Medias); err != nil {
		return nil, fmt.Errorf("SETUP: %w", err)
	}
	v.format = desc.Medias[0].Formats[0]
	for i, m := range desc.Medias {
		if m.Type == description.MediaTypeAudio {
			v.sound = m.Formats[0]
		}
		var last *rtp.Packet
		var document []byte
		v.OnPacketRTP(m, m.Formats[0], func(p *rtp.Packet) {
			if last != nil {
				v.lost.Add(int64(p.SequenceNumber - last.SequenceNumber - 1))
			}
			last = p
			switch {
			case i == 0:
				select {
				case v.packets <- p:
				default: // the test has seen enough
				}
			case m.Type == description.MediaTypeAudio:
				select {
				case v.sounds <- p:
				default:
				}
			case m.Type == description.MediaTypeApplication:
				if document = append(document, p.Payload...); !p.Marker {
					return
				}
				if bytes.HasPrefix(document, []byte("<?xml ")) { // the session may begin in the middle of one
					select {
					case v.documents <- string(document):
					default:
					}
				}
				document = nil
			}
		})
	}
	if _, err := v.Play(nil); err != nil {
		return nil, fmt.Errorf("PLAY: %w", err)
	}
	return v, nil
}

// view is a viewer by TCP.
func view(t testing.TB, address string) *viewer {
	t.Helper()
	v, err := watch(t, address, password, gortsplib.ProtocolTCP)
	if err != nil {
		t.Fatalf("%s: %v", address, err)
	}
	return v
}

func (v *viewer) next(t testing.TB) *rtp.Packet {
	t.Helper()
	select {
	case p := <-v.packets:
		return p
	case <-time.After(patience):
		t.Fatalf("no packet in %v", patience)
		return nil
	}
}

// keyFrame waits for a whole key frame of H.264, and gives its time, as RTP has it.
func (v *viewer) keyFrame(t testing.TB) (at uint32) {
	t.Helper()
	pictures, err := v.format.(*format.H264).CreateDecoder()
	if err != nil {
		t.Fatal(err)
	}
	for {
		// A picture that is not whole gives an error, as one that the viewer came in.
		p := v.next(t)
		if units, err := pictures.Decode(p); err == nil && h264.IsRandomAccess(units) {
			return p.Timestamp
		}
	}
}
