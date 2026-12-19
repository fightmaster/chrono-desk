package service

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"gitlab.com/fightmaster1/chrono-desk/internal/domain"
)

// Outbound client for the run5 sync API. This is the app's only outbound HTTP
// surface; everything else is the local embedded server. Auth is a per-event
// token sent as X-SYNC-TOKEN (mirrors run5's PWA token).

const syncHTTPTimeout = 120 * time.Second

var syncHTTPClient = newSyncHTTPClient()

func newSyncHTTPClient() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	// Packet issuance and event synchronization are small, bounded HTTP/1.1
	// exchanges. Disabling HTTP/2 keeps the Go 1.24 compatibility build away
	// from its known HTTP/2 advisories until the competition Mac can move to a
	// supported Go toolchain.
	transport.ForceAttemptHTTP2 = false
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	transport.Protocols = protocols
	// Clone initializes DefaultTransport's HTTP/2 support and copies its ALPN
	// list. Go 1.24 does not remove h2 when Protocols later disables HTTP/2,
	// so align TLS negotiation with the HTTP/1.1 parser explicitly.
	if transport.TLSClientConfig == nil {
		transport.TLSClientConfig = &tls.Config{}
	}
	transport.TLSClientConfig.NextProtos = []string{"http/1.1"}
	return &http.Client{
		Transport: &syncRetryTransport{base: transport, wait: waitSyncRetry},
		Timeout:   syncHTTPTimeout,
		// Never forward X-SYNC-TOKEN or relay bearer credentials through an
		// HTTP redirect. Receiver endpoints are explicit versioned contracts.
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

type SyncCapabilities struct {
	AssignedStartDualTimeVersion     int   `json:"assigned_start_dual_time_version"`
	CheckpointWindowSelectionVersion int   `json:"checkpoint_window_selection_version"`
	ClubAffiliationVersion           int   `json:"club_affiliation_version"`
	PushSchemaVersions               []int `json:"push_schema_versions"`
	PreferredPushSchemaVersion       int   `json:"preferred_push_schema_version"`
	ChangeFeedSchemaVersions         []int `json:"change_feed_schema_versions"`
	PreferredChangeFeedSchemaVersion int   `json:"preferred_change_feed_schema_version"`
}

type ChangeFeedObservation struct {
	*domain.EdgeMetadata
	ID                 string  `json:"id"`
	EventID            string  `json:"event_id"`
	ObservationVersion int     `json:"observation_version"`
	CaptureSourceID    string  `json:"capture_source_id"`
	OriginSystem       string  `json:"origin_system"`
	OriginInstanceID   string  `json:"origin_instance_id"`
	OriginSequence     int64   `json:"origin_sequence"`
	Status             int     `json:"status"`
	Number             int64   `json:"number"`
	TimeMs             int64   `json:"time_ms"`
	Ant                int     `json:"ant"`
	EPC                string  `json:"epc"`
	RSSI               int     `json:"rssi"`
	Board              string  `json:"board"`
	DisabledAt         *string `json:"disabled_at"`
}

type ChangeFeedItem struct {
	Type        string                `json:"type"`
	Observation ChangeFeedObservation `json:"observation"`
}

type ChangeFeedPage struct {
	SchemaVersion int              `json:"schema_version"`
	Items         []ChangeFeedItem `json:"items"`
	NextCursor    string           `json:"next_cursor"`
	HasMore       bool             `json:"has_more"`
}

type ObservationAckItem struct {
	ID             string `json:"id"`
	OriginSequence int64  `json:"origin_sequence"`
	Status         string `json:"status"`
	Reason         string `json:"reason,omitempty"`
}

type ObservationAck struct {
	BatchID                 string               `json:"batch_id"`
	OriginInstanceID        string               `json:"origin_instance_id"`
	AcceptedThroughSequence *int64               `json:"accepted_through_sequence"`
	Items                   []ObservationAckItem `json:"items"`
}

type SyncPushResponse struct {
	Summary        map[string]any
	ObservationAck *ObservationAck
}

// PushSync POSTs the assembled payload to run5 and returns the decoded summary.
func PushSync(ctx context.Context, baseURL, token, eventID string, payload []byte) (SyncPushResponse, error) {
	var header struct {
		AssignedStartDualTimeVersion     int `json:"assigned_start_dual_time_version"`
		SchemaVersion                    int `json:"schema_version"`
		CheckpointWindowSelectionVersion int `json:"checkpoint_window_selection_version"`
	}
	if err := json.Unmarshal(payload, &header); err != nil || header.SchemaVersion <= 0 {
		return SyncPushResponse{}, fmt.Errorf("не определить версию payload")
	}
	capabilities, err := GetSyncCapabilities(ctx, baseURL, token, eventID)
	if err != nil {
		return SyncPushResponse{}, err
	}
	if !supportsSyncSchema(capabilities.PushSchemaVersions, header.SchemaVersion) {
		return SyncPushResponse{}, fmt.Errorf("сайт не поддерживает безопасную схему синхронизации v%d", header.SchemaVersion)
	}
	if header.CheckpointWindowSelectionVersion > capabilities.CheckpointWindowSelectionVersion {
		return SyncPushResponse{}, fmt.Errorf("сайт не поддерживает настройки окна чекпоинта; обновите сервер")
	}
	if header.AssignedStartDualTimeVersion > capabilities.AssignedStartDualTimeVersion {
		return SyncPushResponse{}, fmt.Errorf("сайт не поддерживает раздельные назначенный и chip старты; обновите сервер")
	}
	if payloadHasClub(payload) && capabilities.ClubAffiliationVersion < 2 {
		return SyncPushResponse{}, fmt.Errorf("сайт не поддерживает сохранение клуба; обновите сайт перед отправкой")
	}
	url, err := syncURL(baseURL, eventID)
	if err != nil {
		return SyncPushResponse{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return SyncPushResponse{}, fmt.Errorf("сформировать запрос: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-SYNC-TOKEN", token)

	resp, err := syncHTTPClient.Do(req)
	if err != nil {
		return SyncPushResponse{}, fmt.Errorf("нет связи с сайтом: %w", err)
	}
	defer resp.Body.Close()
	// A maximum-size v3 batch can legitimately return 20,000 item-level
	// acknowledgements. Keep the response bounded, but large enough for the
	// contract's worst-case identifiers and rejection reasons.
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return SyncPushResponse{}, fmt.Errorf("сайт ответил %d: %s", resp.StatusCode, summaryError(body))
	}
	var summary map[string]any
	var envelope struct {
		ObservationAck *ObservationAck `json:"observation_ack"`
	}
	if len(body) > 0 {
		if err := json.Unmarshal(body, &summary); err != nil {
			return SyncPushResponse{}, fmt.Errorf("ответ сайта не разобран: %w", err)
		}
		if err := json.Unmarshal(body, &envelope); err != nil {
			return SyncPushResponse{}, fmt.Errorf("подтверждение сайта не разобрано: %w", err)
		}
	}
	return SyncPushResponse{Summary: summary, ObservationAck: envelope.ObservationAck}, nil
}

func GetSyncCapabilities(ctx context.Context, baseURL, token, eventID string) (SyncCapabilities, error) {
	url, err := syncURL(baseURL, eventID)
	if err != nil {
		return SyncCapabilities{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url+"/capabilities", nil)
	if err != nil {
		return SyncCapabilities{}, fmt.Errorf("сформировать запрос возможностей: %w", err)
	}
	req.Header.Set("X-SYNC-TOKEN", token)
	resp, err := syncHTTPClient.Do(req)
	if err != nil {
		return SyncCapabilities{}, fmt.Errorf("не проверить версию синхронизации сайта: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return SyncCapabilities{}, fmt.Errorf("сайт не подтвердил безопасную синхронизацию (%d): %s", resp.StatusCode, summaryError(body))
	}
	var capabilities SyncCapabilities
	if err := json.Unmarshal(body, &capabilities); err != nil {
		return SyncCapabilities{}, fmt.Errorf("возможности синхронизации сайта не разобраны: %w", err)
	}
	return capabilities, nil
}

func supportsSyncSchema(versions []int, want int) bool {
	for _, version := range versions {
		if version == want {
			return true
		}
	}
	return false
}

func SupportsChangeFeed(capabilities SyncCapabilities, version int) bool {
	return supportsSyncSchema(capabilities.ChangeFeedSchemaVersions, version)
}

func PullChangeFeedPage(ctx context.Context, baseURL, token, eventID, after string, limit int) (ChangeFeedPage, error) {
	url, err := syncURL(baseURL, eventID)
	if err != nil {
		return ChangeFeedPage{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url+"/changes", nil)
	if err != nil {
		return ChangeFeedPage{}, fmt.Errorf("сформировать запрос change feed: %w", err)
	}
	query := req.URL.Query()
	if after != "" {
		query.Set("after", after)
	}
	query.Set("limit", fmt.Sprint(limit))
	req.URL.RawQuery = query.Encode()
	req.Header.Set("X-SYNC-TOKEN", token)
	resp, err := syncHTTPClient.Do(req)
	if err != nil {
		return ChangeFeedPage{}, fmt.Errorf("нет связи с change feed сайта: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return ChangeFeedPage{}, fmt.Errorf("change feed ответил %d: %s", resp.StatusCode, summaryError(body))
	}
	var page ChangeFeedPage
	if err := json.Unmarshal(body, &page); err != nil {
		return ChangeFeedPage{}, fmt.Errorf("change feed не разобран: %w", err)
	}
	if page.SchemaVersion != 1 || strings.TrimSpace(page.NextCursor) == "" {
		return ChangeFeedPage{}, fmt.Errorf("change feed вернул неподдерживаемый контракт")
	}
	return page, nil
}

// PullExport GETs the current event export from run5 (same contract chrono-desk
// imports). Returns the raw JSON bytes.
func PullExport(ctx context.Context, baseURL, token, eventID string) ([]byte, error) {
	url, err := syncURL(baseURL, eventID)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("сформировать запрос: %w", err)
	}
	req.Header.Set("X-SYNC-TOKEN", token)

	resp, err := syncHTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("нет связи с сайтом: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 512<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("сайт ответил %d: %s", resp.StatusCode, summaryError(body))
	}
	return body, nil
}

func syncURL(baseURL, eventID string) (string, error) {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		return "", fmt.Errorf("не задан адрес сайта")
	}
	return base + "/api/sync/events/" + eventID, nil
}

// summaryError pulls a human message out of a run5 error body, falling back to
// the raw text.
func summaryError(body []byte) string {
	var m map[string]any
	if json.Unmarshal(body, &m) == nil {
		if m["error"] == "age_rule_refresh_required" {
			return "Правило возраста изменилось. Загрузите мероприятие с сайта с сохранением локальных правок и повторите отправку."
		}
		for _, k := range []string{"error", "message"} {
			if v, ok := m[k].(string); ok && v != "" {
				return v
			}
		}
	}
	s := strings.TrimSpace(string(body))
	if len(s) > 300 {
		s = s[:300]
	}
	return s
}

func payloadHasClub(payload []byte) bool {
	var document struct {
		Members []map[string]json.RawMessage `json:"new_members"`
		Edits   []struct {
			Fields map[string]json.RawMessage `json:"fields"`
		} `json:"member_edits"`
	}
	if json.Unmarshal(payload, &document) != nil {
		return false
	}
	for _, member := range document.Members {
		if _, ok := member["club"]; ok {
			return true
		}
	}
	for _, edit := range document.Edits {
		if _, ok := edit.Fields["club"]; ok {
			return true
		}
	}
	return false
}
