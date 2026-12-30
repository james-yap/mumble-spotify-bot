# Mumble Spotify Bot

A headless Linux voice bot that appears as a **Spotify Connect speaker** (via [Spotify Soloist](https://developer.spotify.com/documentation/soloist)) and streams stereo Opus audio straight into one channel on a **local or remote Mumble server**. Use Spotify to control playback and **Spotify Jam** so collaborators can queue music.

The bot runs its own private, headless PipeWire audio bridge internally—no desktop environment, desktop audio mixer, or physical sound card is required.

## Requirements

- A reachable Mumble server. The bot needs permission to enter the target channel, speak, and send text messages.
- A Spotify Premium account to generate a personal [Spotify Soloist API key](https://developer.spotify.com/).
- PipeWire and WirePlumber packages (`pipewire`, `pipewire-bin`, `wireplumber`), `curl`, Go 1.26 or later with cgo enabled, a C compiler, `pkg-config`, the Opus development library, Git, and Make.

On Debian or Ubuntu, install the runtime and build dependencies with:

```sh
sudo apt install git make curl build-essential pkg-config libopus-dev pipewire pipewire-bin wireplumber
```

Install [Go](https://go.dev/doc/install) separately if the distribution version is older than 1.26.

## Quick start

Run these commands as your regular user, not root.

```sh
git clone https://github.com/james-yap/mumble-spotify-bot.git
cd mumble-spotify-bot
make install-soloist
make install
export PATH="$HOME/.local/bin:$PATH"
```

- `make install-soloist` downloads Spotify’s official Soloist binary (`x86_64`, `arm64`, or `arm32`) into `~/.local/bin/soloist`.
- `make install` builds `mumble-spotify-bot` in `~/.local/bin`, installs the [user unit](mumble-spotify-bot.service), and reloads systemd. It does not start the bot. Add `~/.local/bin` to your shell’s `PATH` permanently if needed.

### 1. Choose a server and channel

The defaults are `127.0.0.1:64738`, username `JamBot`, the root channel `/`, and no password. **To avoid transmitting in the root channel**, configure a different channel before starting the bot. Skip this step if the defaults are right for you.

```sh
config="$HOME/.config/mumble-spotify-bot"
mkdir -p -m 700 "$config"
# First setup only: don't overwrite an existing configuration.
install -m 600 mumble.env.example "$config/mumble.env"
"${EDITOR:-vi}" "$config/mumble.env"
```

| Variable | Meaning |
| --- | --- |
| `MUMBLE_HOST` | DNS name or IP address without a scheme, port, or brackets (e.g. `voice.example.org` or `2001:db8::1`) |
| `MUMBLE_PORT` | Server port, from `1` to `65535` |
| `MUMBLE_CERT_SHA256` | Optional certificate fingerprint for [explicit trust](#private-files-and-server-identity), including self-signed servers |
| `MUMBLE_USERNAME` | Bot’s display name; choose one not already in use |
| `MUMBLE_CHANNEL` | Existing channel path, e.g. `"/Friends/Music Room"` |
| `MUMBLE_PASSWORD` | Optional server password, not a Spotify credential |
| `SPOTIFY_DEVICE_NAME` | Spotify Connect speaker name (defaults to `MUMBLE_USERNAME`, i.e. `JamBot`) |
| `SPOTIFY_INITIAL_VOLUME` | Optional initial speaker volume (`0`–`100`) |
| `SPOTIFY_VOLUME_NORMALIZATION` | Optional loudness normalization (`off`, `quiet`, `normal`, `loud`, or `auto`) |

To switch servers, edit `~/.config/mumble-spotify-bot/mumble.env` ([example](mumble.env.example)). For instance:

```ini
MUMBLE_HOST=voice.example.org
MUMBLE_PORT=64738
MUMBLE_CHANNEL=/Friends
```

Check the password and any certificate fingerprint before changing servers. **A shared Jam follows the bot.** Run `mumble-spotify-bot clear` first if the new channel shouldn’t see the invite. Apply the change with `mumble-spotify-bot restart` if the service is already running.

### 2. Configure your Spotify Soloist API key

Generate a **Spotify Soloist API key** in the [Spotify Developer Dashboard](https://developer.spotify.com/) (requires Spotify Premium), then save it locally:

```sh
mumble-spotify-bot setup-api-key
```

### 3. Start the bot and play Spotify

```sh
mumble-spotify-bot start
mumble-spotify-bot status
```

Open Spotify on any phone or computer on the same local network, tap the **Devices / Connect** icon, and select **JamBot**. Audio plays straight into the Mumble channel in 48 kHz stereo Opus and stops transmitting during silence. If the bot is muted, suppressed, or moved out of the configured channel, it won’t transmit there.

To start automatically with your systemd user session (including on a headless server after `loginctl enable-linger "$USER"`), run `mumble-spotify-bot enable`.

## Spotify Jam and chat commands

In Spotify while playing to **JamBot**, start a **Jam** and copy the invite link. Run `mumble-spotify-bot jam` and paste just the HTTPS URL at the prompt. The bot accepts links on `spotify.link` or `open.spotify.com`.

Anyone in the configured channel can send these commands while the bot is there. Replies go only to the sender; a command typed into channel chat is still visible to the channel.

| Command | Private reply |
| --- | --- |
| `!help` | Command summary |
| `!jam` | Link to join the shared Spotify Jam |
| `!np` | Track currently playing on JamBot |
| `!queue` | Up to five upcoming tracks on JamBot |

`!np` and `!queue` read live state from Soloist’s local loopback WebSocket API only while JamBot itself is the active Spotify Connect speaker (with a two-second cooldown across all users). They do not require a separate Spotify Web API app or OAuth login and will not expose listening on your other devices.

Sharing a Jam invite expires **four hours after you paste the link**. Run `mumble-spotify-bot clear` to stop sharing the invite immediately, and end the Jam separately in Spotify.

## Operations

| `mumble-spotify-bot` subcommand | Effect |
| --- | --- |
| `start`, `stop`, `restart` | Control the user service now |
| `enable`, `disable` | Enable and start, or disable and stop, the user service |
| `setup-api-key` | Save your Spotify Soloist API key |
| `pair` | Optionally pair via Spotify Connect in the foreground |
| `jam`, `clear` | Share or stop sharing a Spotify Jam invite URL |
| `status` | Show Soloist speaker state, Jam state, and systemd status |
| `logs` | Show the last 50 journal entries |
| `run` | Run in the foreground, reading the process environment, **not** `mumble.env` |
| `--help` | List all commands |

**Soloist 90-day build expiry:** Official Spotify Soloist builds expire 90 days after release (exiting with code `10`). Refresh the binary anytime with:

```sh
make install-soloist && mumble-spotify-bot restart
```

To update the bot itself, run `git pull --ff-only && make install && mumble-spotify-bot restart`. To remove the service, run `mumble-spotify-bot disable`, remove `~/.config/systemd/user/mumble-spotify-bot.service`, `~/.local/bin/mumble-spotify-bot`, and `~/.local/bin/soloist`, then run `systemctl --user daemon-reload`. The configuration directory remains until you remove it.

### Private files and server identity

The CLI and bot share `$XDG_CONFIG_HOME/mumble-spotify-bot` (normally `~/.config/mumble-spotify-bot`). The bundled unit always looks for `mumble.env` under `~/.config/mumble-spotify-bot`. If you customize `XDG_CONFIG_HOME`, use the same value in the shell and user service so they see the same state.

- `mumble.env` can contain the server password. `soloist/` stores your Soloist API key and Spotify Connect session credentials. Keep the directory private (`0700`) and don’t attach its contents to bug reports.
- `jam.json` stores the invite and expiration time. Expiration stops replies but doesn’t erase the file; `clear` removes it.

By default, the bot verifies server certificates against the system trust store and the configured host. The one exception is `127.0.0.1`: the bot trusts the first certificate on that port and saves its SHA-256 fingerprint in `mumble-PORT.pin`. A changed local certificate blocks reconnects. Verify the replacement before removing **only that port’s pin** and restarting.

For a **self-signed remote server**, ask the administrator for the server certificate’s SHA-256 fingerprint over a trusted channel. They can obtain it from the certificate file with `openssl x509 -in server.pem -noout -fingerprint -sha256`. Put only the value after `=` in `MUMBLE_CERT_SHA256` (64 hexadecimal digits, with or without colons). This replaces the normal checks with an exact certificate match, even on loopback. Update the fingerprint after verifying any replacement certificate.

### Troubleshooting

Start with `mumble-spotify-bot logs`.

| Symptom | What to check |
| --- | --- |
| Connection refused or channel not found | Confirm the server host, port, password, and exact channel path. The bot doesn’t create channels. |
| Certificate verification failed | Check that the hostname matches the certificate. For a self-signed certificate, configure the verified fingerprint as described above. |
| JamBot doesn’t appear in Spotify Connect | Ensure your phone/computer is on the same LAN (not isolated or behind a VPN blocking mDNS UDP 5353), check `mumble-spotify-bot status`, and verify `soloist` hasn’t hit its 90-day build expiry. |
| Private audio bridge failed to start | Confirm `pipewire`, `wireplumber`, `pw-record`, and `pw-link` are installed (`sudo apt install pipewire pipewire-bin wireplumber`). |
| Bot joins but stays silent | Confirm Spotify is playing to **JamBot** (and volume isn’t muted), and check the bot’s channel, mute state, and Speak permission in Mumble. |
| No chat reply | Join the configured channel and send just `!help`. Check text permissions for both accounts. |
| Service stopped after a kick or ban | The bot exits cleanly in these cases. Resolve the server restriction before starting it again. Other failures retry after 20 seconds under systemd. |

## Development

Build and run without installing a service. Stop any running instance first. The `nolibopusfile` tag skips the unused Opus file decoder; the Opus library is still required.

```sh
go build -tags nolibopusfile -o mumble-spotify-bot .
./mumble-spotify-bot --help
MUMBLE_CHANNEL=/Friends ./mumble-spotify-bot run
```

Run `make test` for the test suite. It verifies invite privacy, Soloist CLI argument validation, local WebSocket `!np`/`!queue` handling, Soloist supervision (`SIGTERM` and expired build exit code `10`), and full local + configured-host Mumble integration (including TLS certificate verification, fingerprint matching, and 44.1 kHz float32 stereo playback through the private headless PipeWire bridge). Integration tests skip if `mumble-server` isn’t on `PATH`; no running desktop PipeWire session or Spotify credentials are needed.

When reporting a problem, include your OS, Go, PipeWire, and `soloist --version` output, the command you ran, and relevant redacted log lines. Omit passwords, API keys, and Jam links.

## License

No license has been granted for reuse of this project. Public visibility does not grant permission to redistribute or modify it beyond rights provided by law or GitHub’s terms.
