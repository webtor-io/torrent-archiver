# torrent-archiver
Generates zip/tar archive from torrent. The format is selected by the
extension of the requested filename (`<name>.zip` or `<name>.tar`, zip by
default). Both formats are laid out deterministically (zip uses Store, tar is
plain ustar/PAX), so archive size is known up front and any byte range can be
served independently — downloads are resumable. Tar additionally carries no
per-file checksums, so a resumed download never unpacks as "corrupt".

By default the archive contains every file under the requested path
(`X-Origin-Path`). A partial archive can be requested with one or more
repeated `?paths=` query values: each value is a torrent-rooted file or
folder path, and only files matching a value exactly or living under a
value-as-folder are included. The selection participates in the `ETag`, a
selection matching no files yields `404`, and more than 1024 values yield
`400`.

For a directory of a torrent Vault holds whole, rest-api puts thp's `~v` mod
right before `~arch` (`/<id>/<dir>~v~arch/<name>.zip`). thp strips `~v` from
`X-Origin-Path` only, so `X-Path` is exactly `X-Origin-Path` + `~v`; then every
file is read through the mod, at `<file URL>~v/<base name>`, and Vault decides
per file whether its copy or the torrent answers. A file whose path holds `~`
is read without `~v`, as rest-api reads such a file. Any other header pair
reads as before, a `~v` inside the directory's path included; a directory
whose own name ends with `~v` is not, as thp parses `/<id>/D~v~arch/...` to
the same pair as `D`'s `~v~arch`.

When Vault does not answer with its copy (no copy, a copy being deleted, or
its database fails), the mod sends the read back to thp, which fetches it
from itself as an external request: a session-limiter slot and the viewer's
bucket per file, and `429` past five big files at once per torrent and
session (a file of a size thp has not seen yet counts as big, prefetched ones
included). So a read through `~v` that fails before its first byte, with an
error status or no answer, is made once more without `~v` and with the same
range. That fallback read is the old path: internal, through the seeder, not
limited, exactly what an archive without `~v` reads. From then on every read
the request starts goes without `~v` at once: live reads, prefetches, the zip
CRC gap read and the refusal probe, whose refusal is then the plain answer's.
Prefetches already under way through `~v` fall back each on its own. A read
cut by the client leaving is not retried, and a read failing mid-body breaks
the archive off as it does without `~v`. Each fallback is one warning with
the status alone and one count of `archiver_vault_fallbacks_total`, so one
request counts up to 1 + `--prefetch-depth` of them.

## Streaming behaviour

The archive is a strictly sequential stream, but upstream reads are not: while
the current file streams to the client, the next `--prefetch-depth` files
(default 4) that are small enough (`--prefetch-max-file-bytes`, default 8 MiB)
are fetched into memory, within `--prefetch-budget-bytes` (default 64 MiB) per
request. Big files are never prefetched — they stream as before, and
torrent-http-proxy caps distinct big files per session at five, a budget the
user's own player shares. `PREFETCH_DEPTH=0` turns prefetching off.

Before blocking on an upstream body the writer flushes everything it has —
the entry's header included — so a slow swarm never looks like a silent
connection to the client. Neither mechanism outlives the request: a client
that disconnects cancels its prefetches; keeping the swarm working across a
client's retries is torrent-web-seeder's job (`READER_LINGER`).

## Refusals

Before the status line of a GET the archiver asks upstream about the first
file the requested window would read: a `HEAD` with the same URL, token and
`Range` as that file's content GET. A `403`, `404` or `451` is passed on
to the client as is, with a short plain body, and no archive is started;
started, it would have sent the status and the first entry's header and
then failed on the first file, and download managers retry such a range at
once. The answer is kept in memory for 60 s per URL (token included: a
private torrent is refused to one user and served to another), at most
1000 entries, so retries are answered without asking upstream again. Any
other probe failure, or no answer within 5 s, is neither kept nor a
refusal: the archive starts as before. With `~v`, a probe through the mod
that fails or does not answer within its 5 s is made again without `~v`
with 5 s of its own, so the status line may wait up to 10 s. A window that reads no file content
(the zip central directory, the tar end marker) is not probed.

On the seeder the probe opens the reader the GET would (loading the torrent
if needed), so it costs work the GET that follows does anyway. A HEAD from
the client may never be followed by a GET (link checkers, size queries), so
it asks upstream nothing: it is refused only from an answer already in
memory, and otherwise gets the archive's headers as before.

## Metrics

Prometheus metrics are served on the prom port (`--prom-port`, see
`--help`) under the `archiver_` namespace:

| Metric | Labels | Meaning |
|---|---|---|
| `archiver_archives_total` | `format` (zip/tar), `outcome` | One per archive request that reached the file list stage and was not refused. `ok`, `client_gone` (client hung up — most aborted downloads, not a fault), `upstream_error` (proxy/seeder GET or body failed), `error` (torrent store, size). |
| `archiver_archives_refused_total` | `status` (403/404/451) | Archive requests refused before the first byte (see Refusals), answers from memory included. Not in `archives_total` or `archive_duration_seconds`: no archive was started. |
| `archiver_refusal_probes_total` | `outcome` (ok/refused/error/timeout) | Upstream HEADs of the refusal probe; answers from memory are not probes. `error` (any other status or failure) and `timeout` (the status line waited the full 5 s, 10 s after a `~v` fallback) are not kept, so each request probes again; failures are logged at warn with the redacted URL. |
| `archiver_archives_active` | | Requests in flight; each may hold up to the prefetch budget in memory. |
| `archiver_bytes_total` | `format` | Bytes written to clients, counted as they leave. |
| `archiver_archive_duration_seconds` | `format` | Request wall time, all outcomes; the 30 s edge is the download-manager timeout. |
| `archiver_file_fetch_duration_seconds` | | Upstream GET time to headers (swarm time to first byte), prefetches included. A read that fell back without `~v` is timed whole, the failed `~v` read included (about 2 s of thp's limiter before its `429`). |
| `archiver_file_fetches_total` | `outcome` | Upstream GETs: `ok`, `canceled` (client gone), `error`. A read that fell back without `~v` counts once, with the plain read's outcome. |
| `archiver_vault_fallbacks_total` | `status` (4xx/5xx/error) | Reads through `~v` (GETs and the probe's HEAD) made again without it; `4xx` includes thp's `429`, `error` is no answer. Counts reads, not archives: prefetches under way when the first read falls back add up to `--prefetch-depth` more. Each is a warning with the exact status and nothing else. |

Client disconnects are logged at info level, everything else at error, so
`level=error` in logs tracks the `upstream_error` + `error` series.

# Usage

```
% ./torrent-archiver --help
NAME:
   torrent-archiver - Generates archive with selected content from torrent

USAGE:
   torrent-archiver [global options] command [command options] [arguments...]

VERSION:
   0.0.1

COMMANDS:
   help, h  Shows a list of commands or help for one command

GLOBAL OPTIONS:
   --probe-host value          probe listening host
   --probe-port value          probe listening port (default: 8081)
   --host value                listening host
   --port value                http listening port (default: 8080)
   --torrent-store-host value  torrent store host [$TORRENT_STORE_SERVICE_HOST, $ TORRENT_STORE_HOST]
   --torrent-store-port value  torrent store port (default: 50051) [$TORRENT_STORE_SERVICE_PORT, $ TORRENT_STORE_PORT]
   --help, -h                  show help
   --version, -v               print the version
```
