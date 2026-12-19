package service

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"github.com/google/uuid"
	"gitlab.com/fightmaster1/chrono-desk/internal/domain"
	"gitlab.com/fightmaster1/chrono-desk/internal/infrastructure/sqlite"
	"gitlab.com/fightmaster1/chrono-desk/internal/packetissuance"
)

// Local offline edits ("старт задержали"): whitelisted fields are updated in
// place, journaled into local_changes, and — per the chosen conflict policy —
// re-applied on top of every event re-import (local edits win; the journal is
// the audit trail and the future to-site sync list).

type fieldKind int

const (
	kindInt fieldKind = iota // unix-millis or plain integers; null allowed
	kindText
)

type editableField struct {
	table string
	kind  fieldKind
	// recountNeeded marks fields that change derivation (times, matching),
	// not just display/ranking.
	recountNeeded bool
}

var editWhitelist = map[string]map[string]editableField{
	"event": {
		"use_race_date_for_age": {table: "events", kind: kindInt},
	},
	"race": {
		"timing_basis":          {table: "races", kind: kindText, recountNeeded: true},
		"shift_assigned_starts": {table: "races", kind: kindInt},
		"started_at_ms":         {table: "races", kind: kindInt, recountNeeded: true},
		"name":                  {table: "races", kind: kindText},
		// 0/1: exclude the overall top-3 per gender from category standings
		// (run5's ExcludeTopByGender strategy). Ranking-only — no recount.
		"category_excludes_top_by_gender": {table: "races", kind: kindInt},
	},
	"checkpoint": {
		"until_ms":                 {table: "checkpoints", kind: kindInt, recountNeeded: true},
		"until_offset_seconds":     {table: "checkpoints", kind: kindInt, recountNeeded: true},
		"read_selection":           {table: "checkpoints", kind: kindText, recountNeeded: true},
		"since_ms":                 {table: "checkpoints", kind: kindInt, recountNeeded: true},
		"since_offset_seconds":     {table: "checkpoints", kind: kindInt, recountNeeded: true},
		"sleep_after_prev_seconds": {table: "checkpoints", kind: kindInt, recountNeeded: true},
		"board":                    {table: "checkpoints", kind: kindText, recountNeeded: true},
		"sort":                     {table: "checkpoints", kind: kindInt, recountNeeded: true},
		// 1=START/2=CHECKPOINT/3=FINISH. Editable so a mistyped checkpoint can be
		// fixed without delete+recreate; changes derivation, so recount.
		"type": {table: "checkpoints", kind: kindInt, recountNeeded: true},
	},
	"member": {
		"status":        {table: "members", kind: kindInt}, // ranking-only
		"number":        {table: "members", kind: kindInt, recountNeeded: true},
		"epc":           {table: "members", kind: kindText, recountNeeded: true},
		"category_id":   {table: "members", kind: kindText},
		"first_name":    {table: "members", kind: kindText},
		"last_name":     {table: "members", kind: kindText},
		"gender":        {table: "members", kind: kindText}, // "male" | "female" | null
		"dob":           {table: "members", kind: kindText}, // ISO date; display-only
		"team":          {table: "members", kind: kindText},
		"club":          {table: "members", kind: kindText},
		"city":          {table: "members", kind: kindText},
		"start_time_ms": {table: "members", kind: kindInt, recountNeeded: true},
		"race_id":       {table: "members", kind: kindText, recountNeeded: true},
	},
	"rfid_log": {
		"disabled_at": {table: "rfid_logs", kind: kindInt, recountNeeded: true},
	},
}

// EditRequest is the API payload for one field change.
type EditRequest struct {
	ConfirmLegacyAssigned bool            `json:"confirm_legacy_assigned,omitempty"`
	Entity                string          `json:"entity"`
	EntityID              string          `json:"entity_id"`
	Field                 string          `json:"field"`
	Value                 json.RawMessage `json:"value"` // null | number | string
	ClubPersonID          json.RawMessage `json:"club_person_id,omitempty"`
}

// EditResult tells the UI whether a recount is required to see the effect.
type EditResult struct {
	RecountNeeded bool `json:"recount_needed"`
}

// ApplyEdit validates against the whitelist, updates the field and journals
// the change.
func ApplyEdit(ctx context.Context, store *sqlite.Store, req EditRequest) (EditResult, error) {
	if req.Entity == "member" && req.Field == "club" {
		return applyNativeClubEdit(ctx, store, req)
	}
	return applyEdit(ctx, newSQLiteEditStore(store), req)
}

func applyEdit(ctx context.Context, store editStore, req EditRequest) (EditResult, error) {
	spec, value, err := validateEdit(req)
	if err != nil {
		return EditResult{}, err
	}
	if err := store.WithinTx(ctx, func(txStore editTxStore) error {
		packetChange, err := preparePacketMemberChange(ctx, txStore, req)
		if err != nil {
			return err
		}
		if err := applyValidatedEdit(ctx, txStore, req, spec, value); err != nil {
			return err
		}
		return publishPacketMemberChange(ctx, txStore, packetChange)
	}); err != nil {
		return EditResult{}, err
	}
	return EditResult{RecountNeeded: spec.recountNeeded}, nil
}

type packetMemberChange struct {
	eventID string
	field   string
	before  sqlite.PacketRegistrationRecord
}

var packetMemberFields = map[string]bool{
	"status": true, "number": true, "epc": true, "category_id": true,
	"first_name": true, "last_name": true, "gender": true, "dob": true,
	"team": true, "city": true, "race_id": true,
}

// preparePacketMemberChange joins the legacy Desk editor to the packet journal
// only when an issuance scope is installed. Timing-only member fields remain in
// the timing/local_changes paths and never create issuance feed traffic.
func preparePacketMemberChange(ctx context.Context, store editTxStore, req EditRequest) (*packetMemberChange, error) {
	if req.Entity != "member" || !packetMemberFields[req.Field] {
		return nil, nil
	}
	member, err := store.GetMember(ctx, req.EntityID)
	if err != nil {
		return nil, err
	}
	scope, err := store.GetPacketIssuanceScope(ctx, member.EventID)
	if err != nil || scope.ScopeID == "" {
		return nil, err
	}
	before, err := store.FindPacketRegistration(ctx, member.EventID, member.ID)
	if err != nil {
		return nil, err
	}
	if !before.Found || before.Deleted {
		return nil, fmt.Errorf("участник отсутствует в активном журнале выдачи; обновите подключение")
	}
	return &packetMemberChange{eventID: member.EventID, field: req.Field, before: before}, nil
}

func publishPacketMemberChange(ctx context.Context, store editTxStore, change *packetMemberChange) error {
	if change == nil {
		return nil
	}
	member, err := store.GetMember(ctx, change.before.Value.ID)
	if err != nil {
		return err
	}
	race, err := store.GetRace(ctx, member.RaceID)
	if err != nil {
		return err
	}
	if race.EventID != member.EventID {
		return fmt.Errorf("дистанция участника не принадлежит событию выдачи")
	}
	after, err := packetRegistrationFromMember(change.before.Value, member, change.field)
	if err != nil {
		return err
	}
	actionID := uuid.NewString()
	heads := uniquePacketHeads(append(append([]string(nil), change.before.Heads...), actionID))
	if len(heads) > 64 {
		return fmt.Errorf("история участника выдачи переполнена; требуется синхронизация и разбор")
	}
	if err := store.PutPacketRegistration(ctx, after, heads, member.CategoryID); err != nil {
		return err
	}
	return store.PublishPacketServerChange(ctx, change.eventID, actionID, "chrono_desk.local_edit",
		[]packetissuance.Change{{RegistrationID: after.ID, Before: change.before.Value, After: after}}, time.Now().UnixMilli())
}

func packetRegistrationFromMember(current packetissuance.Registration, member domain.Member, field string) (packetissuance.Registration, error) {
	after := current
	if field == "race_id" {
		after.RaceID = member.RaceID
	}
	if field == "number" {
		after.Bib = ""
		if member.Number != nil {
			after.Bib = strconv.FormatInt(*member.Number, 10)
		}
	}
	if field == "epc" {
		after.EPC = ""
		if member.EPC != nil {
			after.EPC = *member.EPC
		}
	}
	if field == "status" {
		status, err := mapPacketMemberStatus(member.Status)
		if err != nil {
			return packetissuance.Registration{}, err
		}
		after.Status = status
	}
	if packetPersonField(field) {
		if member.FirstName == "" && member.LastName == "" {
			after.Person = nil
		} else {
			personID := "desk-member:" + member.ID
			if current.Person != nil {
				personID = current.Person.ID
			}
			after.Person = &packetissuance.Person{
				ID: personID, FirstName: member.FirstName, LastName: member.LastName,
				BirthDate: packetString(member.DOB), Gender: packetString(member.Gender),
				Team: packetString(member.Team), City: packetString(member.City),
			}
		}
	}
	if err := packetissuance.ValidateRegistration(after); err != nil {
		if after.Reserve && after.Person != nil {
			return packetissuance.Registration{}, fmt.Errorf("резервный слот изменяется через операцию передачи пакета")
		}
		return packetissuance.Registration{}, fmt.Errorf("правка несовместима с активным журналом выдачи: %w", err)
	}
	return after, nil
}

func packetPersonField(field string) bool {
	switch field {
	case "first_name", "last_name", "gender", "dob", "team", "city":
		return true
	default:
		return false
	}
}

func mapPacketMemberStatus(status domain.MemberStatus) (string, error) {
	switch status {
	case domain.StatusOK:
		return "registered", nil
	case domain.StatusDNS:
		return "dns", nil
	case domain.StatusDNF:
		return "dnf", nil
	case domain.StatusDSQ:
		return "dsq", nil
	default:
		return "", fmt.Errorf("неизвестный статус участника: %d", status)
	}
}

func packetString(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func applyValidatedEdit(ctx context.Context, store editTxStore, req EditRequest, spec editableField, value any) error {
	if req.Entity == "race" && req.Field == "shift_assigned_starts" {
		flag, ok := value.(int64)
		if !ok || flag < 0 || flag > 1 {
			return fmt.Errorf("выберите, сдвигать ли назначенные старты")
		}
		if flag == 1 {
			race, err := store.GetRace(ctx, req.EntityID)
			if err != nil {
				return err
			}
			if !race.ShiftAssignedStarts {
				preparer, ok := store.(interface {
					PrepareAssignedStarts(context.Context, string, bool, bool) error
				})
				if !ok {
					return fmt.Errorf("хранилище не поддерживает назначенные старты")
				}
				if err := preparer.PrepareAssignedStarts(ctx, req.EntityID, req.ConfirmLegacyAssigned, false); err != nil {
					return err
				}
			}
		}
	}
	if req.Entity == "race" && req.Field == "timing_basis" {
		basis, ok := value.(string)
		if !ok || basis != "legacy" && basis != "gun" && basis != "chip" {
			return fmt.Errorf("неизвестный режим расчёта времени")
		}
		if basis != "legacy" {
			race, err := store.GetRace(ctx, req.EntityID)
			if err != nil {
				return err
			}
			if race.Format != domain.FormatFixedDistance {
				return fmt.Errorf("gun/chip доступен для гонки на фиксированной дистанции")
			}
			preparer, ok := store.(interface {
				PrepareDualTiming(context.Context, string, bool) error
			})
			if !ok {
				return fmt.Errorf("хранилище не поддерживает назначенные старты")
			}
			if err := preparer.PrepareDualTiming(ctx, req.EntityID, req.ConfirmLegacyAssigned); err != nil {
				return err
			}
		}
	}
	if req.Entity == "event" && req.Field == "use_race_date_for_age" {
		event, err := store.GetEvent(ctx, req.EntityID)
		if err != nil {
			return err
		}
		if event.AgeRuleRevision > 0 {
			return fmt.Errorf("измените правило возраста на сайте и обновите мероприятие")
		}
	}
	old, err := store.UpdateEntityField(ctx, spec.table, req.Field, req.EntityID, value)
	if err != nil {
		return err
	}
	if err := updateStartProvenance(ctx, store, req, value); err != nil {
		return err
	}

	oldJSON, err := json.Marshal(normalizeDriverValue(old))
	if err != nil {
		return fmt.Errorf("encode old value: %w", err)
	}
	if err := store.InsertLocalChange(ctx, sqlite.LocalChange{
		Entity:   req.Entity,
		EntityID: req.EntityID,
		Field:    req.Field,
		OldValue: string(oldJSON),
		NewValue: string(req.Value),
	}); err != nil {
		return err
	}

	if err := maybeRecalculateMemberCategory(ctx, store, req); err != nil {
		return err
	}

	// Delayed/advanced start: when the race start moves, the whole field moves
	// with it by the same delta — so chip-less mass starters follow, and a
	// staggered start keeps its 30s gaps. We need the old start to size the
	// delta; UpdateEntityField returned it above. Each shift is journaled as a
	// member edit so it survives re-import and syncs back to the site.
	if req.Entity == "race" && req.Field == "started_at_ms" {
		race, err := store.GetRace(ctx, req.EntityID)
		if err != nil {
			return err
		}
		if newStart, ok := value.(int64); ok && race.ShiftAssignedStarts {
			if oldStart, ok := asInt64(old); ok {
				if err := shiftMemberStarts(ctx, store, req.EntityID, newStart-oldStart); err != nil {
					return err
				}
			}
		}
	}

	return nil
}

type memberCategoryStore interface {
	GetMember(ctx context.Context, memberID string) (domain.Member, error)
	GetRace(ctx context.Context, raceID string) (domain.Race, error)
	GetEvent(ctx context.Context, id string) (domain.Event, error)
	ListRaceCategories(ctx context.Context, raceID string) ([]domain.Category, error)
	UpdateEntityField(ctx context.Context, table, field, id string, value any) (old any, err error)
	InsertLocalChange(ctx context.Context, c sqlite.LocalChange) error
}

func maybeRecalculateMemberCategory(ctx context.Context, store memberCategoryStore, req EditRequest) error {
	if req.Entity != "member" {
		return nil
	}
	switch req.Field {
	case "dob", "gender", "race_id", "category_id":
	default:
		return nil
	}

	member, err := store.GetMember(ctx, req.EntityID)
	if err != nil {
		return err
	}
	event, err := store.GetEvent(ctx, member.EventID)
	if err != nil {
		return err
	}
	if req.Field == "category_id" {
		source := "manual"
		if string(req.Value) == "null" {
			source = "automatic"
		}
		if _, err := store.UpdateEntityField(ctx, "members", "category_assignment_source", req.EntityID, source); err != nil {
			return err
		}
		if source == "manual" {
			return nil
		}
	} else if member.CategorySource == "manual" || (event.AgeRuleRevision > 0 && member.CategorySource != "automatic") {
		return nil
	}
	oldCategoryID := member.CategoryID
	newCategoryID, err := resolveCategoryIDForMember(ctx, store, member)
	if err != nil {
		return err
	}
	if stringPtrEqual(oldCategoryID, newCategoryID) {
		return nil
	}

	oldJSON, err := json.Marshal(oldCategoryID)
	if err != nil {
		return fmt.Errorf("encode old category_id: %w", err)
	}
	newJSON, err := json.Marshal(newCategoryID)
	if err != nil {
		return fmt.Errorf("encode new category_id: %w", err)
	}

	if _, err := store.UpdateEntityField(ctx, "members", "category_id", req.EntityID, newCategoryID); err != nil {
		return err
	}
	// A v6 server derives the category from the journaled inputs. Sending
	// a second category_id edit would convert it into a judge override.
	if event.AgeRuleRevision > 0 {
		return nil
	}
	return store.InsertLocalChange(ctx, sqlite.LocalChange{
		Entity:   "member",
		EntityID: req.EntityID,
		Field:    "category_id",
		OldValue: string(oldJSON),
		NewValue: string(newJSON),
	})
}

// asInt64 coerces a driver scan result (int64, or a numeric []byte/string) to
// int64; reports false for NULL or non-numeric values.
func asInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case int64:
		return n, true
	case float64:
		return int64(n), true
	case []byte:
		i, err := strconv.ParseInt(string(n), 10, 64)
		return i, err == nil
	case string:
		i, err := strconv.ParseInt(n, 10, 64)
		return i, err == nil
	default:
		return 0, false
	}
}

// shiftMemberStarts moves every member's start by deltaMs and journals each
// change (entity "member", field "start_time_ms").
type memberStartShiftStore interface {
	ShiftMemberStarts(ctx context.Context, raceID string, deltaMs int64) ([]sqlite.MemberStartShift, error)
	InsertLocalChange(ctx context.Context, c sqlite.LocalChange) error
}

func shiftMemberStarts(ctx context.Context, store memberStartShiftStore, raceID string, deltaMs int64) error {
	shifts, err := store.ShiftMemberStarts(ctx, raceID, deltaMs)
	if err != nil {
		return err
	}
	for _, sh := range shifts {
		oldJSON, err := json.Marshal(sh.OldStartMs)
		if err != nil {
			return fmt.Errorf("encode old start: %w", err)
		}
		newJSON, err := json.Marshal(sh.NewStartMs)
		if err != nil {
			return fmt.Errorf("encode new start: %w", err)
		}
		if err := store.InsertLocalChange(ctx, sqlite.LocalChange{
			Entity: "member", EntityID: sh.MemberID, Field: "start_time_ms",
			OldValue: string(oldJSON), NewValue: string(newJSON),
		}); err != nil {
			return err
		}
	}
	return nil
}

func stringPtrEqual(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// ReapplyLocalEdits replays the journal on top of freshly imported site data
// (local edits win). Entries whose entity vanished from the export are
// skipped silently.
func ReapplyLocalEdits(ctx context.Context, store editReplayStore) (applied int, err error) {
	changes, err := store.ListLocalChanges(ctx)
	if err != nil {
		return 0, err
	}
	for _, c := range changes {
		if c.Entity == "event" && c.Field == "use_race_date_for_age" {
			if reader, ok := store.(memberCategoryStore); ok {
				event, err := reader.GetEvent(ctx, c.EntityID)
				if err != nil {
					return applied, err
				}
				if event.AgeRuleRevision > 0 {
					continue
				}
			}
		}
		if c.Field == "_deleted" && c.Entity == "checkpoint" {
			// Re-imports resurrect site checkpoints; re-delete what the judge
			// removed (idempotent — no-op when already absent).
			if err := store.DeleteCheckpointCascade(ctx, c.EntityID); err == nil {
				applied++
			}
			continue
		}
		if c.Entity == "race_category" && (c.Field == "_attached" || c.Field == "_detached") {
			// The import replaced the event's pivot with the site's; replay the
			// judge's attach/detach on top (local wins). Processed oldest→newest,
			// so the last action for a pair wins. Both are idempotent.
			var p categoryRacePair
			if json.Unmarshal([]byte(c.NewValue), &p) != nil || p.RaceID == "" || p.CategoryID == "" {
				continue
			}
			var e error
			if c.Field == "_attached" {
				e = store.AttachRaceCategory(ctx, p.RaceID, p.CategoryID)
			} else {
				e = store.DetachRaceCategory(ctx, p.RaceID, p.CategoryID)
			}
			if e == nil {
				applied++
			}
			continue
		}
		if len(c.Field) > 0 && c.Field[0] == '_' {
			continue // other pseudo-fields (_created): audit/sync entries only
		}
		if c.Entity == "member" && c.Field == "club" {
			if c.ClubRelayOperationID != nil && c.ClubRelayAcknowledged {
				continue
			}
			if guard, ok := store.(interface {
				ClubChangeOwnerMatches(context.Context, sqlite.LocalChange) (bool, error)
			}); ok {
				matches, err := guard.ClubChangeOwnerMatches(ctx, c)
				if err != nil {
					return applied, err
				}
				if !matches {
					continue
				}
			}
		}
		spec, value, err := validateEdit(EditRequest{
			Entity: c.Entity, EntityID: c.EntityID, Field: c.Field, Value: json.RawMessage(c.NewValue),
		})
		if err != nil {
			continue // journal predates a whitelist change — skip
		}
		if _, err := store.UpdateEntityField(ctx, spec.table, c.Field, c.EntityID, value); err != nil {
			continue // entity no longer exists in the export
		}
		if c.Entity == "member" && c.Field == "category_id" {
			source := "manual"
			if value == nil {
				source = "automatic"
			}
			if _, err := store.UpdateEntityField(ctx, "members", "category_assignment_source", c.EntityID, source); err != nil {
				return applied, err
			}
		}
		if err := updateStartProvenance(ctx, store, EditRequest{
			Entity: c.Entity, EntityID: c.EntityID, Field: c.Field,
		}, value); err != nil {
			continue
		}
		applied++
	}
	return applied, nil
}

func updateStartProvenance(ctx context.Context, store interface {
	UpdateEntityField(ctx context.Context, table, field, id string, value any) (old any, err error)
}, req EditRequest, value any) error {
	if req.Entity != "member" || req.Field != "start_time_ms" {
		return nil
	}
	source := "manual"
	if value == nil {
		source = "unknown"
	}
	if _, err := store.UpdateEntityField(ctx, "members", "start_time_source", req.EntityID, source); err != nil {
		return err
	}
	_, err := store.UpdateEntityField(ctx, "members", "start_observation_id", req.EntityID, nil)
	return err
}

func validateEdit(req EditRequest) (editableField, any, error) {
	fields, ok := editWhitelist[req.Entity]
	if !ok {
		return editableField{}, nil, fmt.Errorf("entity %q is not editable", req.Entity)
	}
	spec, ok := fields[req.Field]
	if !ok {
		return editableField{}, nil, fmt.Errorf("field %s.%s is not editable", req.Entity, req.Field)
	}
	if req.EntityID == "" {
		return editableField{}, nil, fmt.Errorf("entity_id is required")
	}

	if req.Entity == "member" && req.Field == "club" {
		club, err := decodeClubMetadata(req.Value)
		if err != nil {
			return editableField{}, nil, err
		}
		if club == nil {
			return spec, nil, nil
		}
		return spec, *club, nil
	}

	var raw any
	if len(req.Value) > 0 {
		if err := json.Unmarshal(req.Value, &raw); err != nil {
			return editableField{}, nil, fmt.Errorf("invalid value: %w", err)
		}
	}

	switch spec.kind {
	case kindInt:
		switch v := raw.(type) {
		case nil:
			return spec, nil, nil
		case float64:
			return spec, int64(v), nil
		default:
			return editableField{}, nil, fmt.Errorf("field %s.%s expects a number or null", req.Entity, req.Field)
		}
	default: // kindText
		switch v := raw.(type) {
		case nil:
			return spec, nil, nil
		case string:
			return spec, v, nil
		default:
			return editableField{}, nil, fmt.Errorf("field %s.%s expects a string or null", req.Entity, req.Field)
		}
	}
}

// normalizeDriverValue converts driver scan results into JSON-friendly types.
func normalizeDriverValue(v any) any {
	if b, ok := v.([]byte); ok {
		return string(b)
	}
	return v
}
