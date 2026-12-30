package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"net"
	"os"
	"os/exec"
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
	for _, cmd := range []string{"!jam", "!np", "!queue"} {
		msg, err := answer(t.Context(), cmd)
		if err != nil || !strings.Contains(msg, "No Spotify Jam") {
			t.Fatalf("expired %s: %q, %v", cmd, msg, err)
		}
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

func checkOutput(t *testing.T, port int, probe audioProbe) {
	t.Helper()
	target := sinkName(port)
	deadline := time.Now().Add(3 * time.Second)
	for {
		ports, err := exec.Command("pw-link", "-i").Output()
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(ports), target+":") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("virtual sink not available")
		}
		time.Sleep(50 * time.Millisecond)
	}
	// A short left-only test signal must survive encoding, transport and
	// decoding without collapsing to mono.
	tone := make([]byte, 24000*4)
	for i := range 24000 {
		sample := int16(8000 * math.Sin(2*math.Pi*500*float64(i)/48000))
		binary.NativeEndian.PutUint16(tone[4*i:], uint16(sample))
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "pw-play", "--target", target, "-P", "{ node.dont-fallback = true }", "--rate=48000", "--channels=2", "--format=s16", "-")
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

// Exercise actual TLS login and private replies without touching a running server.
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
	done := make(chan error, 1)
	go func() { done <- run(ctx) }()
	defer cancel()
	select {
	case <-joined:
	case err := <-done:
		t.Fatalf("bot exited: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("bot did not join")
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
	ask("!np", "hasn")
	if err := remove("jam.json"); err != nil {
		t.Fatal(err)
	}
	ask("!jam", "No Spotify Jam")
	checkOutput(t, port, probe)
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	ports, err := exec.Command("pw-link", "-i").Output()
	if err != nil || strings.Contains(string(ports), sinkName(port)+":") {
		t.Fatalf("sink not removed after shutdown: %v", err)
	}
}
