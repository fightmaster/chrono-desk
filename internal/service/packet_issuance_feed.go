package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"time"

	"gitlab.com/fightmaster1/chrono-desk/internal/infrastructure/sqlite"
	"gitlab.com/fightmaster1/chrono-desk/internal/packetissuance"
)

type PacketFeedApplication struct {
	ActionID    string  `json:"action_id"`
	Application string  `json:"application"`
	Code        *string `json:"code,omitempty"`
	Known       bool    `json:"known"`
}

// ApplyPacketFeedPage commits the untrusted site page, projection changes and
// cursor as one unit. Incompatible concurrent edits are retained for review;
// they never replace the local projection.
func ApplyPacketFeedPage(ctx context.Context, store *sqlite.Store, eventID string, page packetissuance.FeedPage) ([]PacketFeedApplication, error) {
	applications := make([]PacketFeedApplication, 0, len(page.Actions))
	err := store.WithinTx(ctx, func(txStore *sqlite.Store) error {
		scope, err := txStore.GetPacketIssuanceScope(ctx, eventID)
		if err != nil {
			return err
		}
		if scope.ScopeID == "" || scope.ScopeID != page.ScopeID || scope.SiteFeedCursor != page.Cursor.After {
			return errors.New("packet_feed_cursor_changed")
		}
		for _, action := range page.Actions {
			known, found, err := txStore.FindPacketSiteFeedAction(ctx, action.ActionID)
			if err != nil {
				return err
			}
			if found {
				if known.EventID != eventID || known.SiteSequence != action.Sequence ||
					!reflect.DeepEqual(known.ActionJSON, action.CanonicalJSON()) {
					return errors.New("packet_feed_action_identity_conflict")
				}
				applications = append(applications, PacketFeedApplication{ActionID: action.ActionID,
					Application: known.Application, Code: known.ApplicationCode, Known: true})
				continue
			}
			if action.Operation != nil {
				local, exists, err := txStore.FindPacketOperation(ctx, action.ActionID)
				if err != nil {
					return err
				}
				if exists && !reflect.DeepEqual(local.OperationJSON, action.Operation.CanonicalJSON()) {
					return errors.New("packet_feed_action_identity_conflict")
				}
			}
			recordedAt, err := time.Parse("2006-01-02T15:04:05.000Z", action.RecordedAt)
			if err != nil {
				return errors.New("invalid_feed_response")
			}
			application, code := "observed", action.Code
			trustedSiteState := action.Outcome == "applied" || action.Outcome == "equivalent"
			resolution := action.Operation != nil && action.Operation.SchemaVersion == 2
			if trustedSiteState {
				if err := validatePacketSiteBaseline(ctx, txStore, eventID, action.Changes, resolution); err != nil {
					return err
				}
			}
			if resolution {
				application, code, err = applyPacketResolution(ctx, txStore, eventID, action, recordedAt.UnixMilli())
				if err != nil {
					return err
				}
			} else if action.Outcome == "conflict" {
				application = "review"
			} else if action.Outcome == "applied" {
				application, code, err = applyPacketFeedChanges(ctx, txStore, eventID, action)
				if err != nil {
					return err
				}
			}
			if trustedSiteState {
				if err := advancePacketSiteBaseline(ctx, txStore, eventID, action.Changes); err != nil {
					return err
				}
			}
			if action.Operation != nil && action.Operation.SchemaVersion != 2 {
				if err := txStore.SaveReceivedPacketOperation(ctx, *action.Operation, eventID,
					packetLocalOperationOutcome(application, action.Outcome), code, action.Outcome, action.Code,
					recordedAt.UnixMilli()); err != nil {
					return err
				}
			}
			if err := txStore.SavePacketSiteFeedAction(ctx, sqlite.PacketSiteFeedRecord{
				ActionID: action.ActionID, EventID: eventID, SiteSequence: action.Sequence,
				ActionJSON: action.CanonicalJSON(), Application: application,
				ApplicationCode: code, RecordedAt: recordedAt.UnixMilli(),
			}); err != nil {
				return err
			}
			if err := txStore.RelayPacketSiteAction(ctx, eventID, action, recordedAt.UnixMilli()); err != nil {
				return err
			}
			applications = append(applications, PacketFeedApplication{ActionID: action.ActionID,
				Application: application, Code: code})
		}
		return txStore.AdvancePacketSiteCursor(ctx, eventID, page.Cursor.After, page.Cursor.Next)
	})
	return applications, err
}

func validatePacketSiteBaseline(ctx context.Context, store *sqlite.Store, eventID string,
	changes []packetissuance.FeedChange, resolution bool) error {
	if resolution {
		// A resolution's before value describes the selected causal branch, not
		// necessarily the site's current projection. Its authenticated after
		// value is authoritative and is persisted below.
		return nil
	}
	for _, change := range changes {
		baseline, err := store.FindPacketSiteRegistration(ctx, eventID, change.RegistrationID)
		if err != nil {
			return err
		}
		if change.Before == nil {
			if baseline.Found && !baseline.Deleted {
				return errors.New("packet_site_baseline_mismatch")
			}
			continue
		}
		if !baseline.Found || baseline.Deleted ||
			!reflect.DeepEqual(packetFeedProjection(baseline.Value), packetFeedProjection(*change.Before)) {
			return errors.New("packet_site_baseline_mismatch")
		}
	}
	return nil
}

func advancePacketSiteBaseline(ctx context.Context, store *sqlite.Store, eventID string,
	changes []packetissuance.FeedChange) error {
	for _, change := range changes {
		if change.After != nil {
			if err := store.PutPacketSiteRegistration(ctx, eventID, change.After); err != nil {
				return err
			}
			continue
		}
		baseline, err := store.FindPacketSiteRegistration(ctx, eventID, change.RegistrationID)
		if err != nil {
			return err
		}
		var previous packetissuance.Registration
		switch {
		case baseline.Found:
			previous = baseline.Value
		case change.Before != nil:
			previous = *change.Before
		default:
			return errors.New("packet_site_baseline_mismatch")
		}
		if err := store.DeletePacketSiteRegistration(ctx, eventID, previous); err != nil {
			return err
		}
	}
	return nil
}

func packetLocalOperationOutcome(application, siteOutcome string) string {
	if application == "applied" {
		return "applied"
	}
	if application == "observed" && siteOutcome == "equivalent" {
		return "equivalent"
	}
	return "conflict"
}

func applyPacketResolution(ctx context.Context, store *sqlite.Store, eventID string, action packetissuance.FeedAction, recordedAt int64) (string, *string, error) {
	operation := action.Operation
	if operation == nil || operation.SchemaVersion != 2 || len(operation.Command.Inputs) != 1 {
		return "", nil, errors.New("invalid_feed_response")
	}
	inputID := operation.Command.Inputs[0]
	input, found, err := store.FindPacketOperation(ctx, inputID)
	if err != nil {
		return "", nil, err
	}
	if !found || input.EventID != eventID || input.ScopeID != operation.ScopeID || input.BaselineID != operation.BaselineID {
		return "", nil, errors.New("packet_resolution_input_missing")
	}
	inputOccurrence, found, err := store.FindPacketSiteFeedAction(ctx, inputID)
	if err != nil {
		return "", nil, err
	} else if !found || !packetConflictOccurrence(inputOccurrence, inputID) {
		return "", nil, errors.New("packet_resolution_input_missing")
	}
	if action.Outcome == "conflict" {
		if err := store.SaveReceivedPacketOperation(ctx, *operation, eventID,
			"conflict", action.Code, action.Outcome, action.Code, recordedAt); err != nil {
			return "", nil, err
		}
		return "review", action.Code, nil
	}
	existing, resolved, err := store.FindPacketResolutionByInput(ctx, inputID)
	if err != nil {
		return "", nil, err
	}
	if resolved {
		if existing.ResolutionOperationID == operation.OperationID {
			return "observed", nil, nil
		}
		code := "packet_resolution_already_decided"
		if err := store.SaveReceivedPacketOperation(ctx, *operation, eventID,
			"conflict", &code, action.Outcome, action.Code, recordedAt); err != nil {
			return "", nil, err
		}
		// A different decision may have been made while Desk was offline. Keep
		// both immutable decisions visible, retain the first local projection,
		// and advance this source cursor so later actions are not blocked.
		return "review", &code, nil
	}
	application, code, err := applyPacketResolutionChanges(ctx, store, eventID, action, inputID)
	if err != nil {
		return "", nil, err
	}
	if err := store.SaveReceivedPacketOperation(ctx, *operation, eventID,
		packetLocalOperationOutcome(application, action.Outcome), code, action.Outcome, action.Code, recordedAt); err != nil {
		return "", nil, err
	}
	if err := store.SavePacketResolution(ctx, sqlite.PacketResolutionRecord{
		ResolutionOperationID: operation.OperationID, EventID: eventID, InputOperationID: inputID,
		KeepInput: len(operation.Command.Keep) == 1, Reason: operation.Command.Reason, RecordedAt: recordedAt,
	}); err != nil {
		return "", nil, err
	}
	return application, code, nil
}

func packetConflictOccurrence(record sqlite.PacketSiteFeedRecord, inputID string) bool {
	var action struct {
		ActionID  string `json:"actionId"`
		Kind      string `json:"kind"`
		Outcome   string `json:"outcome"`
		Operation *struct {
			OperationID string `json:"operationId"`
		} `json:"operation"`
	}
	return json.Unmarshal(record.ActionJSON, &action) == nil && action.ActionID == inputID &&
		action.Kind == "operation" && action.Outcome == "conflict" && action.Operation != nil &&
		action.Operation.OperationID == inputID
}

func applyPacketResolutionChanges(ctx context.Context, store *sqlite.Store, eventID string, action packetissuance.FeedAction, inputID string) (string, *string, error) {
	plans := make([]packetFeedPlan, 0, len(action.Changes))
	for _, change := range action.Changes {
		current, err := store.FindPacketRegistration(ctx, eventID, change.RegistrationID)
		if err != nil {
			return "", nil, err
		}
		merged, conflict := mergePacketFeedChange(current, change)
		if conflict != "" {
			return "review", &conflict, nil
		}
		heads := make([]string, 0, len(current.Heads)+1)
		for _, head := range current.Heads {
			if head != inputID {
				heads = append(heads, head)
			}
		}
		heads = uniquePacketHeads(append(heads, action.ActionID))
		if len(heads) > 64 {
			code := "feed_head_limit"
			return "review", &code, nil
		}
		plans = append(plans, packetFeedPlan{change: change, before: current, after: merged, heads: heads})
	}
	if err := applyPacketFeedPlans(ctx, store, eventID, plans); err != nil {
		return "", nil, err
	}
	return "applied", nil, nil
}

type packetFeedPlan struct {
	change packetissuance.FeedChange
	before sqlite.PacketRegistrationRecord
	after  *packetissuance.Registration
	heads  []string
}

func applyPacketFeedChanges(ctx context.Context, store *sqlite.Store, eventID string, action packetissuance.FeedAction) (string, *string, error) {
	plans := make([]packetFeedPlan, 0, len(action.Changes))
	for _, change := range action.Changes {
		current, err := store.FindPacketRegistration(ctx, eventID, change.RegistrationID)
		if err != nil {
			return "", nil, err
		}
		merged, code := mergePacketFeedChange(current, change)
		if code != "" {
			return "review", &code, nil
		}
		heads := append([]string(nil), current.Heads...)
		heads = append(heads, action.ActionID)
		heads = uniquePacketHeads(heads)
		if len(heads) > 64 {
			code := "feed_head_limit"
			return "review", &code, nil
		}
		plans = append(plans, packetFeedPlan{change: change, before: current, after: merged, heads: heads})
	}
	if err := applyPacketFeedPlans(ctx, store, eventID, plans); err != nil {
		return "", nil, err
	}
	return "applied", nil, nil
}

func applyPacketFeedPlans(ctx context.Context, store *sqlite.Store, eventID string, plans []packetFeedPlan) error {
	changes := make([]packetissuance.Change, 0, len(plans))
	for _, plan := range plans {
		if plan.after != nil {
			changes = append(changes, packetissuance.Change{RegistrationID: plan.change.RegistrationID, Before: plan.before.Value, After: *plan.after})
		}
	}
	clubs, err := packetClubProjection(ctx, store, eventID, changes)
	if err != nil {
		return err
	}
	for _, plan := range plans {
		if plan.after == nil {
			if !plan.before.Found || plan.before.Deleted {
				continue
			}
			if err := store.DeletePacketRegistration(ctx, eventID, plan.change.RegistrationID, plan.heads); err != nil {
				return err
			}
			continue
		}
		member := packetMember(*plan.after)
		var categoryID *string
		if plan.before.Found {
			existing, err := store.GetMember(ctx, member.ID)
			if err != nil {
				return err
			}
			member.CategorySource = existing.CategorySource
			categoryID = existing.CategoryID
		}
		if member.CategorySource != "manual" {
			categoryID, err = resolveCategoryIDForMember(ctx, store, member)
		}
		if err != nil {
			return fmt.Errorf("resolve packet category %s: %w", plan.change.RegistrationID, err)
		}
		if !plan.before.Found {
			err = store.InsertPacketRegistration(ctx, *plan.after, plan.heads, categoryID)
		} else {
			err = store.PutPacketRegistration(ctx, *plan.after, plan.heads, categoryID)
		}
		if err != nil {
			return err
		}
	}
	return applyPacketClubs(ctx, store, eventID, clubs)
}

func mergePacketFeedChange(current sqlite.PacketRegistrationRecord, change packetissuance.FeedChange) (*packetissuance.Registration, string) {
	var currentValue *packetissuance.Registration
	if current.Found && !current.Deleted {
		value := current.Value
		currentValue = &value
	}
	if change.Before == nil {
		if currentValue == nil {
			value := *change.After
			value.HasTimingEvidence = false
			return &value, ""
		}
		if reflect.DeepEqual(packetFeedProjection(*currentValue), packetFeedProjection(*change.After)) {
			value := *currentValue
			return &value, ""
		}
		return nil, "feed_lifecycle_conflict"
	}
	if change.After == nil {
		if currentValue == nil {
			return nil, ""
		}
		if reflect.DeepEqual(packetFeedProjection(*currentValue), packetFeedProjection(*change.Before)) {
			return nil, ""
		}
		return nil, "feed_lifecycle_conflict"
	}
	if currentValue == nil {
		return nil, "feed_lifecycle_conflict"
	}
	merged, ok := mergePacketFeedValue(packetFeedProjection(*change.Before), packetFeedProjection(*change.After), packetFeedProjection(*currentValue))
	if !ok {
		return nil, "feed_state_conflict"
	}
	raw, err := json.Marshal(merged)
	if err != nil {
		return nil, "feed_state_conflict"
	}
	var result packetissuance.Registration
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, "feed_state_conflict"
	}
	result.HasTimingEvidence = currentValue.HasTimingEvidence
	return &result, ""
}

func packetFeedProjection(value packetissuance.Registration) map[string]any {
	raw, _ := json.Marshal(value)
	var projection map[string]any
	_ = json.Unmarshal(raw, &projection)
	delete(projection, "hasTimingEvidence")
	return projection
}

func mergePacketFeedValue(before, after, current any) (any, bool) {
	if reflect.DeepEqual(before, after) {
		return current, true
	}
	beforeMap, beforeOK := before.(map[string]any)
	afterMap, afterOK := after.(map[string]any)
	currentMap, currentOK := current.(map[string]any)
	if beforeOK && afterOK && currentOK && sameKeys(beforeMap, afterMap) && sameKeys(beforeMap, currentMap) {
		merged := make(map[string]any, len(beforeMap))
		for key, beforeValue := range beforeMap {
			value, ok := mergePacketFeedValue(beforeValue, afterMap[key], currentMap[key])
			if !ok {
				return nil, false
			}
			merged[key] = value
		}
		return merged, true
	}
	if reflect.DeepEqual(current, before) || reflect.DeepEqual(current, after) {
		return after, true
	}
	return nil, false
}

func uniquePacketHeads(heads []string) []string {
	seen := make(map[string]bool, len(heads))
	result := make([]string, 0, len(heads))
	for _, head := range heads {
		if head != "" && !seen[head] {
			seen[head] = true
			result = append(result, head)
		}
	}
	sort.Strings(result)
	return result
}
