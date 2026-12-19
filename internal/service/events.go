package service

import (
	"context"
	"io"
	"log"
	"sort"
	"time"

	"gitlab.com/fightmaster1/chrono-desk/internal/domain"
	"gitlab.com/fightmaster1/chrono-desk/internal/infrastructure/sqlite"
)

// EventService hosts event-level use cases on top of the infrastructure
// catalog: import, list, and store access for transports.
type EventService struct {
	catalog     *sqlite.EventCatalog
	logger      *log.Logger
	finishRanks liveFinishRankCache
}

func NewEventService(catalog *sqlite.EventCatalog, logger *log.Logger) *EventService {
	return &EventService{catalog: catalog, logger: logger}
}

// NewEventManager is a compatibility helper for tests and older wiring. New
// application code should compose sqlite.EventCatalog in the app layer and then
// build EventService from it.
func NewEventManager(dataDir string, logger *log.Logger) (*EventService, error) {
	catalog, err := sqlite.NewEventCatalog(dataDir)
	if err != nil {
		return nil, err
	}
	return NewEventService(catalog, logger), nil
}

// EventInfo is a list entry for the UI.
type EventInfo struct {
	ID                string `json:"id"`
	Name              string `json:"name"`
	Date              string `json:"date"`
	Timezone          string `json:"timezone"`
	File              string `json:"file"`
	RaceCount         int    `json:"race_count"`
	MemberCount       int    `json:"member_count"`
	UseRaceDateForAge bool   `json:"use_race_date_for_age"`
	AgeReferenceYear  *int   `json:"age_reference_year,omitempty"`
	AgeRuleRevision   int    `json:"age_rule_revision,omitempty"`
}

// Open returns the store for an existing event file.
func (s *EventService) Open(eventID string) (*sqlite.Store, error) {
	return s.catalog.Open(eventID)
}

// WithReadSnapshot gives query use cases a coherent view independent of the
// writer and releases it before transports encode or send their response.
func (s *EventService) WithReadSnapshot(ctx context.Context, eventID string, load func(*sqlite.Store) error) error {
	store, err := s.catalog.Open(eventID)
	if err != nil {
		return err
	}
	return store.WithinReadSnapshot(ctx, load)
}

// StorageStats returns SQLite main/WAL/SHM sizes without checkpointing.
func (s *EventService) StorageStats(eventID string) (sqlite.EventStorageStats, error) {
	return s.catalog.StorageStats(eventID)
}

func (s *EventService) InstallationID() string { return s.catalog.InstallationID() }

func (s *EventService) NextInstallationSequence() (int64, error) {
	return s.catalog.NextInstallationSequence()
}

func (s *EventService) PreparePacketRelay(ctx context.Context, eventID, siteBaseURL string) (sqlite.PacketRelayState, error) {
	return s.catalog.PreparePacketRelay(ctx, eventID, siteBaseURL)
}

func (s *EventService) CompletePacketRelay(ctx context.Context, state sqlite.PacketRelayState) error {
	return s.catalog.CompletePacketRelay(ctx, state)
}

func (s *EventService) GetPacketRelay(ctx context.Context, eventID string) (sqlite.PacketRelayState, bool, error) {
	return s.catalog.GetPacketRelay(ctx, eventID)
}

func (s *EventService) EnablePacketLAN(ctx context.Context, eventID string) error {
	return s.catalog.EnablePacketLAN(ctx, eventID)
}

func (s *EventService) DisablePacketLAN(ctx context.Context) error {
	return s.catalog.DisablePacketLAN(ctx)
}

func (s *EventService) ActivePacketLAN(ctx context.Context) (string, bool, error) {
	return s.catalog.ActivePacketLAN(ctx)
}

func (s *EventService) CreatePacketLANInvitation(ctx context.Context, eventID, scopeID, label string, now time.Time) (sqlite.PacketLANInvitation, error) {
	return s.catalog.CreatePacketLANInvitation(ctx, eventID, scopeID, label, now)
}

func (s *EventService) ClaimPacketLAN(ctx context.Context, connectionID, pairingCode, origin, credential string, now time.Time) (sqlite.PacketLANConnection, error) {
	return s.catalog.ClaimPacketLAN(ctx, connectionID, pairingCode, origin, credential, now)
}

func (s *EventService) AuthenticatePacketLAN(ctx context.Context, connectionID, credential string, now time.Time) (sqlite.PacketLANConnection, error) {
	return s.catalog.AuthenticatePacketLAN(ctx, connectionID, credential, now)
}

func (s *EventService) ListPacketLANConnections(ctx context.Context, eventID string) ([]sqlite.PacketLANConnection, error) {
	return s.catalog.ListPacketLANConnections(ctx, eventID)
}

func (s *EventService) RevokePacketLAN(ctx context.Context, eventID, connectionID, reason string, now time.Time) error {
	return s.catalog.RevokePacketLAN(ctx, eventID, connectionID, reason, now)
}

// ImportExport parses a run5 event export and applies it to the event's
// database file, creating the file on first import. Local edits win.
func (s *EventService) ImportExport(ctx context.Context, r io.Reader) (ImportStats, error) {
	return s.ImportExportOpts(ctx, r, false)
}

// ImportExportOpts is ImportExport with control over the conflict policy:
// siteWins=true skips the local-edits-win journal replay (the site's values are
// taken verbatim) — used by a "site wins" pull.
func (s *EventService) ImportExportOpts(ctx context.Context, r io.Reader, siteWins bool) (ImportStats, error) {
	export, err := ParseEventExport(r)
	if err != nil {
		return ImportStats{}, err
	}

	store, err := s.catalog.OpenOrCreate(export.Event.ID)
	if err != nil {
		return ImportStats{}, err
	}

	return NewEventImporter(store).WithSkipLocalReplay(siteWins).Import(ctx, export)
}

// List scans the event catalog and reads each event's header row.
func (s *EventService) List(ctx context.Context) ([]EventInfo, error) {
	ids, err := s.catalog.ListEventIDs()
	if err != nil {
		return nil, err
	}

	infos := make([]EventInfo, 0, len(ids))
	for _, id := range ids {
		store, err := s.catalog.Open(id)
		if err != nil {
			s.logger.Printf("skip event file %s.chrono: %v", id, err)
			continue
		}
		var info EventInfo
		err = store.WithinReadSnapshot(ctx, func(read *sqlite.Store) error {
			event, err := FirstEvent(ctx, read)
			if err != nil {
				return err
			}
			raceCount, memberCount, err := read.CountRacesAndMembers(ctx)
			if err != nil {
				return err
			}
			info = EventInfo{ID: event.ID, Name: event.Name, Date: event.Date, Timezone: event.Timezone, File: id + ".chrono", RaceCount: raceCount, MemberCount: memberCount, AgeReferenceYear: event.AgeReferenceYear, AgeRuleRevision: event.AgeRuleRevision, UseRaceDateForAge: event.UseRaceDateForAge}
			return nil
		})
		if err != nil {
			s.logger.Printf("skip event file %s.chrono: %v", id, err)
			continue
		}
		infos = append(infos, info)
	}
	sort.Slice(infos, func(i, j int) bool { return infos[i].Date > infos[j].Date })
	return infos, nil
}

// FirstEvent reads the single event header row from a store (one .chrono file
// holds exactly one event). Used by the event list and the public LAN server.
func FirstEvent(ctx context.Context, store *sqlite.Store) (domain.Event, error) {
	return store.FirstEvent(ctx)
}

// Close releases all open event databases.
func (s *EventService) Close() {
	if err := s.catalog.Close(); err != nil {
		s.logger.Printf("close event catalog: %v", err)
	}
}
