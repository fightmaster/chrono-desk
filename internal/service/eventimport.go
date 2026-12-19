package service

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"time"

	"gitlab.com/fightmaster1/chrono-desk/internal/domain"
	"gitlab.com/fightmaster1/chrono-desk/internal/infrastructure/sqlite"
	timing "gitlab.com/fightmaster1/timing-core"
)

// Event export DTOs — the wire format produced by run5's `event:export`
// command, defined in docs/event-export-format.md. Datetimes are ISO 8601
// strings; rfid_logs.time is unix milliseconds.

type EventExport struct {
	SchemaVersion int                  `json:"schema_version"`
	ExportedAt    string               `json:"exported_at"`
	Timezone      string               `json:"timezone"`
	Event         exportEvent          `json:"event"`
	Laps          []exportLap          `json:"laps"`
	Races         []exportRace         `json:"races"`
	Categories    []exportCategory     `json:"categories"`
	CategoryRaces []exportCategoryRace `json:"category_races"`
	Checkpoints   []exportCheckpoint   `json:"checkpoints"`
	Members       []exportMember       `json:"members"`
	RfidLogs      []exportRfidLog      `json:"rfid_logs"`
}

type exportEvent struct {
	ID                string `json:"id"`
	Name              string `json:"name"`
	Slug              string `json:"slug"`
	Date              string `json:"date"`
	UseRaceDateForAge bool   `json:"use_race_date_for_age"`
	AgeReferenceYear  *int   `json:"age_reference_year,omitempty"`
	AgeRuleRevision   int    `json:"age_rule_revision,omitempty"`
}

// A cleared season must travel as an explicit null on v6 backups.
func (e exportEvent) MarshalJSON() ([]byte, error) {
	type plain exportEvent
	if e.AgeRuleRevision == 0 {
		return json.Marshal(plain(e))
	}
	return json.Marshal(struct {
		plain
		Year *int `json:"age_reference_year"`
	}{plain(e), e.AgeReferenceYear})
}

type exportLap struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Slug        string `json:"slug"`
	Description string `json:"description"`
}

type exportRace struct {
	TimingBasis                 *string `json:"timing_basis,omitempty"`
	ShiftAssignedStarts         *bool   `json:"shift_assigned_starts,omitempty"`
	ID                          string  `json:"id"`
	EventID                     string  `json:"event_id"`
	Name                        string  `json:"name"`
	Date                        string  `json:"date"`
	StartedAt                   *string `json:"started_at"`
	LapID                       *string `json:"lap_id"`
	Format                      string  `json:"format"`
	TimeLimitSeconds            *int64  `json:"time_limit_seconds"`
	CategoryExcludesTopByGender bool    `json:"category_excludes_top_by_gender"`
}

type exportCategory struct {
	ID     string  `json:"id"`
	Name   string  `json:"name"`
	Min    *int    `json:"min"`
	Max    *int    `json:"max"`
	Gender *string `json:"gender"`
}

type exportCategoryRace struct {
	RaceID     string `json:"race_id"`
	CategoryID string `json:"category_id"`
}

type exportCheckpoint struct {
	ID                    string  `json:"id"`
	EventID               string  `json:"event_id"`
	RaceID                string  `json:"race_id"`
	Name                  string  `json:"name"`
	Type                  int     `json:"type"`
	Sort                  int64   `json:"sort"`
	Board                 string  `json:"board"`
	Since                 *string `json:"since"`
	Until                 *string `json:"until,omitempty"`
	UntilOffsetSeconds    *int64  `json:"until_offset_seconds,omitempty"`
	ReadSelection         string  `json:"read_selection,omitempty"`
	SinceOffsetSeconds    *int64  `json:"since_offset_seconds"`
	SleepAfterPrevSeconds *int64  `json:"sleep_after_prev_seconds"`
}

type exportMember struct {
	StartTimeSource    *string         `json:"start_time_source,omitempty"`
	StartObservationID *string         `json:"start_observation_id,omitempty"`
	ID                 string          `json:"id"`
	EventID            string          `json:"event_id"`
	RaceID             string          `json:"race_id"`
	CategorySource     string          `json:"category_assignment_source,omitempty"`
	CategoryID         *string         `json:"category_id"`
	Number             *int64          `json:"number"`
	EPC                *string         `json:"epc"`
	RFID               *string         `json:"rfid"`
	FirstName          string          `json:"first_name"`
	LastName           string          `json:"last_name"`
	Gender             *string         `json:"gender"`
	DOB                *string         `json:"dob"`
	City               *string         `json:"city"`
	Team               *string         `json:"team"`
	Status             int             `json:"status"`
	StartTime          *string         `json:"start_time"`
	FinishTime         *string         `json:"finish_time"`
	CleanTime          *string         `json:"clean_time"`
	Club               json.RawMessage `json:"club,omitempty"`
	ClubPersonID       json.RawMessage `json:"club_person_id,omitempty"`
}

type exportRfidLog struct {
	*domain.EdgeMetadata
	ObservationVersion int     `json:"observation_version"`
	CaptureSourceID    string  `json:"capture_source_id"`
	OriginSystem       string  `json:"origin_system"`
	OriginInstanceID   string  `json:"origin_instance_id"`
	OriginSequence     int64   `json:"origin_sequence"`
	ID                 string  `json:"id"`
	EventID            string  `json:"event_id"`
	Status             int     `json:"status"`
	Number             int64   `json:"number"`
	Time               int64   `json:"time"`
	Ant                int     `json:"ant"`
	EPC                string  `json:"epc"`
	RSSI               int     `json:"rssi"`
	Board              string  `json:"board"`
	DisabledAt         *string `json:"disabled_at"`
}

// ImportStats reports what an event import touched.
type ImportStats struct {
	EventID     string `json:"event_id"`
	Races       int    `json:"races"`
	Categories  int    `json:"categories"`
	Checkpoints int    `json:"checkpoints"`
	Members     int    `json:"members"`
	RfidLogs    int    `json:"rfid_logs"`
	// LocalEditsReapplied counts journal entries replayed on top of the
	// import (local edits win — see docs/architecture.md).
	LocalEditsReapplied int `json:"local_edits_reapplied"`
}

// EventImporter applies a run5 event export to an event database. Re-import
// is an upsert: site-owned data overwrites local rows in place.
type EventImporter struct {
	store importStore
	// skipLocalReplay drops the local-edits-win journal replay — used by a
	// "site wins" pull, where the operator wants the site's values verbatim.
	skipLocalReplay bool
}

func NewEventImporter(store *sqlite.Store) *EventImporter {
	return &EventImporter{store: newSQLiteImportStore(store)}
}

// WithSkipLocalReplay toggles whether the local_changes journal is replayed on
// top of the imported data (default: replay = local edits win).
func (i *EventImporter) WithSkipLocalReplay(skip bool) *EventImporter {
	i.skipLocalReplay = skip
	return i
}

func ParseEventExport(r io.Reader) (*EventExport, error) {
	var export EventExport
	dec := json.NewDecoder(r)
	if err := dec.Decode(&export); err != nil {
		return nil, fmt.Errorf("parse event export: %w", err)
	}
	// v1: categories[] are only those used by members, no category_races pivot.
	// v2: categories[] is the full global catalog + a category_races pivot.
	// v3: event.use_race_date_for_age adds the event-level age rule.
	if export.SchemaVersion < 1 || export.SchemaVersion > 6 {
		return nil, fmt.Errorf("unsupported schema_version %d (want 1 through 6)", export.SchemaVersion)
	}
	year := export.Event.AgeReferenceYear
	if (export.SchemaVersion == 6 && export.Event.AgeRuleRevision < 1) ||
		(export.SchemaVersion < 6 && (year != nil || export.Event.AgeRuleRevision != 0)) ||
		(year != nil && (*year < 1000 || *year > 9999)) {
		return nil, fmt.Errorf("invalid age rule for schema_version %d", export.SchemaVersion)
	}
	for _, m := range export.Members {
		if m.CategorySource != "" && (export.SchemaVersion < 6 || (m.CategorySource != "automatic" && m.CategorySource != "manual")) {
			return nil, fmt.Errorf("invalid category assignment source")
		}
	}
	if err := validateDualExport(&export); err != nil {
		return nil, err
	}
	for _, cp := range export.Checkpoints {
		if export.SchemaVersion < 4 && (cp.Until != nil || cp.UntilOffsetSeconds != nil || cp.ReadSelection == "last") {
			return nil, fmt.Errorf("checkpoint window settings require export schema4")
		}
	}
	if export.Event.ID == "" {
		return nil, fmt.Errorf("event export has no event id")
	}
	return &export, nil
}

func (i *EventImporter) Import(ctx context.Context, export *EventExport) (ImportStats, error) {
	stats := ImportStats{EventID: export.Event.ID}
	if err := validateDualExport(export); err != nil {
		return stats, err
	}
	if export.SchemaVersion < 5 {
		races, err := i.store.ListRaces(ctx, export.Event.ID)
		if err != nil {
			return stats, err
		}
		for _, race := range races {
			if race.TimingBasis.Dual() || race.ShiftAssignedStarts {
				return stats, fmt.Errorf("для события с назначенными стартами нужен экспорт schema5; старый файл не применён")
			}
		}
	}

	// Validate-first: parse every time field and build the full record set in
	// memory before touching the DB. A malformed value aborts here, leaving the
	// .chrono untouched (the apply below is then all-or-nothing).
	data, err := buildImportData(export)
	if err != nil {
		return stats, err
	}
	if data.Event.AgeRuleRevision > 0 {
		data.BeforeCommit = func(local *sqlite.Store, packet bool) error {
			if !packet && !i.skipLocalReplay {
				applied, err := ReapplyLocalEdits(ctx, local)
				if err != nil {
					return err
				}
				stats.LocalEditsReapplied = applied
			}
			return refreshSeasonCategories(ctx, local, data.Event)
		}
	}
	packetScopeActive, err := i.store.ApplyEventImport(ctx, data)
	if err != nil {
		return stats, err
	}
	stats.Races = len(data.Races)
	stats.Categories = len(data.Categories)
	stats.Checkpoints = len(data.Checkpoints)
	stats.Members = len(data.Members)
	stats.RfidLogs = len(data.RfidLogs)

	// Once packet issuance is installed, its projection/feed owns registration
	// convergence. Replaying the older local_changes policy over that state would
	// bypass packet heads and could undo an explicit resolution.
	// Outside packet issuance, preserve the established local-edits-win policy
	// unless the caller explicitly requested the site snapshot.
	if data.BeforeCommit == nil && !packetScopeActive && !i.skipLocalReplay {
		applied, err := i.store.ReapplyLocalEdits(ctx)
		if err != nil {
			return stats, err
		}
		stats.LocalEditsReapplied = applied
	}

	return stats, nil
}

// Recompute after journal replay, including offline arrivals absent from the export.
func refreshSeasonCategories(ctx context.Context, store *sqlite.Store, event domain.Event) error {
	members, err := store.ListMembersFullByEvent(ctx, event.ID)
	if err != nil {
		return err
	}
	races, err := store.ListRaces(ctx, event.ID)
	if err != nil {
		return err
	}
	byRace := map[string]domain.Race{}
	groups := map[string][]domain.Category{}
	for _, r := range races {
		byRace[r.ID] = r
		groups[r.ID], err = store.ListRaceCategories(ctx, r.ID)
		if err != nil {
			return err
		}
	}
	for _, m := range members {
		if m.CategorySource != "automatic" {
			continue
		}
		var id *string
		if m.DOB != nil && *m.DOB != "" && m.Gender != nil && *m.Gender != "" {
			id, err = resolveCategoryID(byRace[m.RaceID], event, groups[m.RaceID], *m.Gender, *m.DOB)
			if err != nil {
				return err
			}
		}
		if !stringPtrEqual(id, m.CategoryID) {
			if _, err := store.UpdateEntityField(ctx, "members", "category_id", m.ID, id); err != nil {
				return err
			}
		}
	}
	return nil
}

// buildImportData parses and validates the whole export into domain objects in
// memory. Every time field is parsed here — before any DB write — so a malformed
// value aborts the import without leaving a partially-written .chrono.
func buildImportData(export *EventExport) (sqlite.EventImportData, error) {
	d := sqlite.EventImportData{
		Event: domain.Event{
			ID: export.Event.ID, Name: export.Event.Name, Slug: export.Event.Slug,
			Date: export.Event.Date, Timezone: export.Timezone,
			AgeReferenceYear: export.Event.AgeReferenceYear, AgeRuleRevision: export.Event.AgeRuleRevision, UseRaceDateForAge: export.Event.UseRaceDateForAge,
		},
		Laps:        make([]domain.Lap, 0, len(export.Laps)),
		Races:       make([]domain.Race, 0, len(export.Races)),
		Categories:  make([]domain.Category, 0, len(export.Categories)),
		Checkpoints: make([]domain.Checkpoint, 0, len(export.Checkpoints)),
		Members:     make([]domain.Member, 0, len(export.Members)),
		RfidLogs:    make([]domain.RfidLog, 0, len(export.RfidLogs)),
	}

	for _, l := range export.Laps {
		d.Laps = append(d.Laps, domain.Lap(l))
	}
	for _, r := range export.Races {
		startedAt, err := parseTimeMs(r.StartedAt)
		if err != nil {
			return sqlite.EventImportData{}, fmt.Errorf("race %s started_at: %w", r.ID, err)
		}
		d.Races = append(d.Races, domain.Race{
			ID: r.ID, EventID: r.EventID, Name: r.Name, Date: r.Date,
			TimingBasis: importTimingBasis(r.TimingBasis), ShiftAssignedStarts: r.ShiftAssignedStarts != nil && *r.ShiftAssignedStarts, TimingSettingsPresent: export.SchemaVersion >= 5,
			StartedAtMs: startedAt, LapID: r.LapID, Format: domain.RaceFormat(r.Format),
			TimeLimitSeconds: r.TimeLimitSeconds, CategoryExcludesTopByGender: r.CategoryExcludesTopByGender,
		})
	}
	for _, c := range export.Categories {
		d.Categories = append(d.Categories, domain.Category(c))
	}
	for _, cp := range export.Checkpoints {
		since, err := parseTimeMs(cp.Since)
		if err != nil {
			return sqlite.EventImportData{}, fmt.Errorf("checkpoint %s since: %w", cp.ID, err)
		}
		until, err := parseTimeMs(cp.Until)
		if err != nil {
			return sqlite.EventImportData{}, fmt.Errorf("checkpoint %s until: %w", cp.ID, err)
		}
		d.Checkpoints = append(d.Checkpoints, domain.Checkpoint{
			ID: cp.ID, EventID: cp.EventID, RaceID: cp.RaceID, Name: cp.Name,
			Type: domain.CheckpointType(cp.Type), Sort: cp.Sort, Board: cp.Board,
			SinceMs: since, SinceOffsetSeconds: cp.SinceOffsetSeconds,
			UntilMs: until, UntilOffsetSeconds: cp.UntilOffsetSeconds, ReadSelection: cp.ReadSelection, WindowSettingsPresent: export.SchemaVersion >= 4, SleepAfterPrevSeconds: cp.SleepAfterPrevSeconds,
		})
	}
	for _, m := range export.Members {
		if len(m.ClubPersonID) > 0 {
			var owner *string
			if err := json.Unmarshal(m.ClubPersonID, &owner); err != nil {
				return sqlite.EventImportData{}, fmt.Errorf("invalid Club owner: %w", err)
			}
			if d.ClubOwners == nil {
				d.ClubOwners = map[string]*string{}
			}
			d.ClubOwners[m.ID] = owner
		}
		if len(m.Club) > 0 {
			club, err := decodeClubMetadata(m.Club)
			if err != nil {
				return sqlite.EventImportData{}, err
			}
			if d.Clubs == nil {
				d.Clubs = make(map[string]*string)
			}
			d.Clubs[m.ID] = club
		}
		startMs, err := parseTimeMs(m.StartTime)
		if err != nil {
			return sqlite.EventImportData{}, fmt.Errorf("member %s start_time: %w", m.ID, err)
		}
		finishMs, err := parseTimeMs(m.FinishTime)
		if err != nil {
			return sqlite.EventImportData{}, fmt.Errorf("member %s finish_time: %w", m.ID, err)
		}
		d.Members = append(d.Members, domain.Member{
			ID: m.ID, EventID: m.EventID, RaceID: m.RaceID, CategoryID: m.CategoryID, CategorySource: m.CategorySource,
			Number: m.Number, EPC: m.EPC, RFID: m.RFID,
			FirstName: m.FirstName, LastName: m.LastName, Gender: m.Gender, DOB: m.DOB,
			City: m.City, Team: m.Team, Status: domain.MemberStatus(m.Status),
			StartTimeMs: startMs, FinishTimeMs: finishMs, CleanTime: m.CleanTime,
			StartTimeSource: domain.StartTimeSource(sourceText(m.StartTimeSource)), StartObservationID: observationText(m.StartObservationID), StartProvenancePresent: export.SchemaVersion >= 5,
		})
	}
	for _, l := range export.RfidLogs {
		disabledAt, err := parseTimeMs(l.DisabledAt)
		if err != nil {
			return sqlite.EventImportData{}, fmt.Errorf("rfid_log %s disabled_at: %w", l.ID, err)
		}
		log := domain.RfidLog{
			ID: l.ID, EventID: l.EventID, Status: l.Status, Number: l.Number,
			TimeMs: l.Time, Ant: l.Ant, EPC: l.EPC, RSSI: l.RSSI, Board: l.Board,
			DisabledAt:         disabledAt,
			ObservationVersion: l.ObservationVersion, CaptureSourceID: l.CaptureSourceID,
			OriginSystem: l.OriginSystem, OriginInstanceID: l.OriginInstanceID,
			OriginSequence: l.OriginSequence, EdgeMetadata: l.EdgeMetadata,
		}
		if log.EventID != d.Event.ID {
			return sqlite.EventImportData{}, fmt.Errorf("rfid_log %s belongs to another event", log.ID)
		}
		if err := log.ValidateEdgeMetadata(); err != nil {
			return sqlite.EventImportData{}, err
		}
		d.RfidLogs = append(d.RfidLogs, log)
	}

	// Race↔category pivot. A v2 export carries it explicitly (the site is the
	// source of truth). A pre-v2 export (CategoryRaces == nil) has no pivot, so
	// seed it from member usage — exactly the set the UI used to infer, so the
	// attached chips don't regress on an old export.
	if export.CategoryRaces == nil {
		d.CategoryRaces = seedPivotFromMembers(d.Members)
	} else {
		d.CategoryRaces = make([]sqlite.CategoryRace, 0, len(export.CategoryRaces))
		for _, cr := range export.CategoryRaces {
			d.CategoryRaces = append(d.CategoryRaces, sqlite.CategoryRace(cr))
		}
	}
	return d, nil
}

// seedPivotFromMembers derives the race↔category pivot from member.category_id —
// the fallback for pre-v2 exports that carry no explicit pivot. Mirrors run5's
// Race::categoriesUsedByMembers (the previous inference) so an old export keeps
// showing the same per-race category chips.
func seedPivotFromMembers(members []domain.Member) []sqlite.CategoryRace {
	seen := map[string]bool{}
	pivot := make([]sqlite.CategoryRace, 0)
	for _, m := range members {
		if m.CategoryID == nil || *m.CategoryID == "" {
			continue
		}
		key := m.RaceID + "\x00" + *m.CategoryID
		if seen[key] {
			continue
		}
		seen[key] = true
		pivot = append(pivot, sqlite.CategoryRace{RaceID: m.RaceID, CategoryID: *m.CategoryID})
	}
	return pivot
}

// parseTimeMs accepts RFC 3339 timestamps (with or without fractional
// seconds) and the plain `2006-01-02 15:04:05` form Laravel often emits
// (interpreted as UTC); returns unix milliseconds.
func parseTimeMs(s *string) (*int64, error) {
	if s == nil || *s == "" {
		return nil, nil
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05.999999", "2006-01-02 15:04:05"} {
		if t, err := time.Parse(layout, *s); err == nil {
			ms := t.UnixMilli()
			return &ms, nil
		}
	}
	return nil, fmt.Errorf("unparseable time %q", *s)
}

func sourceText(source *string) string {
	if source == nil || *source == "" {
		return "unknown"
	}
	return *source
}
func observationText(id *string) string {
	if id == nil {
		return ""
	}
	return *id
}
func importTimingBasis(basis *string) timing.TimingBasis {
	if basis == nil {
		return timing.TimingLegacy
	}
	return timing.TimingBasis(*basis)
}

func validateDualExport(export *EventExport) error {
	for _, race := range export.Races {
		if export.SchemaVersion < 5 && (race.TimingBasis != nil || race.ShiftAssignedStarts != nil) {
			return fmt.Errorf("назначенные старты требуют export schema5")
		}
		if export.SchemaVersion >= 5 {
			if race.TimingBasis == nil || race.ShiftAssignedStarts == nil {
				return fmt.Errorf("schema5 не содержит настройки стартов дистанции")
			}
			basis := importTimingBasis(race.TimingBasis)
			if !basis.Valid() || basis.Dual() && race.Format != string(domain.FormatFixedDistance) {
				return fmt.Errorf("некорректный режим Gun/Chip")
			}
		}
	}
	for _, member := range export.Members {
		if export.SchemaVersion < 5 && (member.StartTimeSource != nil || member.StartObservationID != nil) {
			return fmt.Errorf("происхождение старта требует export schema5")
		}
		if export.SchemaVersion >= 5 {
			if member.StartTimeSource == nil {
				return fmt.Errorf("schema5 не содержит происхождение старта участника")
			}
			source := sourceText(member.StartTimeSource)
			if source != "unknown" && source != "manual" && source != "race_default" && source != "observation" {
				return fmt.Errorf("неизвестное происхождение старта")
			}
			if source != "observation" && observationText(member.StartObservationID) != "" {
				return fmt.Errorf("ссылка на отсечку допускается только для считанного старта")
			}
		}
	}
	return nil
}
