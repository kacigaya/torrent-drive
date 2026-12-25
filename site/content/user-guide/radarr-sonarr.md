---
title: Radarr and Sonarr
description: Use Torrent Drive as the download client for Radarr and Sonarr, so Seerr requests are searched and saved to Google Drive.
---

# Radarr and Sonarr

The worker can serve a small qBittorrent-compatible API. Radarr and Sonarr then
use Torrent Drive as a download client. Seerr sends requests to them, they
search your indexers, and Torrent Drive saves the chosen release to Google Drive.

Radarr and Sonarr must see the Drive folders on disk, for example through an
`rclone` mount of the same Google account.

## Set up

1. Create one Drive folder for each app, inside the mounted part of your Drive.
   Keep them outside the Radarr and Sonarr library folders.
2. In the dashboard, open **Settings** and turn on **Radarr and Sonarr**. Enter a
   listen address that they can reach, a username, and a password of 16 or more
   characters.
3. For each category, choose its Drive folder. Then enter the same folder as
   Radarr or Sonarr sees it. Save.
4. In Radarr and Sonarr, add a **qBittorrent** download client. Enter the host,
   port, username, password, and category. Leave the post-import category empty,
   keep both priorities on **Last**, and keep **Remove Completed** on.

If the worker cannot use a saved address after a restart, it tries again every
15 seconds, and Settings shows a warning. The bundled Compose files do not
publish a port for this API.

## Use a config file instead

A config file sets the API before the first save in Settings. After that, the
saved settings replace it.

1. Get the folder IDs with `torrent-drive folders --parent PARENT_ID`.
2. Save a private config file that only the worker can read:

   ```json
   {
     "listen": "127.0.0.1:8090",
     "username": "arr",
     "password": "A_RANDOM_PASSWORD_OF_16_OR_MORE_CHARACTERS",
     "categories": {
       "radarr": {"folder": "DRIVE_FOLDER_ID", "path": "/data/Downloads/radarr"},
       "sonarr": {"folder": "DRIVE_FOLDER_ID", "path": "/data/Downloads/sonarr"}
     }
   }
   ```

   `path` is the same folder as Radarr or Sonarr sees it. `listen` needs an IP
   address that they can reach.
3. Start the worker with `--qbittorrent-api /path/to/config.json`.

## What to expect

- The API uses plain HTTP. Keep it on loopback or a private network.
- Only the categories that you configure exist. Transfers from the dashboard or
  the CLI do not appear in Radarr or Sonarr.
- A finished transfer is reported as moving for two minutes, so the mount can
  list all its files before the import.
- After an import, the transfer stays in the dashboard, and **Open** shows the
  library folder. You can seed it from there. It no longer appears in the app.
- If you clear a transfer from the dashboard before the import, the app cannot
  import it.
- Removing a transfer in the app never deletes files in Google Drive, because
  imported files keep their Drive IDs. Delete the files of a cancelled transfer
  yourself.
- Seed goals are ignored.
- A failed transfer shows a warning. Remove and blocklist it in Radarr or Sonarr
  to search for another release.
- A magnet must have a tracker. Links to `.torrent` files are not fetched.
- The queue holds 16 unfinished transfers, including those from the dashboard.
  When it is full, new releases are refused. Finished transfers do not count.
