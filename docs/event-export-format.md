# Event export format (run5 → chrono-desk)

Contract for the run5 artisan command `event:export {event_id}` and the
chrono-desk importer. One JSON document per event.

Re-import is an upsert by `id` (all ids are strings); importing the same export twice is
a no-op, importing a newer export overwrites site-owned data and triggers a recount.

```json
{
  "schema_version": 3,
  "exported_at": "2026-06-05T12:00:00+03:00",
  "timezone": "Europe/Moscow",
  "event": {},
  "laps": [],
  "races": [],
  "categories": [],
  "category_races": [],
  "checkpoints": [],
  "members": [],
  "rfid_logs": []
}
```

**Schema versions.** v1: `categories` carried only the groups referenced by the
event's members, and there was no `category_races`. v2: `categories` is the **full
global catalog** (so a judge can attach a not-yet-used group offline), plus a
`category_races` pivot mapping which categories are attached to which race. v3:
`event.use_race_date_for_age` tells the desktop whether age groups use only the
birth year (legacy default) or the full birth date on the race date. The importer
accepts v1/v2/v3; a v1 export (no `category_races`) seeds the pivot from
`member.category_id` so per-race chips don't regress.

`timezone` — IANA zone of the event; used as the default when importing Feibot
flash-drive CSV (which carries zoneless local time).

## Entities

Field sources: run5 `app/Models/*` and `database/migrations/*`. Datetimes are ISO 8601
strings with offset unless noted; `rfid_logs.time` is unix milliseconds.

### event

`id`, `name`, `slug`, `date`, `use_race_date_for_age`

`use_race_date_for_age` — when `false`, age categories use `race_year - birth_year`
(legacy run5 behavior). When `true`, age is calculated on the race date with the
full birth date.

### laps

`id`, `name`, `slug`, `description`

### races

`id`, `event_id`, `name`, `date`, `started_at`, `lap_id`, `format`
(`FixedDistance` | `TimeLimited` | `Run5Stopwatch`), `time_limit_seconds`,
`category_excludes_top_by_gender`

### categories

`id`, `name`, `min`, `max`, `gender`

The **full global catalog** (run5 categories are event-global, attached to races via
the `category_race` pivot). v1 exports carried only the used subset — see schema
versions above.

### category_races

`race_id`, `category_id` — run5's `category_race` pivot: which catalog categories are
attached to each race. This is the set the desktop offers when assigning a participant
(not the whole catalog). Re-import REPLACES the event's pivot (site is the source of
truth); local attach/detach edits (`race_category` journal entries) replay on top.
Protocol grouping still derives from members (`member.category_id`), mirroring run5
`Race::categoriesUsedByMembers()` — the pivot governs availability, not ranking.

### checkpoints

`id`, `event_id`, `race_id`, `name`, `type` (1=START, 2=CHECKPOINT, 3=FINISH), `sort`,
`board`, `since`, `since_offset_seconds`, `sleep_after_prev_seconds`

Required for any recount — a log is matched to a checkpoint by `board` and the
eligibility guards. **An export without checkpoints cannot be recounted.**

### members

Core: `id`, `event_id`, `race_id`, `category_id`, `number` (bib), `epc`, `rfid`,
`first_name`, `last_name`, `gender`, `dob`, `city`, `team`, `status`
(MemberStatus enum: ok/DNS/DNF/DSQ)

`gender` is exported as the string `"male"` / `"female"` / `null` — run5 stores an int
(1=male, 2=female), the `event:export` command must map it. `dob` is an ISO date
(`YYYY-MM-DD`).

Times (informational; chrono-desk recomputes them on recount): `start_time`,
`finish_time`, `clean_time`

Optional (for on-site registration fixes): `phone`, `sosPhone`, `email`,
`first_name_lat`, `last_name_lat`

### rfid_logs

`id`, `event_id`, `status`, `number`, `time` (unix millis), `ant`, `epc`, `rssi`,
`board`, `disabled_at` (nullable)

- `id = md5(board + epc + timeMillis + ant)` — see architecture.md, decision 4. The
  export must carry the stored id verbatim, never recompute on export.
- **Disabled logs are included** (run5 ADR-0007). Recount skips logs with
  `disabled_at != null`; a re-import that disables a previously active log must cause
  its derived result to disappear on the next recount.

Additive source metadata (CHR-SIDE-002, coordinated with RUN5 `e78c766`):

- Optional origin v1: `observation_version`, `capture_source_id`, `origin_system`,
  `origin_instance_id`, `origin_sequence`. The importer retains supplied origin;
  it never substitutes the current Desk installation or creates an outbox entry.
- Optional owned edge v1: `edge_version`, `source_session_id`, `identity_profile`,
  `clock_evidence_id`, `clock_quality`. Presence of any edge key (including an
  explicit zero/null marker) requires a complete valid envelope. Validation is
  delegated to `rfid-core/edge`; unknown versions, invalid IDs, clock metadata
  or event mismatches abort the import before writes. A legacy export omits
  these keys and remains supported unchanged. The export schema stays 3.
- Raw facts are not replaced on re-import. A valid edge duplicate retains the
  first writer's source and clock metadata; matching nullable legacy provenance
  can be enriched only without changing raw facts. A bounded physical lookup
  resolves one historical alias while retaining its ID/profile, rejecting
  ambiguity. Site disable state still applies. Snapshot and change-feed paths
  use the same transactional storage rule; downloaded rows enter neither the
  Desk-owned outbox nor the edge relay journal.

The golden legacy export remains unchanged. The additional core-owned fixture
`internal/service/testdata/edge-observation-v1.json` is checksum-checked in tests:
`952e179f068c3027da3232f46bcd81b525aa3490580e741ed4d93015c670c83d`.
This is source compatibility, not a published edge release or connected relay.

When a site-backed packet-issuance scope is active, this legacy export is no
longer authoritative for member registration fields: it does not carry packet
issued/reserve state or causal heads. Re-import still refreshes event, race,
category, checkpoint, raw-observation and existing-member timing data. It does
not add or overwrite registration profiles, status, race, bib or EPC, and it
does not replay the legacy local-wins member journal. Those changes arrive via
the authenticated packet feed. Before packet issuance is installed, the v1-v3
import and local-edit replay behavior is unchanged.

## What is intentionally NOT exported

- `results` / `member_results` — derived data; chrono-desk recounts from `rfid_logs`.
  (Exception: golden-test fixtures export reference results separately for comparison.)
- Users, payments, organizations — out of scope for the offline helper.

## Reverse direction

Current native push uses ownership-journal batches in sync schema v3, not a
full export of the local table or a CSV fallback. The separate owned edge
source journal is not yet relayed. See [architecture](architecture.md) and
[edge receiver](edge-receiver.md) for the two ownership paths and release gates.

### Checkpoint window schema4 — CHR-CHIP-002

Schema4 adds checkpoint `until` (UTC ISO milliseconds),
`until_offset_seconds` and `read_selection` (`first`/`last`). Default events keep
schema3; upper bounds, last selection or gun-relative START require schema4 so
older applications reject rather than ignore changed rules. Bounds are inclusive.
START relative bounds always use actual gun, not selected personal start. Other
checkpoint roles retain personal-start/gun fallback. Last requires a finite upper
bound. Readers accept1…4; missing fields in legacy imports preserve existing
extended configuration. An explicit schema4 snapshot can clear those fields.

Raw sync remains3; the payload requires checkpoint_window_selection_version1
when the event uses extended rules, and PushSync checks that existing server
capabilities advertise support before POST. Raw identity and ownership do not
change. Native and member replay use the shared snapshot engine for windowed
races, preserving manual facts and recalculating dependent timings. Pure last
lookahead retains observations in the replay scope; first-only replay remains
streaming. No gun/chip ranking mode is introduced here.

### Schema5: assigned start / dual time (CHR-CHIP-003)

Schema5 requires race `timing_basis` (`legacy`, `gun`, `chip`) and
`shift_assigned_starts` boolean, and member `start_time_source` plus nullable
`start_observation_id`. Member `start_time` is assigned input in dual mode.
Measured chip start is recomputed locally and never exported as assigned input.
Schema5 is emitted for dual policy, explicit shift setting, or retained machine
start provenance. Other exports retain schema3/4. Older files cannot overwrite
locally enabled dual timing settings; raw collection remains compatible.
Sync push3 advertises `assigned_start_dual_time_version: 1` and requires the
same server capability before posting policy/assigned inputs.

Changing common gun does not shift personal inputs unless the explicit schedule
shift switch is enabled. That operation journals absolute personal values;
reimport and upload do not apply a delta again. Unknown legacy start values
require explicit classification before enabling dual mode. Raw times never move.


### Primary Club affiliation (CHR-REG-001)

`members[].club` is an optional UTF-8 string up to255bytes or null, independent
of Team. RUN5 stores Club in members/users; Desk exposes Member.Club across the
native editor, results/passes/on-course/private API, LAN/public pages and CSV,
while retaining its compatible normalized metadata table. Absence preserves;
explicit null clears. A one-time local Team capture retains source/decision and
never reinterprets subsequent Team edits. Legacy new-row creation alone may seed
Club when the whole old payload lacks that field.

For an active packet scope, import/refresh requires `club_person_id` matching
current canonical Person under the same SQLite transaction. Missing/mismatching
binding preserves known data. Generic Club edits capture this owner in a detached
journal binding; stale-owner edits cannot be pushed or replayed onto a replacement.
V3 pushes include `member_ref.club_person_id` and require receiver capability
`club_affiliation_version:2`; old v2 pushes fail explicitly when Club would be lost.
Non-packet events use event/member identity. Backups retain optional known Club
and owner binding without changing canonical Person JSON/hashes, observations or
cursors. Explicit packet moves transfer the source registration's own Club;
replacement/release clears it. Derived feed projection is never echoed as a new
local Club edit. CSV appends Club after existing columns.

Contract/rollout: sibling chrono-docs/contracts/registration-display-metadata.md
(registration-club-affiliation-v2). This is a source candidate; production and Mac
rollout and the independent tablet issuance Club channel remain pending.

The private LAN issuance receiver also exposes detached GET/POST
`connections/{id}/club-affiliations` under the existing grant (CHR-REG-001).
DTOs and terminal receipts match the shared registration-display-metadata
contract; these do not enter canonical Person JSON, hashes or packet feed.
Receipts capture original origin/connection and survive lost replies. Read
ETags permit empty304 after authenticating the request; HTTP remains no-store.

### Causal Club relay (CHR-REG-001)

For active packet scopes, native and LAN tablet Club edits use a separate
`packet_club_outbox`; original UUID/origin/body and required canonical heads are
persisted atomically with the display edit and private journal. Native member
GET returns `club_person_id`; Club edit requests must echo that captured owner
so a stale drawer cannot edit a replacement. Generic member sync excludes these
outbox-backed edits. Confirmed relay edits are not replayed over later site
corrections.

`SyncPacketOperations` drains ready Club metadata via the existing scoped relay
grant at `relays/{relayId}/club-affiliations`, then accepts each required canonical
operation before dependent Club metadata. It sends Club before later owner moves.
Durable retry preserves UUID after a lost response or restart; terminal dependency
conflicts remain visible for review and release later queued work. Native sync
status exposes `club_pending`/`club_review` separately from canonical operations
and accepted site receipt counts separately from local LAN acceptance.

After successful delivery, an owner-checked metadata GET refreshes site corrections.
Pending local edits are protected from a late GET. Refresh failure retains known
metadata and sets `club_refresh_deferred` without undoing accepted uploads. Older
sites returning404 to GET remain compatible; sending new Club metadata to an
unsupported receiver requires review and cannot silently downgrade to generic sync.

The opt-in `TestClubRelayActualLaravelLostReplyRestartMoveAndCreation` runs against
an isolated actual Laravel fixture with synthetic data when
`RUN5_ISSUANCE_FIXTURE_ROOT` names the RUN5 source checkout. It proves lost-reply
restart/backoff, UUID/origin retention, edit-before-move, creation-before-Club,
native edits, reverse site corrections and no generic echo/raw timing writes.

## Seasonal age rule (v6, CHR-AGE-002)

V6 includes all required v5 fields. The site owns event.age_reference_year
(integer 1000–9999 or null), event.age_rule_revision (positive integer) and
members[].category_assignment_source (automatic, manual or unknown/null).
A supplied year takes precedence over both previous modes. Age equals the
reference year minus birth year. A reset keeps v6 with an explicit null year.
Older exports cannot replace a newer revision. Import replays pending edits
and recalculates automatic groups, including local arrivals, before commit.
Event settings show the rule read-only. Re-download after a site change.

Push age_rule_revision with registration changes. For automatic arrivals send
category_id=null, and journal only explicit category commands on v6. Packet
relay batches carry ageRuleRevision outside hashed operations. On HTTP 409
age_rule_refresh_required keep pending work and refresh the event before retry.
Older files keep the existing v1–5 import and v3–5 export modes.
