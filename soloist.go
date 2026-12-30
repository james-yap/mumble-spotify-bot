package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	soloistDir             = "soloist"
	soloistExpiredExitCode = 10
	wsMaxPayload           = 256 * 1024
)

func soloistPath() (string, error) {
	if custom := strings.TrimSpace(os.Getenv("SOLOIST_BIN")); custom != "" {
		return exec.LookPath(custom)
	}
	if p, err := exec.LookPath("soloist"); err == nil {
		return p, nil
	}
	if exe, err := os.Executable(); err == nil {
		sibling := filepath.Join(filepath.Dir(exe), "soloist")
		if info, err := os.Stat(sibling); err == nil && !info.IsDir() && info.Mode()&0111 != 0 {
			return sibling, nil
		}
	}
	return "", errors.New(`soloist binary not found; install with "make install-soloist" or from https://developer.spotify.com/documentation/soloist`)
}

func soloistDataDir() (string, error) {
	return filepath.Abs(soloistDir)
}

func soloistCacheDir(dataDir string) string {
	if base, err := os.UserCacheDir(); err == nil && base != "" {
		return filepath.Join(base, name, soloistDir)
	}
	return filepath.Join(dataDir, "cache")
}

func soloistConfigured(dataDir string) bool {
	info, err := os.Stat(filepath.Join(dataDir, "credentials", "api_key"))
	return err == nil && info.Mode().IsRegular() && info.Size() > 0
}

func speakerName(mumbleUsername string) string {
	if s := strings.TrimSpace(os.Getenv("SPOTIFY_DEVICE_NAME")); s != "" {
		return s
	}
	if s := strings.TrimSpace(mumbleUsername); s != "" {
		return s
	}
	return "JamBot"
}

func soloistDisabled() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv("SPOTIFY_SPEAKER")))
	return v == "0" || v == "false" || v == "no" || v == "off"
}

func soloistArgs(deviceName, sink, dataDir, cacheDir string) ([]string, error) {
	args := []string{
		"--device-name", deviceName,
		"--audio-device", sink,
		"--data-dir", dataDir,
		"--cache-dir", cacheDir,
		"--ws", "127.0.0.1:0",
		"--integrator-name", name,
	}
	if raw := strings.TrimSpace(os.Getenv("SPOTIFY_INITIAL_VOLUME")); raw != "" {
		vol, err := strconv.Atoi(raw)
		if err != nil || vol < 0 || vol > 100 {
			return nil, errors.New("SPOTIFY_INITIAL_VOLUME must be an integer from 0 to 100")
		}
		args = append(args, "--initial-volume", strconv.Itoa(vol))
	}
	if norm := strings.TrimSpace(os.Getenv("SPOTIFY_VOLUME_NORMALIZATION")); norm != "" {
		switch norm {
		case "off", "quiet", "normal", "loud", "auto":
			args = append(args, "--volume-normalization", norm)
		default:
			return nil, errors.New("SPOTIFY_VOLUME_NORMALIZATION must be off, quiet, normal, loud, or auto")
		}
	}
	return args, nil
}

func setupSoloistAPIKey(ctx context.Context) error {
	bin, err := soloistPath()
	if err != nil {
		return err
	}
	dataDir, err := soloistDataDir()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dataDir, 0700); err != nil {
		return err
	}
	fmt.Println("Generate a Spotify Soloist API key at https://developer.spotify.com/ (requires Spotify Premium).")
	cmd := exec.CommandContext(ctx, bin, "setup-api-key", "--data-dir", dataDir)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return err
	}
	fmt.Printf("Restart the service to advertise %q as a Spotify Connect speaker.\n", speakerName(os.Getenv("MUMBLE_USERNAME")))
	return nil
}

func pairSoloist(ctx context.Context) error {
	bin, err := soloistPath()
	if err != nil {
		return err
	}
	dataDir, err := soloistDataDir()
	if err != nil {
		return err
	}
	if !soloistConfigured(dataDir) {
		return errors.New(`no Soloist API key saved; run "mumble-spotify-bot setup-api-key" first`)
	}
	cacheDir := soloistCacheDir(dataDir)
	if err := os.MkdirAll(cacheDir, 0700); err != nil {
		return err
	}
	device := speakerName(os.Getenv("MUMBLE_USERNAME"))
	fmt.Printf("Advertising %q for Spotify Connect pairing. Select it in your Spotify app...\n", device)
	cmd := exec.CommandContext(ctx, bin,
		"--device-name", device,
		"--data-dir", dataDir,
		"--cache-dir", cacheDir,
		"--integrator-name", name,
		"--pair",
	)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 3 * time.Second
	return cmd.Run()
}

func runSoloist(ctx context.Context, env []string, sink, deviceName string) {
	if soloistDisabled() {
		log.Print("Spotify Connect speaker disabled (SPOTIFY_SPEAKER)")
		return
	}
	bin, err := soloistPath()
	if err != nil {
		log.Printf("Spotify Connect speaker disabled: %v", err)
		return
	}
	dataDir, err := soloistDataDir()
	if err != nil {
		log.Printf("Spotify Connect speaker disabled: %v", err)
		return
	}
	if !soloistConfigured(dataDir) {
		log.Print(`Spotify Connect speaker disabled: run "mumble-spotify-bot setup-api-key" to configure Spotify Soloist`)
		return
	}
	cacheDir := soloistCacheDir(dataDir)
	if err := os.MkdirAll(dataDir, 0700); err != nil {
		log.Printf("Spotify Connect speaker disabled: %v", err)
		return
	}
	if err := os.MkdirAll(cacheDir, 0700); err != nil {
		log.Printf("Spotify Connect speaker disabled: %v", err)
		return
	}
	args, err := soloistArgs(deviceName, sink, dataDir, cacheDir)
	if err != nil {
		log.Printf("Spotify Connect speaker disabled: %v", err)
		return
	}

	backoff := 5 * time.Second
	for {
		if ctx.Err() != nil {
			return
		}
		cmd := exec.CommandContext(ctx, bin, args...)
		if len(env) > 0 {
			cmd.Env = env
		}
		cmd.Stdout = os.Stderr
		cmd.Stderr = os.Stderr
		cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
		cmd.WaitDelay = 3 * time.Second
		started := time.Now()
		err = cmd.Start()
		if err != nil {
			log.Printf("Failed to start Spotify Soloist: %v", err)
		} else {
			log.Printf("Spotify Connect speaker: %q (routing directly into Mumble)", deviceName)
			avahiCtx, stopAvahi := context.WithCancel(ctx)
			avahiDone := make(chan struct{})
			go func() {
				defer close(avahiDone)
				publishAvahi(avahiCtx, cmd.Process.Pid, deviceName)
			}()
			err = cmd.Wait()
			stopAvahi()
			<-avahiDone
		}
		if ctx.Err() != nil {
			return
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == soloistExpiredExitCode {
			log.Print(`Spotify Soloist build expired (90-day limit); run "make install-soloist" and restart the service`)
			return
		}
		if time.Since(started) > 30*time.Second {
			backoff = 5 * time.Second
		}
		log.Printf("Spotify Soloist exited (%v); restarting in %s", err, backoff)
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, 60*time.Second)
	}
}

// Soloist's built-in mDNS responder can pick a Docker bridge IP on multi-homed
// Linux hosts. Mirror its ZeroConf port through Avahi when available so each
// LAN interface advertises its own reachable address.
func publishAvahi(ctx context.Context, pid int, deviceName string) {
	bin, err := exec.LookPath("avahi-publish-service")
	if err != nil {
		return
	}
	port := waitForZeroConfPort(ctx, pid)
	if port == 0 {
		return
	}
	cmd := exec.CommandContext(ctx, bin,
		deviceName, "_spotify-connect._tcp", strconv.Itoa(port),
		"CPath=/zc", "VERSION=1.0", "Stack=SP",
	)
	cmd.Stderr = os.Stderr
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 2 * time.Second
	if err := cmd.Start(); err != nil {
		log.Printf("Avahi advertisement unavailable: %v", err)
		return
	}
	log.Printf("Advertising Spotify Connect speaker %q via Avahi on port %d", deviceName, port)
	_ = cmd.Wait()
}

func waitForZeroConfPort(ctx context.Context, pid int) int {
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		if port := soloistZeroConfPort(pid); port > 0 {
			return port
		}
		select {
		case <-ctx.Done():
			return 0
		case <-deadline.C:
			return 0
		case <-ticker.C:
		}
	}
}

func soloistZeroConfPort(pid int) int {
	entries, err := os.ReadDir(fmt.Sprintf("/proc/%d/fd", pid))
	if err != nil {
		return 0
	}
	inodes := make(map[string]struct{})
	for _, entry := range entries {
		target, err := os.Readlink(fmt.Sprintf("/proc/%d/fd/%s", pid, entry.Name()))
		if err != nil {
			continue
		}
		if inode, ok := strings.CutPrefix(target, "socket:["); ok && strings.HasSuffix(inode, "]") {
			inodes[inode[:len(inode)-1]] = struct{}{}
		}
	}
	if len(inodes) == 0 {
		return 0
	}
	for _, path := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		b, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		if port := parseProcTCPZeroConfPort(string(b), inodes); port > 0 {
			return port
		}
	}
	return 0
}

func parseProcTCPZeroConfPort(table string, inodes map[string]struct{}) int {
	lines := strings.Split(table, "\n")
	for _, line := range lines[1:] {
		fields := strings.Fields(line)
		if len(fields) < 10 || fields[3] != "0A" {
			continue
		}
		if _, ok := inodes[fields[9]]; !ok {
			continue
		}
		addrHex, portHex, ok := strings.Cut(fields[1], ":")
		if !ok {
			continue
		}
		// Skip Soloist's loopback WebSocket listener (127.0.0.1 / ::1).
		if addrHex == "0100007F" || addrHex == "00000000000000000000000001000000" {
			continue
		}
		port, err := strconv.ParseUint(portHex, 16, 16)
		if err == nil && port > 0 {
			return int(port)
		}
	}
	return 0
}

func soloistStatus(ctx context.Context) {
	device := speakerName(os.Getenv("MUMBLE_USERNAME"))
	bin, binErr := soloistPath()
	dataDir, err := soloistDataDir()
	configured := err == nil && soloistConfigured(dataDir)
	switch {
	case binErr != nil:
		fmt.Println("Spotify speaker (Soloist): binary not found (run make install-soloist)")
		return
	case !configured:
		fmt.Printf("Spotify speaker (Soloist): not configured (binary: %s; run setup-api-key)\n", bin)
		return
	}
	state := "stopped"
	if addr, err := soloistWSAddr(dataDir); err == nil {
		ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		if ws, err := dialSoloistWS(ctx, addr); err == nil {
			defer ws.Close()
			if raw, err := ws.readText(); err == nil {
				var auth soloistAuthState
				if json.Unmarshal(raw, &auth) == nil && auth.Type == "auth_state" {
					if auth.DeviceName != "" {
						device = auth.DeviceName
					}
					switch {
					case auth.LoggedIn && auth.IsActive:
						state = "running, active"
					case auth.LoggedIn:
						state = "running, logged in (idle)"
					default:
						state = "running, waiting for Spotify Connect"
					}
				}
			}
		}
	}
	fmt.Printf("Spotify speaker (Soloist): %s (%s)\n", device, state)
}

// Local WebSocket client for Soloist's loopback integration API (--ws 127.0.0.1:0).

func soloistWSAddr(dataDir string) (string, error) {
	addrBytes, err := os.ReadFile(filepath.Join(dataDir, "ws.addr"))
	if err != nil {
		return "", err
	}
	portBytes, err := os.ReadFile(filepath.Join(dataDir, "ws.port"))
	if err != nil {
		return "", err
	}
	host := strings.TrimSpace(string(addrBytes))
	portStr := strings.TrimSpace(string(portBytes))
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return "", fmt.Errorf("non-loopback soloist ws.addr %q", host)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return "", fmt.Errorf("invalid soloist ws.port %q", portStr)
	}
	return net.JoinHostPort(host, portStr), nil
}

type wsConn struct {
	conn net.Conn
	r    *bufio.Reader
}

func dialSoloistWS(ctx context.Context, addr string) (*wsConn, error) {
	conn, err := (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	var nonce [16]byte
	if _, err := io.ReadFull(rand.Reader, nonce[:]); err != nil {
		conn.Close()
		return nil, err
	}
	key := base64.StdEncoding.EncodeToString(nonce[:])
	req := fmt.Sprintf(
		"GET / HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\n\r\n",
		addr, key,
	)
	if _, err := io.WriteString(conn, req); err != nil {
		conn.Close()
		return nil, err
	}
	r := bufio.NewReader(conn)
	resp, err := http.ReadResponse(r, nil)
	if err != nil {
		conn.Close()
		return nil, err
	}
	resp.Body.Close()
	sum := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	expected := base64.StdEncoding.EncodeToString(sum[:])
	if resp.StatusCode != http.StatusSwitchingProtocols || resp.Header.Get("Sec-WebSocket-Accept") != expected {
		conn.Close()
		return nil, fmt.Errorf("unexpected soloist WebSocket handshake: %s", resp.Status)
	}
	return &wsConn{conn: conn, r: r}, nil
}

func (w *wsConn) Close() error { return w.conn.Close() }

func (w *wsConn) writeFrame(opcode byte, payload []byte) error {
	var hdr [14]byte
	hdr[0] = 0x80 | opcode
	n := 2
	switch {
	case len(payload) < 126:
		hdr[1] = 0x80 | byte(len(payload))
	case len(payload) <= 0xffff:
		hdr[1] = 0x80 | 126
		binary.BigEndian.PutUint16(hdr[2:4], uint16(len(payload)))
		n = 4
	default:
		hdr[1] = 0x80 | 127
		binary.BigEndian.PutUint64(hdr[2:10], uint64(len(payload)))
		n = 10
	}
	var mask [4]byte
	if _, err := io.ReadFull(rand.Reader, mask[:]); err != nil {
		return err
	}
	copy(hdr[n:n+4], mask[:])
	n += 4
	masked := make([]byte, len(payload))
	for i, b := range payload {
		masked[i] = b ^ mask[i%4]
	}
	if _, err := w.conn.Write(hdr[:n]); err != nil {
		return err
	}
	_, err := w.conn.Write(masked)
	return err
}

func (w *wsConn) writeText(payload []byte) error {
	return w.writeFrame(0x1, payload)
}

func (w *wsConn) readText() ([]byte, error) {
	var msg []byte
	for {
		var hdr [2]byte
		if _, err := io.ReadFull(w.r, hdr[:]); err != nil {
			return nil, err
		}
		fin := hdr[0]&0x80 != 0
		opcode := hdr[0] & 0x0f
		masked := hdr[1]&0x80 != 0
		length := uint64(hdr[1] & 0x7f)
		switch length {
		case 126:
			var ext [2]byte
			if _, err := io.ReadFull(w.r, ext[:]); err != nil {
				return nil, err
			}
			length = uint64(binary.BigEndian.Uint16(ext[:]))
		case 127:
			var ext [8]byte
			if _, err := io.ReadFull(w.r, ext[:]); err != nil {
				return nil, err
			}
			length = binary.BigEndian.Uint64(ext[:])
		}
		if length > wsMaxPayload || uint64(len(msg))+length > wsMaxPayload {
			return nil, errors.New("soloist WebSocket frame too large")
		}
		var mask [4]byte
		if masked {
			if _, err := io.ReadFull(w.r, mask[:]); err != nil {
				return nil, err
			}
		}
		payload := make([]byte, length)
		if _, err := io.ReadFull(w.r, payload); err != nil {
			return nil, err
		}
		if masked {
			for i := range payload {
				payload[i] ^= mask[i%4]
			}
		}
		switch opcode {
		case 0x8:
			return nil, io.EOF
		case 0x9:
			_ = w.writeFrame(0xA, payload)
			continue
		case 0xA:
			continue
		case 0x0, 0x1:
			msg = append(msg, payload...)
			if fin {
				return msg, nil
			}
		default:
			return nil, fmt.Errorf("unexpected WebSocket opcode %d", opcode)
		}
	}
}

type soloistAuthState struct {
	Type       string `json:"type"`
	LoggedIn   bool   `json:"logged_in"`
	IsActive   bool   `json:"is_active"`
	DeviceName string `json:"device_name"`
}

type soloistIdentity struct {
	Name string `json:"name"`
}

type soloistEntity struct {
	URI         string `json:"uri"`
	EntityType  string `json:"entity_type"`
	Decorations struct {
		Identity soloistIdentity `json:"identity"`
		Creators []struct {
			Entity struct {
				Decorations struct {
					Identity soloistIdentity `json:"identity"`
				} `json:"decorations"`
			} `json:"entity"`
			Decorations struct {
				Identity soloistIdentity `json:"identity"`
			} `json:"decorations"`
		} `json:"creators"`
		Artists []struct {
			Name        string `json:"name"`
			Decorations struct {
				Identity soloistIdentity `json:"identity"`
			} `json:"decorations"`
		} `json:"artists"`
	} `json:"decorations"`
}

func (e soloistEntity) label() string {
	title := e.Decorations.Identity.Name
	if title == "" {
		title = e.URI
	}
	var artist string
	for _, c := range e.Decorations.Creators {
		if c.Entity.Decorations.Identity.Name != "" {
			artist = c.Entity.Decorations.Identity.Name
			break
		}
		if c.Decorations.Identity.Name != "" {
			artist = c.Decorations.Identity.Name
			break
		}
	}
	if artist == "" {
		for _, a := range e.Decorations.Artists {
			if a.Decorations.Identity.Name != "" {
				artist = a.Decorations.Identity.Name
				break
			}
			if a.Name != "" {
				artist = a.Name
				break
			}
		}
	}
	if artist != "" {
		title += " — " + artist
	}
	label := html.EscapeString(fmt.Sprintf("%.110s", title))
	if parts := strings.Split(e.URI, ":"); len(parts) == 3 && parts[0] == "spotify" && parts[2] != "" {
		switch parts[1] {
		case "track", "episode", "album":
			u := "https://open.spotify.com/" + parts[1] + "/" + parts[2]
			return `<a href="` + html.EscapeString(u) + `">` + label + `</a>`
		}
	}
	return label
}

func soloistPlayback(ctx context.Context, command string) (string, error) {
	dataDir, err := soloistDataDir()
	if err != nil {
		return "Nothing playing on Spotify.", nil
	}
	addr, err := soloistWSAddr(dataDir)
	if err != nil {
		return "Nothing playing on Spotify.", nil
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	ws, err := dialSoloistWS(ctx, addr)
	if err != nil {
		return "Nothing playing on Spotify.", nil
	}
	defer ws.Close()

	var auth soloistAuthState
	for range 4 {
		raw, err := ws.readText()
		if err != nil {
			return "", err
		}
		var env struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(raw, &env); err != nil {
			continue
		}
		if env.Type == "auth_state" {
			if err := json.Unmarshal(raw, &auth); err != nil {
				return "", err
			}
			break
		}
	}
	if !auth.LoggedIn || !auth.IsActive {
		return "Nothing playing on Spotify.", nil
	}

	if command == "!np" {
		if err := ws.writeText([]byte(`{"type":"command","command":"get_state"}`)); err != nil {
			return "", err
		}
		for range 8 {
			raw, err := ws.readText()
			if err != nil {
				return "", err
			}
			var ps struct {
				Type     string         `json:"type"`
				Status   string         `json:"status"`
				IsActive bool           `json:"is_active"`
				Item     *soloistEntity `json:"item"`
			}
			if err := json.Unmarshal(raw, &ps); err != nil {
				continue
			}
			if ps.Type != "playback_state" {
				continue
			}
			if !ps.IsActive || ps.Item == nil || (ps.Status != "playing" && ps.Status != "buffering") {
				return "Nothing playing on Spotify.", nil
			}
			return "Spotify: " + ps.Item.label(), nil
		}
		return "", errors.New("timed out waiting for Soloist playback_state")
	}

	if err := ws.writeText([]byte(`{"type":"command","command":"get_queue","limit":5}`)); err != nil {
		return "", err
	}
	for range 8 {
		raw, err := ws.readText()
		if err != nil {
			return "", err
		}
		var q struct {
			Type     string `json:"type"`
			Upcoming []struct {
				Item soloistEntity `json:"item"`
			} `json:"upcoming"`
		}
		if err := json.Unmarshal(raw, &q); err != nil {
			continue
		}
		if q.Type != "queue_changed" {
			continue
		}
		if len(q.Upcoming) == 0 {
			return "Spotify queue is empty.", nil
		}
		lines := []string{"Up next on Spotify:"}
		for i, entry := range q.Upcoming[:min(5, len(q.Upcoming))] {
			lines = append(lines, fmt.Sprintf("%d. %s", i+1, entry.Item.label()))
		}
		return strings.Join(lines, "<br>"), nil
	}
	return "", errors.New("timed out waiting for Soloist queue_changed")
}
