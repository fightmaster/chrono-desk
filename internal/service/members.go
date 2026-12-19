package service

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"

	"gitlab.com/fightmaster1/chrono-desk/internal/domain"
	"gitlab.com/fightmaster1/chrono-desk/internal/infrastructure/sqlite"
)

// On-site registration (package C). Locally created members get a "local-"
// id prefix: they never collide with site ids, survive re-imports untouched
// (exports simply don't carry them) and are recognizable by the future
// to-site sync. Creation is journaled with the pseudo-field "_created" —
// replay skips underscore fields, the entry exists for audit/sync.

// CreateMemberRequest is the registration form payload.
type CreateMemberRequest struct {
	Club       json.RawMessage `json:"club,omitempty"`
	RaceID     string          `json:"race_id"`
	FirstName  string          `json:"first_name"`
	LastName   string          `json:"last_name"`
	Number     *int64          `json:"number"`
	EPC        *string         `json:"epc"`
	Gender     *string         `json:"gender"`
	CategoryID *string         `json:"category_id"`
	DOB        *string         `json:"dob"` // ISO date (YYYY-MM-DD), required (run5 parity)
	Team       *string         `json:"team"`
	City       *string         `json:"city"`
}

// CreateMember validates uniqueness of bib/EPC within the event, inserts the
// member and journals the creation. recount is needed when the new member has
// an EPC — already-imported logs of that tag may now match.
func CreateMember(ctx context.Context, store *sqlite.Store, eventID string, req CreateMemberRequest) (memberID string, result EditResult, err error) {
	if req.LastName == "" && req.FirstName == "" {
		return "", EditResult{}, fmt.Errorf("укажите имя участника")
	}
	// run5 parity: a participant cannot exist without a birth date.
	if req.DOB == nil || *req.DOB == "" {
		return "", EditResult{}, fmt.Errorf("укажите дату рождения")
	}
	if _, err := time.Parse("2006-01-02", *req.DOB); err != nil {
		return "", EditResult{}, fmt.Errorf("дата рождения должна быть в формате ГГГГ-ММ-ДД")
	}
	clubJSON := req.Club
	if len(clubJSON) == 0 {
		clubJSON, err = json.Marshal(req.Team) // Legacy creation only; never reinterpret an existing Team edit.
		if err != nil {
			return "", EditResult{}, err
		}
	}
	club, err := decodeClubMetadata(clubJSON)
	if err != nil {
		return "", EditResult{}, err
	}
	memberID = "local-" + randomHex(8)
	member := domain.Member{
		ID: memberID, EventID: eventID, RaceID: req.RaceID,
		FirstName: req.FirstName, LastName: req.LastName,
		Number: req.Number, EPC: req.EPC, Gender: req.Gender,
		CategoryID: req.CategoryID, DOB: req.DOB, Team: req.Team, City: req.City,
	}
	payload, err := json.Marshal(req)
	if err != nil {
		return "", EditResult{}, fmt.Errorf("encode member: %w", err)
	}
	err = store.WithinTx(ctx, func(txStore *sqlite.Store) error {
		scope, err := txStore.GetPacketIssuanceScope(ctx, eventID)
		if err != nil {
			return err
		}
		if scope.ScopeID != "" {
			return fmt.Errorf("при активной выдаче добавляйте участника через резервный слот")
		}
		race, err := txStore.GetRace(ctx, req.RaceID)
		if err != nil || race.EventID != eventID {
			return fmt.Errorf("гонка %s не найдена в событии", req.RaceID)
		}
		if req.Number != nil {
			taken, err := txStore.MemberNumberTaken(ctx, eventID, *req.Number)
			if err != nil {
				return err
			}
			if taken {
				return fmt.Errorf("номер %d уже занят в этом событии", *req.Number)
			}
		}
		if req.EPC != nil && *req.EPC != "" {
			taken, err := txStore.MemberEPCTaken(ctx, eventID, *req.EPC)
			if err != nil {
				return err
			}
			if taken {
				return fmt.Errorf("метка %s уже занята в этом событии", *req.EPC)
			}
		}
		member.CategorySource = "manual"
		if member.CategoryID == nil {
			member.CategorySource = "automatic"
			member.CategoryID, err = resolveCategoryIDForMember(ctx, txStore, member)
			if err != nil {
				return err
			}
		}
		if err := txStore.UpsertMember(ctx, member); err != nil {
			return err
		}
		if _, err := txStore.ApplyMemberClubs(ctx, eventID, map[string]*string{memberID: club}); err != nil {
			return err
		}
		return txStore.InsertLocalChange(ctx, sqlite.LocalChange{
			Entity:   "member",
			EntityID: memberID,
			Field:    "_created",
			OldValue: "null",
			NewValue: string(payload),
		})
	})
	if err != nil {
		return "", EditResult{}, err
	}

	return memberID, EditResult{RecountNeeded: req.EPC != nil && *req.EPC != ""}, nil
}

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err) // crypto/rand never fails on supported platforms
	}
	return hex.EncodeToString(b)
}
