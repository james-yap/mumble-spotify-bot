package main

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"html"
	"log"
	"net"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"layeh.com/gumble/gumble"
	"layeh.com/gumble/gumbleutil"
)

func mumbleTLS(host string, port int, fingerprint string) (*tls.Config, error) {
	if fingerprint == "" && host == "127.0.0.1" {
		return localTLS(port), nil
	}
	cfg := &tls.Config{MinVersion: tls.VersionTLS12, ServerName: host}
	if fingerprint == "" {
		return cfg, nil
	}
	pin, err := hex.DecodeString(strings.ReplaceAll(fingerprint, ":", ""))
	if err != nil || len(pin) != sha256.Size {
		return nil, errors.New("MUMBLE_CERT_SHA256 must be a SHA-256 certificate fingerprint (64 hex digits)")
	}
	// An explicit leaf certificate pin replaces CA and hostname verification.
	cfg.InsecureSkipVerify = true
	cfg.VerifyConnection = func(s tls.ConnectionState) error {
		if sha256.Sum256(s.PeerCertificates[0].Raw) != [sha256.Size]byte(pin) {
			return errors.New("Mumble server certificate does not match MUMBLE_CERT_SHA256")
		}
		return nil
	}
	return cfg, nil
}

// Preserve trust on first use and existing pins only for the original loopback address.
func localTLS(port int) *tls.Config {
	return &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: true, VerifyConnection: func(s tls.ConnectionState) error {
		path := fmt.Sprintf("mumble-%d.pin", port)
		fingerprint := fmt.Sprintf("%x", sha256.Sum256(s.PeerCertificates[0].Raw))
		var known string
		err := load(path, &known)
		if errors.Is(err, os.ErrNotExist) {
			return save(path, fingerprint)
		}
		if err != nil {
			return err
		}
		if known != fingerprint {
			return fmt.Errorf("local Mumble certificate changed; verify before removing %s", path)
		}
		return nil
	}}
}

var markup = regexp.MustCompile(`<[^>]*>`)

type request struct {
	from    *gumble.User
	command string
}

func answer(ctx context.Context, cmd string) (string, error) {
	if cmd == "!help" {
		return "Live audio plays in Mumble. Optional Spotify commands: !jam — invite; !np — host's current track; !queue — next five.", nil
	}
	j, err := activeJam()
	if err != nil {
		return "", err
	}
	if j.URL == "" {
		return "No Spotify Jam shared right now.", nil
	}
	if cmd == "!jam" {
		return `<a href="` + html.EscapeString(j.URL) + `">Join Spotify Jam</a>`, nil
	}
	msg, err := playback(ctx, cmd)
	if errors.Is(err, os.ErrNotExist) {
		return "The host hasn't linked Spotify. Use !jam to join.", nil
	}
	if err != nil {
		return "", err
	}
	// A slow request must not return private listening data after clear/logout.
	current, err := activeJam()
	if current != j {
		return "The shared Jam changed. Try !jam.", err
	}
	return msg, err
}

func run(ctx context.Context) error {
	host := os.Getenv("MUMBLE_HOST")
	if host == "" {
		host = "127.0.0.1"
	}
	port := 64738
	if raw := os.Getenv("MUMBLE_PORT"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 65535 {
			return errors.New("invalid MUMBLE_PORT")
		}
		port = n
	}
	addr := net.JoinHostPort(host, strconv.Itoa(port))
	tlsConfig, err := mumbleTLS(host, port, os.Getenv("MUMBLE_CERT_SHA256"))
	if err != nil {
		return err
	}
	cfg := gumble.NewConfig()
	cfg.Username = os.Getenv("MUMBLE_USERNAME")
	if cfg.Username == "" {
		cfg.Username = "JamBot"
	}
	cfg.Password = os.Getenv("MUMBLE_PASSWORD")
	path := strings.Trim(os.Getenv("MUMBLE_CHANNEL"), "/")
	var parts []string
	if path != "" {
		parts = strings.Split(path, "/")
	}
	var channel *gumble.Channel
	bitrate := 128000
	requests := make(chan request, 8)
	disconnected := make(chan gumble.DisconnectType, 1)
	cfg.Attach(gumbleutil.Listener{
		Connect: func(e *gumble.ConnectEvent) {
			self := e.Client.Self
			if maxRate := e.MaximumBitrate; maxRate != nil && *maxRate > 0 {
				// Reserve room for transport overhead at 50 packets per second.
				bitrate = min(bitrate, max(12000, *maxRate-24000))
			}
			channel = e.Client.Channels.Find(parts...)
			if channel != nil && self.Channel != channel {
				self.Move(channel)
			}
		},
		Disconnect: func(e *gumble.DisconnectEvent) { disconnected <- e.Type },
		TextMessage: func(e *gumble.TextMessageEvent) {
			self := e.Client.Self
			if channel == nil || self == nil || self.Channel != channel || e.Sender == nil || e.Sender == self || e.Sender.Channel != channel {
				return
			}
			cmd := strings.TrimSpace(html.UnescapeString(markup.ReplaceAllString(e.Message, "")))
			switch cmd {
			case "!help", "!jam", "!np", "!queue":
				select {
				case requests <- request{e.Sender, cmd}:
				default:
				}
			}
		},
	})
	client, err := gumble.DialWithDialer(&net.Dialer{Timeout: 10 * time.Second}, addr, cfg, tlsConfig)
	if err != nil {
		return err
	}
	defer client.Conn.Close()
	if channel == nil {
		return fmt.Errorf("Mumble channel /%s not found", path)
	}
	log.Printf("Connected to Mumble at %s as %s, configured channel /%s", addr, cfg.Username, path)
	ctx, cancel := context.WithCancel(ctx)
	audioDone := make(chan error, 1)
	go func() {
		defer close(audioDone)
		audioDone <- stream(ctx, client, channel, port, bitrate)
	}()
	defer func() {
		cancel()
		<-audioDone
	}()
	var nextLookup time.Time
	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-audioDone:
			if ctx.Err() != nil {
				return nil
			}
			return err
		case kind := <-disconnected:
			if kind == gumble.DisconnectKicked || kind == gumble.DisconnectBanned {
				return nil
			}
			return errors.New("lost Mumble connection")
		case req := <-requests:
			lookup := req.command == "!np" || req.command == "!queue"
			msg := "Please wait a few seconds before another Spotify lookup."
			if !lookup || !time.Now().Before(nextLookup) {
				if lookup {
					nextLookup = time.Now().Add(2 * time.Second)
				}
				msg, err = answer(ctx, req.command)
				if err != nil {
					log.Print(err)
					msg = "Couldn't read Spotify. The host can check the bot logs."
				}
			}
			client.Do(func() {
				if client.Self.Channel == channel && req.from.Channel == channel && client.Users[req.from.Session] == req.from {
					client.Send(&gumble.TextMessage{Users: []*gumble.User{req.from}, Message: msg})
				}
			})
		}
	}
}
