# اوا ۴ (Ava 4)

A small, self-hostable voice chat: Go server, Go desktop client with a custom
browser UI. Opus (or a lighter built-in codec), WebSocket signalling, UDP media.

> GitHub repository slug: `ava-4`. Internal Go module and binary names remain
> `tsopen` (`tsopen-server`, `tsopen-client`).

## Layout

```
cmd/tsopen-server/     server entrypoint
cmd/tsopen-client/     client entrypoint (CLI mode, or -ui for the desktop UI)
internal/proto/        versioned wire protocol (JSON over WS, binary media headers)
internal/audio/        codecs, jitter buffer, PCM helpers, WAV I/O
internal/server/       server: channels, roles, permissions, media relay
internal/client/       client: session, reconnect, devices, Web UI bridge
internal/client/web/   custom UI (index.html, app.js, style.css) - embedded
config.example.toml    sample server config
Makefile               build, test, run
```

## Requirements

Go 1.22+. Nothing else - the UI is plain HTML/CSS/JS embedded in the binary,
so there is no `npm install` and no build step.

## Build and test

```sh
make build     # bin/tsopen-server, bin/tsopen-client
make test      # full suite (includes the reconnect test, ~20s)
make test-fast # skips the heartbeat-based reconnect test
```

The wire parsers have `go test` fuzz targets (`FuzzParseMedia`, `FuzzOpenMedia`,
`FuzzJitterBuffer`, `FuzzReplayWindow` in `internal/proto/fuzz_test.go`):

```sh
go test ./internal/proto -run '^$' -fuzz FuzzOpenMedia -fuzztime 30s
```

## Run

Server:

```sh
cp config.example.toml config.toml
make run-server          # or: bin/tsopen-server -config config.toml -v
```

Client, desktop UI (backend on :8765, open the printed URL):

```sh
bin/tsopen-client -ui 127.0.0.1:8765 -url ws://localhost:9987/ws -name alice
```

The UI backend speaks plain HTTP by default. Pass a certificate to serve it
over TLS (browsers then need `https://`):

```sh
bin/tsopen-client -ui 127.0.0.1:8765 -ui-cert cert.pem -ui-key key.pem -name alice
```

The UI bridge is protected by a random per-process token: it is injected into
`index.html` only, and every `/api/*` request plus the WebSocket and video
streams must present it. Origin checks, method checks and
`Content-Type: application/json` on writes are enforced, so other pages open
in the same browser cannot drive the local API. Audio in the browser: the
`Send mic` button streams your microphone to the session, and remote speakers
are played back through a jitter buffer (PTT gating and Mute apply). Browser
media APIs require a secure origin - `http://127.0.0.1` counts, but a LAN
address needs `-ui-cert`/`-ui-key` or a reverse proxy.

Client, headless CLI (send a WAV, record the reply):

```sh
bin/tsopen-client -url ws://localhost:9987/ws -name alice \
  -in voice.wav -out received.wav -seconds 5
```

Recording one file per speaker instead of a single mix:

```sh
bin/tsopen-client -url ws://localhost:9987/ws -name recorder \
  -out-dir rec/ -seconds 30
```

`-out-dir` writes `rec/mix.wav` plus one `<name>-<mediaID>.wav` per speaker,
so a session recording can be split without post-processing. Names come from
the roster; unknown speakers fall back to `peer-<mediaID>`. Everything is held
in RAM until exit, which suits minutes, not hours.

Two clients in one channel - run the second with a different `-identity`
file and the same `-channel`:

```sh
bin/tsopen-client -ui 127.0.0.1:8766 -url ws://localhost:9987/ws -name bob \
  -identity bob.key
```

## Install

### Docker

```sh
docker build -t tsopen .
docker run -d --name tsopen \
  -p 9987:9987/tcp -p 9988:9988/udp \
  -v tsopen-data:/data tsopen
```

The image runs as uid 10001, keeps state in `/data/tsopen-state.json` and has
a `HEALTHCHECK` on `http://127.0.0.1:9987/healthz`. To change the config,
mount your own file: `-v $PWD/config.toml:/etc/tsopen/config.toml:ro`
(remember to move `state_file` to `/data/` so it stays writable).

### systemd

```sh
sudo install -m755 bin/tsopen-server /usr/local/bin/tsopen-server
sudo useradd -r -s /usr/sbin/nologin -d /var/lib/tsopen tsopen
sudo install -d -o tsopen -g tsopen /etc/tsopen /var/lib/tsopen
sudo install -m640 -o root -g tsopen config.example.toml /etc/tsopen/config.toml
sudo install -m644 deploy/tsopen-server.service /etc/systemd/system/
sudo systemctl daemon-reload && sudo systemctl enable --now tsopen-server
```

Set `state_file = "/var/lib/tsopen/tsopen-state.json"` in
`/etc/tsopen/config.toml` so channels and bans survive a restart. Logs go to
the journal: `journalctl -u tsopen-server -f`.

Firewall: open TCP `9987` (WebSocket) and UDP `9988` (media). If you set
`tls_cert`/`tls_key`, signalling moves to `wss://` and clients must use that
scheme.

## Config

`config.example.toml` documents every key. Notes:

- `listen` = WebSocket signalling, `media_listen` = UDP media.
- Comments must be on their own line; the loader is a small hand parser.
- `tls_cert` + `tls_key` switch signalling to `wss://` (TLS 1.2+).
- `users.<fingerprint> = "name:role"` assigns roles to identities.
  Roles: `admin`, `moderator`, `guest`, `restricted`.
- Each `[[channel]]` may set `password`, `role` (minimum role to join) and
  `max_users`.

## Channel management

Admins can manage channels live from the UI (buttons on each channel) or the
client bridge (`POST /api/channel`), no restart needed:

- `create` — new channel, optionally under a `parent` (for future nesting).
- `edit` — rename / change password / role / max users (pointer fields: only
  sent fields change).
- `move` — reorder inside the parent list (target swaps, minimum 2 channels).
- `delete` — removes the channel; its members are moved back to the lobby and
  get a `joined` event. The lobby itself cannot be edited or deleted.

Only `admin` has the permission; everyone else gets `err-denied` and the
channel list is untouched.

## Moderation

`TMod` (`proto.ModRequest{Action, Target, Reason, Duration}`) carries four
actions: `mute`, `unmute`, `kick`, `ban`. `Target` is the session id, so
moderators act on a live session and a kicked client that reconnects gets a
new id. The server checks the caller's role and `PermKick`; everyone else gets
`err-denied`. The reply is `RMod` followed by a fresh roster.

A server mute is separate from the client's own self-mute (`setMute`): it
lives on the session, cannot be cleared by the muted client, survives rekey,
and drops audio server-side. It shows up as `muted: true` on the member in
every roster so everyone sees who was silenced. `kick` closes the socket with
a `kicked` error; `ban` also records the ban (see below).

The client treats `banned` as terminal: it stops retrying and reports
`ErrBanned`, so a banned identity does not hammer the server. `Manager.Add`
replaces such a dead session instead of handing it out again.

## Bans

`server.AddBan(identity, ttl)` bans an identity until the deadline: new logins
are refused with `banned` and live sessions of that identity are closed. The
ban list lives in memory unless `state_file` is set, in which case bans and
channels are written to that file (mode `0600`, it holds channel passwords)
after every change and read back on startup. Expired bans are pruned on load
and on every ban check, so a ban that lapses while the server is down does not
come back. A corrupt or unreadable file is logged and ignored: the server
starts from the config instead of refusing to boot.

The server takes an exclusive `flock` on `<state_file>.lock` for its lifetime.
A second instance pointed at the same file refuses to start (it would clobber
the first one's writes); give it a different `state_file` or a different port.

## Reconnect and resume

The client reconnects on its own with exponential backoff. When the server
has resume on (`resume_ttl`, default 120s) it also hands out a `resumeToken`
in `welcome`; a reconnecting client sends `resume` instead of `login` and
gets its session id, media id and channel seat back. Keeping the media id
matters: peers bind their E2E sender keys to it, so a fresh id would force a
full key exchange with everyone in the channel.

The token is bound to the identity fingerprint and the resume is signed, so a
token sniffed on a plain `ws://` link is not enough to take over a session:

1. client sends `resume` with token + identity (no signature);
2. server answers `challenge` with a one-shot 32-byte nonce;
3. client signs `nonce || token || identity` with its ed25519 identity key
   (`proto.ResumeProof`) and resends `resume` with `sig`;
4. server verifies against the public key inside the fingerprint, burns the
   nonce and rotates the token.

The nonce lives only on that connection and is cleared after every verify
attempt. Once the window passes the server refuses the token and the client
falls back to a normal login. Signing stops replay of a captured token; it
does not stop an active man-in-the-middle on `ws://` — use `wss://`
(`tls_cert`/`tls_key`) for anything beyond loopback.

## Codecs

`codec = "adpcm"` (default, low bandwidth), `"pcm16"` (raw, for debugging) or
`"opus"` (best quality, needs `-tags opus` and libopus). Clients may ask
for a different codec per session; the server relays whatever the channel
negotiates.

Opus is opt-in at build time because it needs cgo:

```sh
sudo apt install libopus-dev pkg-config   # Debian/Ubuntu
make build-opus                          # or: go build -tags opus ./...
make test-opus                           # runs the Opus round-trip tests
```

Without the tag the client falls back to the pure-Go codecs and `"opus"` is
rejected with a clear error. If libopus lives outside the loader path (a
prefix install, no root), point the loader at it:
`LD_LIBRARY_PATH=$HOME/opus/lib go test -tags opus ./...`.

## Protocol

`internal/proto` owns the wire format and `Version`. Every message is
`{"type": "...", "version": N, ...}` over WebSocket; media frames go over UDP
with a small binary header (session id, sequence, codec, payload).

### Media encryption

Media is end-to-end encrypted and the relay is not trusted:

- Each client sends an ephemeral X25519 public key (`type: "key"`); the server
  answers with every member's public key (`type: "keys"`).
- Both sides derive a pairwise key:
  `HKDF-SHA256(X25519(priv, peerPub), salt = min(pub)||max(pub), "tsopen-media-v2")`,
  used as AES-256-GCM.
- On the wire: `version(1) || dst(4) || src(4) || nonce(12) || ciphertext`.
  `dst`/`src` stay cleartext so the relay can route, and both are
  authenticated as AAD, so the relay cannot redirect or forge a frame.
- The server only ever holds public keys. It relays sealed frames by media id
  after checking that `src` matches the address the frame came from, that the
  recipient is in the same channel, and that the sender is speaking.

Limitation: one sealed copy per recipient, so cost grows with channel size
(`BenchmarkSealFor` in `internal/client`: ~0.7µs for 1 peer, ~4.7µs for 8,
~23µs for 32, per 20ms frame). That is well inside the frame budget at normal
channel sizes, and sender keys are not used because a shared channel key would
let any member impersonate another (the frame's `src` would no longer be bound
to one peer). Revisit only if channels grow into hundreds of members.

## Known limits

- UI is served by the client backend; it is not a full native window.
- Reconnect uses a fixed short backoff and re-joins the last channel.
- Media encryption is pairwise per member; a channel with many speakers
  multiplies packets. No forward secrecy across restarts: keys are per
  connection.
- The reconnect test rebinds the same TCP port, so it is skipped on hosts
  where the port cannot be rebound immediately.
