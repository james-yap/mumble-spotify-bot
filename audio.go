package main

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"gopkg.in/hraban/opus.v2"
	"layeh.com/gumble/gumble"
)

const (
	opusID       = 4
	channels     = 2
	frameSamples = gumble.AudioSampleRate / 50 // 20 ms per channel
	speakerSink  = "mumble-speaker"
)

// Gumble's bundled codec is mono. Use the system Opus library in stereo
// audio mode for both encoding and decoding.
type stereo struct{}
type encoder struct {
	enc    *opus.Encoder
	err    error
	packet [1275]byte
}
type decoder struct {
	dec *opus.Decoder
	err error
}

func init()            { gumble.RegisterAudioCodec(opusID, stereo{}) }
func (stereo) ID() int { return opusID }
func (stereo) NewEncoder() gumble.AudioEncoder {
	e := new(encoder)
	e.enc, e.err = opus.NewEncoder(gumble.AudioSampleRate, channels, opus.AppAudio)
	return e
}
func (stereo) NewDecoder() gumble.AudioDecoder {
	d := new(decoder)
	d.dec, d.err = opus.NewDecoder(gumble.AudioSampleRate, channels)
	return d
}
func (*encoder) ID() int { return opusID }
func (e *encoder) Reset() {
	if e.err == nil {
		e.err = e.enc.Reset()
	}
}
func (e *encoder) Encode(pcm []int16, _ int, maxBytes int) ([]byte, error) {
	if e.err != nil {
		return nil, e.err
	}
	limit := min(maxBytes, len(e.packet))
	n, err := e.enc.Encode(pcm, e.packet[:limit:limit])
	return e.packet[:n], err
}
func (*decoder) ID() int  { return opusID }
func (d *decoder) Reset() { d.dec, d.err = opus.NewDecoder(gumble.AudioSampleRate, channels) }
func (d *decoder) Decode(packet []byte, size int) ([]int16, error) {
	if d.err != nil {
		return nil, d.err
	}
	pcm := make([]int16, size*channels)
	n, err := d.dec.Decode(packet, pcm)
	if err != nil {
		return nil, err
	}
	return pcm[:n*channels], nil
}

const headlessPipeWireConf = `context.properties = {
    support.dbus = false
    core.daemon = true
    core.name = pipewire-0
    default.clock.rate = 48000
    default.clock.allowed-rates = [ 44100 48000 ]
}
context.spa-libs = {
    audio.convert.* = audioconvert/libspa-audioconvert
    support.* = support/libspa-support
}
context.modules = [
    { name = libpipewire-module-protocol-native }
    { name = libpipewire-module-metadata }
    { name = libpipewire-module-spa-node-factory }
    { name = libpipewire-module-client-node }
    { name = libpipewire-module-access args = { } }
    { name = libpipewire-module-adapter }
    { name = libpipewire-module-link-factory }
    { name = libpipewire-module-session-manager }
]
context.objects = [
    { factory = metadata args = { metadata.name = default } }
    { factory = spa-node-factory args = {
        factory.name = support.node.driver
        node.name = Dummy-Driver
        node.group = pipewire.dummy
        priority.driver = 20000
    } }
]
`

const headlessWirePlumberConf = `context.properties = {
    support.dbus = false
}
wireplumber.profiles = {
    main = {
        support.dbus = disabled
        support.logind = disabled
        support.portal-permissionstore = disabled
        support.reserve-device = disabled
        monitor.alsa = disabled
        monitor.alsa-midi = disabled
        monitor.bluez = disabled
        monitor.bluez-midi = disabled
        monitor.v4l2 = disabled
        monitor.libcamera = disabled
        hardware.audio = disabled
        hardware.bluetooth = disabled
        hardware.video-capture = disabled
        policy.standard = required
    }
}
`

// audioBus runs an isolated, headless PipeWire + WirePlumber instance in a
// private runtime directory so Soloist routes audio directly into Mumble with
// no desktop audio session, mixer, or sound card required.
type audioBus struct {
	dir     string
	env     []string
	pcm     io.ReadCloser
	cancel  context.CancelFunc
	procs   []*exec.Cmd
	waitChs []chan error
}

func audioEnv(runtimeDir string, extra ...string) []string {
	var env []string
	for _, kv := range os.Environ() {
		key, _, _ := strings.Cut(kv, "=")
		switch key {
		case "PIPEWIRE_RUNTIME_DIR", "PIPEWIRE_REMOTE", "XDG_RUNTIME_DIR", "XDG_STATE_HOME", "PULSE_SERVER":
			continue
		}
		env = append(env, kv)
	}
	env = append(env,
		"PIPEWIRE_RUNTIME_DIR="+runtimeDir,
		"XDG_RUNTIME_DIR="+runtimeDir,
		"XDG_STATE_HOME="+runtimeDir,
	)
	return append(env, extra...)
}

func startDaemon(ctx context.Context, env []string, name string, args ...string) (*exec.Cmd, chan error, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = env
	cmd.Stderr = os.Stderr
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 2 * time.Second
	if err := cmd.Start(); err != nil {
		return nil, nil, err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	return cmd, done, nil
}

func waitForPath(ctx context.Context, path string, done <-chan error) error {
	deadline := time.NewTimer(3 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		if _, err := os.Stat(path); err == nil {
			return nil
		}
		select {
		case err := <-done:
			return fmt.Errorf("pipewire exited before creating socket: %w", err)
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return fmt.Errorf("timed out waiting for %s", path)
		case <-ticker.C:
		}
	}
}

func waitForSink(ctx context.Context, env []string, sink string, failed <-chan struct{}) error {
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		cmd := exec.CommandContext(ctx, "pw-link", "-i")
		cmd.Env = env
		if ports, err := cmd.Output(); err == nil && strings.Contains(string(ports), sink+":") {
			return nil
		}
		select {
		case <-failed:
			return errors.New("private audio bus stopped while initializing sink")
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return fmt.Errorf("private PipeWire sink %s not available", sink)
		case <-ticker.C:
		}
	}
}

func startAudioBus(ctx context.Context) (*audioBus, error) {
	dir, err := os.MkdirTemp("", name+"-pw-*")
	if err != nil {
		return nil, err
	}
	busCtx, busCancel := context.WithCancel(ctx)
	bus := &audioBus{
		dir:    dir,
		env:    audioEnv(dir),
		cancel: busCancel,
	}
	cleanup := true
	defer func() {
		if cleanup {
			bus.Close()
		}
	}()

	pwConf := filepath.Join(dir, "pw.conf")
	if err := os.WriteFile(pwConf, []byte(headlessPipeWireConf), 0600); err != nil {
		return nil, err
	}
	pwCmd, pwDone, err := startDaemon(busCtx, bus.env, "pipewire", "-c", pwConf)
	if err != nil {
		return nil, fmt.Errorf("start private pipewire: %w", err)
	}
	bus.procs = append(bus.procs, pwCmd)
	bus.waitChs = append(bus.waitChs, pwDone)

	if err := waitForPath(busCtx, filepath.Join(dir, "pipewire-0"), pwDone); err != nil {
		return nil, err
	}

	var wpArgs []string
	wpEnv := bus.env
	if _, err := os.Stat("/usr/share/wireplumber/policy.conf"); err == nil {
		// WirePlumber 0.4.x ships a pure linking policy config with no hardware monitors.
		wpArgs = []string{"-c", "policy.conf"}
	} else {
		// WirePlumber 0.5+ layers headless profile overrides from XDG_CONFIG_HOME.
		cfgDir := filepath.Join(dir, "cfg")
		fragDir := filepath.Join(cfgDir, "wireplumber", "wireplumber.conf.d")
		if err := os.MkdirAll(fragDir, 0700); err != nil {
			return nil, err
		}
		if err := os.WriteFile(filepath.Join(fragDir, "headless.conf"), []byte(headlessWirePlumberConf), 0600); err != nil {
			return nil, err
		}
		wpEnv = audioEnv(dir, "XDG_CONFIG_HOME="+cfgDir)
	}
	wpCmd, wpDone, err := startDaemon(busCtx, wpEnv, "wireplumber", wpArgs...)
	if err != nil {
		return nil, fmt.Errorf("start private wireplumber: %w", err)
	}
	bus.procs = append(bus.procs, wpCmd)
	bus.waitChs = append(bus.waitChs, wpDone)

	// If either private audio daemon exits unexpectedly, tear down the stream.
	failed := make(chan struct{})
	go func() {
		select {
		case <-pwDone:
			close(failed)
			busCancel()
		case <-wpDone:
			close(failed)
			busCancel()
		case <-busCtx.Done():
		}
	}()

	props := fmt.Sprintf(`{ media.class = Audio/Sink node.name = %s node.virtual = true }`, speakerSink)
	recCmd := exec.CommandContext(busCtx, "pw-record", "--target=0", "--properties", props, "--latency=20ms", "--rate=48000", "--channels=2", "--format=s16", "-")
	recCmd.Env = bus.env
	recCmd.Stderr = os.Stderr
	recCmd.Cancel = func() error { return recCmd.Process.Signal(syscall.SIGTERM) }
	recCmd.WaitDelay = 2 * time.Second
	pcm, err := recCmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := recCmd.Start(); err != nil {
		return nil, fmt.Errorf("start pw-record: %w", err)
	}
	recDone := make(chan error, 1)
	go func() { recDone <- recCmd.Wait() }()
	bus.procs = append(bus.procs, recCmd)
	bus.waitChs = append(bus.waitChs, recDone)
	bus.pcm = pcm

	if err := waitForSink(busCtx, bus.env, speakerSink, failed); err != nil {
		return nil, err
	}
	cleanup = false
	return bus, nil
}

func (b *audioBus) Close() {
	b.cancel()
	for i := len(b.procs) - 1; i >= 0; i-- {
		if b.procs[i].Process != nil {
			_ = b.procs[i].Process.Signal(syscall.SIGTERM)
		}
		select {
		case <-b.waitChs[i]:
		case <-time.After(2 * time.Second):
			if b.procs[i].Process != nil {
				_ = b.procs[i].Process.Kill()
			}
			<-b.waitChs[i]
		}
	}
	_ = os.RemoveAll(b.dir)
}

func stream(ctx context.Context, client *gumble.Client, channel *gumble.Channel, bus *audioBus, bitrate int) error {
	log.Printf("Private headless audio bridge ready (%d kb/s stereo Opus)", bitrate/1000)
	var raw [frameSamples * channels * 2]byte
	var frame [frameSamples * channels]int16
	var seq int64
	var quiet int
	var last time.Time
	var current *encoder
	for {
		if _, err := io.ReadFull(bus.pcm, raw[:]); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("audio stream ended: %w", err)
		}
		if _, err := binary.Decode(raw[:], binary.NativeEndian, frame[:]); err != nil {
			return err
		}
		// Allow a short silent tail, but don't transmit idle audio.
		quiet++
		for _, sample := range frame {
			if sample > 3 || sample < -3 {
				quiet = 0
				break
			}
		}
		if quiet > 5 || (quiet > 0 && last.IsZero()) {
			continue
		}
		var enc *encoder
		client.Do(func() {
			if client.Self.Channel == channel && !client.Self.Muted && !client.Self.Suppressed && !client.Self.SelfMuted {
				enc, _ = client.AudioEncoder.(*encoder)
			}
		})
		if enc == nil {
			continue
		}
		if enc != current {
			if enc.err != nil {
				return enc.err
			}
			if err := enc.enc.SetBitrate(bitrate); err != nil {
				return err
			}
			current = enc
		}
		now := time.Now()
		if now.Sub(last) > 250*time.Millisecond {
			enc.Reset()
			seq = 0
		}
		packet, err := enc.Encode(frame[:], frameSamples, bitrate/8/50)
		if err != nil {
			return err
		}
		final := quiet == 5
		if err := client.Conn.WriteAudio(opusID, 0, seq, final, packet, nil, nil, nil); err != nil {
			return err
		}
		seq += 2 // Mumble sequence numbers use 10 ms units.
		last = now
		if final {
			last = time.Time{}
		}
	}
}
