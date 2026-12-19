package sqlite

import (
	"context"
	"database/sql"
	"fmt"

	"gitlab.com/fightmaster1/chrono-desk/internal/domain"
)

// Entity upserts used by the event importer. All keyed on run5 string ids so
// re-imports overwrite site-owned data in place.

func (s *Store) UpsertLap(ctx context.Context, l domain.Lap) error {
	return upsertLap(ctx, s.db, l)
}

func upsertLap(ctx context.Context, ex execer, l domain.Lap) error {
	_, err := ex.ExecContext(ctx, `
		INSERT INTO laps (id, name, slug, description) VALUES (?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET name=excluded.name, slug=excluded.slug, description=excluded.description`,
		l.ID, l.Name, l.Slug, l.Description)
	if err != nil {
		return fmt.Errorf("upsert lap %s: %w", l.ID, err)
	}
	return nil
}

func (s *Store) UpsertRace(ctx context.Context, r domain.Race) error {
	return upsertRace(ctx, s.db, r)
}

func upsertRace(ctx context.Context, ex execer, r domain.Race) error {
	_, err := ex.ExecContext(ctx, `
		INSERT INTO races (id, event_id, name, date, started_at_ms, lap_id, format, time_limit_seconds, category_excludes_top_by_gender, timing_basis, shift_assigned_starts)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			event_id=excluded.event_id, name=excluded.name, date=excluded.date,
			started_at_ms=excluded.started_at_ms, lap_id=excluded.lap_id, format=excluded.format,
			time_limit_seconds=excluded.time_limit_seconds,
			category_excludes_top_by_gender=excluded.category_excludes_top_by_gender,
            timing_basis=CASE WHEN ? THEN excluded.timing_basis ELSE races.timing_basis END,
            shift_assigned_starts=CASE WHEN ? THEN excluded.shift_assigned_starts ELSE races.shift_assigned_starts END`,
		r.ID, r.EventID, r.Name, r.Date, r.StartedAtMs, r.LapID, string(r.Format), r.TimeLimitSeconds, r.CategoryExcludesTopByGender, defaultTimingBasis(r.TimingBasis), r.ShiftAssignedStarts, r.TimingSettingsPresent || r.TimingBasis.Dual(), r.TimingSettingsPresent || r.TimingBasis.Dual())
	if err != nil {
		return fmt.Errorf("upsert race %s: %w", r.ID, err)
	}
	return nil
}

func (s *Store) UpsertCategory(ctx context.Context, c domain.Category) error {
	return upsertCategory(ctx, s.db, c)
}

func upsertCategory(ctx context.Context, ex execer, c domain.Category) error {
	_, err := ex.ExecContext(ctx, `
		INSERT INTO categories (id, name, min, max, gender) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET name=excluded.name, min=excluded.min, max=excluded.max, gender=excluded.gender`,
		c.ID, c.Name, c.Min, c.Max, c.Gender)
	if err != nil {
		return fmt.Errorf("upsert category %s: %w", c.ID, err)
	}
	return nil
}

func (s *Store) UpsertCheckpoint(ctx context.Context, cp domain.Checkpoint) error {
	return upsertCheckpoint(ctx, s.db, cp)
}

func upsertCheckpoint(ctx context.Context, ex execer, cp domain.Checkpoint) error {
	if err := validateCheckpointWindow(cp); err != nil {
		return err
	}
	hasWindow := cp.WindowSettingsPresent || cp.UntilMs != nil || cp.UntilOffsetSeconds != nil || cp.ReadSelection != ""
	_, err := ex.ExecContext(ctx, `
		INSERT INTO checkpoints (id, event_id, race_id, name, type, sort, board, since_ms, since_offset_seconds, sleep_after_prev_seconds, until_ms, until_offset_seconds, read_selection)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			event_id=excluded.event_id, race_id=excluded.race_id, name=excluded.name,
			type=excluded.type, sort=excluded.sort, board=excluded.board, since_ms=excluded.since_ms,
			since_offset_seconds=excluded.since_offset_seconds,
			sleep_after_prev_seconds=excluded.sleep_after_prev_seconds,
            until_ms=CASE WHEN ? THEN excluded.until_ms ELSE checkpoints.until_ms END,
            until_offset_seconds=CASE WHEN ? THEN excluded.until_offset_seconds ELSE checkpoints.until_offset_seconds END,
            read_selection=CASE WHEN ? THEN excluded.read_selection ELSE checkpoints.read_selection END`,
		cp.ID, cp.EventID, cp.RaceID, cp.Name, int(cp.Type), cp.Sort, cp.Board, cp.SinceMs, cp.SinceOffsetSeconds, cp.SleepAfterPrevSeconds, cp.UntilMs, cp.UntilOffsetSeconds, defaultReadSelection(cp.ReadSelection), hasWindow, hasWindow, hasWindow)
	if err != nil {
		return fmt.Errorf("upsert checkpoint %s: %w", cp.ID, err)
	}
	return nil
}

// MemberStartShift records one member whose start moved by the race-start
// delta, with both values so the service can journal the diff.
type MemberStartShift struct {
	MemberID   string
	OldStartMs int64
	NewStartMs int64
}

// ShiftMemberStarts moves every member of the race that has a start by deltaMs
// (the race start moved later/earlier, so the whole field follows). A relative
// shift preserves the gaps of a staggered start (раздельный старт каждые 30 с),
// unlike snapping everyone to one time. NULL starts are left alone — they
// re-derive to the current race start on the next recount. Returns the affected
// members with old/new for journaling.
func (s *Store) ShiftMemberStarts(ctx context.Context, raceID string, deltaMs int64) ([]MemberStartShift, error) {
	if deltaMs == 0 {
		return nil, nil
	}
	var shifts []MemberStartShift
	err := s.WithinTx(ctx, func(txStore *Store) error {
		rows, err := txStore.db.QueryContext(ctx,
			`SELECT id, start_time_ms FROM members
			 WHERE race_id = ? AND start_time_ms IS NOT NULL AND start_time_source NOT IN ('observation','race_default')
			 ORDER BY id`, raceID)
		if err != nil {
			return fmt.Errorf("list members with start: %w", err)
		}
		for rows.Next() {
			var sh MemberStartShift
			if err := rows.Scan(&sh.MemberID, &sh.OldStartMs); err != nil {
				rows.Close()
				return err
			}
			sh.NewStartMs = sh.OldStartMs + deltaMs
			shifts = append(shifts, sh)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()

		if len(shifts) > 0 {
			txStore.finishChanged()
			if _, err := txStore.db.ExecContext(ctx,
				`UPDATE members SET start_time_ms = start_time_ms + ?,
				 start_time_source = 'manual', start_observation_id = NULL
				 WHERE race_id = ? AND start_time_ms IS NOT NULL AND start_time_source NOT IN ('observation','race_default')`,
				deltaMs, raceID); err != nil {
				return fmt.Errorf("shift member starts: %w", err)
			}
		}
		return nil
	})
	return shifts, err
}

func (s *Store) UpsertMember(ctx context.Context, m domain.Member) error {
	if m.Club == nil {
		err := upsertMember(ctx, s.db, m)
		if err == nil {
			s.finishChanged()
		}
		return err
	}
	return s.WithinTx(ctx, func(tx *Store) error {
		if err := upsertMember(ctx, tx.db, m); err != nil {
			return err
		}
		tx.finishChanged()
		return nil
	})
}

// UpdateMemberFinish applies a judge-entered finish. A non-nil start is persisted
// when the race start had to be used as the member's missing start reference.
func (s *Store) UpdateMemberFinish(ctx context.Context, memberID string, start *int64, finish int64, clean *string) error {
	var err error
	if start != nil {
		_, err = s.db.ExecContext(ctx,
			`UPDATE members SET start_time_ms = ?, start_time_source = 'race_default', start_observation_id = NULL,
			 finish_time_ms = ?, clean_time = ? WHERE id = ?`,
			*start, finish, clean, memberID)
	} else {
		_, err = s.db.ExecContext(ctx,
			`UPDATE members SET finish_time_ms = ?, clean_time = ? WHERE id = ?`,
			finish, clean, memberID)
	}
	if err != nil {
		return fmt.Errorf("update member finish: %w", err)
	}
	s.finishChanged()
	return nil
}

func upsertMember(ctx context.Context, ex execer, m domain.Member) error {
	if m.Club != nil {
		if _, err := domain.NormalizeClub(m.Club); err != nil {
			return err
		}
	}
	_, err := ex.ExecContext(ctx, `
		INSERT INTO members (id, event_id, race_id, category_id, category_assignment_source, number, epc, rfid, first_name, last_name,
			gender, dob, city, team, status, start_time_ms, start_time_source, start_observation_id,
			finish_time_ms, clean_time)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			event_id=excluded.event_id, race_id=excluded.race_id, category_id=excluded.category_id, category_assignment_source=excluded.category_assignment_source,
			number=excluded.number, epc=excluded.epc, rfid=excluded.rfid,
			first_name=excluded.first_name, last_name=excluded.last_name, gender=excluded.gender,
			dob=excluded.dob, city=excluded.city, team=excluded.team, status=excluded.status,
			start_time_ms=excluded.start_time_ms,
            start_time_source=CASE WHEN ? THEN excluded.start_time_source WHEN members.start_time_ms IS excluded.start_time_ms THEN members.start_time_source ELSE 'unknown' END,
            start_observation_id=CASE WHEN ? THEN excluded.start_observation_id WHEN members.start_time_ms IS excluded.start_time_ms THEN members.start_observation_id ELSE NULL END,
			finish_time_ms=excluded.finish_time_ms,
			clean_time=excluded.clean_time`,
		m.ID, m.EventID, m.RaceID, m.CategoryID, m.CategorySource, m.Number, m.EPC, m.RFID, m.FirstName, m.LastName,
		m.Gender, m.DOB, m.City, m.Team, int(m.Status), m.StartTimeMs, importedStartSource(m), nullableObservation(m.StartObservationID), m.FinishTimeMs, m.CleanTime, m.StartProvenancePresent, m.StartProvenancePresent)
	if err != nil {
		return fmt.Errorf("upsert member %s: %w", m.ID, err)
	}
	// Nil means an older writer supplied no affiliation; explicit clears use ApplyMemberClubs.
	if m.Club != nil {
		_, err := applyMemberClubs(ctx, ex, m.EventID, map[string]*string{m.ID: m.Club})
		return err
	}
	return nil
}

// UpsertRfidLogs upserts logs in their own transaction (standalone callers).
func (s *Store) UpsertRfidLogs(ctx context.Context, logs []domain.RfidLog) error {
	tx, err := beginTransaction(ctx, s.root, nil)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // no-op after commit

	if err := upsertRfidLogs(ctx, tx.Tx, logs); err != nil {
		return err
	}
	return tx.Commit()
}

// upsertRfidLogs upserts every log on ex (a tx), using a prepared statement so
// a full event's worth of logs (thousands) stays fast.
func upsertRfidLogs(ctx context.Context, tx *sql.Tx, logs []domain.RfidLog) error {
	stmt, err := tx.PrepareContext(ctx, insertImportedRfidSQL)
	if err != nil {
		return fmt.Errorf("prepare: %w", err)
	}
	defer stmt.Close()

	txStore := &Store{db: tx, tx: tx}
	for _, l := range logs {
		if _, err := txStore.importObservation(ctx, l, stmt); err != nil {
			return fmt.Errorf("upsert rfid_log %s: %w", l.ID, err)
		}
	}
	return nil
}

// EventImportData is a fully-parsed event export, ready to apply atomically.
type EventImportData struct {
	// BeforeCommit reconciles age assignments with the imported rule and local journal.
	BeforeCommit func(*Store, bool) error
	ClubOwners   map[string]*string
	Clubs        map[string]*string
	Event        domain.Event
	Laps         []domain.Lap
	Races        []domain.Race
	Categories   []domain.Category
	Checkpoints  []domain.Checkpoint
	Members      []domain.Member
	RfidLogs     []domain.RfidLog
	// CategoryRaces is the race↔category pivot from the export. It REPLACES the
	// event's pivot (site is the source of truth); local attach/detach edits are
	// replayed on top afterwards. Nil means the export carried no pivot (a
	// pre-v2 export) — the importer seeds it from member usage instead.
	CategoryRaces []CategoryRace
}

// ApplyEventImport writes a parsed export in a single transaction: either every
// site entity lands or none do, so a malformed or internally-inconsistent
// export can never leave a half-updated .chrono before a race. Parents are
// written before children (event → laps → races → categories → checkpoints →
// members → logs) to satisfy foreign keys. The local-edits replay runs after
// this commits (it touches only the now-consistent imported rows).
func (s *Store) ApplyEventImport(ctx context.Context, d EventImportData) (bool, error) {
	tx, err := beginTransaction(ctx, s.root, nil)
	if err != nil {
		return false, fmt.Errorf("begin import: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // no-op after commit

	var packetScopeExists bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM packet_issuance_scopes WHERE event_id=?)`, d.Event.ID).Scan(&packetScopeExists); err != nil {
		return false, fmt.Errorf("inspect packet issuance scope: %w", err)
	}
	if err := upsertEvent(ctx, tx, d.Event); err != nil {
		return packetScopeExists, err
	}
	for _, l := range d.Laps {
		if err := upsertLap(ctx, tx, l); err != nil {
			return packetScopeExists, err
		}
	}
	for _, r := range d.Races {
		if err := upsertRace(ctx, tx, r); err != nil {
			return packetScopeExists, err
		}
	}
	for _, c := range d.Categories {
		if err := upsertCategory(ctx, tx, c); err != nil {
			return packetScopeExists, err
		}
	}
	// Replace the event's race↔category pivot with the export's: the site owns
	// it, and local attach/detach edits replay on top after the commit. Done
	// here (after races+categories upsert) so the FK targets exist.
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM race_categories WHERE race_id IN (SELECT id FROM races WHERE event_id = ?)`,
		d.Event.ID); err != nil {
		return packetScopeExists, fmt.Errorf("clear race_categories: %w", err)
	}
	for _, cr := range d.CategoryRaces {
		if err := upsertRaceCategory(ctx, tx, cr.RaceID, cr.CategoryID); err != nil {
			return packetScopeExists, err
		}
	}
	for _, cp := range d.Checkpoints {
		if err := upsertCheckpoint(ctx, tx, cp); err != nil {
			return packetScopeExists, err
		}
	}
	clubs, err := importedMemberClubs(ctx, tx.Tx, d)
	if err != nil {
		return packetScopeExists, err
	}
	for _, m := range d.Members {
		if packetScopeExists {
			if d.Event.AgeRuleRevision > 0 {
				if _, err := tx.ExecContext(ctx, "UPDATE members SET category_assignment_source=?, category_id=? WHERE event_id=? AND id=?", m.CategorySource, m.CategoryID, m.EventID, m.ID); err != nil {
					return true, err
				}
			}
			if err := updateImportedMemberTiming(ctx, tx.Tx, m); err != nil {
				return packetScopeExists, err
			}
		} else if err := upsertMember(ctx, tx, m); err != nil {
			return packetScopeExists, err
		}
	}
	if _, err := applyMemberClubs(ctx, tx, d.Event.ID, clubs); err != nil {
		return packetScopeExists, err
	}
	if err := upsertRfidLogs(ctx, tx.Tx, d.RfidLogs); err != nil {
		return packetScopeExists, err
	}
	if d.BeforeCommit != nil {
		local := &Store{db: tx, root: s.root, tx: tx.Tx, finishDirty: new(bool), finishChanges: s.finishChanges}
		if err := d.BeforeCommit(local, packetScopeExists); err != nil {
			return packetScopeExists, err
		}
	}
	if err := tx.Commit(); err != nil {
		return packetScopeExists, err
	}
	s.finishChanged()
	return packetScopeExists, nil
}

// updateImportedMemberTiming keeps the legacy event export useful for timing
// while an issuance scope is active. Registration fields then advance only via
// the packet feed; the older export has no issued/reserve/causal-head state and
// cannot safely overwrite that projection.
func updateImportedMemberTiming(ctx context.Context, tx *sql.Tx, member domain.Member) error {
	_, err := tx.ExecContext(ctx, `UPDATE members SET rfid=?,start_time_ms=?,start_time_source='unknown',
		start_observation_id=NULL,finish_time_ms=?,clean_time=?
		WHERE id=? AND event_id=? AND EXISTS(
			SELECT 1 FROM packet_issuance_registrations p
			WHERE p.registration_id=members.id AND p.event_id=members.event_id AND p.deleted=0
		)`, member.RFID, member.StartTimeMs, member.FinishTimeMs, member.CleanTime, member.ID, member.EventID)
	if err != nil {
		return fmt.Errorf("update imported member timing %s: %w", member.ID, err)
	}
	return nil
}
