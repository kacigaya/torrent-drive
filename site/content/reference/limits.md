---
title: Limits
description: Torrent Drive size, memory, CPU, speed, and peer limits, and what they mean for large transfers.
---

# Limits

## Fixed limits

- Up to three active torrents (one to three in Settings), each up to 256 GiB and 4,096 files.
- Pieces of up to 64 MiB.
- Per active torrent: a 64 MiB window of pieces, and an 8 MiB upload buffer.
- Worker: 768 MiB RAM, no swap, two CPUs, and 128 processes or threads.
- Dashboard: 128 MiB RAM, no swap, and half of one CPU.
- Torrent download: at most 16 MiB/s per transfer, or less in Settings. Drive upload: 16 MiB/s, shared by all
  transfers.
- Per active torrent: at most 32 connected peers and four connection attempts
  at a time.
- At most 16 unfinished jobs. Finished jobs stay listed until you clear them.
- 128 MiB of job metadata, for all jobs.
- Peer uploads are off by default, per job, and at most 16 MiB/s.
- At most four finished transfers seeding at a time, read back from Drive in
  1 MiB blocks with a 16 MiB cache.
- No WebTorrent, webseeds, or symlink torrents.

## What to expect

RAM use does not depend on the total file size. This makes files larger than
your free disk possible. It does not make the transfer fast, and it does not
find peers that are not there.

- Pieces are requested in order within a 64 MiB window. This can be slower than a
  normal torrent client, mostly for torrents with very large pieces.
- Uploads during a download never happen for a private torrent. Seeding a
  finished private torrent is allowed. Check your tracker's rules first.
- A missing piece cannot be skipped.
- A long interruption can expire a Drive upload session. That file then restarts
  from zero. Finished files stay intact.
