<img src="icon.png" width="96" align="right" alt="">

# colibri-matrix

A Matrix ↔ [Colibri](https://colibri.social) puppeting bridge. It works with any Matrix
homeserver and with [Beeper](https://www.beeper.com) (as a self-hosted bridge).

Colibri Spaces work like Discord servers here: each Space becomes a Matrix space, and **you choose
which channels come in**. Messages you send from Matrix are posted by your own Colibri account.

## Features

- Sign in with atproto OAuth (Bluesky or any PDS). The bridge asks for Colibri's
  "messages" permission and the few account calls it needs. It never asks for the whole account,
  so it can't change your profile or delete your account.
- Spaces → Matrix spaces, channels → rooms, chosen per channel (`bridge`, `unbridge`).
- Text with formatting (bold, italic, code, quotes, lists, links, spoilers), replies, edits,
  deletions, reactions and attachments, both ways; forwards from Colibri.
- Recent history when a channel is bridged, and catch-up of what was missed while the bridge was off.
- Read receipts from Matrix move your read position on Colibri.
- Mentions as Matrix pills, and link previews from Colibri's embeds.
- Custom emoji shown as images, in messages and reactions. From Matrix you can add a custom emoji
  reaction that is already on a message (clicking it); Matrix clients can't pick other custom emoji.
- Several users per bridge.

Not bridged (yet): threads, voice channels' calls, sending new custom emoji from Matrix.

## How it works

Two processes in one bridge:

- **`colibri-matrix`** (Go) is a [mautrix bridgev2](https://github.com/mautrix/go) bridge: rooms,
  spaces, encryption, backfill, commands.
- **`sidecar/`** (Node.js 22+) uses the official
  [`@colibri-social/sdk`](https://www.npmjs.com/package/@colibri-social/sdk) for everything Colibri:
  the live event socket, writes, uploads, and atproto OAuth. The bridge starts it and talks to it
  over stdin/stdout. When Colibri's API changes, updating the SDK is usually enough.

## Choosing channels

Talk to the bridge bot in its management room:

```
login                      sign in (asks for your handle, then gives you a link)
spaces                     list your Spaces, numbered
channels 2                 list Space 2's channels, numbered (✅ = bridged)
bridge 2 1 3 5-7           bring channels 1, 3, 5, 6, 7 of Space 2 into Matrix
bridge zelk.space general  names work too, for Spaces and channels
bridge 2                   bring all of Space 2, including channels made later
unbridge 2 3               take channel 3 out of Matrix (nothing changes on Colibri)
unbridge 2                 take the whole Space out
```

A Space can also be named instead of numbered: `channels colibri hq`.

## Signing in: OAuth setup

atproto OAuth needs the bridge's client metadata at a public HTTPS address. Two ways:

1. **Recommended: a public address.** Set `network.oauth.public_url` (e.g.
   `https://example.com/colibri`) and `network.oauth.listen` (e.g. `127.0.0.1:29352`), and proxy
   that path to that address. Example for nginx:

   ```nginx
   location /colibri/ {
       proxy_pass http://127.0.0.1:29352;
   }
   ```

   The bridge serves `client-metadata.json`, `jwks.json` and `callback` there. Sign-ins finish
   on their own, and last indefinitely (a confidential client: the signing key stays in
   `data_dir`).

2. **No public address.** Leave `public_url` empty. The bridge then uses a loopback client:
   users open the sign-in link, and paste back the `http://127.0.0.1/callback?…` address their
   browser ends on. atproto limits such sessions to two weeks, after which users sign in again.

## Running it

### With Beeper (self-hosted bridge)

```sh
bbctl config -t bridgev2 -o config.yaml sh-colibri
./colibri-matrix -c config.yaml        # first run adds the `network:` section, then edit it
```

### With any Matrix homeserver

```sh
./colibri-matrix -e                     # writes an example config.yaml
# edit config.yaml (homeserver, appservice, permissions, network.oauth…)
./colibri-matrix -g                     # writes registration.yaml, add it to your homeserver
./colibri-matrix
```

### Docker

```sh
docker build -t colibri-matrix .
docker run -v $PWD/data:/data colibri-matrix
```

The image keeps its config, database and `colibri-data` (OAuth key and sessions) in `/data`.
Set `network.sidecar.script: /opt/colibri-matrix/sidecar/index.mjs` and
`network.sidecar.data_dir: /data/colibri-data`.

### From source

Go 1.26+ and Node.js 22+:

```sh
go build -tags goolm -o colibri-matrix ./cmd/colibri-matrix
(cd sidecar && npm ci)
```

## Config (`network:` section)

| Key | Meaning |
|---|---|
| `appview`, `appview_did` | The Colibri AppView. Leave as is unless you run your own. |
| `sidecar.node` | Path to the Node.js binary. |
| `sidecar.script` | Path to `sidecar/index.mjs`. |
| `sidecar.data_dir` | OAuth signing key, sessions and catch-up cursors. Keep it private, back it up. |
| `oauth.public_url`, `oauth.listen`, `oauth.client_name` | See "Signing in" above. |
| `displayname_template` | Names of Colibri users in Matrix. |
| `channel_name_template` | Room names. Variables: `.Name`, `.Category`, `.SpaceName`. |

## Status

Early. Colibri's API is in beta (`social.colibri.beta.*`) and may change. Issues and pull requests
are welcome.

The icon is Colibri's logo, from colibri.social. This project isn't made by Colibri's team. Colibri is open source software by Louis Escher and
Reuben Tier.

## License

AGPL-3.0-or-later. See [LICENSE](LICENSE).
