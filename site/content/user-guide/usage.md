---
title: Usage
description: Use the Torrent Drive dashboard, configure optional settings, and control jobs from the CLI.
---

# Usage

## Dashboard

The dashboard accepts a magnet link or a `.torrent` file. You can:

- Choose a Drive folder for each transfer.
- Choose which files of a torrent to save.
- Follow progress and speed.
- Move waiting transfers up or down in the queue.
- Pause, resume, or retry a transfer.
- Open verified results in Google Drive.
- Clear completed transfers from the list. The files stay in Drive.

Private trackers sometimes need the `.torrent` file, because peers do not share
magnet metadata. DHT and peer exchange stay off unless you allow public
discovery for a public magnet.

### Choose files

Turn on **Choose files first** when you add a transfer. The transfer waits for
your selection when the torrent has more than one file. A `.torrent` file shows
its list at once. A magnet link must get a transfer slot and find peers first.

To change the selection later, pause the transfer, open **Details**, and click
**Change files**. Files that are already verified in Drive stay selected. You
cannot change the files of a finished transfer.

A piece can hold parts of two files, so the worker can download a small part of
a file that you left out. It never saves that part to Drive.

### Queue order

Use the arrows on a transfer in **Up next** to change its position. The worker
starts ready transfers from the top. A move does not stop a running transfer.

## Settings

Click **Settings** in the dashboard. You can:

- Connect or reconnect Google Drive.
- Choose the default Drive folder.
- Set one to three simultaneous transfers.
- Set the download limit of each transfer and the upload limit for all peers.
- Set the ratio limit that stops seeding.
- Turn on the [Radarr and Sonarr API](/docs/user-guide/radarr-sonarr/).
- Add a link to your qBittorrent dashboard.

Changes apply without a restart. After the first save, the saved values replace
`DRIVE_FOLDER_ID`, `QBITTORRENT_URL`, `UPLOAD_RATE`, and the
`--qbittorrent-api` file. An upload limit of `0` also stops all seeding.

The port, the origin, and the VPN are part of the deployment, so they stay out
of the dashboard.

### Launch values

Set these optional values in `.env`:

| Setting | Default | Purpose |
| --- | --- | --- |
| `PORT` | `8080` | Dashboard port on host loopback |
| `ORIGIN` | `http://127.0.0.1:8080` | Exact browser origin for Host and CSRF checks |
| `DRIVE_FOLDER_ID` | Empty | Until you save Settings: preselect a destination folder |
| `QBITTORRENT_URL` | Empty | Until you save Settings: add a link to your qBittorrent dashboard |
| `UPLOAD_RATE` | `1024` | Until you save Settings: maximum KiB/s for jobs with peer uploads on; `0` turns peer uploads off |

Run `docker compose up -d` to apply changes. When you change `PORT`, also change
the port in `ORIGIN`.

## CLI

The CLI talks to the worker through a private Unix socket:

```bash
docker compose exec worker torrent-drive status --watch
docker compose exec worker torrent-drive folders
docker compose exec worker torrent-drive pause --job JOB_ID
docker compose exec worker torrent-drive retry --job JOB_ID
docker compose exec worker torrent-drive up --job JOB_ID
docker compose exec worker torrent-drive down --job JOB_ID
```

File selection is available only in the dashboard.

Submit a torrent from the CLI:

```bash
docker compose exec worker torrent-drive submit --folder FOLDER_ID \
  --magnet 'magnet:?xt=urn:btih:...'
```

Add `--public-discovery` only for a public magnet with no tracker. Never use it
for a private torrent.

## Peer uploads

Uploads are off by default. Turn on **Upload to peers** when you add a transfer,
or pass `--peer-upload` to `submit`, to let peers download from that job while
it runs.

**Upload limit** in Settings sets the maximum rate in KiB/s, from `0` to
`16384`. Set it to `0` to refuse every peer upload. `UPLOAD_RATE` in `.env`, or
`--upload-rate` on `serve`, sets the value before the first save.

- The worker uploads only to peers that also send it pieces.
- It can share only the piece that is in RAM, so uploads stay small.
- It never uploads for a private torrent.
- It stops when the job ends.
- A peer can ask for a piece the worker already removed from RAM. The worker
  then drops that peer, which can slow the download.

## Seeding finished transfers

Click **Seed** on a verified transfer, or run `torrent-drive seed --job JOB_ID`,
to share it with peers again. The worker reads the pieces back from Google
Drive while peers ask for them. Click **Stop seeding**, or run
`torrent-drive unseed --job JOB_ID`, to stop.

- At most four transfers seed at a time, and they share the upload limit.
- **Ratio limit** in Settings stops seeding when the sent data reaches that many
  times the transfer size. `0`, the default, means no limit. The worker checks
  every 10 seconds, so a transfer can send a little more.
- The sent total includes peer uploads during the download, and it stays after a
  restart. Data sent before you installed this version is not counted.
- If you saved only some files, the worker shares only the pieces that it has in
  full.
- Seeding uses Drive download bandwidth and quota for every piece peers fetch.
- Private torrents can seed, so check your tracker's client rules.
- The worker finds peers through trackers only, and does not accept incoming
  connections, so a trackerless magnet finds no peers.
- Seeding resumes after a worker restart. If a file changed or left Drive,
  seeding stops and the transfer shows why.

Uploading makes you a distributor of the content. Check the law and your
provider's rules before you turn it on.
