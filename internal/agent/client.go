// Package agent contains the local polling client used by the Tokemon binary.
package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/tokemon/tokemon/internal/adapters"
	"github.com/tokemon/tokemon/internal/database"
	"github.com/tokemon/tokemon/internal/usage"
)

type Client struct {
	ServerURL      string
	Token          string
	HTTPClient     *http.Client
	RequestTimeout time.Duration
}

// StatusError is returned when the Tokemon server responds with a non-2xx HTTP status.
type StatusError struct {
	StatusCode int
	Status     string
	Body       string
}

func (e *StatusError) Error() string {
	if e.Body == "" {
		return fmt.Sprintf("server returned %s", e.Status)
	}
	return fmt.Sprintf("server returned %s: %s", e.Status, e.Body)
}

type batchRequest struct {
	Events []usage.Event `json:"events"`
}

type rateLimitBatchRequest struct {
	Samples []usage.RateLimitSample `json:"samples"`
}

type AdapterHeartbeat struct {
	ID           string                `json:"id"`
	Version      string                `json:"version"`
	Capabilities adapters.Capabilities `json:"capabilities"`
}

// SourceHealthHeartbeat reports one discovered source's connector state.
// IdentityHash is the source's existing safe identity ("sha256:…") — raw local
// paths never leave the machine, and LastErrorClass is a coarse constant
// token, never the error text, which can carry local paths. LastSuccessfulSync
// is nil when the source has not synced successfully yet. The field is always
// serialized (no omitempty) so the hub can tell a health-aware agent sending
// zero sources from an older agent that omits the field entirely.
type SourceHealthHeartbeat struct {
	Adapter            string     `json:"adapter"`
	IdentityHash       string     `json:"identity_hash"`
	LastSuccessfulSync *time.Time `json:"last_successful_sync"`
	LastErrorClass     string     `json:"last_error_class"`
}

type HeartbeatRequest struct {
	MachineID        string                  `json:"machine_id"`
	AgentVersion     string                  `json:"agent_version"`
	OperatingSystem  string                  `json:"operating_system"`
	Architecture     string                  `json:"architecture"`
	Adapters         []AdapterHeartbeat      `json:"adapters"`
	SourceCount      int                     `json:"source_count"`
	SourceErrorCount int                     `json:"source_error_count"`
	Sources          []SourceHealthHeartbeat `json:"sources"`
	DetectedAccounts []usage.DetectedAccount `json:"detected_accounts,omitempty"`
}

// SourceErrorClass reduces a collection error to a coarse, path-free token
// for the per-source heartbeat. The hub displays the class as-is, so the
// values are a closed vocabulary.
func SourceErrorClass(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, os.ErrNotExist):
		return "missing"
	case errors.Is(err, fs.ErrPermission):
		return "permission"
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return "timeout"
	default:
		return "other"
	}
}

const (
	maxIngestBatchBytes = 4 << 20
	// maxIngestBatchEvents stays comfortably below the hub's 1,000-event hard
	// cap so representative SQLite backfills also finish within the shared
	// request deadline.
	maxIngestBatchEvents = 100
)

const DefaultRequestTimeout = 30 * time.Second

// healthTimeout keeps an offline hub from delaying collection passes; a health
// check never needs the full request deadline.
const healthTimeout = 10 * time.Second

func (c Client) requestContext(parent context.Context) (context.Context, context.CancelFunc) {
	timeout := c.RequestTimeout
	if timeout <= 0 {
		timeout = DefaultRequestTimeout
	}
	return context.WithTimeout(parent, timeout)
}

func (c Client) Ingest(ctx context.Context, events []usage.Event) (database.IngestResult, error) {
	if strings.TrimSpace(c.ServerURL) == "" {
		return database.IngestResult{}, fmt.Errorf("server URL is required")
	}
	if len(events) == 0 {
		return database.IngestResult{}, fmt.Errorf("events must not be empty")
	}
	events = sanitizeOutboundEvents(events)
	// Validate the complete batch before encoding or opening the first HTTP
	// request. A privacy rejection therefore cannot partially upload a batch.
	if err := usage.ValidateOutboundBatch(events); err != nil {
		return database.IngestResult{}, err
	}
	batches, err := splitIngestBatches(events)
	if err != nil {
		return database.IngestResult{}, err
	}
	var combined database.IngestResult
	for index, batch := range batches {
		result, err := c.ingestBatch(ctx, batch)
		if err != nil {
			return database.IngestResult{}, err
		}
		if index == 0 {
			combined.PreviousTotal = result.PreviousTotal
			combined.PreviousStage = result.PreviousStage
		}
		combined.Accepted += result.Accepted
		combined.Duplicates += result.Duplicates
		combined.Rejected += result.Rejected
		combined.Errors = append(combined.Errors, result.Errors...)
		combined.CurrentTotal = result.CurrentTotal
		combined.CurrentStage = result.CurrentStage
		combined.Evolved = combined.Evolved || result.Evolved
	}
	return combined, nil
}

// sanitizeOutboundEvents copies the batch with inconsistent provider totals
// downgraded to unknown; the caller's events (and their delta fingerprints)
// are left unchanged.
func sanitizeOutboundEvents(events []usage.Event) []usage.Event {
	sanitized := make([]usage.Event, len(events))
	for index, event := range events {
		sanitized[index] = usage.SanitizeOutbound(event)
	}
	return sanitized
}

func splitIngestBatches(events []usage.Event) ([][]usage.Event, error) {
	envelopeBytes := len(`{"events":[]}`) - 2
	var batches [][]usage.Event
	var batch []usage.Event
	batchBytes := envelopeBytes
	for _, event := range events {
		encoded, err := json.Marshal(event)
		if err != nil {
			return nil, err
		}
		separatorBytes := 0
		if len(batch) > 0 {
			separatorBytes = 1
		}
		if len(batch) > 0 && (batchBytes+separatorBytes+len(encoded) > maxIngestBatchBytes || len(batch) >= maxIngestBatchEvents) {
			batches = append(batches, batch)
			batch = nil
			batchBytes = envelopeBytes
			separatorBytes = 0
		}
		if batchBytes+separatorBytes+len(encoded) > maxIngestBatchBytes {
			return nil, fmt.Errorf("usage event exceeds the %d-byte ingest batch limit", maxIngestBatchBytes)
		}
		batch = append(batch, event)
		batchBytes += separatorBytes + len(encoded)
	}
	if len(batch) > 0 {
		batches = append(batches, batch)
	}
	return batches, nil
}

func (c Client) ingestBatch(ctx context.Context, events []usage.Event) (database.IngestResult, error) {
	var result database.IngestResult
	if err := c.postJSON(ctx, "/api/v1/events/batch", batchRequest{Events: events}, &result); err != nil {
		return database.IngestResult{}, err
	}
	return result, nil
}

func (c Client) Heartbeat(ctx context.Context, heartbeat HeartbeatRequest) error {
	return c.postJSON(ctx, "/api/v1/agents/heartbeat", heartbeat, nil)
}

// IngestRateLimits validates and uploads metadata-only rate-limit observations
// in bounded chunks to /api/v1/ratelimits/batch.
func (c Client) IngestRateLimits(ctx context.Context, samples []usage.RateLimitSample) (database.RateLimitIngestResult, error) {
	if strings.TrimSpace(c.ServerURL) == "" {
		return database.RateLimitIngestResult{}, fmt.Errorf("server URL is required")
	}
	if len(samples) == 0 {
		return database.RateLimitIngestResult{}, nil
	}
	for i, sample := range samples {
		if err := sample.Validate(); err != nil {
			return database.RateLimitIngestResult{}, fmt.Errorf("sample %d: %w", i, err)
		}
	}
	const chunkSize = 250
	var combined database.RateLimitIngestResult
	for start := 0; start < len(samples); start += chunkSize {
		end := min(start+chunkSize, len(samples))
		var res database.RateLimitIngestResult
		if err := c.postJSON(ctx, "/api/v1/ratelimits/batch", rateLimitBatchRequest{Samples: samples[start:end]}, &res); err != nil {
			return database.RateLimitIngestResult{}, err
		}
		combined.Accepted += res.Accepted
		combined.Duplicates += res.Duplicates
	}
	return combined, nil
}

func (c Client) Overview(ctx context.Context) (database.Overview, error) {
	var overview database.Overview
	if err := c.getJSON(ctx, "/api/v1/analytics/overview", &overview); err != nil {
		return database.Overview{}, err
	}
	return overview, nil
}

// OverviewFresh requests an uncached overview snapshot so single-shot status
// reads observe recently ingested events without waiting on SWR refresh.
func (c Client) OverviewFresh(ctx context.Context) (database.Overview, error) {
	var overview database.Overview
	if err := c.getJSON(ctx, "/api/v1/analytics/overview?fresh=1", &overview); err != nil {
		return database.Overview{}, err
	}
	return overview, nil
}

// Health verifies that the hub is reachable before the agent performs an
// expensive local collection pass. Offline hubs therefore trigger the normal
// failure backoff without repeatedly parsing unchanged provider histories.
func (c Client) Health(ctx context.Context) error {
	if strings.TrimSpace(c.ServerURL) == "" {
		return fmt.Errorf("server URL is required")
	}
	timeout := c.RequestTimeout
	if timeout <= 0 || timeout > healthTimeout {
		timeout = healthTimeout
	}
	healthCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	request, err := http.NewRequestWithContext(healthCtx, http.MethodGet, strings.TrimRight(c.ServerURL, "/")+"/healthz", nil)
	if err != nil {
		return err
	}
	if c.Token != "" {
		request.Header.Set("Authorization", "Bearer "+c.Token)
	}
	client := c.HTTPClient
	if client == nil {
		client = http.DefaultClient
	}
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		body, _ := io.ReadAll(io.LimitReader(response.Body, 4<<10))
		return fmt.Errorf("server returned %s: %s", response.Status, strings.TrimSpace(string(body)))
	}
	return nil
}

func (c Client) postJSON(ctx context.Context, path string, payload any, result any) error {
	if strings.TrimSpace(c.ServerURL) == "" {
		return fmt.Errorf("server URL is required")
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	requestContext, cancel := c.requestContext(ctx)
	defer cancel()
	request, err := http.NewRequestWithContext(requestContext, http.MethodPost, strings.TrimRight(c.ServerURL, "/")+path, bytes.NewReader(encoded))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	if c.Token != "" {
		request.Header.Set("Authorization", "Bearer "+c.Token)
	}
	client := c.HTTPClient
	if client == nil {
		client = http.DefaultClient
	}
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		body, _ := io.ReadAll(io.LimitReader(response.Body, 4<<10))
		return fmt.Errorf("server returned %s: %s", response.Status, strings.TrimSpace(string(body)))
	}
	if result == nil {
		return nil
	}
	if err := json.NewDecoder(response.Body).Decode(result); err != nil {
		return fmt.Errorf("decode response: %w", err)
	}
	return nil
}

func (c Client) getJSON(ctx context.Context, path string, result any) error {
	if strings.TrimSpace(c.ServerURL) == "" {
		return fmt.Errorf("server URL is required")
	}
	requestContext, cancel := c.requestContext(ctx)
	defer cancel()
	request, err := http.NewRequestWithContext(requestContext, http.MethodGet, strings.TrimRight(c.ServerURL, "/")+path, nil)
	if err != nil {
		return err
	}
	request.Header.Set("Accept", "application/json")
	if c.Token != "" {
		request.Header.Set("Authorization", "Bearer "+c.Token)
	}
	client := c.HTTPClient
	if client == nil {
		client = http.DefaultClient
	}
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		body, _ := io.ReadAll(io.LimitReader(response.Body, 4<<10))
		return &StatusError{
			StatusCode: response.StatusCode,
			Status:     response.Status,
			Body:       strings.TrimSpace(string(body)),
		}
	}
	if result == nil {
		return nil
	}
	if err := json.NewDecoder(response.Body).Decode(result); err != nil {
		return fmt.Errorf("decode response: %w", err)
	}
	return nil
}
