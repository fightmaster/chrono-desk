# chrono-desk

Offline-first desktop companion for the run5 race-timing platform. When there is no
internet at a competition site, chrono-desk acts as a local "server analogue": it imports
an event exported from the run5 site, ingests RFID logs from files and live
Feibot TCP, recalculates results offline, shows live standings and
top-3, and exports printable CSV protocols for spreadsheet applications.

Version 0.6.5 allows creating participants without a number during packet issuance,
on top of number assignment/removal and roster synchronization.
See [0.6.5 release notes](docs/releases/0.6.5.md) for the coordinated RUN5,
Desk and Stopwatch update. Native Feibot input and existing site sync remain
supported. The bundle version matches `VERSION`.

The site stays the source of truth. Synchronization is bidirectional: the desktop pulls
the current event export and pushes local edits/manual finishes plus only the raw
observations recorded in its durable outbound journal. Push schema v3 uses a server
capability preflight and item-level acknowledgements, so observations pulled from other
timing points are never claimed or uploaded by this desktop. Manual pull imports the full
event snapshot and then drains the v1 change feed page by page, committing each opaque
cursor atomically with its observations. Starting live ingest also starts a five-second
background pull; stopping live ingest stops it. Manual and background pulls are serialized
per event.

## Ecosystem

| Project | Stack | Role | Local path |
|---|---|---|---|
| run5 | Laravel | Main site: registration, events, results, protocols | `~/projects/run5` |
| rfid-hub | Go | On-site TCP ingest from RFID readers → Redis Stream | `../rfid-hub` |
| rfid-sync | Go | Redis Stream → MySQL; derives results from rfid_logs | `../rfid-sync` |
| run5-stopwatch | Cordova | Offline stopwatch / manual finish-order capture | `~/projects/run5-stopwatch` |
| RaceTorchApp | Go + Wails | Finish-camera photo processing (future integration) | `~/GolandProjects/RaceTorchApp` |

chrono-desk and rfid-sync use the same `timing-core` contracts for
checkpoint eligibility, member-time projection, outcome materialization and
ranking. Each application retains only its storage/transaction adapter. TCP
ingest uses the shared `rfid-core` module.

## Stack

- Go 1.24 (pinned: newer Go drops macOS 11, the competition MacBook's OS), Wails v2,
  Svelte + Vite frontend (same pattern as RaceTorchApp)
- SQLite via `modernc.org/sqlite` (pure Go, no CGO) — one event = one portable `.db` file
- protocol export as UTF-8 CSV for Excel, Numbers and LibreOffice
- UI talks to the Go core through an embedded localhost HTTP API (not Wails bindings),
  so the same API can later be opened to the local network and run headless

## Status & roadmap

v0.1 core works end-to-end: import a run5 event export (JSON) → import Feibot flash-drive
CSV per reader → offline recount (engine ported from rfid-sync, golden-tested against a
real 8.5k-log production event byte-for-byte) → ranked protocol (FixedDistance +
TimeLimited) with top-3, category podiums and Excel export matching the site's layout.
Remaining for v0.1: the run5 `event:export` command on the site.

- **v0.1 (MVP)**: import run5 event export (JSON) · import Feibot CSV from flash drive ·
  offline recalculation · results screen + top-3 · Excel protocol export
- **v0.2**: live TCP ingest from Feibot in the local network, live standings
- **v0.3**: push-own observation batches with durable acknowledgements · registration
  and judge edits sync · reader heartbeat monitoring · snapshot + incremental pull
- **v0.4**: shared `timing-core v0.8.0`, start provenance, concurrent pull-all /
  push-own evidence, revision/parity telemetry and source-addressed release artifacts
- later: RaceTorch integration, multi-tool monitoring/processing center; a machine-readable
  results feed (e.g. XML/JSON) for IPTV/streaming overlays so a broadcast can show live
  times and the leaderboard as on-screen text (idea — to be scoped)

## LAN results broadcast

At a venue with no internet the only copy of the live results is on the desk. People who
sign certificates, engrave medal times or run social media can read them from their own
phones: in **Настройки события → «Трансляция результатов по сети»** the operator turns the
broadcast on and shows an address + QR code. Anyone on the same Wi-Fi opens that page and
gets a read-only results board — a distance dropdown and three tabs:
**Призёры** (absolute M/F top-3 plus age-group podiums) and **Протокол** (full table with
search by surname/number), auto-refreshing as the judge recounts. **Финиши** is a
tablet presenter feed at `/live`: the latest 10 confirmed FixedDistance finishes,
with bib, name, Club, Team, city, race, official time and gender/category places.
SSE sends a fresh latest-ten snapshot immediately after committed finish changes,
without recounting or idle polling; **Обновить** reloads display metadata. Repeated reads never add duplicate participation cards; corrections
update them and revoked finishes disappear. Broadcast settings include a dedicated
presenter link/QR. See [presenter guide and acceptance](docs/presenter-live.md). The Призёры tab has a
**copy-for-Telegram** button that puts the winners/prize-winners on the clipboard as
Markdown, so the SMM person posts without retyping names.

This runs as a **separate read-only HTTP server** (`internal/transport/publicweb`, default
port `8090`, override `CHRONO_PUBLIC_PORT`), distinct from the localhost control API: only
GET endpoints with a PII-trimmed projection are exposed (no date of birth, no internal
ids, no edits, no sync token). The LAN port is opened only while broadcasting and closed
when it is switched off — nothing is reachable from the network by default. Address
discovery skips virtual interfaces (Docker bridges, VMs, VPNs) so a QR never points at an
unreachable address; if the machine has several real NICs up (Ethernet + Wi-Fi), the
settings screen shows each address with its own QR so the operator picks the venue one.

The embedded localhost control API is separate and requires a random memory-only bearer
token passed from Go to the Wails frontend at startup. That token does not apply to the
read-only LAN server and is never included in its QR codes.

## Packet issuance tablets (release candidate)

After the event has been connected to chrono.events and its packet roster is
installed, **Настройки события → Выдача пакетов** can start a separate HTTPS
receiver for tablets. The first use on each phone/tablet requires installing the
downloaded Chrono Desk CA certificate. Then the operator starts reception and
creates one QR per tablet; the QR carries a short-lived pairing code, not the
site sync token or Desk control token.

The receiver uses `https://chrono-desk.local:8443/api/packet-issuance/v1`
(`CHRONO_PACKET_LAN_PORT` overrides the port) and advertises that name by mDNS
only while enabled. The enabled event resumes automatically when the Desk
application restarts; restarting the computer or Desk does not require selecting
the event again. Explicit **Остановить приём** closes both HTTPS and mDNS.
Connection access lasts7 days, can be revoked individually, and already-downloaded
offline data remain on that tablet after revoke.

Only the packet bootstrap/operations/feed contract is reachable on this listener.
The public results server and localhost control API remain separate. The
installation CA and hashed grants live outside portable `.chrono` event files.
Changes pulled from chrono.events are relayed into the same local tablet feed.
This includes administrator conflict decisions. Desk consumes a trusted
schema-v2 operation from the site, or creates the same operation when an operator
resolves a stored conflict locally. A local decision closes the referenced
review, is published to LAN tablets and is queued unchanged for the site;
received site decisions are not uploaded back. Ordinary tablet uploads remain
schema v1.
If the site feed cursor is no longer available, Desk fetches one authenticated
snapshot and rebases it without deleting pending tablet work. Local same-field
conflicts remain visible instead of using timestamp last-write-wins.

The tablet transport keeps the newest 10,000 feed actions live. When older rows
exist, the settings panel offers bounded archive batches only after LAN reception
is stopped and every current tablet access is revoked. The private compressed
history is retained; an old tablet cursor receives `cursor_expired` and safely
rebases from a new Desk snapshot. Compaction is never automatic.
Do not publish this candidate until Android and iPhone have both passed local
certificate, `chrono-desk.local`, offline/reconnect and resource acceptance.

## Development

CHR-SIDE-002 feature work adds an opt-in owned edge-v1 receiver next to native
Feibot, with explicit event/session provisioning and a durable source-preserving
relay journal and automatic forwarding to an explicitly configured Hub edge
input. The relay preserves the original packet and is independent of native
v3/site pull; enabled queues resume at app startup. This is unpublished and
**not yet accepted end to end with production Hub/central storage**;
it is not a complete new sidecar/Desk release. See the [receiver guide](docs/edge-receiver.md)
for operator controls, persistence, tests and dependency/release boundaries.
The opt-in [local receiver-chain gate](docs/edge-chain-integration.md) connects
both actual sidecar profiles, Hub/Redis and Desk's SQLite/relay services; it is
separate from central MySQL/site, field and standalone-release acceptance.

Photo-series completion (CHR-CAM-004, v0.4.4): a Chrono Cam track may arrive
before its burst is finished. Subsequent polls now append missing frames in one
transaction without shifting the stored track/frame times or removing frames
absent from a shorter response. Periodic full refresh also repairs older partial
albums while the phone still serves the original event. No phone update or
database migration is required. See [release notes](docs/releases/0.4.4.md) for
verification and rollback boundaries.

Always build through `make` — it pins `GOTOOLCHAIN=go1.24.13` (see docs/architecture.md)
and passes the `webkit2_41` build tag for Ubuntu 24.04. Frontend tooling requires
Node `^20.19.0 || >=22.12.0`; the release workflow uses Node 22 and local release
evidence uses Node 24.18.0:

```bash
make dev              # hot reload
make build            # production binary for the current OS
make test             # full test suite
make race             # race-detector pass
make check            # required gate: gofmt, test, race, vet, staticcheck
make quality          # clean-checkout gate: npm ci/audit/build, then make check
make audit            # vulnerability report (known Go 1.24 findings; see architecture)
```

Reader transport is shared with RFID Hub (CHR-ARC-003): bounded JSON framing,
a 1024-connection default per listener and one 250 ms shutdown ACK window per
connection are implemented in core. Data ACK still follows successful SQLite
publication; failed/unconfirmed data is not acknowledged. Blocked ACK writers
are closed at the deadline. Observation identity and outbound ownership are
unchanged. `/api/version` and the version tooltip identify the reader module;
diagnostics expose `reader_transport_version: 1`.

`timing-core` is pinned to `v0.11.0` and canonical GitLab `rfid-core` to
`v0.4.2`; release builds never use mutable sibling replacements. The core pin
names a published tag, verified from its source and Go module checksum,
not a sibling checkout. The patch includes the existing core CI cache fix;
reader/edge contracts remain unchanged. See
[release boundary](docs/edge-receiver.md#verification-and-release-boundary).
Because both
GitLab projects are private and currently live as independent projects in the
personal namespace, GitHub Actions requires one Personal Access Token with
access to both repositories. Store it in the `TIMING_MODULES_READ_TOKEN`
repository secret; never commit it. A project Deploy Token from RFID Hub,
`rfid-core`, or `timing-core` cannot read the other projects. For a legacy PAT
the required scope is `read_repository`; for a
fine-grained PAT the required Git permission is `Code: Download` across both
projects. Fine-grained `Code: Read` and `Repository: Read` cover API operations
but do not authorize `git clone`, and `read_registry` is also insufficient
because Go fetches source repositories, not container images. The deprecated
`TIMING_CORE_READ_TOKEN` fallback is intentionally ignored so an obsolete
single-project credential cannot silently mask a missing cross-project PAT.
The workflow fails before the Wails build with a safe, module-specific error
that distinguishes a secret unavailable to the job from denied access to
`timing-core` or `rfid-core`; it never prints the token.
Pushes to `release/**` run the same quality and macOS/Windows packaging jobs as
a tag, allowing credentials and platform builds to be rehearsed before an
immutable version is published. Only an exact `v$(cat VERSION)` tag creates the
GitHub Release. Go module and npm caches use the dependency files inside the
`chrono-desk/` checkout subdirectory, so the rehearsal neither misses the cache
nor relies on a repository-root layout that the workflow does not use.
Generated Wails JavaScript bindings are tracked because the frontend quality
gate must build from a clean checkout without launching Wails. GitHub Actions
builds the frontend first because `main.go` embeds `frontend/dist`, then runs
the built bundle in headless Chromium, and only then runs backend tests, race
detection, formatting, vet and staticcheck before either release artifact.
The runtime smoke checks the rendered application shell and uncaught browser
errors; a successful Vite compilation alone is not release evidence.
CHR-SIDE-002: the first Chromium command allows up to 30s for cold startup on
shared CI runners, without sleeping on fast machines. Subsequent commands keep
their 5s deadline and rendered UI checks keep their 15s budget. `npm run test:smoke`
checks delayed/hung startup and failure propagation using a fake CDP peer; CI
then runs the real browser shell and edge-action smokes. This changes only the
test harness, not the desktop, sidecar, device clocks or management protocol.
It waits for explicit UI completion through private inherited Chromium debug
pipes, rather than relying on `--dump-dom` to exit. The optional harness failure
regressions run with `node --test scripts/runtime-smoke.test.mjs` in `frontend/`
and the same `CHRONO_DESK_BROWSER`; they do not replace the built-product smoke.
The version API exposes `member_time_version=member-time-v2-start-provenance`;
manual and unclassified starts remain protected while machine-owned starts
trace their race default or immutable observation.

Each release stamps the full source commit and commit timestamp into both
the application diagnostics and projection-evidence identity. Tag builds create
versioned macOS 11 Intel and Windows artifacts, generate and verify
`SHA256SUMS`, and publish all files as an immutable GitHub release. The macOS
bundle is always verified with `codesign --deep --strict`: without signing
secrets it receives an explicit ad-hoc signature for direct competition use;
with `DEVELOPER_ID_APPLICATION`, `MACOS_CERTIFICATE_P12` and
`MACOS_CERTIFICATE_PASSWORD` it receives a timestamped Developer ID signature.
The release includes `chrono-desk-macos-signing.txt`, so these modes cannot be
confused. Notarization is not claimed.

`GET /api/version` now reports the complete timing-core identity plus event
export v3, sync push v3 and change-feed v1. The title bar remains compact, while
the endpoint is the machine-readable evidence used during field acceptance.

## Docs

- [docs/architecture.md](docs/architecture.md) — components, data flow, key decisions
- [docs/event-export-format.md](docs/event-export-format.md) — the run5 → chrono-desk
  event export contract (JSON, schema_version 3)


## CHR-SW-027: preserving participants when removing numbers

Docs-Impact: CROSS_PROJECT. The single «Убрать номер» action detaches bib/EPC
and issued state without deleting the participant. Explicit reserve provenance
returns the number/EPC to its original race; manually entered numbers are freed
without creating a reserve and can be assigned across races. New assignment
never creates an empty reserve. Negotiated `reserveOrigins` bootstrap metadata
and durable audit images preserve this choice across restart and other clients.
See canonical `chrono-docs/contracts/packet-issuance-release-number.md` for
`clear_number`, `return_to_reserve`, `assign_reserve`, virtual row/atomic feed
semantics and compatibility. Legacy commands retain their replay semantics.

CHR-DESK-PERF-001: [shared snapshot calculation, reader pool and UI lifecycle](docs/snapshot-recount.md), released in v0.6.13; installation evidence is maintained separately.

Released [0.6.13](docs/releases/0.6.13.md): shared snapshot recount, independent readers, lazy card/Live, revision-keyed photo views and the «На дистанции» roster. Native packaging/installation status is recorded separately.

Operational roster and explicit race counters: [On course](docs/on-course.md).

Shared engine alignment for CHR-CUT-002: [timing-core 0.11 adoption](docs/timing-core-0.11-adoption.md) documents the compatibility update and the boundary between existing member replay and the new optional merged-projection API.

Prepared [0.6.14 compatibility update](docs/releases/0.6.14.md): align the shared timing-core dependency while preserving existing desktop calculation and sync behavior.

Checkpoint windows (CHR-CHIP-002): distance settings support inclusive "Учитывать
до" (absolute/relative) and first/last reading. Set an upper bound before selecting
last. START offsets use actual race gun; other roles use personal start then gun.
Changing configuration requires recount; a new/late read on a windowed event uses
member replay so last selections and subsequent passes stay coherent. Extended
exports require schema4/capable Desk and site. Existing raw data is retained.

Local connection history and safe incident export are described in
[connection diagnostics](docs/connection-diagnostics.md) (CHR-OBS-001).

Release [0.6.17](docs/releases/0.6.17.md) combines bounded checkpoint selection
and local reader connection history, using published shared-core versions.

### Assigned start and gun/chip time — CHR-CHIP-003

Fixed-distance protocol settings choose legacy, gun or chip ranking and an
independent schedule-shift switch (off by default). Dual mode displays both
durations and missing-chip fallback. Measured START and assigned input use
separate columns. SQLite migration is additive; old exports cannot erase
new timing settings. Unknown old personal starts require confirmation.

Release [0.6.19](docs/releases/0.6.19.md): immediate SSE presenter snapshots,
bounded slow-client isolation, reconnect/Refresh lifecycle and synthetic
RFID/sidecar/resource regression coverage.

## Seasonal categories · 0.6.21

Set the reference year on the site before downloading a seasonal event.
For example, the winter season 2026–2027 uses age on December 31, 2027.
After a rule change reload the event preserving local edits, then retry sync.
See [the v6 contract](docs/event-export-format.md#seasonal-age-rule-v6-chr-age-002).
This release uses timing-core v0.14.0 for age calculations. It keeps the same
ranking and checkpoint contracts as v0.13.0.
