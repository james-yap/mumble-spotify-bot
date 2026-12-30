package main

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"time"

	"gopkg.in/hraban/opus.v2"
	"layeh.com/gumble/gumble"
)

const (
	opusID       = 4
	channels     = 2
	frameSamples = gumble.AudioSampleRate / 50 // 20 ms per channel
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

func sinkName(port int) string { return fmt.Sprintf("mumble-jukebox-%d", port) }

func stream(ctx context.Context, client *gumble.Client, channel *gumble.Channel, port, bitrate int) error {
	// Expose a playback destination, never record the default microphone or
	// desktop mix. PipeWire removes the node when pw-record exits.
	sink := sinkName(port)
	props := fmt.Sprintf(`{ media.class = Audio/Sink node.name = %s node.description = "Mumble Jukebox" node.virtual = true priority.session = 1 node.autoconnect = false }`, sink)
	cmd := exec.CommandContext(ctx, "pw-record", "--target=0", "--properties", props, "--latency=20ms", "--rate=48000", "--channels=2", "--format=s16", "-")
	cmd.Stderr = os.Stderr
	pcm, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	defer func() { cmd.Process.Kill(); cmd.Wait() }()
	log.Printf("Stereo output: %s (%d kb/s Opus)", sink, bitrate/1000)
	var raw [frameSamples * channels * 2]byte
	var frame [frameSamples * channels]int16
	var seq int64
	var quiet int
	var last time.Time
	var current *encoder
	for {
		if _, err := io.ReadFull(pcm, raw[:]); err != nil {
			return fmt.Errorf("PipeWire stream ended: %w", err)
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
