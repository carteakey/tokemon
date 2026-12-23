package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/tokemon/tokemon/internal/adapters"
	"github.com/tokemon/tokemon/internal/database"
	"github.com/tokemon/tokemon/internal/usage"
)

// errorClassUndelivered marks a source that was read locally but whose poll
// did not confirm delivery to the hub.
const errorClassUndelivered = "undelivered"

// Poller runs agent polls: parse, upload, commit, then heartbeat.
type Poller struct {
	State        *StateStore
	Client       Client
	Adapters     []adapters.Adapter
	OmitProjects bool
	// Identity carries the heartbeat fields that do not change between polls.
	Identity       HeartbeatRequest
	DetectAccounts func() []usage.DetectedAccount
}

// PollResult describes what one poll scanned and uploaded.
type PollResult struct {
	Collected bool // the sources were scanned
	Reports   []adapters.SourceReport
	Scanned   int  // session snapshots parsed
	Uploaded  int  // new or changed events the hub accepted
	Delivered bool // the delivery was also committed
	Ingest    database.IngestResult
}

// Poll collects every source, delivers what changed, and then reports each
// source's outcome in a best-effort heartbeat. It returns the delivery error,
// or else the joined source errors.
func (p Poller) Poll(ctx context.Context) (PollResult, error) {
	machineID := p.Identity.MachineID
	snapshot, err := p.State.Snapshot(ctx, machineID)
	if err != nil {
		return PollResult{}, err
	}
	events, reports := adapters.CollectWithCursors(ctx, p.Adapters, machineID, snapshot.Cursors)
	if p.OmitProjects {
		for index := range events {
			events[index].Project = ""
		}
	}
	result := PollResult{Collected: true, Reports: reports, Scanned: len(events)}
	deliveryErr := p.deliver(ctx, snapshot, events, &result)

	sourceErrors := p.heartbeat(ctx, reports, deliveryErr == nil)
	if deliveryErr != nil {
		return result, deliveryErr
	}
	return result, errors.Join(sourceErrors...)
}

// deliver uploads pending events and commits state only once the hub has
// accepted all of them.
func (p Poller) deliver(ctx context.Context, snapshot StateSnapshot, events []usage.Event, result *PollResult) error {
	machineID := p.Identity.MachineID
	pending, err := p.State.Pending(ctx, machineID, events)
	if err != nil {
		return err
	}
	if len(pending) > 0 {
		ingest, err := p.Client.Ingest(ctx, pending)
		if err != nil {
			return err
		}
		if ingest.Rejected > 0 {
			message := fmt.Sprintf("hub rejected %d of %d events", ingest.Rejected, len(pending))
			if len(ingest.Errors) > 0 {
				message += ": " + strings.Join(ingest.Errors, "; ")
			}
			return errors.New(message)
		}
		result.Ingest, result.Uploaded = ingest, len(pending)
	}
	if err := p.State.Commit(ctx, machineID, snapshot, result.Reports, pending, time.Now().UTC()); err != nil {
		return err
	}
	result.Delivered = true
	return nil
}

// heartbeat reports every source with its last confirmed delivery time and
// returns the collection errors. A failed heartbeat is only logged.
func (p Poller) heartbeat(ctx context.Context, reports []adapters.SourceReport, delivered bool) []error {
	// A state-read failure leaves sync times unknown; the heartbeat still goes.
	syncs, err := p.State.LastSuccessfulSyncs(ctx, p.Identity.MachineID)
	if err != nil {
		slog.Default().Warn("source_health_state_error")
	}
	request := p.Identity
	request.Sources = make([]SourceHealthHeartbeat, 0, len(reports))
	var sourceErrors []error
	for _, report := range reports {
		if report.Path != "" {
			request.SourceCount++
		}
		// The identity is already hashed; raw paths are never sent. A failed
		// discovery has no source, so it reports under an adapter-level
		// pseudo-source instead of disappearing from the per-source view.
		entry := SourceHealthHeartbeat{Adapter: report.Adapter, IdentityHash: reportIdentity(report)}
		if synced, ok := syncs[SourceKey(report.Adapter, report.Path)]; ok {
			synced = synced.UTC()
			entry.LastSuccessfulSync = &synced
		}
		switch {
		case report.Err != nil:
			sourceErrors = append(sourceErrors, fmt.Errorf("%s source collection failed", report.Adapter))
			slog.Default().Warn("source_error", "adapter", report.Adapter, "path_present", report.Path != "")
			entry.LastErrorClass = SourceErrorClass(report.Err)
		case !delivered:
			entry.LastErrorClass = errorClassUndelivered
		}
		if entry.LastErrorClass != "" {
			request.SourceErrorCount++
		}
		request.Sources = append(request.Sources, entry)
	}
	if p.DetectAccounts != nil {
		request.DetectedAccounts = p.DetectAccounts()
	}
	if err := p.Client.Heartbeat(ctx, request); err != nil {
		slog.Default().Warn("heartbeat_error")
	}
	return sourceErrors
}

// reportIdentity is the safe source identity shared by stored cursors and the
// heartbeat.
func reportIdentity(report adapters.SourceReport) string {
	switch {
	case report.Cursor.Identity != "":
		return report.Cursor.Identity
	case report.Source.Identity != "":
		return report.Source.Identity
	case report.Path != "":
		return adapters.HashIdentity(report.Adapter + ":" + report.Path)
	default:
		return adapters.HashIdentity(report.Adapter + ":discover")
	}
}
