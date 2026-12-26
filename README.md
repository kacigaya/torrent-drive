<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/branding/logo-white.svg">
    <img src="docs/branding/logo-black.svg" alt="Torrent Drive logo" width="140">
  </picture>
</p>

<h1 align="center">Torrent Drive</h1>

<p align="center">
  <strong>Download torrents to Google Drive with bounded RAM.</strong><br>
  <em>Original files. No payload on disk.</em>
</p>

<p align="center">
  <a href="https://go.dev"><img alt="Go 1.27" src="https://shieldcn.dev/badge/Go-1.27-171717.svg?variant=secondary&amp;logo=go&amp;logoColor=ffffff"></a>
  <a href="https://nextjs.org"><img alt="Next.js 16.4.6" src="https://shieldcn.dev/badge/Next.js-16.4.6-171717.svg?variant=secondary&amp;logo=nextdotjs&amp;logoColor=ffffff"></a>
  <a href="https://bun.sh"><img alt="Bun 1.4.4" src="https://shieldcn.dev/badge/Bun-1.4.4-171717.svg?variant=secondary&amp;logo=bun&amp;logoColor=ffffff"></a>
</p>

<p align="center">
  <a href="https://kacigaya.github.io/torrent-drive/"><strong>Documentation</strong></a> ·
  <a href="https://kacigaya.github.io/torrent-drive/docs/getting-started/quick-start/">Quick start</a> ·
  <a href="https://kacigaya.github.io/torrent-drive/docs/reference/limits/">Limits</a>
</p>

Each transfer streams verified pieces to Google Drive through a fixed 64 MiB
RAM window. Up to three transfers run at once.

## Features

- Submit magnet links and `.torrent` files from a web dashboard or the CLI.
- Keep the original folder tree, or choose only some files.
- Change the queue order, limit speeds, and stop seeding at a ratio.
- Connect Google Drive and change settings from the dashboard.
- Verify torrent pieces before upload and Drive checksums after upload.
- Resume interrupted uploads from saved checkpoints.
- Connect Radarr and Sonarr through a
  [qBittorrent-compatible API](https://kacigaya.github.io/torrent-drive/docs/user-guide/radarr-sonarr/).
- Run with Docker Compose on Linux ARM64 and AMD64, with an optional VPN.

## Quick start

```sh
git clone https://github.com/kacigaya/torrent-drive.git
cd torrent-drive
cp .env.example .env
docker compose build
mkdir -m 700 secrets   # save your Desktop OAuth client as secrets/client.json
docker compose --profile setup run --rm -T \
  -p 127.0.0.1:53682:53682 authorize < secrets/client.json
docker compose up -d
```

Open <http://127.0.0.1:8080>. The [quick start guide](https://kacigaya.github.io/torrent-drive/docs/getting-started/quick-start/)
explains each step, including [Google OAuth](https://kacigaya.github.io/torrent-drive/docs/getting-started/google-oauth/)
and [remote servers](https://kacigaya.github.io/torrent-drive/docs/user-guide/remote-access/).

AI coding agents can set it up with the
[`torrent-drive-setup` skill](.agents/skills/torrent-drive-setup/SKILL.md).

The dashboard has no login. Keep it on loopback or behind an authenticated
proxy. Read [SECURITY.md](SECURITY.md).

## License

[MIT](LICENSE).
