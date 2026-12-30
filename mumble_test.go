package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"layeh.com/gumble/gumble"
	"layeh.com/gumble/gumbleutil"
)

func TestInvitePrivacy(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, bad := range []string{"http://spotify.link/example", "https://spotify.link@evil.example/test", "https://spotify.link.evil.example/test"} {
		if share(bad) == nil {
			t.Errorf("accepted %s", bad)
		}
	}
	if err := save("jam.json", jam{"https://spotify.link/expired", time.Now().Add(-time.Minute)}); err != nil {
		t.Fatal(err)
	}
	msg, err := answer(t.Context(), "!jam")
	if err != nil || !strings.Contains(msg, "No Spotify Jam") {
		t.Fatalf("expired !jam: %q, %v", msg, err)
	}
	for _, cmd := range []string{"!np", "!queue"} {
		msg, err := answer(t.Context(), cmd)
		if err != nil || !strings.Contains(msg, "Nothing playing") {
			t.Fatalf("inactive %s: %q, %v", cmd, msg, err)
		}
	}
}

func TestSoloistArgs(t *testing.T) {
	t.Setenv("SPOTIFY_DEVICE_NAME", "")
	t.Setenv("SPOTIFY_INITIAL_VOLUME", "")
	t.Setenv("SPOTIFY_VOLUME_NORMALIZATION", "")
	if got := speakerName(""); got != "JamBot" {
		t.Fatalf("speakerName empty: %q", got)
	}
	if got := speakerName("MusicBot"); got != "MusicBot" {
		t.Fatalf("speakerName fallback: %q", got)
	}
	t.Setenv("SPOTIFY_DEVICE_NAME", "Living Room")
	if got := speakerName("MusicBot"); got != "Living Room" {
		t.Fatalf("speakerName override: %q", got)
	}

	args, err := soloistArgs("JamBot", speakerSink, "/tmp/data", "/tmp/cache")
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(args, " ")
	for _, want := range []string{
		"--device-name JamBot",
		"--audio-device " + speakerSink,
		"--data-dir /tmp/data",
		"--cache-dir /tmp/cache",
		"--ws 127.0.0.1:0",
		"--integrator-name " + name,
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %q in %q", want, joined)
		}
	}

	t.Setenv("SPOTIFY_INITIAL_VOLUME", "75")
	t.Setenv("SPOTIFY_VOLUME_NORMALIZATION", "normal")
	args, err = soloistArgs("JamBot", speakerSink, "/tmp/data", "/tmp/cache")
	if err != nil {
		t.Fatal(err)
	}
	joined = strings.Join(args, " ")
	if !strings.Contains(joined, "--initial-volume 75") || !strings.Contains(joined, "--volume-normalization normal") {
		t.Fatalf("missing optional flags in %q", joined)
	}

	t.Setenv("SPOTIFY_INITIAL_VOLUME", "150")
	if _, err := soloistArgs("JamBot", speakerSink, "/tmp/data", "/tmp/cache"); err == nil {
		t.Fatal("expected invalid volume error")
	}
	t.Setenv("SPOTIFY_INITIAL_VOLUME", "")
	t.Setenv("SPOTIFY_VOLUME_NORMALIZATION", "max")
	if _, err := soloistArgs("JamBot", speakerSink, "/tmp/data", "/tmp/cache"); err == nil {
		t.Fatal("expected invalid normalization error")
	}
}

func TestParseProcTCPZeroConfPort(t *testing.T) {
	table := `  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode
   0: 0100007F:A2DF 00000000:0000 0A 00000000:00000000 00:00000000 00000000  1000        0 1001 1 0 100 0 0 10 0
   1: 00000000:DF09 00000000:0000 0A 00000000:00000000 00:00000000 00000000  1000        0 1002 1 0 100 0 0 10 0
`
	port := parseProcTCPZeroConfPort(table, map[string]struct{}{"1001": {}, "1002": {}})
	if port != 0xDF09 {
		t.Fatalf("got port %d, want %d", port, 0xDF09)
	}
}

func writeWSServerText(conn net.Conn, payload any) error {
	b, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	var hdr []byte
	hdr = append(hdr, 0x81)
	switch {
	case len(b) < 126:
		hdr = append(hdr, byte(len(b)))
	case len(b) <= 0xffff:
		hdr = append(hdr, 126, byte(len(b)>>8), byte(len(b)))
	default:
		return fmt.Errorf("payload too large")
	}
	if _, err := conn.Write(hdr); err != nil {
		return err
	}
	_, err = conn.Write(b)
	return err
}

func readWSClientText(r *bufio.Reader) ([]byte, error) {
	var hdr [2]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	ln := int(hdr[1] & 0x7f)
	if ln == 126 {
		var ext [2]byte
		if _, err := io.ReadFull(r, ext[:]); err != nil {
			return nil, err
		}
		ln = int(binary.BigEndian.Uint16(ext[:]))
	}
	var mask [4]byte
	if hdr[1]&0x80 != 0 {
		if _, err := io.ReadFull(r, mask[:]); err != nil {
			return nil, err
		}
	}
	buf := make([]byte, ln)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, err
	}
	if hdr[1]&0x80 != 0 {
		for i := range buf {
			buf[i] ^= mask[i%4]
		}
	}
	return buf, nil
}

func startMockSoloistWS(t *testing.T, onConn func(conn net.Conn, r *bufio.Reader)) (string, int) {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				r := bufio.NewReader(c)
				req, err := http.ReadRequest(r)
				if err != nil {
					return
				}
				key := req.Header.Get("Sec-WebSocket-Key")
				sum := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
				accept := base64.StdEncoding.EncodeToString(sum[:])
				fmt.Fprintf(c, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", accept)
				onConn(c, r)
			}(conn)
		}
	}()
	addr := ln.Addr().(*net.TCPAddr)
	return addr.IP.String(), addr.Port
}

func TestSoloistWebSocketPlayback(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	if err := os.MkdirAll(soloistDir, 0700); err != nil {
		t.Fatal(err)
	}

	var active bool
	var status string
	var upcoming []map[string]any
	host, port := startMockSoloistWS(t, func(conn net.Conn, r *bufio.Reader) {
		_ = writeWSServerText(conn, map[string]any{
			"type":        "auth_state",
			"logged_in":   true,
			"is_active":   active,
			"device_name": "JamBot",
		})
		if !active {
			return
		}
		raw, err := readWSClientText(r)
		if err != nil {
			return
		}
		var cmd struct {
			Command string `json:"command"`
		}
		if json.Unmarshal(raw, &cmd) != nil {
			return
		}
		switch cmd.Command {
		case "get_state":
			_ = writeWSServerText(conn, map[string]any{
				"type":      "playback_state",
				"status":    status,
				"is_active": true,
				"item": map[string]any{
					"uri":         "spotify:track:2JRo0gjbX4GrCqBYdRohoo",
					"entity_type": "track",
					"decorations": map[string]any{
						"identity": map[string]any{"name": "Never Gonna Give You Up"},
						"creators": []map[string]any{{
							"entity": map[string]any{
								"decorations": map[string]any{
									"identity": map[string]any{"name": "Rick Astley"},
								},
							},
						}},
					},
				},
			})
		case "get_queue":
			_ = writeWSServerText(conn, map[string]any{
				"type":     "queue_changed",
				"upcoming": upcoming,
			})
		}
	})
	if err := os.WriteFile(filepath.Join(soloistDir, "ws.addr"), []byte(host+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(soloistDir, "ws.port"), []byte(strconv.Itoa(port)+"\n"), 0600); err != nil {
		t.Fatal(err)
	}

	// Inactive speaker must not report private listening from other devices.
	active = false
	for _, cmd := range []string{"!np", "!queue"} {
		msg, err := answer(t.Context(), cmd)
		if err != nil || msg != "Nothing playing on Spotify." {
			t.Fatalf("inactive %s: %q, %v", cmd, msg, err)
		}
	}

	// Active playing speaker reports current track and upcoming queue.
	active = true
	status = "playing"
	upcoming = []map[string]any{{
		"uid":    "1",
		"source": "queue",
		"item": map[string]any{
			"uri":         "spotify:track:4ziqqoW1o3P5EhNqK6CPb1",
			"entity_type": "track",
			"decorations": map[string]any{
				"identity": map[string]any{"name": "Next Track"},
				"creators": []map[string]any{{
					"entity": map[string]any{
						"decorations": map[string]any{
							"identity": map[string]any{"name": "Next Artist"},
						},
					},
				}},
			},
		},
	}}

	np, err := answer(t.Context(), "!np")
	if err != nil || !strings.Contains(np, "https://open.spotify.com/track/2JRo0gjbX4GrCqBYdRohoo") || !strings.Contains(np, "Never Gonna Give You Up — Rick Astley") {
		t.Fatalf("!np: %q, %v", np, err)
	}
	q, err := answer(t.Context(), "!queue")
	if err != nil || !strings.Contains(q, "1. ") || !strings.Contains(q, "Next Track — Next Artist") {
		t.Fatalf("!queue: %q, %v", q, err)
	}

	status = "paused"
	np, err = answer(t.Context(), "!np")
	if err != nil || np != "Nothing playing on Spotify." {
		t.Fatalf("paused !np: %q, %v", np, err)
	}

	upcoming = nil
	q, err = answer(t.Context(), "!queue")
	if err != nil || q != "Spotify queue is empty." {
		t.Fatalf("empty !queue: %q, %v", q, err)
	}
}

func TestSoloistSupervision(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(dir, "cache"))

	argsFile := filepath.Join(dir, "args.txt")
	termFile := filepath.Join(dir, "term.txt")
	fakeBin := filepath.Join(dir, "fake-soloist")
	script := fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$@" > %q
sleep 30 &
pid=$!
trap 'echo term > %q; kill "$pid" 2>/dev/null; exit 0' TERM
wait "$pid"
`, argsFile, termFile)
	if err := os.WriteFile(fakeBin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SOLOIST_BIN", fakeBin)
	t.Setenv("SPOTIFY_SPEAKER", "")

	// Without credentials/api_key, runSoloist exits immediately without spawning.
	runSoloist(t.Context(), nil, speakerSink, "JamBot")
	if _, err := os.Stat(argsFile); err == nil {
		t.Fatal("launched soloist without configured API key")
	}

	// Create dummy credentials/api_key and verify launch + graceful SIGTERM shutdown.
	credDir := filepath.Join(dir, soloistDir, "credentials")
	if err := os.MkdirAll(credDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(credDir, "api_key"), []byte("dummy"), 0600); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		runSoloist(ctx, nil, speakerSink, "JamBot")
	}()
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, err := os.Stat(argsFile); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("fake soloist did not start")
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(4 * time.Second):
		t.Fatal("runSoloist did not exit after cancel")
	}
	rawArgs, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	gotArgs := string(rawArgs)
	for _, want := range []string{"--device-name\nJamBot", "--audio-device\n" + speakerSink, "--ws\n127.0.0.1:0"} {
		if !strings.Contains(gotArgs, want) {
			t.Fatalf("missing %q in soloist args:\n%s", want, gotArgs)
		}
	}
	if _, err := os.Stat(termFile); err != nil {
		t.Fatalf("soloist did not receive SIGTERM: %v", err)
	}

	// Exit code 10 (expired 90-day build) must stop supervision immediately.
	expiredBin := filepath.Join(dir, "expired-soloist")
	if err := os.WriteFile(expiredBin, []byte("#!/bin/sh\nexit 10\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SOLOIST_BIN", expiredBin)
	done = make(chan struct{})
	go func() {
		defer close(done)
		runSoloist(t.Context(), nil, speakerSink, "JamBot")
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("runSoloist did not stop on expired build exit code 10")
	}
}

type audioProbe chan gumble.AudioBuffer

func (p audioProbe) OnAudioStream(e *gumble.AudioStreamEvent) {
	go func() {
		for frame := range e.C {
			select {
			case p <- frame.AudioBuffer:
			default:
			}
		}
	}()
}

func checkOutput(t *testing.T, bus *audioBus, probe audioProbe) {
	t.Helper()
	// A short left-only 44.1 kHz float32 test signal (matching Spotify Soloist's
	// PipeWire output format) must survive resampling, Opus encoding, transport
	// and decoding without collapsing to mono.
	tone := make([]byte, 22050*8)
	for i := range 22050 {
		sample := float32(0.4 * math.Sin(2*math.Pi*500*float64(i)/44100))
		binary.NativeEndian.PutUint32(tone[8*i:], math.Float32bits(sample))
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "pw-play", "--target", speakerSink, "--rate=44100", "--channels=2", "--format=f32", "-")
	cmd.Env = bus.env
	cmd.Stdin = bytes.NewReader(tone)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	for {
		select {
		case frame := <-probe:
			var left, right float64
			for i := 0; i < len(frame); i += 2 {
				left += math.Abs(float64(frame[i]))
				right += math.Abs(float64(frame[i+1]))
			}
			if left > 1000000 && left > right*4 {
				return
			}
		case <-ctx.Done():
			t.Fatal("listener received no distinct left channel")
		}
	}
}

func TestLocalMumble(t *testing.T) {
	testMumble(t, "127.0.0.1")
}

func TestConfiguredMumble(t *testing.T) {
	// A separate address makes ignoring MUMBLE_HOST fail without external traffic.
	testMumble(t, "127.0.0.2")
}

// Exercise actual TLS login, private replies, and private headless PipeWire -> Mumble stereo streaming.
func testMumble(t *testing.T, host string) {
	t.Helper()
	bin, err := exec.LookPath("mumble-server")
	if err != nil {
		t.Skip("local integration requires mumble-server")
	}
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	ln, err := net.Listen("tcp4", net.JoinHostPort(host, "0"))
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	addr := ln.Addr().String()
	ln.Close()
	t.Setenv("MUMBLE_HOST", "")
	t.Setenv("MUMBLE_CERT_SHA256", "")
	t.Setenv("MUMBLE_PORT", strconv.Itoa(port))
	t.Setenv("MUMBLE_PASSWORD", "test-only")
	t.Setenv("MUMBLE_USERNAME", "JamBot")
	t.Setenv("MUMBLE_CHANNEL", "/")
	ini := fmt.Sprintf("host=%s\nport=%d\ndatabase=%s/mumble.sqlite\nserverpassword=test-only\nbonjour=false\n", host, port, dir)
	if err := os.WriteFile("test.ini", []byte(ini), 0600); err != nil {
		t.Fatal(err)
	}
	srv := exec.Command(bin, "-ini", dir+"/test.ini", "-fg")
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { srv.Process.Kill(); srv.Wait() }()
	deadline := time.Now().Add(10 * time.Second)
	for {
		conn, err := net.DialTimeout("tcp", addr, 100*time.Millisecond)
		if err == nil {
			conn.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatal(err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	cfg := gumble.NewConfig()
	cfg.Username, cfg.Password = "Listener", "test-only"
	probe := make(audioProbe, 64)
	cfg.AttachAudio(probe)
	joined := make(chan struct{}, 1)
	msgs := make(chan gumble.TextMessage, 4)
	cfg.Attach(gumbleutil.Listener{
		UserChange: func(e *gumble.UserChangeEvent) {
			if e.User.Name == "JamBot" && e.Type.Has(gumble.UserChangeConnected) {
				joined <- struct{}{}
			}
		},
		TextMessage: func(e *gumble.TextMessageEvent) {
			if e.Sender != nil && e.Sender.Name == "JamBot" {
				msgs <- e.TextMessage
			}
		},
	})
	listener, err := gumble.DialWithDialer(&net.Dialer{Timeout: 4 * time.Second}, addr, cfg, localTLS(port))
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Conn.Close()
	if host != "127.0.0.1" {
		t.Setenv("MUMBLE_HOST", host)
		// The test listener recorded this server's self-signed certificate.
		// The bot must not implicitly trust a local pin for a different host.
		var pin string
		if err := load(fmt.Sprintf("mumble-%d.pin", port), &pin); err != nil {
			t.Fatal(err)
		}
		probeCtx, stop := context.WithTimeout(t.Context(), 5*time.Second)
		defer stop()
		var certErr *tls.CertificateVerificationError
		if err := run(probeCtx); !errors.As(err, &certErr) {
			t.Fatalf("expected an untrusted certificate error, got %v", err)
		}
		t.Setenv("MUMBLE_CERT_SHA256", strings.Repeat("00", 32))
		if err := run(probeCtx); err == nil || !strings.Contains(err.Error(), "does not match") {
			t.Fatalf("expected a pin mismatch, got %v", err)
		}
		t.Setenv("MUMBLE_CERT_SHA256", strings.ToUpper(pin[:2]+":"+pin[2:]))
	}
	ctx, cancel := context.WithCancel(t.Context())
	busReady := make(chan *audioBus, 1)
	done := make(chan error, 1)
	go func() {
		done <- runWithHook(ctx, func(bus *audioBus) { busReady <- bus })
	}()
	defer cancel()
	select {
	case <-joined:
	case err := <-done:
		t.Fatalf("bot exited: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("bot did not join")
	}
	var bus *audioBus
	select {
	case bus = <-busReady:
	case err := <-done:
		t.Fatalf("bot exited before audio ready: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("private audio bus did not become ready")
	}
	ask := func(command, expected string) {
		t.Helper()
		listener.Do(func() {
			listener.Send(&gumble.TextMessage{Channels: []*gumble.Channel{listener.Self.Channel}, Message: command})
		})
		select {
		case msg := <-msgs:
			if len(msg.Channels) != 0 || len(msg.Users) != 1 || !strings.Contains(msg.Message, expected) {
				t.Fatalf("unexpected reply: %+v", msg)
			}
		case <-time.After(4 * time.Second):
			t.Fatal("no reply to " + command)
		}
	}
	if err := share("https://spotify.link/test-invite"); err != nil {
		t.Fatal(err)
	}
	ask("<p>!jam</p>", "https://spotify.link/test-invite")
	ask("!np", "Nothing playing")
	if err := remove("jam.json"); err != nil {
		t.Fatal(err)
	}
	ask("!jam", "No Spotify Jam")
	checkOutput(t, bus, probe)
	runtimeDir := bus.dir
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(runtimeDir); !os.IsNotExist(err) {
		t.Fatalf("private audio runtime dir not cleaned up: %s", runtimeDir)
	}
}
