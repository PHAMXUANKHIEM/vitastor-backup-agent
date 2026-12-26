# Agent protocol v1

The listener uses HTTPS with TLS 1.3 on an internal IPv4 address. Every route starts with `/agent/v1`. Requests carry a known, unexpired client certificate except for enrollment. The certificate's machine ID and serial identify the machine on every request. The agent pins the CA fingerprint during enrollment and checks the listener IP against its certificate.

## Enrollment and scheduling

| Method and path | Request | Successful response |
| --- | --- | --- |
| `POST /enroll` | `code`, PEM `request` (CSR) | `machine`, `name`, PEM `certificate`, base64 `policy_key`, `poll_seconds` |
| `POST /renew` | PEM `request` | PEM `certificate` |
| `POST /heartbeat` | `hostname`, `os`, `version`, absolute `roots`, current `run` or an empty string | `active`, `offer` (run ID or null), `poll_seconds`, `lease_seconds` |
| `POST /backup` | `{}` | `{}`. The next heartbeat offers a run |
| `POST /runs/{run}/claim` | JSON with a random `lease` per claim | `lease`, `lease_seconds`, `attempt`, `epoch`, boolean `empty_domain`, `domain`, `store`, base64 `key`, `document`, base64 `signature` |

The listener finds the code in the text of `code`, which may hold up to 512 characters. A code expires after 30 minutes. The same CSR can replay its result for 10 minutes after use. The listener certifies a P-256 CSR for 14 days. Renewal requires a valid certificate and leaves the data epoch unchanged. The listener refuses revoked certificates even when TLS accepts them.

The agent verifies the Ed25519 signature over the literal UTF-8 bytes of `document`. The document declares `machine`, `policy`, `revision`, `roots`, `excludes`, and `level`. Revisions increase for each machine. The agent accepts a revision for its own machine at least as recent as the previous one. Every root must fall below a locally allowed root. An empty `roots` list means every locally allowed root, and needs an agent of version 0.2.0 or later. Excludes are file path patterns. A Windows path is written with `/` after a leading `/` and the drive letter: `C:\Users\an` is `/C:/Users/an`. The agent and the console compare such paths without regard to case. A claim returns a credential for the run and the data key for its epoch. Keep the data key in memory. Retry a claim with the same lease. Sending a different lease starts a new claim and replaces the previous one.

## Upload and commit

Send `X-Lease` on the following requests. Run IDs and leases are 32 lowercase hexadecimal characters.

| Method and path | Request | Successful response |
| --- | --- | --- |
| `POST /runs/{run}/chunks/missing` | `{"ids": [...]}`, up to 4096 chunk IDs | `{"missing": [...]}` |
| `POST /runs/{run}/chunks` | Up to 8 MiB of binary chunk frames | `accepted` frame count |
| `PUT /runs/{run}/chunks/{id}` | A binary envelope, with decimal `X-Plain-Length` | `accepted` frame count |
| `POST /runs/{run}/commit` | UTF-8 recipe, up to 4 GiB | `id`, `size`, `files`, `stored_bytes` |
| `POST /runs/{run}/fail` | `error` and boolean `final` | Boolean `ended` |

A frame starts with the raw 32-byte ID, followed by the unsigned 32-bit plaintext length and unsigned 32-bit envelope length, both big endian. The envelope immediately follows these fields. JSON bodies otherwise use UTF-8. Every request has a content length.

An agent may send all chunks directly when a claim reports `empty_domain`. The listener still validates every frame and reuses recorded chunks if concurrent uploads supplied them.

A successful missing-chunk query pins the chunks the console already has. Upload acknowledges verified frames queued for durable writing. Commit waits until the chunks are durable, checks that the recipe holds only chunks pinned by its run, and publishes the restore point. Repeating a successful commit with the same recipe returns the saved response. A reused run can query missing chunks again after a failed request or a listener restart.

Responses use JSON and HTTP 200 on success. Errors include an `error` string. HTTP 403 denies an invalid identity, 404 identifies an unavailable route or run, 409 rejects an expired lease or conflicting commit, 413 rejects an oversized body, 422 rejects an invalid envelope, 429 reports throttling, and 503 reports temporary failure. HTTP 507 reports low disk space.

## Restore

`POST /restore` takes `code`, and optionally `after` and `offset`. An administrator creates the code in the console for one machine, backup and folder. The listener refuses it for any other machine. A code starts a restore for 24 hours and continues one for 7 days. HTTP 404 means a wrong code or a backup that is gone, and 410 an expired code. The console offers codes to agents of version 0.4.0 or later.

The answer is a stream that ends when the connection closes. It holds frames of a one-byte type, an unsigned 32-bit big-endian length, and that many bytes:

| Type | Content |
| --- | --- |
| `I` | JSON with `entries`, `files` and `size` of the folder. Always first |
| `E` | A recipe entry without `chunks`. Its `path` is relative to the restored folder and empty for the folder itself |
| `D` | The next plaintext chunk of the file in the last `E` |
| `X` | UTF-8 text. The console cannot read the rest of this file and goes on with the next entry |
| `Z` | Empty. The restore is complete |

Entries keep the order of the recipe. For a whole backup, paths start at `/`, a drive `C:` becomes `C`, and folders above the roots have no entry. A stream without `Z` was cut. Ask again with the number of finished entries in `after` and the bytes already written of the next file, a multiple of the chunk size, in `offset`. The agent checks each file against `sha256`.

## Agent releases

| Method and path | Request | Successful response |
| --- | --- | --- |
| `POST /release` | `system` (`linux` or `windows`) and `arch` (`amd64` or `386`) | `name`, `version`, `sha256` and `size` of the newest package, with an empty `name` if there is none |
| `POST /release/file` | The same fields and `name` | The package. HTTP 404 means that the console no longer offers this name |

The console never asks an agent to update. The agent asks when a person at the machine opens the update screen. It accepts only a higher version, checks the size and SHA-256 of the download, and returns to the old version if the new one does not connect.

## Chunk envelopes

Cut each regular file independently into 1,048,576-byte chunks starting at offset zero. The final chunk may be shorter. An empty file has zero chunks.

`store` is the hexadecimal store ID. Use its 32 decoded bytes as the HKDF-SHA256 salt. Use the 32-byte data key as input and the UTF-8 bytes of `vitastor-backup/chunks/{domain}` as info. Derive 64 bytes. Use the first 32 for HMAC-SHA256 chunk IDs over the plaintext, and the remaining 32 for AES-256-GCM. The domain is `machine-{uuid}-{epoch}`.

The envelope starts with `VBDC\x01`, a one-byte flag, and a fresh 12-byte nonce. AES-GCM ciphertext and the 16-byte tag follow. The AAD is the magic, the UTF-8 domain, the raw chunk ID, and the flag byte. Set flag bit 1 for encryption. Set bit 0 when the body is a zstd frame with the plaintext length in its frame header. Send the original bytes when compression would increase length. IDs in JSON and URL paths use lowercase hexadecimal.

## Recipe

Encode one JSON object per line and end every line with LF. Use a header with `format: "vitastor-backup/files"`, `version: 1`, `machine`, `run`, the `roots` it backed up, and `chunk_size: 1048576`.

Each entry has `path`, `type`, `mode`, `uid`, `gid`, and `mtime_ns`. Paths are unique UTF-8 paths relative to `/`. Sort by UTF-8 bytes with `/` before all other bytes. A `file` entry has `size`, lowercase file `sha256`, and an ordered `chunks` array of `[id, length]` pairs. A `symlink` entry has `target`. A `dir` entry needs only the common fields. Symlinks are recorded as metadata and are never followed by the walker. A Windows agent records junctions as symlinks, `uid` and `gid` 0, mode 0755 for directories, and 0644 or 0444 for files.

End with `type: "end"`, `entries`, `changed_count`, and the first 100 changed paths in `changed`. The console hashes the complete recipe and signs its manifest before publishing it.

[vectors.json](vectors.json) is checked by both implementations. Its compressed vector checks that the console decodes the Go encoder's output. The data key and nonces in that file are test fixtures.
