package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const name = "mumble-spotify-bot"
const usage = `mumble-spotify-bot COMMAND
  start | stop | restart | enable | disable | status | logs
      Manage the systemd user service. enable/disable also start/stop it.
  setup-api-key
      Save your Spotify Soloist API key so JamBot appears as a Spotify Connect
      speaker (requires Spotify Premium).
  pair
      Pair JamBot via Spotify Connect in the foreground (optional; you can also
      select JamBot directly in Spotify while the service is running).
  jam       Paste an invite from Spotify > Start a Jam > Invite. Expires in 4h.
  clear     Stop sharing the Jam invite. End the Jam in Spotify.
  run       Run in foreground. MUMBLE_HOST=127.0.0.1 MUMBLE_PORT=64738
      MUMBLE_CHANNEL=/ MUMBLE_USERNAME=JamBot, optional MUMBLE_PASSWORD,
      MUMBLE_CERT_SHA256, and SPOTIFY_DEVICE_NAME=JamBot.

JamBot runs Spotify Soloist over a private headless PipeWire bridge and streams
stereo Opus directly into Mumble. Use Spotify Connect to play to JamBot and
Spotify Jam so collaborators can queue music.
Mumble (private replies in the bot's channel): !jam, !np, !queue, !help.`

// The working directory is always the private per-user config directory.
func save(path string, value any) error {
	f, err := os.CreateTemp(".", ".save-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(value)
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), path)
}

func load(path string, value any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, value)
}

type jam struct {
	URL   string
	Until time.Time
}

func activeJam() (jam, error) {
	var j jam
	err := load("jam.json", &j)
	if errors.Is(err, os.ErrNotExist) || (err == nil && !j.Until.After(time.Now())) {
		return jam{}, nil
	}
	return j, err
}

func share(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || (u.Host != "spotify.link" && u.Host != "open.spotify.com") || len(u.Path) < 2 || len(raw) > 1500 {
		return errors.New("expected an HTTPS invite from spotify.link or open.spotify.com")
	}
	j := jam{u.String(), time.Now().Add(4 * time.Hour)}
	if err := save("jam.json", j); err != nil {
		return err
	}
	fmt.Printf("Sharing until %s. Ask friends to type !jam in Mumble.\n", j.Until.Format(time.RFC822))
	return nil
}

func remove(path string) error {
	err := os.Remove(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func manage(action string) error {
	cmd := exec.Command("systemctl", "--user", action, name+".service")
	if action == "enable" || action == "disable" {
		cmd.Args = append(cmd.Args, "--now")
	}
	if action == "logs" {
		cmd = exec.Command("journalctl", "--user", "-u", name, "-n", "50", "--no-pager")
	}
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	return cmd.Run()
}

func cli(args []string) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" {
		fmt.Println(usage)
		return nil
	}
	if len(args) != 1 {
		return errors.New(usage)
	}
	home, err := os.UserConfigDir()
	if err != nil {
		return err
	}
	dir := filepath.Join(home, name)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	if err := os.Chdir(dir); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	switch args[0] {
	case "setup-api-key":
		return setupSoloistAPIKey(ctx)
	case "pair":
		return pairSoloist(ctx)
	case "jam":
		fmt.Print("Paste Spotify Jam invite URL: ")
		s := bufio.NewScanner(os.Stdin)
		if !s.Scan() {
			return errors.New("missing invite")
		}
		return share(strings.TrimSpace(s.Text()))
	case "clear":
		return remove("jam.json")
	case "status":
		j, err := activeJam()
		if err != nil {
			return err
		}
		soloistStatus(ctx)
		fmt.Printf("Sharing Jam: %t\n", j.URL != "")
		return manage("status")
	case "enable", "disable", "start", "stop", "restart", "logs":
		return manage(args[0])
	case "run":
		return run(ctx)
	default:
		return errors.New(usage)
	}
}

func main() {
	if err := cli(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
