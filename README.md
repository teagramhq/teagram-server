<p align="center">
  <img src="https://raw.githubusercontent.com/teagramhq/.github/main/assets/brand/png/t-primary-256.png" width="128" height="128" alt="Teagram logo">
</p>

<h1 align="center">Teagram Server</h1>

<p align="center">The server for Teagram, self-hosted messaging that speaks the Telegram protocol.</p>

<p align="center">
  <a href="https://teagram.io">teagram.io</a> ·
  <a href="https://web.teagram.io">Open Teagram Web</a> ·
  <a href="https://github.com/teagramhq/teagram-server">Server</a> ·
  <a href="https://github.com/teagramhq/teagram-web">Web client</a> ·
  <a href="https://github.com/teagramhq/teagram-desktop">Mac app</a>
</p>

```mermaid
flowchart LR
  web["Teagram Web<br/>built for your server"]
  mac["Teagram for Mac"]

  subgraph host["Your Linux host"]
    caddy["Caddy<br/>HTTPS"]
    haproxy["HAProxy<br/>TCP"]
    server["Teagram Server"]
    postgres[("Postgres<br/>accounts and messages")]
    media[("Media storage<br/>local disk or S3-compatible")]
  end

  web -->|"WebSocket, 443"| caddy
  mac -->|"server discovery, 443"| caddy
  mac -->|"MTProto, 2443"| haproxy
  caddy --> server
  haproxy --> server
  server --> postgres
  server --> media
```

## Status

Teagram is in early development. Expect breaking changes, and don't rely on it for anything important yet.

Ordinary chat messages are not end-to-end encrypted: whoever operates a server can read them. Voice and video calls and stories are not supported.

## Get started

- [Run your own server](docs/self-hosting.md). You need a Linux host and a public DNS name for it.
- Then connect with [Teagram for Mac](https://github.com/teagramhq/teagram-desktop/releases), or [build Teagram Web](https://github.com/teagramhq/teagram-web#build) for your server.

## Features

- Sign-in with a username and password, no phone number. Phone and QR sign-in are not supported.
- Open, invite-only or closed sign-up. You issue invites, and can let members issue a weekly quota of their own.
- Private chats, groups and channels, with reactions, polls, folders, search and drafts.
- Photos, files, stickers and custom emoji.
- Bot accounts that you create, with a small Bot API: `getMe`, `sendMessage` and `getUpdates`.
- An optional admin dashboard with server metrics.

## Build

You need Git, GNU make and Go, in the version named in [go.mod](go.mod).

```sh
git clone https://github.com/teagramhq/teagram-server.git
cd teagram-server
make build
```

[Running the tests](docs/testing.md) describes what the tests need.

## Documentation

| Document | Contents |
|---|---|
| [Self-hosting](docs/self-hosting.md) | Install, back up and update a server on one Linux host |
| [Configuration](docs/configuration.md) | Every environment variable the server reads |
| [Connecting clients](docs/clients.md) | Discovery, enrollment, sign-in and invites |
| [Admin observability](docs/observability.md) | The admin dashboard and its metrics |
| [Security](docs/security.md) | Protection of the admin login and of password checks |
| [Sticker bundles](docs/sticker-bundles.md) | Adding your own sticker and custom emoji packs |
| [Migrations](docs/migrations.md) | Changing the database schema |
| [Testing](docs/testing.md) | The test harness and how to run it |
| [Roadmap](ROADMAP.md) | What the server implements and its known limits |

## License

Teagram Server is licensed under the GNU Affero General Public License v3.0 or later (AGPL-3.0-or-later); see [LICENSE](LICENSE). It uses the exported packages from [gotd](https://github.com/gotd/td) for MTProto support.

Teagram is software. Its authors hold no liability for what operators or users
do with a self-hosted Teagram instance. Each instance's operator and its users
are responsible for the content on that instance, including sticker and emoji
packs users import.

## Not affiliated with Telegram

Teagram is an independent project. It is not affiliated with, endorsed by or connected to Telegram. "Telegram" is a trademark of its owner, used here only to describe protocol compatibility.
