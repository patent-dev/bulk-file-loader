# Download queue

Every download goes through a queue in the database. Whoever wants a file
downloaded (the web UI, the CLI, a scheduled sync, enabling auto-download)
adds a job; workers take jobs from the queue and run them. This makes the
server the owner of downloads while it runs, retries transient failures, and
keeps an honest record of files that were given up.

## Jobs

Table `download_jobs`, one row per file that is waiting for or in a download:

| Column | Meaning |
|--------|---------|
| `file_id` | primary key |
| `state` | `queued`, `running`, `retrying` or `failed` |
| `attempts`, `max_attempts` | attempts made so far and the limit (`BULK_LOADER_MAX_ATTEMPTS`, default 5) |
| `next_attempt_at` | when a `retrying` job is due |
| `last_error` | error of the last attempt |
| `requested_by` | who queued the file first: `api` (web UI and API), `schedule`, `auto` (enabling auto-download) or `cli` |
| `claimed_by`, `lease_until` | the process running the job (`host:pid`) and until when its claim holds |
| `cancel_requested` | set when another process asks for the running download to stop |
| `stream_cuts` | attempts of the current request that received data and then lost the stream (not those ended by the loader's own download timeout) |
| `cut_bytes`, `cut_seconds` | how much of the file was stored and how long the stream ran when the last attempt was cut; 0 while an attempt runs and when the last one did not end in a cut |
| `uncounted_attempts` | failed attempts of the current request that were not added to `attempts` (at most 20) |
| `version` | optimistic lock for claiming |

A finished download deletes its job; `download_entries` stays the history of
attempts. A cancelled download deletes its job too. A `failed` job stays until
the file is requested again, which resets it to `queued`. Queuing a file that
already has a job changes nothing, so the first requester stays recorded.
Turning auto-download off removes the product's waiting `schedule` and `auto`
jobs; files queued by hand stay queued.

## Cancelling

A waiting job (`queued`, `retrying`, `failed`) is deleted directly. For a
running job the process that runs it stops the download itself:

- in the same process, the download is cancelled at once;
- in another process, `cancel_requested` is set; the worker sees it at its
  next lease renewal (within 30 seconds), stops the download and deletes the
  job;
- a running job whose lease has expired (its process died) is deleted
  directly.

A cancel holds when the process is shut down at the same moment: the job is
deleted, not queued again. A cancel that reaches a download which a shutdown
is already ending is left as `cancel_requested` on the job, and the next
worker that comes across the job deletes it with its partial file. Requesting
the file again before that happens supersedes the cancel: the request clears
`cancel_requested` of a job that is not running.

Times in the queue are stored in UTC.

## Workers

The server runs `BULK_LOADER_MAX_CONCURRENT` workers. A worker claims a due
job (`queued`, `retrying` past `next_attempt_at`, or `running` with an expired
lease) with a conditional update on `version`, so two workers cannot claim
the same job at once. While it downloads it renews the lease every 30 seconds;
a lease lasts two minutes, so a job of a process that died is taken over by
another worker after at most two minutes.

A worker whose renewals fail for most of the lease, or that finds the job
claimed by someone else, stops its download and leaves the job alone: from
then on another worker may own it. The workers of one process do not take
over each other's jobs: when a lease runs out while its process lives (the
process was suspended, or the database did not answer for a while), the
download goes on and its next renewal takes the lease up again, unless
another process claimed the job in between. Leases compare wall clocks, so processes
on different hosts sharing a database need synchronized clocks (NTP).

Outcome of an attempt:

- success: the job is deleted;
- cancelled by the user: the job is deleted;
- the worker shuts down: the job goes back to `queued` and the attempt does
  not count;
- the worker lost the job to another worker: the job is left to that worker;
- the file is being downloaded elsewhere right now (outside the queue, or
  its partial file is still held by a worker that lost the job): the job
  waits as `retrying` with `last_error` starting `waiting since ...`, is
  looked at again after 2, 4, 8 ... seconds (at most a minute apart), and the
  attempt does not count. This is logged once per file. After ten minutes of
  waiting the attempts count as failed (`gave up waiting after ...`), so the
  file is given up after `max_attempts` of them;
- permanent error (authentication, not found, invalid configuration): `failed`;
- transient error (network, rate limit, timeout, anything else): `retrying`
  after 1, 2, 4, 8 ... minutes (capped at one hour, with 20 % jitter), and
  `failed` once `max_attempts` attempts were made. Some failed attempts do
  not count, see below.

A process that is stopped (see the next section) gives its jobs back
uncounted. An attempt of a process that was killed counts: its job stays
claimed until the lease runs out and is then taken over as a new attempt.

## Stopping and killing

What is left of a running download of a source that can continue downloads
(EPO BDDS):

| | Partial file | Record | Next run |
|---|---|---|---|
| The server gets SIGTERM or SIGINT (`docker stop`, Ctrl-C) | kept | written at the last byte stored | continues from there |
| A `file download` or `download` command without a server gets SIGTERM or SIGINT | kept | written at the last byte stored | continues from there, in the next command or in a server |
| The process is killed (SIGKILL, out of memory, power loss, a `docker stop` that runs into its grace period) | kept | as last written: at most 16 MiB behind the file | continues from the record once the lease of the dead process (2 minutes) has run out |
| The download is cancelled (`file cancel`, `file skip`, the web UI) | removed | removed | starts from zero |

In the first two cases the job goes back to `queued` and the attempt does
not count; nothing is downloaded twice. After a kill up to 16 MiB are
downloaded again and the attempt counts. On SIGTERM the server stops its
downloads first and then waits for open connections, so the records are
written within the grace period of a container stop.

For every other source the `.tmp` file of a stopped or killed download is of
no use and the next attempt starts from zero.

## Timeouts

- `BULK_LOADER_DOWNLOAD_TIMEOUT` (`--timeout`, default 3600 s) is the longest one attempt
  may transfer. Waiting for a free slot and reading a partial file again are
  not part of it; an attempt that has to start from zero because the file
  changed gets no second allowance. An attempt it ends fails with an error that names the
  setting. For a source that can continue a download the partial file stays
  and the next attempt goes on from it, so the timeout does not limit the
  size of a file, only the length of one attempt. The loader's own timeout is
  never taken for, or reported as, a limit of the source.
- `BULK_LOADER_STALL_TIMEOUT` (`--stall-timeout`, default 120 s) is how long a download may
  receive nothing before its stream is taken for dead. It is what the EPO
  BDDS client gets as its timeout: a stalled stream is cut and continued
  from the last byte within the same attempt. For the client's other
  requests (product and file lists) it limits the request as a whole.

## Sources that continue downloads (EPO BDDS)

EPO BDDS resets every download stream after 30 minutes, and its bandwidth is
shared between the streams of an account: with 8 parallel downloads each
stream got under 1 MB/s, so a 2 GB file was reset at about 1.6 GB.

The client library continues a reset stream with a range request from the
last byte, within the same attempt, so the loader does not see these resets
as failures. What it records is how often it happened: `streamResumes` in
the `Download completed` log line and in the file's download history (`file
show`, API). An attempt ends unfinished only when the download timeout is
reached, when several requests in a row bring no data, or on a permanent
error.

When an attempt of such a source fails, its partial file is kept (see
below) and the next attempt asks for the rest. The number of parallel
downloads of the source is never lowered: a cut costs one request, not the
bytes.

## Attempts that do not count

A failed attempt is not added to `attempts` when

- it left the partial file larger by at least 5 % of the file's size, and
  by at least 1 MiB (the bound for files of unknown size), or
- it was cut at the time limit of a source that cannot continue downloads
  and the next attempt runs with fewer downloads of that source next to it
  (see the next section).

At most 20 attempts of one request go uncounted; after that every failed
attempt counts. So a file that keeps being cut but advances is not given up
after `max_attempts` cuts, and a file that does not advance, or advances a
byte at a time, is.

## Stream time limits of sources that cannot continue

For a source without resume every attempt starts from zero, so a file only
finishes if its stream gets enough of the bandwidth before the source cuts
it. This is a safety net for such sources; it does not apply to EPO BDDS.

A *stream cut* is an attempt that received data and then failed with a
transient error other than the loader's own download timeout.

- **Finding the limit.** Four cuts of one source in a row, each after the
  same time (within 2 %, at least five minutes), two of them from streams
  that did not run at the same time, are taken for a time limit. A cut
  after any other time starts the count anew, so unrelated failures do not
  add up to a limit, and streams that all broke together (a network outage)
  are not enough. A limit once found is not replaced by another one.
- **Lowering the bound.** When a stream is cut at the limit while other
  downloads of that source ran next to it, the source's bound is set to
  half the number that ran (8, 4, 2, 1). Cuts of streams that started before
  the lowering do not lower it again, and cuts after any other time change
  nothing. A file that is cut while it is the only download of its source
  changes nothing either and uses up an attempt each time.
- **Raising it again.** After six limit lengths (three hours for a limit of
  30 minutes) without a cut at the limit the bound is doubled; a single cut
  at the limit lowers it again. Back at the maximum and quiet for another
  six limit lengths, the limit is forgotten.

`BULK_LOADER_MAX_CONCURRENT` stays the upper bound, and other sources keep
the full number. The bound is kept per process, in memory: the server has
its own, and so has a CLI command that downloads itself because no server
runs; a restart starts at the maximum again. The limit and the bound are
logged when they change (`Download streams of this source are cut after a
fixed time ...`, with the limit, the bytes reached and the bound before and
after), not on every retry. `status` shows them next to the queue and counts
the retrying files whose last attempt was cut; `file ls` and `file show`
list the cuts per file.

## Partial files

A download is written to `<file>.tmp` and renamed when it is complete. The
`.tmp` file is locked while a download writes it (`flock` on Unix,
`LockFileEx` on Windows), so two processes never write the same one, even
when one of them lost its job to the other without noticing: the second
waits (see the outcomes above). The lock works between processes on one
host; a data directory shared between hosts over a network file system is
only as safe as that file system's locks.

A file system that has no locks at all (`flock` fails with `ENOLCK`,
`ENOTSUP`, `EOPNOTSUPP` or `ENOSYS`: NFS without a lock daemon, some network
and FUSE mounts) is used without one. This is logged once per process (`The
download directory does not support file locks ...`); the leases of the
queue are then all that keeps two downloads of one file apart, as on
platforms without a file lock. Any other failure to lock is a failed
attempt with the error in `last_error`.

For a source that can continue downloads, `<file>.tmp.resume` records next
to the `.tmp` file how many of its bytes are good and which version of the
file they belong to (the ETag). The record is written

- when the transfer starts, with the first bytes,
- again whenever the file is 16 MiB ahead of it,
- and when the attempt ends unfinished (failure, timeout, stop), at the last
  byte stored.

Each time the data is flushed to disk first (`fsync`) and the record is then
replaced in one step, so a killed process never leaves a record that describes
bytes that are not on disk. An fsync per 16 MiB costs next to nothing at
download speeds. The directory is not flushed, so after a power loss the
record found can be an older one instead of the last one written. That is
safe: an older record of the same file names a smaller offset, from which the
download continues, and a record of an earlier version of the file carries
an ETag the source no longer accepts, so the download starts from zero.

The ETag comes with the response headers of every stream, so the record
exists from the first bytes of a download on; a download is one request
unless its stream is cut.

The next attempt

- cuts the `.tmp` file back to the recorded size (bytes after it come from
  an attempt that was killed before it could record them),
- reads the kept bytes again for the checksum, so the SHA-256 covers the
  whole file,
- and asks the source for the rest of that very version.

If the source answers that the file changed, or there is no record, or no
ETag in it, the partial file is discarded and the file is downloaded from
the start in the same attempt. The same goes for bytes the
source sent without an ETag, or with a weak one: they cannot be continued
and are not kept. A `.tmp` file that already holds the whole file is
confirmed by the source and finished without downloading it again. A worker
that finds its job taken over by another worker leaves the file and its
record alone; one that finds its job gone removes them. Removing a partial
file never touches a file that was completed, or started anew by another
download, in the meantime.

The partial file is deleted when the download is cancelled, when its job is
removed (`file cancel`, `file skip`, `file reset`, turning auto-download
off) and when the file is downloaded. It stays, with its record, while the
job is `retrying` and also when the job is `failed`: requesting the file
again continues it. For every other source the `.tmp` file is removed after
a failed attempt.

## Server and CLI

`serve` writes a heartbeat (`server_heartbeat` setting: time, process, version,
start time) every 10 seconds. A CLI command that downloads (`download all`,
`file download`, `pull`) adds its files to the queue and keeps their IDs:

- when a server's heartbeat is fresh (under 30 seconds old), the command
  returns and the server downloads; `--wait` follows the queue until its
  files are done, and takes over with its own workers if the server stops;
- otherwise the command runs its own workers over its files and exits when
  every one is downloaded or given up. Files another process is downloading
  are waited for, not downloaded twice.

The exit code reflects the end state: 0 when all files were downloaded, 3 when
some were given up, 1 when all were. `status` reports the server's heartbeat,
the queue and the transfers in progress from any process.

The server also reloads product schedules every 30 seconds, so a schedule
changed with the CLI takes effect without a restart.

On startup a process marks downloads left `downloading` by a dead process as
interrupted, except those whose job another process holds a valid lease on.
