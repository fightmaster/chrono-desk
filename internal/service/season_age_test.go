package service

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestSeasonRoundTripAndReplay(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	importFixture(t, store)
	event, err := store.GetEvent(ctx, "ev-100")
	if err != nil {
		t.Fatal(err)
	}
	year := 2027
	event.AgeReferenceYear = &year
	event.UseRaceDateForAge = true
	event.AgeRuleRevision = 1
	if err := store.UpsertEvent(ctx, event); err != nil {
		t.Fatal(err)
	}
	// This site participant was deliberately assigned by a judge.
	if _, err := store.UpdateEntityField(ctx, "members", "category_assignment_source", "mem-1", "manual"); err != nil {
		t.Fatal(err)
	}
	data, _, err := BuildEventExport(ctx, store, "ev-100")
	if err != nil {
		t.Fatal(err)
	}
	doc, err := ParseEventExport(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	if doc.SchemaVersion != 6 || doc.Event.AgeReferenceYear == nil || *doc.Event.AgeReferenceYear != 2027 {
		t.Fatalf("missing year: %s", data)
	}
	other := newTestStore(t)
	importer := NewEventImporter(other)
	if _, err = importer.Import(ctx, doc); err != nil {
		t.Fatal(err)
	}
	if _, err = ApplyEdit(ctx, other, EditRequest{Entity: "member", EntityID: "mem-1", Field: "dob", Value: json.RawMessage(`"2015-01-01"`)}); err != nil {
		t.Fatal(err)
	}
	member, err := other.GetMember(ctx, "mem-1")
	if err != nil || member.CategorySource != "manual" || member.CategoryID == nil {
		t.Fatalf("manual lost: %+v %v", member, err)
	}
	id, _, err := CreateMember(ctx, other, event.ID, CreateMemberRequest{RaceID: "race-10k", FirstName: "Тест", LastName: "Сезон", Gender: sptrT("male"), DOB: sptrT("2009-12-25")})
	if err != nil {
		t.Fatal(err)
	}
	arrival, err := other.GetMember(ctx, id)
	if err != nil || arrival.CategoryID == nil || *arrival.CategoryID != "cat-m18" || arrival.CategorySource != "automatic" {
		t.Fatalf("walk-in: %+v %v", arrival, err)
	}
	payload, _, err := BuildSyncPayloadV3(ctx, other, event.ID, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	var push syncPayload
	if err = json.Unmarshal(payload, &push); err != nil || push.AgeRuleRevision != 1 || len(push.NewMembers) != 1 || push.NewMembers[0].CategoryID != nil {
		t.Fatalf("unexpected push %s: %v", payload, err)
	}
	doc.Event.AgeRuleRevision = 2
	doc.Event.AgeReferenceYear = nil
	if _, err = importer.Import(ctx, doc); err != nil {
		t.Fatal(err)
	}
	arrival, err = other.GetMember(ctx, id)
	if err != nil || arrival.CategoryID != nil {
		t.Fatalf("stale group: %+v %v", arrival, err)
	}
	cleared, _, err := BuildEventExport(ctx, other, event.ID)
	if err != nil || !bytes.Contains(cleared, []byte(`"age_reference_year":null`)) {
		t.Fatalf("missing explicit reset: %s %v", cleared, err)
	}
	doc.Event.AgeRuleRevision = 1
	if _, err = importer.Import(ctx, doc); err == nil {
		t.Fatal("accepted stale export")
	}
}

func TestSeasonInvalidWire(t *testing.T) {
	for _, data := range []string{
		`{"schema_version":6,"event":{"id":"e","age_reference_year":2027}}`,
		`{"schema_version":6,"event":{"id":"e","age_rule_revision":1,"age_reference_year":0}}`,
		`{"schema_version":5,"event":{"id":"e","age_reference_year":2027}}`,
	} {
		if _, err := ParseEventExport(strings.NewReader(data)); err == nil {
			t.Fatal(data)
		}
	}
}
