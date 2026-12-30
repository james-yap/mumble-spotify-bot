# Mumble Spotify Bot

A Linux voice bot that sends stereo audio from a dedicated PipeWire output to one channel on a **local or remote Mumble server**. It can also share a Spotify Jam invite and answer questions about the host’s playback in private messages.

**Spotify is optional.** The bot does not fetch audio from Spotify, control playback, or create a Jam. You choose which local application sends audio to **Mumble Jukebox**. The Spotify commands work independently of that audio.

## Requirements

- A reachable Mumble server. The bot needs permission to enter the target channel, speak, and send text messages.
- A running PipeWire session with `pw-record`. Run the bot and the application supplying audio as the same Linux user. The bundled service uses systemd **user** units.
- Go 1.26 or later with cgo enabled, a C compiler, `pkg-config`, the Opus development library, Git, and Make.

On Debian or Ubuntu, install the build dependencies and PipeWire tools with the following command. Install [Go](https://go.dev/doc/install) separately if the distribution version is older than 1.26.

```sh
sudo apt install git make build-essential pkg-config libopus-dev pipewire-bin
```

## Quick start

Run these commands as your regular user, not root. Start PipeWire on the bot host and make sure your Mumble server is running.

```sh
git clone https://github.com/james-yap/mumble-spotify-bot.git
cd mumble-spotify-bot
make install
export PATH="$HOME/.local/bin:$PATH"
```

`make install` builds the binary in `~/.local/bin`, installs the [user unit](mumble-spotify-bot.service), and reloads systemd. It does not start the bot. Add `~/.local/bin` to your shell’s `PATH` permanently if needed.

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

To switch servers, edit `~/.config/mumble-spotify-bot/mumble.env` ([example](mumble.env.example)). For instance:

```ini
MUMBLE_HOST=voice.example.org
MUMBLE_PORT=64738
MUMBLE_CHANNEL=/Friends
```

Check the password and any certificate fingerprint before changing servers. **A shared Jam follows the bot.** Run `mumble-spotify-bot clear` first if the new channel shouldn’t see the invite or playback information. Apply the change with `mumble-spotify-bot restart` if the service is already running.

### 2. Start and check the bot

```sh
mumble-spotify-bot start
mumble-spotify-bot status
```

Join the same channel in Mumble and send `!help`. You should receive a **private reply**. To start automatically with your systemd user session, run `mumble-spotify-bot enable`.

### 3. Send audio

In your desktop audio mixer, set **only the intended application’s** playback device to **Mumble Jukebox**. Don’t make it the system default or route Mumble’s own output back into it. Anything sent to that device can be heard in the channel.

To play a local WAV file you have permission to share, target the device by name (replace `64738` if you changed the port):

```sh
pw-play --target mumble-jukebox-64738 -P '{ node.dont-fallback = true }' ./example.wav
```

The bot encodes 48 kHz stereo audio as Opus, stops sending during silence, and removes the output when it exits. It doesn’t capture the default microphone or desktop mix. If the bot is muted, suppressed, or moved out of the configured channel, it won’t transmit there.

## Spotify Jam and chat commands

In Spotify, start a Jam and copy the invite link. Run `mumble-spotify-bot jam` and paste just the HTTPS URL at the prompt. The bot accepts links on `spotify.link` or `open.spotify.com`. **No Spotify login is needed to share an invite.**

Anyone in the configured channel can send these commands while the bot is there. Replies go only to the sender; a command typed into channel chat is still visible to the channel.

| Command | Private reply | Requires |
| --- | --- | --- |
| `!help` | Command summary | Nothing extra |
| `!jam` | Link to join the Jam | Shared invite |
| `!np` | Host’s current Spotify track | Shared invite and login |
| `!queue` | Up to five upcoming items | Shared invite and login |

`!np` and `!queue` share a two-second cooldown across all users. They describe the linked **account**, not necessarily the audio going to Mumble or even the Jam itself.

Sharing expires **four hours after you paste the link**. The bot doesn’t check whether the Jam has ended. Run `mumble-spotify-bot clear` to stop sharing the invite and playback information immediately. End the Jam separately in Spotify. Neither action stops the PipeWire stream.

### Optional: link the host’s Spotify account

1. Create an app in the [Spotify developer dashboard](https://developer.spotify.com/dashboard) with Web API access. Register the redirect URI **`http://127.0.0.1:8898/callback`** exactly, including the path.
2. On the bot host, run `mumble-spotify-bot login YOUR_CLIENT_ID`. Use the **client ID**, not a client secret.
3. Open the printed URL in a browser and approve access within five minutes. Check the terminal for `Linked Spotify (read-only).` The bot uses OAuth with PKCE and requests only `user-read-playback-state`.

If the browser is on another machine, start an SSH session with this loopback tunnel **before** running `login` in that session:

```sh
ssh -L 127.0.0.1:8898:127.0.0.1:8898 user@bot-host
```

Run `mumble-spotify-bot logout` to delete the local tokens and invite. To revoke the app’s access at Spotify as well, use [your account’s Apps page](https://www.spotify.com/account/apps/).

## Operations

| `mumble-spotify-bot` subcommand | Effect |
| --- | --- |
| `start`, `stop`, `restart` | Control the user service now |
| `enable`, `disable` | Enable and start, or disable and stop, the user service |
| `status` | Show whether credentials are saved, whether an invite is shared, and systemd status |
| `logs` | Show the last 50 journal entries |
| `run` | Run in the foreground, reading the process environment, **not** `mumble.env` |
| `--help` | List all commands |

To update, run `git pull --ff-only` and `make install` in the checkout, then `mumble-spotify-bot restart`. To remove the service, run `mumble-spotify-bot disable` and `mumble-spotify-bot logout`, remove `~/.config/systemd/user/mumble-spotify-bot.service` and `~/.local/bin/mumble-spotify-bot`, then run `systemctl --user daemon-reload`. The configuration directory remains until you remove it.

### Private files and server identity

The CLI and bot share `$XDG_CONFIG_HOME/mumble-spotify-bot` (normally `~/.config/mumble-spotify-bot`). The bundled unit always looks for `mumble.env` under `~/.config/mumble-spotify-bot`. If you customize `XDG_CONFIG_HOME`, use the same value in the shell and user service so they see the same state.

- `mumble.env` can contain the server password. `account.json` contains OAuth tokens. These files are **not encrypted**. Keep the directory private and don’t attach its contents to bug reports.
- `jam.json` stores the invite and expiration time. Expiration stops replies but doesn’t erase the file; `clear` removes it.

By default, the bot verifies server certificates against the system trust store and the configured host. The one exception is `127.0.0.1`: the bot trusts the first certificate on that port and saves its SHA-256 fingerprint in `mumble-PORT.pin`. A changed local certificate blocks reconnects. Verify the replacement before removing **only that port’s pin** and restarting.

For a **self-signed remote server**, ask the administrator for the server certificate’s SHA-256 fingerprint over a trusted channel. They can obtain it from the certificate file with `openssl x509 -in server.pem -noout -fingerprint -sha256`. Put only the value after `=` in `MUMBLE_CERT_SHA256` (64 hexadecimal digits, with or without colons). This replaces the normal checks with an exact certificate match, even on loopback. Update the fingerprint after verifying any replacement certificate.

### Troubleshooting

Start with `mumble-spotify-bot logs`.

| Symptom | What to check |
| --- | --- |
| Connection refused or channel not found | Confirm the server host, port, password, and exact channel path. The bot doesn’t create channels. |
| Certificate verification failed | Check that the hostname matches the certificate. For a self-signed certificate, configure the verified fingerprint as described above. |
| No Jukebox output | Check that `pw-record` is installed, `pw-link -i` lists the sink, and PipeWire runs in the bot’s user session. |
| Bot joins but stays silent | Check the application’s output device, bot channel, mute state, and Speak permission. Recheck routing after a restart. |
| No chat reply | Join the configured channel and send just `!help`. Check text permissions for both accounts. |
| Spotify lookup fails | Check `status`, the host’s active player, and the app’s access to the account. Repeat `login` if token refresh failed. |
| Service stopped after a kick or ban | The bot exits cleanly in these cases. Resolve the server restriction before starting it again. Other failures retry after 20 seconds under systemd. |

## Development

Build and run without installing a service. Stop any running instance first. The `nolibopusfile` tag skips the unused Opus file decoder; the Opus library is still required.

```sh
go build -tags nolibopusfile -o mumble-spotify-bot .
./mumble-spotify-bot --help
MUMBLE_CHANNEL=/Friends ./mumble-spotify-bot run
```

Run `make test` for the test suite. `TestInvitePrivacy` checks rejected invite URLs and expiration. `TestLocalMumble` and `TestConfiguredMumble` start temporary servers on separate loopback addresses, check private replies, send a short left-channel test tone, and check sink cleanup. The configured-host test also checks certificate verification and fingerprint matching. Both integration tests skip if `mumble-server` isn’t on `PATH`; otherwise they require a running PipeWire session, `pw-record`, `pw-link`, and `pw-play`. No Spotify credentials are needed.

To run only the offline invite checks:

```sh
go test -tags nolibopusfile -run '^TestInvitePrivacy$' .
```

When reporting a problem, include your OS, Go and PipeWire versions, the command you ran, and relevant redacted log lines. Omit passwords, tokens, authorization URLs, and Jam links.

## License

No license has been granted for reuse of this project. Public visibility does not grant permission to redistribute or modify it beyond rights provided by law or GitHub’s terms.
