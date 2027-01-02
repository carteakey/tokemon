package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tokemon/tokemon/internal/catalog"
	"github.com/tokemon/tokemon/internal/evolution"
	"github.com/tokemon/tokemon/internal/quota"
	"github.com/tokemon/tokemon/internal/usage"
	_ "modernc.org/sqlite"
)

type Store struct {
	readObserver func(string)

	db       *sql.DB
	readDB   *sql.DB
	catalog  *catalog.Catalog
	location *time.Location
	lock     *databaseLock
	quotas   []quota.Quota

	facetsMu         sync.RWMutex
	facetsCache      *AnalyticsFacets
	facetsFetched    time.Time
	facetsGeneration uint64

	observedMu         sync.RWMutex
	observedCache      map[observedUsageKey]observedUsageAgg
	observedFetched    time.Time
	observedGeneration uint64
	observedFromWarmup bool

	recentMu         sync.RWMutex
	recentCache      *RecentActiveDimensions
	recentSince      time.Time
	recentFetched    time.Time
	recentGeneration uint64
	recentFromWarmup bool

	aliasesMu     sync.Mutex
	aliasesCache  []DisplayAlias
	aliasesCached bool

	aiSettingsMu     sync.Mutex
	aiSettingsCache  InsightsAISettings
	aiSettingsCached bool

	quotaMu           sync.Mutex
	quotaConfigLoaded bool
	mergedConfigCache []ConfiguredQuota
	quotaCache        *quotaCacheEntry
	quotaReady        chan struct{}
	quotaReadyDay     string
	quotaGeneration   uint64
	quotaRefreshes    atomic.Int64
	quotaRefreshDelay time.Duration

	bgMu      sync.Mutex
	bgClosed  bool
	bgCtx     context.Context
	bgCancel  context.CancelFunc
	bgWG      sync.WaitGroup
	closeOnce sync.Once
	closeErr  error
}

type IngestResult struct {
	Accepted      int      `json:"accepted"`
	Duplicates    int      `json:"duplicates"`
	Rejected      int      `json:"rejected"`
	Errors        []string `json:"errors,omitempty"`
	PreviousStage int      `json:"previous_stage"`
	CurrentStage  int      `json:"current_stage"`
	Evolved       bool     `json:"evolved"`
	PreviousTotal int64    `json:"previous_lifetime_tokens"`
	CurrentTotal  int64    `json:"current_lifetime_tokens"`
}

type ModelTotal struct {
	Model         string  `json:"model"`
	Tokens        int64   `json:"tokens"`
	Events        int64   `json:"events,omitempty"`
	UnknownEvents int64   `json:"unknown_events,omitempty"`
	Sessions      int64   `json:"sessions"`
	Cost          float64 `json:"cost"`
}

type MachineTotal struct {
	Machine       string `json:"machine"`
	Tokens        int64  `json:"tokens"`
	Events        int64  `json:"events,omitempty"`
	UnknownEvents int64  `json:"unknown_events,omitempty"`
}

// AgentHeartbeat contains deployment metadata only. It deliberately excludes
// local paths, prompts, responses, and token records.
type AgentHeartbeat struct {
	MachineID        string
	AgentVersion     string
	OperatingSystem  string
	Architecture     string
	Adapters         []string
	SourceCount      int
	SourceErrorCount int
	// Sources carries per-source connector health. A nil slice means the
	// agent predates the field and its previously reported rows must be kept
	// untouched; a non-nil slice (possibly empty) is the machine's current,
	// authoritative source list.
	Sources []AgentSourceHealth
}

// AgentSourceHealth is one source's connector state as reported by the agent.
// SourceHash is the agent-side safe identity hash — raw local paths never
// reach the hub — and LastErrorClass is a coarse constant token, never the
// error text.
type AgentSourceHealth struct {
	Adapter            string
	SourceHash         string
	LastSuccessfulSync *time.Time
	LastErrorClass     string
}

type MachineInfo struct {
	ID               string                `json:"id"`
	Name             string                `json:"name"`
	OperatingSystem  string                `json:"operating_system"`
	Architecture     string                `json:"architecture"`
	AgentVersion     string                `json:"agent_version"`
	DetectedAdapters []string              `json:"detected_adapters"`
	SourceCount      int                   `json:"source_count"`
	SourceErrorCount int                   `json:"source_error_count"`
	FirstSeenAt      string                `json:"first_seen_at"`
	LastSeenAt       string                `json:"last_seen_at"`
	Status           string                `json:"status"`
	SyncContext      string                `json:"sync_context"`
	Sources          []MachineSourceHealth `json:"sources,omitempty"`
	TodayTokens      int64                 `json:"today_tokens"`
	WeekTokens       int64                 `json:"week_tokens"`
	LifetimeTokens   int64                 `json:"lifetime_tokens"`
}

type ToolTotal struct {
	Tool   string `json:"tool"`
	Tokens int64  `json:"tokens"`
}

type ProjectTotal struct {
	Project  string `json:"project"`
	Tokens   int64  `json:"tokens"`
	Sessions int64  `json:"sessions"`
	Machines int64  `json:"machines"`
}

type CostSummary struct {
	Amount         float64 `json:"amount"`
	PricedTokens   int64   `json:"priced_tokens"`
	UnpricedTokens int64   `json:"unpriced_tokens"`
}

type CacheSummary struct {
	HitRate        float64 `json:"hit_rate"`
	CachedTokens   int64   `json:"cached_tokens"`
	EligibleTokens int64   `json:"eligible_tokens"`
}

type TokenComposition struct {
	InputTokens         int64 `json:"input_tokens"`
	UncachedInputTokens int64 `json:"uncached_input_tokens"`
	CachedInputTokens   int64 `json:"cached_input_tokens"`
	OutputTokens        int64 `json:"output_tokens"`
	UnclassifiedTokens  int64 `json:"unclassified_tokens"`
}

const activityWeeks = 53

const (
	databaseSchemaVersion = 16
	backupRetention       = 10
)

type TokenBreakdown struct {
	Name          string `json:"name"`
	Tokens        int64  `json:"tokens"`
	UnknownTokens int64  `json:"unknown_tokens,omitempty"`
}

type DailyUsage struct {
	Date          string           `json:"date"`
	Tokens        int64            `json:"tokens"`
	Events        int64            `json:"events"`
	UnknownTokens int64            `json:"unknown_tokens,omitempty"`
	ByModel       []TokenBreakdown `json:"by_model,omitempty"`
	ByProvider    []TokenBreakdown `json:"by_provider,omitempty"`
}

type ActivityDay struct {
	Date          string           `json:"date"`
	Label         string           `json:"label"`
	Tokens        int64            `json:"tokens"`
	Events        int64            `json:"events"`
	UnknownTokens int64            `json:"unknown_tokens,omitempty"`
	Level         int              `json:"level"`
	Future        bool             `json:"future,omitempty"`
	ByModel       []TokenBreakdown `json:"by_model,omitempty"`
	ByProvider    []TokenBreakdown `json:"by_provider,omitempty"`
}

type ActivityWeek struct {
	MonthLabel string        `json:"month_label,omitempty"`
	Days       []ActivityDay `json:"days"`
}

type ActivityPeakDay struct {
	Date   string `json:"date"`
	Label  string `json:"label"`
	Tokens int64  `json:"tokens"`
}

type ActivityHeatmap struct {
	StartDate      string           `json:"start_date"`
	EndDate        string           `json:"end_date"`
	TotalTokens    int64            `json:"total_tokens"`
	ActiveDays     int64            `json:"active_days"`
	MaxDailyTokens int64            `json:"max_daily_tokens"`
	CurrentStreak  int64            `json:"current_streak"`
	LongestStreak  int64            `json:"longest_streak"`
	PeakDay        *ActivityPeakDay `json:"peak_day,omitempty"`
	Weeks          []ActivityWeek   `json:"weeks"`
}

type Overview struct {
	LifetimeTokens int64                    `json:"lifetime_tokens"`
	Timezone       string                   `json:"timezone"`
	Today          PeriodSummary            `json:"today"`
	Week           PeriodSummary            `json:"week"`
	Evolution      evolution.Snapshot       `json:"evolution"`
	Composition    TokenComposition         `json:"composition"`
	Activity       ActivityHeatmap          `json:"activity"`
	ByModel        []ModelTotal             `json:"by_model"`
	ByTool         []ToolTotal              `json:"by_tool"`
	ByMachine      []MachineTotal           `json:"by_machine"`
	ByProject      []ProjectTotal           `json:"by_project"`
	EstimatedCost  CostSummary              `json:"estimated_cost"`
	Cache          CacheSummary             `json:"cache"`
	Threads        int64                    `json:"threads"`
	Accuracy       map[usage.Accuracy]int64 `json:"accuracy"`
	NewestEvent    *time.Time               `json:"newest_event,omitempty"`
	Machines       []MachineInfo            `json:"machines"`
}

// AnalyticsQuery describes the bounded, metadata-only slice shown by the
// detailed analytics view. Now is injectable so callers and tests can use a
// stable UTC calendar boundary.
type AnalyticsQuery struct {
	Period    string    `json:"period"`
	Dimension string    `json:"dimension"`
	Machine   string    `json:"machine,omitempty"`
	Provider  string    `json:"provider,omitempty"`
	Model     string    `json:"model,omitempty"`
	Tool      string    `json:"tool,omitempty"`
	Project   string    `json:"project,omitempty"`
	Search    string    `json:"q,omitempty"`
	From      string    `json:"from,omitempty"`
	To        string    `json:"to,omitempty"`
	Now       time.Time `json:"-"`

	invalidRange bool
}

// UnknownProjectFilter explicitly matches events whose project label is empty.
const UnknownProjectFilter = "__unknown__"

type AnalyticsSummary struct {
	Tokens                   int64        `json:"tokens"`
	Events                   int64        `json:"events"`
	ActiveDays               int64        `json:"active_days"`
	AverageActiveDay         float64      `json:"average_active_day"`
	UnknownEvents            int64        `json:"unknown_events"`
	EstimatedCost            CostSummary  `json:"estimated_cost"`
	Cache                    CacheSummary `json:"cache"`
	CacheSavings             float64      `json:"cache_savings,omitempty"`
	HasCacheSavings          bool         `json:"has_cache_savings,omitempty"`
	CacheSavingsPricedTokens int64        `json:"cache_savings_priced_tokens,omitempty"`
	EffectiveCostPerMillion  float64      `json:"effective_cost_per_million,omitempty"`
	HasEffectiveCost         bool         `json:"has_effective_cost,omitempty"`
	SessionTokens            int64        `json:"session_tokens"`
	Threads                  int64        `json:"threads"`
}

// EffectiveRatePerMillion returns the estimated API cost per 1M priced tokens
// and whether any priced tokens exist in the summary.
func (s AnalyticsSummary) EffectiveRatePerMillion() (float64, bool) {
	if s.EstimatedCost.PricedTokens <= 0 {
		return 0, false
	}
	return s.EstimatedCost.Amount * 1_000_000 / float64(s.EstimatedCost.PricedTokens), true
}

type AnalyticsComparison struct {
	PreviousTokens     int64    `json:"previous_tokens"`
	PreviousEvents     int64    `json:"previous_events"`
	TokenChangePercent *float64 `json:"token_change_percent,omitempty"`
	// PreviousCacheHitRate is the previous equal-length window's cache hit
	// rate, nil when that window had no cacheable input. It powers the
	// analytics page's cache-efficiency insight without a second query: the
	// previous summary is already computed for the token comparison.
	PreviousCacheHitRate *float64 `json:"previous_cache_hit_rate,omitempty"`
}

type AnalyticsPoint struct {
	Date          string `json:"date"`
	Label         string `json:"label"`
	Tokens        int64  `json:"tokens"`
	Events        int64  `json:"events"`
	UnknownEvents int64  `json:"unknown_events,omitempty"`
	InputTokens   int64  `json:"input_tokens"`
	CachedTokens  int64  `json:"cached_tokens"`
	OutputTokens  int64  `json:"output_tokens"`
}

type AnalyticsBreakdown struct {
	Name                    string  `json:"name"`
	Tokens                  int64   `json:"tokens"`
	Events                  int64   `json:"events"`
	Sessions                int64   `json:"sessions"`
	Share                   float64 `json:"share"`
	CachedTokens            int64   `json:"cached_tokens,omitempty"`
	EligibleCacheTokens     int64   `json:"eligible_cache_tokens,omitempty"`
	CacheHitRate            float64 `json:"cache_hit_rate,omitempty"`
	HasCacheRate            bool    `json:"has_cache_rate,omitempty"`
	Cost                    float64 `json:"cost,omitempty"`
	PricedTokens            int64   `json:"priced_tokens,omitempty"`
	HasCost                 bool    `json:"has_cost,omitempty"`
	CacheSavings            float64 `json:"cache_savings,omitempty"`
	HasCacheSavings         bool    `json:"has_cache_savings,omitempty"`
	EffectiveCostPerMillion float64 `json:"effective_cost_per_million,omitempty"`
	HasEffectiveCost        bool    `json:"has_effective_cost,omitempty"`
}

// EffectiveRatePerMillion returns the breakdown row's estimated API cost per
// 1M priced tokens and whether any priced tokens exist in the row.
func (b AnalyticsBreakdown) EffectiveRatePerMillion() (float64, bool) {
	if !b.HasCost || b.PricedTokens <= 0 {
		return 0, false
	}
	return b.Cost * 1_000_000 / float64(b.PricedTokens), true
}

type AnalyticsShareSeries struct {
	Name   string  `json:"name"`
	Tokens int64   `json:"tokens"`
	Share  float64 `json:"share"`
}

type AnalyticsSharePoint struct {
	Date          string                 `json:"date"`
	Label         string                 `json:"label"`
	Tokens        int64                  `json:"tokens"`
	UnknownEvents int64                  `json:"unknown_events,omitempty"`
	Values        []AnalyticsShareSeries `json:"values"`
}

type AnalyticsSession struct {
	SessionID     string `json:"session_id,omitempty"`
	Timestamp     string `json:"timestamp"`
	Machine       string `json:"machine"`
	Provider      string `json:"provider"`
	Model         string `json:"model"`
	Tool          string `json:"tool"`
	Project       string `json:"project,omitempty"`
	Tokens        int64  `json:"tokens"`
	Events        int64  `json:"events"`
	UnknownEvents int64  `json:"unknown_events,omitempty"`
}

type AnalyticsFacets struct {
	Machines  []string `json:"machines"`
	Providers []string `json:"providers"`
	Models    []string `json:"models"`
	Tools     []string `json:"tools"`
	Projects  []string `json:"projects"`
}

type Analytics struct {
	LifetimeTokens int64                  `json:"lifetime_tokens"`
	Timezone       string                 `json:"timezone"`
	Filter         AnalyticsQuery         `json:"filter"`
	StartDate      string                 `json:"start_date"`
	EndDate        string                 `json:"end_date"`
	Bucket         string                 `json:"bucket"`
	Summary        AnalyticsSummary       `json:"summary"`
	Comparison     *AnalyticsComparison   `json:"comparison,omitempty"`
	Points         []AnalyticsPoint       `json:"points"`
	MaxTokens      int64                  `json:"max_tokens"`
	Breakdown      []AnalyticsBreakdown   `json:"breakdown"`
	ShareSeries    []AnalyticsShareSeries `json:"share_series"`
	SharePoints    []AnalyticsSharePoint  `json:"share_points"`
	Sessions       []AnalyticsSession     `json:"recent_sessions"`
	Facets         AnalyticsFacets        `json:"facets"`
}

// InsightDistribution is a privacy-safe aggregate bucket. Labels are local
// calendar labels (hour or weekday), never event timestamps.
type InsightDistribution struct {
	Label  string  `json:"label"`
	Tokens int64   `json:"tokens"`
	Events int64   `json:"events"`
	Share  float64 `json:"share"`
}

// InsightDataQuality describes which portions of an Insights window are
// directly supported by stored metadata. Unknown values remain unknown; they
// are never converted to zero for a conclusion.
type InsightDataQuality struct {
	KnownEvents   int64                    `json:"known_events"`
	UnknownEvents int64                    `json:"unknown_events"`
	KnownTokens   int64                    `json:"known_tokens"`
	EventCoverage float64                  `json:"event_coverage"`
	Confidence    string                   `json:"confidence"`
	Qualifier     string                   `json:"qualifier,omitempty"`
	Accuracy      map[usage.Accuracy]int64 `json:"accuracy,omitempty"`
}

// InsightCard is an evidence-backed, privacy-safe local summary of one
// aggregate signal. Evidence and Narrative intentionally contain no session
// identifiers or raw event timestamps. AnalyticsQuery keeps a canonical
// deep-linkable filter so a reader can inspect the underlying analytics view
// without exposing records; an outbound AI projection may redact labels too.
type InsightCard struct {
	ID             string             `json:"id"`
	Category       string             `json:"category"`
	Title          string             `json:"title"`
	Narrative      string             `json:"narrative"`
	Observation    string             `json:"observation,omitempty"`
	Evidence       string             `json:"evidence"`
	Basis          string             `json:"basis"`
	AnalyticsURL   string             `json:"analytics_url,omitempty"`
	AnalyticsQuery AnalyticsQuery     `json:"analytics_query"`
	DataQuality    InsightDataQuality `json:"data_quality"`
	Qualifiers     []string           `json:"qualifiers,omitempty"`
	PeakHour       string             `json:"peak_hour,omitempty"`
	PeakWeekday    string             `json:"peak_weekday,omitempty"`
}

// Insights is the deterministic data projection consumed by the future
// /insights page and by optional language-model summarizers. It contains only
// aggregates and canonical analytics metadata.
type Insights struct {
	Period      string                `json:"period"`
	Timezone    string                `json:"timezone"`
	Scope       AnalyticsQuery        `json:"scope"`
	Filter      AnalyticsQuery        `json:"filter"`
	StartDate   string                `json:"start_date"`
	EndDate     string                `json:"end_date"`
	DataQuality InsightDataQuality    `json:"data_quality"`
	Qualifiers  []string              `json:"qualifiers,omitempty"`
	Hourly      []InsightDistribution `json:"hourly,omitempty"`
	Weekdays    []InsightDistribution `json:"weekdays,omitempty"`
	PeakHour    string                `json:"peak_hour,omitempty"`
	PeakWeekday string                `json:"peak_weekday,omitempty"`
	Cards       []InsightCard         `json:"cards"`
	Forensics   *InsightsForensics    `json:"forensics,omitempty"`
}

// InsightsResult is retained as a descriptive alias for callers that prefer
// result-oriented naming.
type InsightsResult = Insights

func Open(path string, modelCatalog *catalog.Catalog, quotas ...quota.Quota) (*Store, error) {
	return OpenWithLocation(path, modelCatalog, time.UTC, quotas...)
}

// OpenWithLocation opens the store and uses location for all calendar
// bucketing. Event timestamps remain stored as UTC instants. Optional
// operator-defined usage quotas power the dashboard's quota panel.
func OpenWithLocation(path string, modelCatalog *catalog.Catalog, location *time.Location, quotas ...quota.Quota) (*Store, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("database path is required")
	}
	if location == nil {
		location = time.UTC
	}
	fileBacked := !strings.HasPrefix(path, ":") && !strings.HasPrefix(path, "file:")
	if fileBacked {
		absolute, err := filepath.Abs(path)
		if err != nil {
			return nil, fmt.Errorf("resolve database path: %w", err)
		}
		path = absolute
	}
	existing := false
	if fileBacked {
		if info, err := os.Stat(path); err == nil {
			existing = info.Size() > 0
		} else if !os.IsNotExist(err) {
			return nil, fmt.Errorf("inspect database: %w", err)
		}
		if directory := filepath.Dir(path); directory != "." {
			if err := os.MkdirAll(directory, 0o755); err != nil {
				return nil, fmt.Errorf("create database directory: %w", err)
			}
		}
	}
	var lock *databaseLock
	if fileBacked {
		var err error
		lock, err = acquireDatabaseLock(path)
		if err != nil {
			return nil, err
		}
	}
	var dsn string
	if fileBacked {
		dsn = sqliteFileDSN(path, false)
	} else {
		dsn = path
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		if lock != nil {
			_ = lock.Close()
		}
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if !fileBacked {
		for _, pragma := range []string{
			"PRAGMA busy_timeout = 5000",
			"PRAGMA synchronous = NORMAL",
			"PRAGMA cache_size = -64000",
			"PRAGMA temp_store = MEMORY",
			"PRAGMA mmap_size = 268435456",
		} {
			if _, err := db.Exec(pragma); err != nil {
				db.Close()
				if lock != nil {
					_ = lock.Close()
				}
				return nil, fmt.Errorf("configure database pragma (%s): %w", pragma, err)
			}
		}
	}
	if fileBacked {
		var journalMode string
		if err := db.QueryRow("PRAGMA journal_mode = WAL").Scan(&journalMode); err != nil {
			db.Close()
			if lock != nil {
				_ = lock.Close()
			}
			return nil, fmt.Errorf("enable database WAL mode: %w", err)
		}
		if !strings.EqualFold(journalMode, "wal") {
			db.Close()
			if lock != nil {
				_ = lock.Close()
			}
			return nil, fmt.Errorf("enable database WAL mode: got %q", journalMode)
		}
	}
	bgCtx, bgCancel := context.WithCancel(context.Background())
	store := &Store{
		db:       db,
		catalog:  modelCatalog,
		location: location,
		lock:     lock,
		quotas:   normalizeYAMLQuotas(quotas),
		bgCtx:    bgCtx,
		bgCancel: bgCancel,
	}
	if existing {
		version, err := schemaVersion(context.Background(), db)
		if err != nil {
			_ = store.Close()
			return nil, err
		}
		if version < databaseSchemaVersion {
			if err := backupBeforeMigration(context.Background(), db, path, version, databaseSchemaVersion, time.Now().UTC()); err != nil {
				_ = store.Close()
				return nil, err
			}
		}
	}
	if err := store.migrate(context.Background()); err != nil {
		_ = store.Close()
		return nil, err
	}
	if _, err := store.RepriceUnpricedEvents(context.Background()); err != nil {
		_ = store.Close()
		return nil, err
	}
	if fileBacked {
		readDB, err := sql.Open("sqlite", sqliteFileDSN(path, true))
		if err != nil {
			_ = store.Close()
			return nil, fmt.Errorf("open read-only database pool: %w", err)
		}
		readDB.SetMaxOpenConns(4)
		readDB.SetMaxIdleConns(4)
		store.readDB = readDB
		if err := readDB.PingContext(context.Background()); err != nil {
			_ = store.Close()
			return nil, fmt.Errorf("open read-only database pool: %w", err)
		}
	} else {
		store.readDB = db
	}
	return store, nil
}

func sqliteFileDSN(absPath string, readOnly bool) string {
	q := url.Values{}
	q.Add("_pragma", "busy_timeout(5000)")
	q.Add("_pragma", "synchronous(NORMAL)")
	q.Add("_pragma", "cache_size(-64000)")
	q.Add("_pragma", "temp_store(MEMORY)")
	q.Add("_pragma", "mmap_size(268435456)")
	if readOnly {
		q.Set("mode", "ro")
		q.Add("_pragma", "query_only(1)")
	}
	u := url.URL{
		Scheme:   "file",
		Path:     filepath.ToSlash(absPath),
		RawQuery: q.Encode(),
	}
	return u.String()
}

// SetReadObserverForTest reports each Analytics and session-list query, so tests
// can prove how many a page render runs. Set it before the store is read.
func (s *Store) SetReadObserverForTest(observe func(name string)) {
	s.readObserver = observe
}

func (s *Store) observeRead(name string) {
	if s.readObserver != nil {
		s.readObserver(name)
	}
}

func (s *Store) readHandle() *sql.DB {
	if s.readDB != nil {
		return s.readDB
	}
	return s.db
}

func (s *Store) backgroundContext() context.Context {
	if s.bgCtx != nil {
		return s.bgCtx
	}
	return context.Background()
}

func (s *Store) tryStartBackground() bool {
	s.bgMu.Lock()
	defer s.bgMu.Unlock()
	if s.bgClosed || s.bgCtx == nil {
		return false
	}
	s.bgWG.Add(1)
	return true
}

func (s *Store) Close() error {
	if s == nil {
		return nil
	}
	s.closeOnce.Do(func() {
		s.bgMu.Lock()
		s.bgClosed = true
		cancel := s.bgCancel
		s.bgMu.Unlock()
		if cancel != nil {
			cancel()
		}
		s.bgWG.Wait()

		var readErr error
		if s.readDB != nil && s.readDB != s.db {
			readErr = s.readDB.Close()
		}
		var writeErr error
		if s.db != nil {
			writeErr = s.db.Close()
		}
		s.closeErr = errors.Join(readErr, writeErr)
		if s.lock != nil {
			s.closeErr = errors.Join(s.closeErr, s.lock.Close())
		}
	})
	return s.closeErr
}

// Ready performs a small read-only query used by the HTTP readiness endpoint.
// It deliberately checks the SQLite connection rather than reporting that
// the process is alive while the database is unavailable.
func (s *Store) Ready(ctx context.Context) error {
	var result int
	if err := s.readHandle().QueryRowContext(ctx, `SELECT 1`).Scan(&result); err != nil {
		return err
	}
	if result != 1 {
		return errors.New("database readiness query returned an unexpected value")
	}
	return nil
}

func (s *Store) Timezone() string {
	return s.reportingLocation().String()
}

// Location returns the store's configured reporting timezone, defaulting to
// time.UTC when the store or location is nil.
func (s *Store) Location() *time.Location {
	return s.reportingLocation()
}

func (s *Store) reportingLocation() *time.Location {
	if s == nil || s.location == nil {
		return time.UTC
	}
	return s.location
}

func (s *Store) migrate(ctx context.Context) error {
	currentVersion, err := schemaVersion(ctx, s.db)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `
CREATE TABLE IF NOT EXISTS machines (
  id TEXT PRIMARY KEY,
  name TEXT NOT NULL,
  operating_system TEXT NOT NULL DEFAULT '',
  architecture TEXT NOT NULL DEFAULT '',
  agent_version TEXT NOT NULL DEFAULT '',
  detected_adapters TEXT NOT NULL DEFAULT '',
  source_count INTEGER NOT NULL DEFAULT 0,
  source_error_count INTEGER NOT NULL DEFAULT 0,
  first_seen_at TEXT NOT NULL,
  last_seen_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS machine_source_health (
  machine_id TEXT NOT NULL,
  adapter TEXT NOT NULL,
  source_hash TEXT NOT NULL,
  last_successful_sync TEXT NOT NULL DEFAULT '',
  last_error_class TEXT NOT NULL DEFAULT '',
  updated_at TEXT NOT NULL,
  PRIMARY KEY (machine_id, adapter, source_hash)
);
CREATE TABLE IF NOT EXISTS usage_events (
  event_id TEXT PRIMARY KEY,
  timestamp TEXT NOT NULL,
  machine_id TEXT NOT NULL,
  project TEXT NOT NULL DEFAULT '',
  account_key TEXT NOT NULL DEFAULT '',
  provider TEXT NOT NULL,
  raw_model TEXT NOT NULL,
  canonical_model TEXT NOT NULL DEFAULT '',
  tool TEXT NOT NULL,
  input_tokens INTEGER,
  output_tokens INTEGER,
  cache_read_tokens INTEGER,
  cache_write_tokens INTEGER,
  cache_write_1h_tokens INTEGER,
  reasoning_tokens INTEGER,
  total_tokens INTEGER,
  cost REAL,
  cost_estimated INTEGER NOT NULL DEFAULT 0,
  currency TEXT NOT NULL DEFAULT 'USD',
  session_id TEXT,
  duration_ms INTEGER,
  token_accuracy TEXT NOT NULL,
  adapter TEXT NOT NULL,
  adapter_version TEXT NOT NULL,
  user_turns INTEGER NOT NULL DEFAULT 0,
  tool_calls INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS codex_thread_totals (
  machine_id TEXT NOT NULL,
  session_id TEXT NOT NULL,
  source_total INTEGER NOT NULL,
  updated_at TEXT NOT NULL,
  PRIMARY KEY (machine_id, session_id)
);
CREATE INDEX IF NOT EXISTS idx_usage_events_timestamp ON usage_events(timestamp);
CREATE INDEX IF NOT EXISTS idx_usage_events_model ON usage_events(canonical_model, raw_model);
CREATE INDEX IF NOT EXISTS idx_usage_events_machine ON usage_events(machine_id);
CREATE INDEX IF NOT EXISTS idx_usage_events_total_tokens ON usage_events(total_tokens)
WHERE total_tokens IS NOT NULL;
CREATE TABLE IF NOT EXISTS display_aliases (
  kind TEXT NOT NULL CHECK (kind IN ('model', 'machine', 'account')),
  identity TEXT NOT NULL,
  alias TEXT NOT NULL,
  updated_at TEXT NOT NULL,
  PRIMARY KEY (kind, identity)
);
CREATE TABLE IF NOT EXISTS quotas (
  provider TEXT NOT NULL DEFAULT '' COLLATE NOCASE,
  model TEXT NOT NULL DEFAULT '' COLLATE NOCASE,
  label TEXT NOT NULL DEFAULT '',
  reset_day INTEGER NOT NULL CHECK (reset_day >= 1 AND reset_day <= 31),
  tokens_per_month INTEGER CHECK (tokens_per_month IS NULL OR tokens_per_month > 0),
  cost_per_month REAL CHECK (cost_per_month IS NULL OR cost_per_month > 0),
  updated_at TEXT NOT NULL,
  CHECK (tokens_per_month IS NOT NULL OR cost_per_month IS NOT NULL),
  PRIMARY KEY (provider, model)
);
CREATE TABLE IF NOT EXISTS insight_reports (
  id TEXT PRIMARY KEY,
  title TEXT NOT NULL,
  subtitle TEXT NOT NULL DEFAULT '',
  period TEXT NOT NULL DEFAULT '30d',
  scope_json TEXT NOT NULL DEFAULT '{}',
  generator TEXT NOT NULL DEFAULT 'agent',
  model TEXT NOT NULL DEFAULT '',
  summary TEXT NOT NULL DEFAULT '',
  report_json TEXT NOT NULL,
  pinned INTEGER NOT NULL DEFAULT 0,
  note TEXT NOT NULL DEFAULT '',
  created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_insight_reports_created ON insight_reports(created_at DESC, id DESC);
CREATE TABLE IF NOT EXISTS insight_saved_views (
  id TEXT PRIMARY KEY,
  name TEXT NOT NULL,
  view_mode TEXT NOT NULL DEFAULT 'live',
  period TEXT NOT NULL DEFAULT '30d',
  dimension TEXT NOT NULL DEFAULT 'projects',
  machine TEXT NOT NULL DEFAULT '',
  provider TEXT NOT NULL DEFAULT '',
  model TEXT NOT NULL DEFAULT '',
  tool TEXT NOT NULL DEFAULT '',
  report_id TEXT NOT NULL DEFAULT '',
  section_id TEXT NOT NULL DEFAULT '',
  created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_insight_saved_views_created ON insight_saved_views(created_at DESC, id DESC);
CREATE TABLE IF NOT EXISTS subscriptions (
  id TEXT PRIMARY KEY,
  label TEXT NOT NULL,
  provider TEXT NOT NULL COLLATE NOCASE,
  tool TEXT NOT NULL DEFAULT '' COLLATE NOCASE,
  machine_id TEXT NOT NULL DEFAULT '',
  account_label TEXT NOT NULL DEFAULT '',
  billing_mode TEXT NOT NULL DEFAULT 'subscription' CHECK (billing_mode IN ('subscription', 'trial', 'api', 'free', 'local')),
  monthly_usd REAL NOT NULL DEFAULT 0 CHECK (monthly_usd >= 0),
  five_hour_budget_usd REAL NOT NULL DEFAULT 0 CHECK (five_hour_budget_usd >= 0),
  weekly_budget_usd REAL NOT NULL DEFAULT 0 CHECK (weekly_budget_usd >= 0),
  weekly_budget_tokens INTEGER NOT NULL DEFAULT 0 CHECK (weekly_budget_tokens >= 0),
  weekly_window TEXT NOT NULL DEFAULT 'calendar' CHECK (weekly_window IN ('calendar', 'rolling')),
  monthly_budget_usd REAL NOT NULL DEFAULT 0 CHECK (monthly_budget_usd >= 0),
  billing_day INTEGER NOT NULL DEFAULT 1 CHECK (billing_day >= 1 AND billing_day <= 31),
  start_date TEXT NOT NULL,
  end_date TEXT NOT NULL DEFAULT '',
  notes TEXT NOT NULL DEFAULT '',
  updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_subscriptions_provider_dates ON subscriptions(provider, start_date, end_date);
CREATE TABLE IF NOT EXISTS promotions (
  id TEXT PRIMARY KEY,
  label TEXT NOT NULL,
  provider TEXT NOT NULL COLLATE NOCASE,
  start_at TEXT NOT NULL,
  end_at TEXT NOT NULL,
  usage_multiplier REAL NOT NULL DEFAULT 1 CHECK (usage_multiplier > 0),
  source_url TEXT NOT NULL DEFAULT '',
  notes TEXT NOT NULL DEFAULT '',
  updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_promotions_provider_dates ON promotions(provider, start_at, end_at);
CREATE TABLE IF NOT EXISTS detected_accounts (
  machine_id      TEXT NOT NULL,
  provider        TEXT NOT NULL,
  account_key     TEXT NOT NULL,
  tool            TEXT NOT NULL DEFAULT '',
  plan_name       TEXT NOT NULL DEFAULT '',
  plan_tier       TEXT NOT NULL DEFAULT '',
  billing_mode    TEXT NOT NULL DEFAULT '',
  suggested_usd   REAL NOT NULL DEFAULT 0,
  active_start    TEXT NOT NULL DEFAULT '',
  active_until    TEXT NOT NULL DEFAULT '',
  rate_limit_tier TEXT NOT NULL DEFAULT '',
  source          TEXT NOT NULL DEFAULT '',
  first_seen_at   TEXT NOT NULL,
  last_seen_at    TEXT NOT NULL,
  PRIMARY KEY (machine_id, provider, account_key)
);
CREATE INDEX IF NOT EXISTS idx_detected_accounts_key ON detected_accounts (provider, account_key);
CREATE TABLE IF NOT EXISTS rate_limit_samples (
  sample_id                TEXT PRIMARY KEY,
  observed_at              TEXT NOT NULL,
  machine_id               TEXT NOT NULL,
  provider                 TEXT NOT NULL,
  account_key              TEXT NOT NULL DEFAULT '',
  tool                     TEXT NOT NULL,
  model                    TEXT NOT NULL DEFAULT '',
  limit_id                 TEXT NOT NULL DEFAULT '',
  plan_type                TEXT NOT NULL DEFAULT '',
  primary_window_minutes   INTEGER NOT NULL DEFAULT 0,
  primary_used_percent     REAL,
  primary_resets_at        INTEGER,
  secondary_window_minutes INTEGER NOT NULL DEFAULT 0,
  secondary_used_percent   REAL,
  secondary_resets_at      INTEGER,
  is_hit                   INTEGER NOT NULL DEFAULT 0,
  hit_window               TEXT NOT NULL DEFAULT '',
  source                   TEXT NOT NULL DEFAULT '',
  data_confidence          TEXT NOT NULL DEFAULT 'exact',
  limit_amount             REAL,
  currency                 TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_rate_limit_samples_time ON rate_limit_samples (provider, observed_at);
CREATE INDEX IF NOT EXISTS idx_rate_limit_samples_resets ON rate_limit_samples (provider, limit_id, primary_resets_at);
CREATE TABLE IF NOT EXISTS app_settings (
  key TEXT PRIMARY KEY,
  value TEXT NOT NULL,
  updated_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS machine_tokens (
  id TEXT PRIMARY KEY,
  label TEXT NOT NULL DEFAULT '',
  machine_id TEXT NOT NULL DEFAULT '',
  token_hash TEXT NOT NULL,
  token_prefix TEXT NOT NULL DEFAULT '',
  created_at TEXT NOT NULL,
  last_used_at TEXT NOT NULL DEFAULT '',
  revoked_at TEXT NOT NULL DEFAULT ''
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_machine_tokens_hash ON machine_tokens(token_hash);
CREATE INDEX IF NOT EXISTS idx_machine_tokens_created ON machine_tokens(created_at DESC, id DESC);
`)
	if err != nil {
		return err
	}
	for _, column := range []struct {
		name       string
		definition string
	}{
		{name: "detected_adapters", definition: "TEXT NOT NULL DEFAULT ''"},
		{name: "source_count", definition: "INTEGER NOT NULL DEFAULT 0"},
		{name: "source_error_count", definition: "INTEGER NOT NULL DEFAULT 0"},
	} {
		exists, err := hasColumn(ctx, s.db, "machines", column.name)
		if err != nil {
			return err
		}
		if !exists {
			if _, err := s.db.ExecContext(ctx, `ALTER TABLE machines ADD COLUMN `+column.name+` `+column.definition); err != nil {
				return fmt.Errorf("add machines.%s: %w", column.name, err)
			}
		}
	}
	if currentVersion < databaseSchemaVersion {
		if _, err := s.db.ExecContext(ctx, `
DELETE FROM usage_events
WHERE adapter = 'codex'
  AND input_tokens IS NOT NULL
  AND output_tokens IS NOT NULL
  AND cache_read_tokens IS NOT NULL
  AND cache_write_tokens IS NOT NULL
  AND reasoning_tokens IS NOT NULL
  AND total_tokens IS NOT NULL
  AND rowid NOT IN (
    SELECT MIN(rowid)
    FROM usage_events
    WHERE adapter = 'codex'
      AND input_tokens IS NOT NULL
      AND output_tokens IS NOT NULL
      AND cache_read_tokens IS NOT NULL
      AND cache_write_tokens IS NOT NULL
      AND reasoning_tokens IS NOT NULL
      AND total_tokens IS NOT NULL
    GROUP BY machine_id, session_id, timestamp, provider, raw_model, tool,
      input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, reasoning_tokens, total_tokens
  )`); err != nil {
			return fmt.Errorf("deduplicate Codex usage: %w", err)
		}
	}
	if _, err := s.db.ExecContext(ctx, `
CREATE UNIQUE INDEX IF NOT EXISTS idx_usage_events_codex_usage
ON usage_events (
  machine_id, session_id, timestamp, provider, raw_model, tool,
  input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, reasoning_tokens, total_tokens
)
WHERE adapter = 'codex'
  AND input_tokens IS NOT NULL
  AND output_tokens IS NOT NULL
  AND cache_read_tokens IS NOT NULL
  AND cache_write_tokens IS NOT NULL
  AND reasoning_tokens IS NOT NULL
  AND total_tokens IS NOT NULL`); err != nil {
		return fmt.Errorf("create Codex usage deduplication index: %w", err)
	}
	hasProject, err := hasColumn(ctx, s.db, "usage_events", "project")
	if err != nil {
		return err
	}
	if !hasProject {
		_, err = s.db.ExecContext(ctx, `ALTER TABLE usage_events ADD COLUMN project TEXT NOT NULL DEFAULT ''`)
	}
	if err != nil {
		return err
	}
	for _, migration := range []struct {
		table      string
		column     string
		definition string
	}{
		{table: "usage_events", column: "account_key", definition: "TEXT NOT NULL DEFAULT ''"},
		{table: "insight_reports", column: "pinned", definition: "INTEGER NOT NULL DEFAULT 0"},
		{table: "insight_reports", column: "note", definition: "TEXT NOT NULL DEFAULT ''"},
	} {
		exists, err := hasColumn(ctx, s.db, migration.table, migration.column)
		if err != nil {
			return err
		}
		if !exists {
			if _, err := s.db.ExecContext(ctx, `ALTER TABLE `+migration.table+` ADD COLUMN `+migration.column+` `+migration.definition); err != nil {
				return fmt.Errorf("add %s.%s: %w", migration.table, migration.column, err)
			}
		}
	}
	if err := s.migrateDisplayAliasesV9(ctx); err != nil {
		return err
	}
	if err := s.migrateSubscriptionsV9(ctx); err != nil {
		return err
	}
	for _, migration := range []struct {
		table      string
		column     string
		definition string
	}{
		{table: "usage_events", column: "cache_write_1h_tokens", definition: "INTEGER"},
		{table: "usage_events", column: "user_turns", definition: "INTEGER NOT NULL DEFAULT 0"},
		{table: "usage_events", column: "tool_calls", definition: "INTEGER NOT NULL DEFAULT 0"},
		{table: "subscriptions", column: "five_hour_budget_usd", definition: "REAL NOT NULL DEFAULT 0"},
		{table: "subscriptions", column: "weekly_budget_usd", definition: "REAL NOT NULL DEFAULT 0"},
		{table: "subscriptions", column: "weekly_budget_tokens", definition: "INTEGER NOT NULL DEFAULT 0"},
		{table: "subscriptions", column: "weekly_window", definition: "TEXT NOT NULL DEFAULT 'calendar'"},
		{table: "subscriptions", column: "monthly_budget_usd", definition: "REAL NOT NULL DEFAULT 0"},
		{table: "rate_limit_samples", column: "data_confidence", definition: "TEXT NOT NULL DEFAULT 'exact'"},
		{table: "rate_limit_samples", column: "limit_amount", definition: "REAL"},
		{table: "rate_limit_samples", column: "currency", definition: "TEXT NOT NULL DEFAULT ''"},
	} {
		exists, err := hasColumn(ctx, s.db, migration.table, migration.column)
		if err != nil {
			return err
		}
		if !exists {
			if _, err := s.db.ExecContext(ctx, `ALTER TABLE `+migration.table+` ADD COLUMN `+migration.column+` `+migration.definition); err != nil {
				return fmt.Errorf("add %s.%s: %w", migration.table, migration.column, err)
			}
		}
	}
	if _, err := s.db.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS idx_insight_reports_pinned_created ON insight_reports(pinned DESC, created_at DESC, id DESC)`); err != nil {
		return err
	}
	// The covering aggregate indexes reference columns added by the
	// migrations above (notably project), so they are created last, after the
	// schema is final. On legacy databases that upgrade in place, the first
	// startup pays a one-time index build.
	if _, err := s.db.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS idx_usage_events_model_sessions ON usage_events(COALESCE(NULLIF(canonical_model, ''), raw_model), canonical_model, raw_model, machine_id, provider, tool, session_id, total_tokens, cost)`); err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS idx_usage_events_project_sessions ON usage_events(project, machine_id, provider, tool, session_id, total_tokens)`); err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS idx_usage_events_sessions_timestamp ON usage_events(timestamp DESC, session_id, machine_id, provider, tool)`); err != nil {
		return err
	}
	if currentVersion < databaseSchemaVersion {
		if _, err := s.db.ExecContext(ctx, `
DELETE FROM rate_limit_samples
WHERE source = 'codex-rollout'
  AND rowid NOT IN (
    SELECT COALESCE(
      MIN(CASE WHEN account_key != '' THEN rowid END),
      MIN(rowid)
    )
    FROM rate_limit_samples
    WHERE source = 'codex-rollout'
    GROUP BY machine_id, source, observed_at, limit_id, model, plan_type,
      primary_window_minutes, COALESCE(primary_used_percent, -1), COALESCE(primary_resets_at, -1),
      secondary_window_minutes, COALESCE(secondary_used_percent, -1), COALESCE(secondary_resets_at, -1),
      is_hit, hit_window
  )`); err != nil {
			return fmt.Errorf("deduplicate Codex rate-limit samples: %w", err)
		}
	}
	if _, err := s.db.ExecContext(ctx, `
CREATE UNIQUE INDEX IF NOT EXISTS idx_rate_limit_samples_codex_rollout_dedup
ON rate_limit_samples (
  machine_id, source, observed_at, limit_id, model, plan_type,
  primary_window_minutes, COALESCE(primary_used_percent, -1), COALESCE(primary_resets_at, -1),
  secondary_window_minutes, COALESCE(secondary_used_percent, -1), COALESCE(secondary_resets_at, -1),
  is_hit, hit_window
)
WHERE source = 'codex-rollout'`); err != nil {
		return fmt.Errorf("create Codex rate-limit deduplication index: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS idx_usage_events_session_id ON usage_events(session_id, timestamp)`); err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, fmt.Sprintf(`PRAGMA user_version = %d`, databaseSchemaVersion))
	return err
}

// RepriceUnpricedEvents fills in estimated costs for historical events whose
// cost is NULL when the current model catalog now publishes standard pricing
// for their model and the event carries component token counts. Existing costs
// and aggregate-only rows without component counts are never modified.
func (s *Store) RepriceUnpricedEvents(ctx context.Context) (int64, error) {
	if s == nil || s.catalog == nil || len(s.catalog.Models) == 0 {
		return 0, nil
	}
	seenNames := make(map[string]struct{})
	var names []string
	for id, model := range s.catalog.Models {
		if model.Pricing.Mode != "standard" || model.Pricing.InputPricePerMillion == nil || model.Pricing.OutputPricePerMillion == nil {
			continue
		}
		if _, ok := seenNames[id]; !ok {
			seenNames[id] = struct{}{}
			names = append(names, id)
		}
		for _, alias := range model.Aliases {
			if _, ok := seenNames[alias]; !ok {
				seenNames[alias] = struct{}{}
				names = append(names, alias)
			}
		}
	}
	if len(names) == 0 {
		return 0, nil
	}
	sort.Strings(names)
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(names)), ",")
	args := make([]any, 0, len(names)*2)
	for _, name := range names {
		args = append(args, name)
	}
	for _, name := range names {
		args = append(args, name)
	}

	rows, err := s.db.QueryContext(ctx, `SELECT event_id, raw_model, canonical_model,
input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, cache_write_1h_tokens
FROM usage_events
WHERE cost IS NULL
  AND (canonical_model IN (`+placeholders+`) OR raw_model IN (`+placeholders+`))
  AND (input_tokens IS NOT NULL OR output_tokens IS NOT NULL OR cache_read_tokens IS NOT NULL OR cache_write_tokens IS NOT NULL)`, args...)
	if err != nil {
		return 0, fmt.Errorf("query unpriced events: %w", err)
	}
	type pendingUpdate struct {
		eventID   string
		canonical string
		cost      float64
	}
	var updates []pendingUpdate
	for rows.Next() {
		var eventID, rawModel, canonicalModel string
		var input, output, cacheRead, cacheWrite, cacheWrite1h sql.NullInt64
		if err := rows.Scan(&eventID, &rawModel, &canonicalModel, &input, &output, &cacheRead, &cacheWrite, &cacheWrite1h); err != nil {
			rows.Close()
			return 0, err
		}
		lookup := canonicalModel
		if lookup == "" {
			lookup = rawModel
		}
		resolvedID, model, ok := s.catalog.Resolve(lookup)
		if !ok && canonicalModel != "" && rawModel != "" && rawModel != canonicalModel {
			resolvedID, model, ok = s.catalog.Resolve(rawModel)
		}
		if !ok {
			continue
		}
		est, ok := catalog.Estimate(usage.Event{
			InputTokens:        nullInt64(input),
			OutputTokens:       nullInt64(output),
			CacheReadTokens:    nullInt64(cacheRead),
			CacheWriteTokens:   nullInt64(cacheWrite),
			CacheWrite1hTokens: nullInt64(cacheWrite1h),
		}, model)
		if !ok || est == nil {
			continue
		}
		updates = append(updates, pendingUpdate{
			eventID:   eventID,
			canonical: resolvedID,
			cost:      *est,
		})
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	if len(updates) == 0 {
		return 0, nil
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.PrepareContext(ctx, `UPDATE usage_events
SET canonical_model = CASE WHEN canonical_model = '' THEN ? ELSE canonical_model END,
    cost = ?,
    cost_estimated = 1
WHERE event_id = ? AND cost IS NULL`)
	if err != nil {
		return 0, err
	}
	defer stmt.Close()

	var updated int64
	for _, u := range updates {
		res, err := stmt.ExecContext(ctx, u.canonical, u.cost, u.eventID)
		if err != nil {
			return 0, err
		}
		if n, err := res.RowsAffected(); err == nil {
			updated += n
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return updated, nil
}

func schemaVersion(ctx context.Context, db *sql.DB) (int, error) {
	var version int
	if err := db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err != nil {
		return 0, fmt.Errorf("read database schema version: %w", err)
	}
	return version, nil
}

func backupBeforeMigration(ctx context.Context, db *sql.DB, databasePath string, fromVersion, toVersion int, now time.Time) error {
	stats, err := verifyDatabase(ctx, db, databasePath)
	if err != nil {
		return fmt.Errorf("check database before migration: %w", err)
	}

	backupDir := filepath.Join(filepath.Dir(databasePath), "backups")
	if err := os.MkdirAll(backupDir, 0o700); err != nil {
		return fmt.Errorf("create backup directory: %w", err)
	}
	base := strings.TrimSuffix(filepath.Base(databasePath), filepath.Ext(databasePath))
	tempPath, err := temporaryStagingPath(backupDir, base, "migration", now)
	if err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx, `VACUUM INTO ?`, tempPath); err != nil {
		_ = os.Remove(tempPath)
		return fmt.Errorf("back up database before migration: %w", err)
	}
	verified, err := VerifyBackup(ctx, tempPath)
	if err != nil {
		_ = os.Remove(tempPath)
		return fmt.Errorf("verify migration backup: %w", err)
	}
	if verified.EventCount != stats.EventCount || verified.LifetimeTokens != stats.LifetimeTokens {
		_ = os.Remove(tempPath)
		return fmt.Errorf("migration backup differs from source: events %d/%d, tokens %d/%d", verified.EventCount, stats.EventCount, verified.LifetimeTokens, stats.LifetimeTokens)
	}
	if err := ctx.Err(); err != nil {
		_ = os.Remove(tempPath)
		return fmt.Errorf("verify migration backup: %w", err)
	}
	name := fmt.Sprintf("%s-v%d-before-v%d-%s.db", base, fromVersion, toVersion, now.UTC().Format("20060102T150405.000000000Z"))
	backupPath := filepath.Join(backupDir, name)
	if err := os.Rename(tempPath, backupPath); err != nil {
		_ = os.Remove(tempPath)
		return fmt.Errorf("install migration backup: %w", err)
	}
	if err := pruneBackups(backupDir, base+"-", backupRetention); err != nil {
		return fmt.Errorf("prune database backups: %w", err)
	}
	return nil
}

func pruneBackups(directory, prefix string, keep int) error {
	entries, err := os.ReadDir(directory)
	if err != nil {
		return err
	}
	var names []string
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasPrefix(entry.Name(), prefix) && strings.HasSuffix(entry.Name(), ".db") {
			names = append(names, entry.Name())
		}
	}
	sort.Strings(names)
	for _, name := range names[:max(0, len(names)-keep)] {
		if err := os.Remove(filepath.Join(directory, name)); err != nil {
			return err
		}
	}
	return nil
}

func hasColumn(ctx context.Context, db *sql.DB, table, column string) (bool, error) {
	rows, err := db.QueryContext(ctx, `PRAGMA table_info(`+table+`)`)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var cid, notNull, primaryKey int
		var name, kind string
		var defaultValue any
		if err := rows.Scan(&cid, &name, &kind, &notNull, &defaultValue, &primaryKey); err != nil {
			return false, err
		}
		if name == column {
			return true, nil
		}
	}
	return false, rows.Err()
}

func (s *Store) tableCreateSQL(ctx context.Context, table string) (string, error) {
	var createSQL sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT sql FROM sqlite_master WHERE type = 'table' AND name = ?`, table).Scan(&createSQL)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return createSQL.String, nil
}

// migrateDisplayAliasesV9 widens the display_aliases.kind CHECK constraint to
// permit 'account' aliases on databases upgraded from schema <= v8.
func (s *Store) migrateDisplayAliasesV9(ctx context.Context) error {
	createSQL, err := s.tableCreateSQL(ctx, "display_aliases")
	if err != nil {
		return fmt.Errorf("inspect display_aliases schema: %w", err)
	}
	if createSQL == "" || strings.Contains(createSQL, "'account'") {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin display_aliases v9 migration: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, stmt := range []string{
		`CREATE TABLE display_aliases_v9 (
  kind TEXT NOT NULL CHECK (kind IN ('model', 'machine', 'account')),
  identity TEXT NOT NULL,
  alias TEXT NOT NULL,
  updated_at TEXT NOT NULL,
  PRIMARY KEY (kind, identity)
)`,
		`INSERT INTO display_aliases_v9 (kind, identity, alias, updated_at)
SELECT kind, identity, alias, updated_at FROM display_aliases`,
		`DROP TABLE display_aliases`,
		`ALTER TABLE display_aliases_v9 RENAME TO display_aliases`,
	} {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("migrate display_aliases to v9: %w", err)
		}
	}
	return tx.Commit()
}

// migrateSubscriptionsV9 widens the subscriptions.billing_mode CHECK
// constraint to permit 'trial' and 'local' modes on databases upgraded from
// schema <= v8.
func (s *Store) migrateSubscriptionsV9(ctx context.Context) error {
	createSQL, err := s.tableCreateSQL(ctx, "subscriptions")
	if err != nil {
		return fmt.Errorf("inspect subscriptions schema: %w", err)
	}
	if createSQL == "" || (strings.Contains(createSQL, "'trial'") && strings.Contains(createSQL, "'local'")) {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin subscriptions v9 migration: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, stmt := range []string{
		`CREATE TABLE subscriptions_v9 (
  id TEXT PRIMARY KEY,
  label TEXT NOT NULL,
  provider TEXT NOT NULL COLLATE NOCASE,
  tool TEXT NOT NULL DEFAULT '' COLLATE NOCASE,
  machine_id TEXT NOT NULL DEFAULT '',
  account_label TEXT NOT NULL DEFAULT '',
  billing_mode TEXT NOT NULL DEFAULT 'subscription' CHECK (billing_mode IN ('subscription', 'trial', 'api', 'free', 'local')),
  monthly_usd REAL NOT NULL DEFAULT 0 CHECK (monthly_usd >= 0),
  weekly_budget_usd REAL NOT NULL DEFAULT 0 CHECK (weekly_budget_usd >= 0),
  weekly_budget_tokens INTEGER NOT NULL DEFAULT 0 CHECK (weekly_budget_tokens >= 0),
  billing_day INTEGER NOT NULL DEFAULT 1 CHECK (billing_day >= 1 AND billing_day <= 31),
  start_date TEXT NOT NULL,
  end_date TEXT NOT NULL DEFAULT '',
  notes TEXT NOT NULL DEFAULT '',
  updated_at TEXT NOT NULL
)`,
		`INSERT INTO subscriptions_v9 (
  id, label, provider, tool, machine_id, account_label, billing_mode,
  monthly_usd, billing_day, start_date, end_date, notes, updated_at
) SELECT
  id, label, provider, tool, machine_id, account_label, billing_mode,
  monthly_usd, billing_day, start_date, end_date, notes, updated_at
FROM subscriptions`,
		`DROP TABLE subscriptions`,
		`ALTER TABLE subscriptions_v9 RENAME TO subscriptions`,
		`CREATE INDEX IF NOT EXISTS idx_subscriptions_provider_dates ON subscriptions(provider, start_date, end_date)`,
	} {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("migrate subscriptions to v9: %w", err)
		}
	}
	return tx.Commit()
}

func (s *Store) Ingest(ctx context.Context, events []usage.Event) (IngestResult, error) {
	before, err := s.LifetimeTokens(ctx)
	if err != nil {
		return IngestResult{}, err
	}
	result := IngestResult{PreviousTotal: before, PreviousStage: evolution.Stage(before)}
	facetsGen := s.currentFacetsGeneration()
	observedGen := s.currentObservedGeneration()
	recentGen := s.currentRecentGeneration()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return result, err
	}
	defer tx.Rollback()

	var (
		facetsNeedInvalidate   bool
		observedNeedInvalidate bool
		addedMachines          map[string]struct{}
		addedProviders         map[string]struct{}
		addedModels            map[string]struct{}
		addedTools             map[string]struct{}
		addedProjects          map[string]struct{}
		addedObserved          []observedUsageDelta
		addedRecent            []recentDimDelta
	)
	addFacet := func(dst *map[string]struct{}, val string) {
		if val == "" {
			return
		}
		if *dst == nil {
			*dst = make(map[string]struct{})
		}
		(*dst)[val] = struct{}{}
	}

	for index, event := range events {
		// Normalize project labels before validation and persistence so local
		// ingestion never stores a filesystem path. The API rejects paths before
		// this point; this also protects direct import callers.
		event.Project = usage.NormalizeProject(event.Project)
		if err := event.Validate(); err != nil {
			result.Rejected++
			result.Errors = append(result.Errors, fmt.Sprintf("event %d: %v", index+1, err))
			continue
		}
		codexThreadSnapshot := isAggregateCodexEvent(event) && event.SessionID != "" && event.TotalTokens != nil
		if codexThreadSnapshot {
			if err := upsertCodexThreadTotal(ctx, tx, event.MachineID, event.SessionID, *event.TotalTokens); err != nil {
				return result, err
			}
			detailed, err := codexDetailedTotal(ctx, tx, event.MachineID, event.SessionID)
			if err != nil {
				return result, err
			}
			residual := max(*event.TotalTokens-detailed, 0)
			if residual == 0 {
				// Detailed rollout events cover the whole thread. Drop the
				// aggregate row so it cannot appear as a zero-token session.
				res, err := tx.ExecContext(ctx, `DELETE FROM usage_events WHERE event_id = ?`, event.EventID)
				if err != nil {
					return result, err
				}
				if deleted, err := res.RowsAffected(); err == nil && deleted > 0 {
					facetsNeedInvalidate = true
				}
				result.Duplicates++
				continue
			}
			// Keep only the part of the thread total not covered by detailed
			// rollout events. The agent re-sends thread snapshots every pass so
			// this row stays in step as detailed events stream in.
			event.TotalTokens = usage.Int64(residual)
		}
		if event.Source.Adapter == "antigravity" && strings.HasPrefix(event.SessionID, "sha256:") && event.CacheReadTokens != nil && event.TotalTokens != nil {
			// Upgraded Antigravity events (v0.3.0+) include cache_read_tokens
			// and hash the session path. Remove any superseded pre-hash UUID
			// row recorded at the exact same instant so backfilling historical
			// conversations cannot double-count them.
			res, err := tx.ExecContext(ctx, `DELETE FROM usage_events
WHERE machine_id = ? AND adapter = 'antigravity' AND timestamp = ?
AND session_id IS NOT NULL AND session_id NOT LIKE 'sha256:%'
AND cache_read_tokens IS NULL`, event.MachineID, event.Timestamp.UTC().Format("2006-01-02T15:04:05.999999999Z07:00"))
			if err != nil {
				return result, err
			}
			if deleted, err := res.RowsAffected(); err == nil && deleted > 0 {
				facetsNeedInvalidate = true
			}
		}
		canonicalModel := event.CanonicalModel
		var estimatedCost *float64
		if canonicalModel == "" && s.catalog != nil {
			if id, model, ok := s.catalog.Resolve(event.Model); ok {
				canonicalModel = id
				if event.Cost == nil {
					estimatedCost, _ = catalog.Estimate(event, model)
				}
			}
		}
		effectiveModel := canonicalModel
		if effectiveModel == "" {
			effectiveModel = event.Model
		}
		cost := event.Cost
		costEstimated := 0
		if event.CostEstimated {
			costEstimated = 1
		}
		if cost == nil && estimatedCost != nil {
			cost = estimatedCost
			costEstimated = 1
		}
		if err := upsertMachine(ctx, tx, event); err != nil {
			return result, err
		}
		args := usageEventArgs(event, canonicalModel, cost, costEstimated)
		res, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO usage_events (
event_id, timestamp, machine_id, project, account_key, provider, raw_model, canonical_model, tool,
input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, cache_write_1h_tokens, reasoning_tokens,
total_tokens, cost, cost_estimated, currency, session_id, duration_ms, token_accuracy,
adapter, adapter_version, user_turns, tool_calls
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			args...,
		)
		if err != nil {
			return result, err
		}
		rows, err := res.RowsAffected()
		if err != nil {
			return result, err
		}
		if rows == 0 {
			// Some local providers expose a mutable aggregate per session rather
			// than append-only records. Keep the deterministic event ID stable and
			// refresh the snapshot so periodic scans do not double-count it.
			updated, facetsChanged, err := refreshUsageEvent(ctx, tx, event, effectiveModel, args)
			if err != nil {
				return result, err
			}
			if !updated {
				return result, fmt.Errorf("usage event %q was ignored without a matching stored row", event.EventID)
			}
			if facetsChanged {
				facetsNeedInvalidate = true
			}
			observedNeedInvalidate = true
			result.Duplicates++
		} else {
			result.Accepted++
			addFacet(&addedMachines, event.MachineID)
			addFacet(&addedProviders, event.Provider)
			addFacet(&addedModels, effectiveModel)
			addFacet(&addedTools, event.Tool)
			addFacet(&addedProjects, event.Project)
			addedRecent = append(addedRecent, recentDimDelta{
				model:     effectiveModel,
				machineID: event.MachineID,
				timestamp: event.Timestamp.UTC(),
			})
			if strings.TrimSpace(event.AccountKey) != "" {
				addedObserved = append(addedObserved, observedUsageDelta{
					accountKey: strings.TrimSpace(event.AccountKey),
					provider:   event.Provider,
					machineID:  event.MachineID,
					tokens:     event.TotalTokens,
					timestamp:  event.Timestamp.UTC().Format(time.RFC3339Nano),
				})
			}
		}
		if event.Source.Adapter == "codex" && event.SessionID != "" && !isAggregateCodexEvent(event) {
			changed, err := refreshCodexResidual(ctx, tx, event.MachineID, event.SessionID)
			if err != nil {
				return result, err
			}
			if changed {
				facetsNeedInvalidate = true
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return result, err
	}
	if facetsNeedInvalidate {
		s.invalidateFacetsCache()
		s.invalidateObservedCache()
		s.invalidateRecentCache()
	} else {
		if result.Accepted > 0 {
			s.mergeFacetsCache(facetsGen, addedMachines, addedProviders, addedModels, addedTools, addedProjects)
			s.mergeRecentCache(recentGen, addedRecent)
		}
		if observedNeedInvalidate {
			s.invalidateObservedCache()
		} else if len(addedObserved) > 0 {
			s.mergeObservedCache(observedGen, addedObserved)
		}
	}
	if result.Accepted > 0 || result.Duplicates > 0 || facetsNeedInvalidate {
		s.invalidateQuotaCache()
	}
	after, err := s.LifetimeTokens(ctx)
	if err != nil {
		return result, err
	}
	result.CurrentTotal = after
	result.CurrentStage = evolution.Stage(after)
	result.Evolved = result.CurrentStage > result.PreviousStage
	return result, nil
}

func extractMetadataInt(meta map[string]any, key string, maxVal int64) int64 {
	if len(meta) == 0 || maxVal <= 0 {
		return 0
	}
	raw, ok := meta[key]
	if !ok || raw == nil {
		return 0
	}
	clamp := func(n int64) int64 {
		if n <= 0 {
			return 0
		}
		if n > maxVal {
			return maxVal
		}
		return n
	}
	fromFloat := func(f float64) int64 {
		if math.IsNaN(f) || math.IsInf(f, 0) || f <= 0 || math.Trunc(f) != f {
			return 0
		}
		if f >= float64(maxVal) {
			return maxVal
		}
		return clamp(int64(f))
	}
	switch v := raw.(type) {
	case int:
		return clamp(int64(v))
	case int64:
		return clamp(v)
	case float64:
		return fromFloat(v)
	case json.Number:
		if n, err := v.Int64(); err == nil {
			return clamp(n)
		}
		if f, err := v.Float64(); err == nil {
			return fromFloat(f)
		}
		return 0
	default:
		return 0
	}
}

// usageEventAccountArg is the index of account_key in usageEventArgs.
const usageEventAccountArg = 4

func usageEventArgs(event usage.Event, canonicalModel string, cost *float64, costEstimated int) []any {
	userTurns := extractMetadataInt(event.Metadata, "tokemon_user_turns", 100000)
	toolCalls := extractMetadataInt(event.Metadata, "tokemon_tool_calls", 100000)
	return []any{
		event.EventID, event.Timestamp.UTC().Format("2006-01-02T15:04:05.999999999Z07:00"), event.MachineID,
		usage.NormalizeProject(event.Project), strings.TrimSpace(event.AccountKey), event.Provider, event.Model, canonicalModel, event.Tool,
		ptrValue(event.InputTokens), ptrValue(event.OutputTokens), ptrValue(event.CacheReadTokens), ptrValue(event.CacheWriteTokens), ptrValue(event.CacheWrite1hTokens), ptrValue(event.ReasoningTokens),
		ptrValue(event.TotalTokens), cost, costEstimated, currency(event.Currency), nullString(event.SessionID), ptrValue(event.DurationMS),
		string(event.TokenAccuracy), event.Source.Adapter, event.Source.AdapterVersion,
		userTurns, toolCalls,
	}
}

func refreshUsageEvent(ctx context.Context, tx *sql.Tx, event usage.Event, effectiveModel string, args []any) (bool, bool, error) {
	var oldMachine, oldProvider, oldModel, oldTool, oldProject, oldAccount string
	err := tx.QueryRowContext(ctx, `SELECT machine_id, provider, COALESCE(NULLIF(canonical_model, ''), raw_model), tool, project, account_key FROM usage_events WHERE event_id = ?`, event.EventID).
		Scan(&oldMachine, &oldProvider, &oldModel, &oldTool, &oldProject, &oldAccount)
	haveOld := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, false, err
	}

	updateArgs := append(slices.Clone(args), event.EventID)
	if event.Source.Adapter == "claude-code" && oldAccount != "" {
		// Claude transcripts do not name the account, so agents report the one
		// signed in now. When they re-read old logs, keep the account recorded
		// at the time.
		updateArgs[usageEventAccountArg] = oldAccount
	}
	res, err := tx.ExecContext(ctx, `UPDATE OR IGNORE usage_events SET
event_id=?, timestamp=?, machine_id=?, project=?, account_key=?, provider=?, raw_model=?, canonical_model=?, tool=?,
input_tokens=?, output_tokens=?, cache_read_tokens=?, cache_write_tokens=?, cache_write_1h_tokens=?, reasoning_tokens=?,
total_tokens=?, cost=?, cost_estimated=?, currency=?, session_id=?, duration_ms=?, token_accuracy=?,
adapter=?, adapter_version=?, user_turns=MAX(user_turns, ?), tool_calls=MAX(tool_calls, ?)
WHERE event_id=?`, updateArgs...)
	if err != nil {
		return false, false, err
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return false, false, err
	}
	if rows > 0 {
		facetsChanged := !haveOld || oldMachine != event.MachineID || oldProvider != event.Provider || oldModel != effectiveModel || oldTool != event.Tool || oldProject != event.Project
		return true, facetsChanged, nil
	}

	if !isDetailedCodexEvent(event) {
		var exists bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM usage_events WHERE event_id = ?)`, event.EventID).Scan(&exists); err != nil {
			return false, false, err
		}
		return exists, false, nil
	}

	duplicateID, found, err := findDetailedCodexDuplicate(ctx, tx, event)
	if err != nil {
		return false, false, err
	}
	if !found {
		var exists bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM usage_events WHERE event_id = ?)`, event.EventID).Scan(&exists); err != nil {
			return false, false, err
		}
		return exists, false, nil
	}
	if duplicateID == event.EventID {
		return true, false, nil
	}

	// A corrected event may have the same dedup dimensions as another row while
	// its old event ID still occupies the row being refreshed. Keep one canonical
	// row and migrate the dedup winner to the incoming event ID.
	if _, err := tx.ExecContext(ctx, `DELETE FROM usage_events WHERE event_id = ?`, event.EventID); err != nil {
		return false, false, err
	}
	updateArgs = append(slices.Clone(args), duplicateID)
	res, err = tx.ExecContext(ctx, `UPDATE usage_events SET
event_id=?, timestamp=?, machine_id=?, project=?, account_key=?, provider=?, raw_model=?, canonical_model=?, tool=?,
input_tokens=?, output_tokens=?, cache_read_tokens=?, cache_write_tokens=?, cache_write_1h_tokens=?, reasoning_tokens=?,
total_tokens=?, cost=?, cost_estimated=?, currency=?, session_id=?, duration_ms=?, token_accuracy=?,
adapter=?, adapter_version=?, user_turns=MAX(user_turns, ?), tool_calls=MAX(tool_calls, ?)
WHERE event_id=?`, updateArgs...)
	if err != nil {
		return false, true, err
	}
	rows, err = res.RowsAffected()
	return rows > 0, true, err
}

func isDetailedCodexEvent(event usage.Event) bool {
	return event.Source.Adapter == "codex" && event.InputTokens != nil && event.OutputTokens != nil &&
		event.CacheReadTokens != nil && event.CacheWriteTokens != nil && event.ReasoningTokens != nil && event.TotalTokens != nil
}

func findDetailedCodexDuplicate(ctx context.Context, tx *sql.Tx, event usage.Event) (string, bool, error) {
	var eventID string
	err := tx.QueryRowContext(ctx, `SELECT event_id FROM usage_events
WHERE adapter = 'codex' AND machine_id = ? AND session_id IS ? AND timestamp = ?
AND provider = ? AND raw_model = ? AND tool = ?
AND input_tokens IS ? AND output_tokens IS ? AND cache_read_tokens IS ?
AND cache_write_tokens IS ? AND reasoning_tokens IS ? AND total_tokens IS ?
LIMIT 1`,
		event.MachineID, nullString(event.SessionID), event.Timestamp.UTC().Format("2006-01-02T15:04:05.999999999Z07:00"),
		event.Provider, event.Model, event.Tool,
		ptrValue(event.InputTokens), ptrValue(event.OutputTokens), ptrValue(event.CacheReadTokens),
		ptrValue(event.CacheWriteTokens), ptrValue(event.ReasoningTokens), ptrValue(event.TotalTokens),
	).Scan(&eventID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return eventID, true, nil
}

func isAggregateCodexEvent(event usage.Event) bool {
	return event.Source.Adapter == "codex" &&
		event.InputTokens == nil && event.OutputTokens == nil &&
		event.CacheReadTokens == nil && event.CacheWriteTokens == nil
}

// upsertCodexThreadTotal remembers the source-of-truth total Codex reports for
// a thread. Detailed rollout events may not cover the whole thread (archived
// or deleted rollouts), so the aggregate row is kept as the residual:
// source_total - sum(detailed event totals).
func upsertCodexThreadTotal(ctx context.Context, tx *sql.Tx, machineID, sessionID string, total int64) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO codex_thread_totals (machine_id, session_id, source_total, updated_at)
VALUES (?, ?, ?, ?)
ON CONFLICT(machine_id, session_id) DO UPDATE SET
    source_total = excluded.source_total,
    updated_at = excluded.updated_at`,
		machineID, sessionID, total, time.Now().UTC().Format(time.RFC3339Nano))
	if err != nil {
		return fmt.Errorf("record Codex thread total: %w", err)
	}
	return nil
}

func codexDetailedTotal(ctx context.Context, tx *sql.Tx, machineID, sessionID string) (int64, error) {
	var total int64
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(COALESCE(total_tokens, 0)), 0)
FROM usage_events
WHERE machine_id = ? AND session_id = ? AND `+codexDetailedRows,
		machineID, sessionID).Scan(&total)
	if err != nil {
		return 0, fmt.Errorf("sum Codex detailed events: %w", err)
	}
	return total, nil
}

// refreshCodexResidual keeps the aggregate row equal to the part of the
// thread total that detailed rollout events do not account for.
func refreshCodexResidual(ctx context.Context, tx *sql.Tx, machineID, sessionID string) (bool, error) {
	var sourceTotal int64
	err := tx.QueryRowContext(ctx, `SELECT source_total FROM codex_thread_totals WHERE machine_id = ? AND session_id = ?`,
		machineID, sessionID).Scan(&sourceTotal)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read Codex thread total: %w", err)
	}
	detailed, err := codexDetailedTotal(ctx, tx, machineID, sessionID)
	if err != nil {
		return false, err
	}
	residual := max(sourceTotal-detailed, 0)
	if residual == 0 {
		res, err := tx.ExecContext(ctx, `DELETE FROM usage_events
WHERE machine_id = ? AND session_id = ? AND `+codexAggregateRows+`
AND reasoning_tokens IS NULL`, machineID, sessionID)
		if err != nil {
			return false, fmt.Errorf("drop Codex residual: %w", err)
		}
		deleted, err := res.RowsAffected()
		return deleted > 0, err
	}
	res, err := tx.ExecContext(ctx, `UPDATE usage_events SET total_tokens = ?
WHERE machine_id = ? AND session_id = ? AND `+codexAggregateRows+`
AND reasoning_tokens IS NULL`, residual, machineID, sessionID)
	if err != nil {
		return false, fmt.Errorf("refresh Codex residual: %w", err)
	}
	updated, err := res.RowsAffected()
	return updated > 0, err
}

func upsertMachine(ctx context.Context, tx *sql.Tx, event usage.Event) error {
	now := event.Timestamp.UTC().Format("2006-01-02T15:04:05.999999999Z07:00")
	_, err := tx.ExecContext(ctx, `INSERT INTO machines (id, name, first_seen_at, last_seen_at)
VALUES (?, ?, ?, ?)
ON CONFLICT(id) DO UPDATE SET
    name = excluded.name,
    last_seen_at = CASE WHEN excluded.last_seen_at > machines.last_seen_at THEN excluded.last_seen_at ELSE machines.last_seen_at END`, event.MachineID, event.MachineID, now, now)
	return err
}

func (s *Store) RecordHeartbeat(ctx context.Context, heartbeat AgentHeartbeat) error {
	if strings.TrimSpace(heartbeat.MachineID) == "" {
		return errors.New("machine ID is required")
	}
	if heartbeat.SourceCount < 0 || heartbeat.SourceErrorCount < 0 {
		return errors.New("heartbeat source counts cannot be negative")
	}
	for _, source := range heartbeat.Sources {
		if strings.TrimSpace(source.Adapter) == "" || strings.TrimSpace(source.SourceHash) == "" {
			return errors.New("heartbeat source health requires adapter and source hash")
		}
	}
	now := time.Now().UTC().Format("2006-01-02T15:04:05.999999999Z07:00")
	adapters := strings.Join(normalizeAdapterIDs(heartbeat.Adapters), ",")
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin heartbeat transaction: %w", err)
	}
	rollback := func(commitErr error) error {
		_ = tx.Rollback()
		return commitErr
	}
	if _, err := tx.ExecContext(ctx, `
INSERT INTO machines (
    id, name, operating_system, architecture, agent_version,
    detected_adapters, source_count, source_error_count, first_seen_at, last_seen_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(id) DO UPDATE SET
    name = excluded.name,
    operating_system = CASE WHEN excluded.operating_system <> '' THEN excluded.operating_system ELSE machines.operating_system END,
    architecture = CASE WHEN excluded.architecture <> '' THEN excluded.architecture ELSE machines.architecture END,
    agent_version = CASE WHEN excluded.agent_version <> '' THEN excluded.agent_version ELSE machines.agent_version END,
    detected_adapters = excluded.detected_adapters,
    source_count = excluded.source_count,
    source_error_count = excluded.source_error_count,
    last_seen_at = excluded.last_seen_at`,
		heartbeat.MachineID, heartbeat.MachineID, heartbeat.OperatingSystem, heartbeat.Architecture,
		heartbeat.AgentVersion, adapters, heartbeat.SourceCount, heartbeat.SourceErrorCount, now, now); err != nil {
		return rollback(fmt.Errorf("record heartbeat: %w", err))
	}
	// A health-aware agent's source list is authoritative: replace the
	// machine's rows every heartbeat. A nil slice means an older agent
	// without the field — its previously reported rows stay untouched so the
	// per-source view degrades to stale/unknown instead of vanishing.
	if heartbeat.Sources != nil {
		if _, err := tx.ExecContext(ctx, `DELETE FROM machine_source_health WHERE machine_id = ?`, heartbeat.MachineID); err != nil {
			return rollback(fmt.Errorf("clear source health: %w", err))
		}
		for _, source := range heartbeat.Sources {
			var syncedAt string
			if source.LastSuccessfulSync != nil {
				syncedAt = source.LastSuccessfulSync.UTC().Format(time.RFC3339Nano)
			}
			if _, err := tx.ExecContext(ctx, `
INSERT INTO machine_source_health (
    machine_id, adapter, source_hash, last_successful_sync, last_error_class, updated_at
) VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT(machine_id, adapter, source_hash) DO UPDATE SET
    last_successful_sync = excluded.last_successful_sync,
    last_error_class = excluded.last_error_class,
    updated_at = excluded.updated_at`,
				heartbeat.MachineID, source.Adapter, source.SourceHash, syncedAt, source.LastErrorClass, now); err != nil {
				return rollback(fmt.Errorf("record source health: %w", err))
			}
		}
	}
	return tx.Commit()
}

func (s *Store) Machines(ctx context.Context) ([]MachineInfo, error) {
	return s.MachinesAt(ctx, time.Now())
}

// StaleAgents counts enrolled machines whose latest heartbeat is older than
// cutoff. The count is derived from SQLite so it remains deterministic across
// process restarts and does not require a second state store.
func (s *Store) StaleAgents(ctx context.Context, cutoff time.Time) (int, error) {
	var count int
	err := s.readHandle().QueryRowContext(ctx, `SELECT COUNT(*) FROM machines WHERE last_seen_at < ?`, cutoff.UTC().Format("2006-01-02T15:04:05.999999999Z07:00")).Scan(&count)
	return count, err
}

func normalizeAdapterIDs(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	result := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		result = append(result, value)
	}
	sort.Strings(result)
	return result
}

func splitAdapterIDs(value string) []string {
	if strings.TrimSpace(value) == "" {
		return []string{}
	}
	return normalizeAdapterIDs(strings.Split(value, ","))
}

func ptrValue(value *int64) any {
	if value == nil {
		return nil
	}
	return *value
}

func nullString(value string) any {
	if value == "" {
		return nil
	}
	return value
}

func currency(value string) string {
	if value == "" {
		return "USD"
	}
	return value
}

// lifetimeTokensQuery must stay covered by idx_usage_events_total_tokens; both
// ingest calls and every evolution recompute scan the whole history otherwise.
const lifetimeTokensQuery = `SELECT COALESCE(SUM(total_tokens), 0) FROM usage_events WHERE total_tokens IS NOT NULL`

func (s *Store) LifetimeTokens(ctx context.Context) (int64, error) {
	var total sql.NullInt64
	err := s.readHandle().QueryRowContext(ctx, lifetimeTokensQuery).Scan(&total)
	return total.Int64, err
}

const tokenCompositionColumns = `
COALESCE(SUM(COALESCE(input_tokens, 0) + COALESCE(cache_read_tokens, 0) + COALESCE(cache_write_tokens, 0)), 0),
COALESCE(SUM(input_tokens), 0),
COALESCE(SUM(COALESCE(cache_read_tokens, 0) + COALESCE(cache_write_tokens, 0)), 0),
COALESCE(SUM(output_tokens), 0),
COALESCE(SUM(MAX(COALESCE(total_tokens, 0) - COALESCE(input_tokens, 0) - COALESCE(cache_read_tokens, 0) - COALESCE(cache_write_tokens, 0) - COALESCE(output_tokens, 0), 0)), 0)`

func (s *Store) TokenComposition(ctx context.Context) (TokenComposition, error) {
	var result TokenComposition
	err := s.readHandle().QueryRowContext(ctx, `SELECT`+tokenCompositionColumns+`
FROM usage_events`).Scan(
		&result.InputTokens,
		&result.UncachedInputTokens,
		&result.CachedInputTokens,
		&result.OutputTokens,
		&result.UnclassifiedTokens,
	)
	return result, err
}

func (s *Store) Evolution(ctx context.Context) (evolution.Snapshot, error) {
	total, err := s.LifetimeTokens(ctx)
	if err != nil {
		return evolution.Snapshot{}, err
	}
	return evolution.SnapshotFor(total), nil
}

func (s *Store) DailyUsage(ctx context.Context, start, end time.Time) ([]DailyUsage, error) {
	start = s.dateOnly(start)
	end = s.dateOnly(end)
	if !end.After(start) {
		return []DailyUsage{}, nil
	}
	pred, args := timestampWindowPredicate(start, end)
	rows, err := s.readHandle().QueryContext(ctx, `SELECT timestamp,
COALESCE(NULLIF(canonical_model, ''), raw_model), provider, total_tokens
FROM usage_events
WHERE `+pred+`
ORDER BY timestamp`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type dailyAccumulator struct {
		item       DailyUsage
		byModel    map[string]TokenBreakdown
		byProvider map[string]TokenBreakdown
	}
	byDate := make(map[string]*dailyAccumulator)
	for rows.Next() {
		var timestamp, model, provider string
		var total sql.NullInt64
		if err := rows.Scan(&timestamp, &model, &provider, &total); err != nil {
			return nil, err
		}
		date, err := s.localDayBucket(timestamp)
		if err != nil {
			return nil, err
		}
		var tokens, unknownTokens int64
		if total.Valid {
			tokens = total.Int64
		} else {
			unknownTokens = 1
		}
		item := byDate[date]
		if item == nil {
			item = &dailyAccumulator{
				item:       DailyUsage{Date: date},
				byModel:    make(map[string]TokenBreakdown),
				byProvider: make(map[string]TokenBreakdown),
			}
			byDate[date] = item
		}
		item.item.Tokens += tokens
		item.item.Events++
		item.item.UnknownTokens += unknownTokens
		modelBreakdown := item.byModel[model]
		modelBreakdown.Name = model
		modelBreakdown.Tokens += tokens
		modelBreakdown.UnknownTokens += unknownTokens
		item.byModel[model] = modelBreakdown
		providerBreakdown := item.byProvider[provider]
		providerBreakdown.Name = provider
		providerBreakdown.Tokens += tokens
		providerBreakdown.UnknownTokens += unknownTokens
		item.byProvider[provider] = providerBreakdown
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	result := make([]DailyUsage, 0, len(byDate))
	for _, item := range byDate {
		item.item.ByModel = breakdowns(item.byModel)
		item.item.ByProvider = breakdowns(item.byProvider)
		result = append(result, item.item)
	}
	sort.Slice(result, func(left, right int) bool { return result[left].Date < result[right].Date })
	return result, nil
}

func breakdowns(values map[string]TokenBreakdown) []TokenBreakdown {
	result := make([]TokenBreakdown, 0, len(values))
	for _, breakdown := range values {
		result = append(result, breakdown)
	}
	sort.Slice(result, func(left, right int) bool {
		if result[left].Tokens == result[right].Tokens {
			return result[left].Name < result[right].Name
		}
		return result[left].Tokens > result[right].Tokens
	})
	return result
}

func (s *Store) Activity(ctx context.Context, now time.Time) (ActivityHeatmap, error) {
	today := s.dateOnly(now)
	currentWeekStart := today.AddDate(0, 0, -int(today.Weekday()))
	start := currentWeekStart.AddDate(0, 0, -7*(activityWeeks-1))
	end := currentWeekStart.AddDate(0, 0, 7*activityWeeks)
	daily, err := s.DailyUsage(ctx, start, end)
	if err != nil {
		return ActivityHeatmap{}, err
	}
	byDate := make(map[string]DailyUsage, len(daily))
	var totalTokens, activeDays, maxDailyTokens int64
	for _, item := range daily {
		byDate[item.Date] = item
		if item.Events > 0 {
			activeDays++
		}
		totalTokens += item.Tokens
		if item.Tokens > maxDailyTokens {
			maxDailyTokens = item.Tokens
		}
	}

	result := ActivityHeatmap{
		StartDate:      start.Format("2006-01-02"),
		EndDate:        today.Format("2006-01-02"),
		TotalTokens:    totalTokens,
		ActiveDays:     activeDays,
		MaxDailyTokens: maxDailyTokens,
		Weeks:          make([]ActivityWeek, 0, activityWeeks),
	}
	for weekIndex := 0; weekIndex < activityWeeks; weekIndex++ {
		weekStart := start.AddDate(0, 0, weekIndex*7)
		week := ActivityWeek{MonthLabel: activityMonthLabel(weekStart, weekIndex), Days: make([]ActivityDay, 0, 7)}
		for dayIndex := 0; dayIndex < 7; dayIndex++ {
			date := weekStart.AddDate(0, 0, dayIndex)
			dateString := date.Format("2006-01-02")
			item := byDate[dateString]
			future := date.After(today)
			week.Days = append(week.Days, ActivityDay{
				Date:          dateString,
				Label:         date.Format("Monday, January 2, 2006"),
				Tokens:        item.Tokens,
				Events:        item.Events,
				UnknownTokens: item.UnknownTokens,
				Level:         activityLevel(item.Tokens, maxDailyTokens),
				Future:        future,
				ByModel:       append([]TokenBreakdown(nil), item.ByModel...),
				ByProvider:    append([]TokenBreakdown(nil), item.ByProvider...),
			})
		}
		result.Weeks = append(result.Weeks, week)
	}
	result.CurrentStreak, result.LongestStreak, result.PeakDay = computeActivityStreaks(result.Weeks)
	return result, nil
}

func computeActivityStreaks(weeks []ActivityWeek) (currentStreak, longestStreak int64, peakDay *ActivityPeakDay) {
	var runningStreak int64
	nonFutureActive := make([]bool, 0, activityWeeks*7)
	for _, week := range weeks {
		for _, day := range week.Days {
			if day.Future {
				continue
			}
			active := day.Events > 0
			nonFutureActive = append(nonFutureActive, active)
			if active {
				runningStreak++
				if runningStreak > longestStreak {
					longestStreak = runningStreak
				}
			} else {
				runningStreak = 0
			}
			if day.Tokens > 0 && (peakDay == nil || day.Tokens > peakDay.Tokens) {
				peakDay = &ActivityPeakDay{
					Date:   day.Date,
					Label:  day.Label,
					Tokens: day.Tokens,
				}
			}
		}
	}
	if n := len(nonFutureActive); n > 0 {
		idx := n - 1
		if !nonFutureActive[idx] && idx > 0 && nonFutureActive[idx-1] {
			idx--
		}
		for idx >= 0 && nonFutureActive[idx] {
			currentStreak++
			idx--
		}
	}
	return currentStreak, longestStreak, peakDay
}

func (s *Store) dateOnly(value time.Time) time.Time {
	value = value.In(s.reportingLocation())
	return time.Date(value.Year(), value.Month(), value.Day(), 0, 0, 0, 0, s.reportingLocation())
}

func activityMonthLabel(weekStart time.Time, weekIndex int) string {
	for dayIndex := 0; dayIndex < 7; dayIndex++ {
		if day := weekStart.AddDate(0, 0, dayIndex); day.Day() == 1 {
			return day.Format("Jan")
		}
	}
	if weekIndex == 0 {
		return weekStart.Format("Jan")
	}
	return ""
}

func activityLevel(tokens, maxTokens int64) int {
	if tokens <= 0 || maxTokens <= 0 {
		return 0
	}
	ratio := float64(tokens) / float64(maxTokens)
	switch {
	case ratio <= 0.25:
		return 1
	case ratio <= 0.5:
		return 2
	case ratio <= 0.75:
		return 3
	default:
		return 4
	}
}

// overviewTotalsQuery collapses what used to be three separate full-table
// scans (lifetime tokens, cost split, cache/threads) into one pass. Each
// aggregate keeps its exact previous semantics; the queries were independent
// only in shape, not in the rows they read.
const overviewTotalsQuery = `SELECT
COALESCE(SUM(total_tokens), 0),
COALESCE(SUM(cost), 0),
COALESCE(SUM(CASE WHEN cost IS NOT NULL THEN total_tokens ELSE 0 END), 0),
COALESCE(SUM(CASE WHEN cost IS NULL THEN total_tokens ELSE 0 END), 0),
COALESCE(SUM(CASE WHEN input_tokens IS NOT NULL AND cache_read_tokens IS NOT NULL THEN cache_read_tokens ELSE 0 END), 0),
COALESCE(SUM(CASE WHEN input_tokens IS NOT NULL AND cache_read_tokens IS NOT NULL THEN input_tokens + cache_read_tokens ELSE 0 END), 0),
COUNT(DISTINCT CASE WHEN NULLIF(session_id, '') IS NOT NULL THEN machine_id || char(31) || provider || char(31) || tool || char(31) || session_id END),
MAX(timestamp),` + tokenCompositionColumns + `
FROM usage_events`

func (s *Store) Overview(ctx context.Context) (Overview, error) {
	var total, eligibleTokens int64
	var newestEvent sql.NullString
	result := Overview{Timezone: s.Timezone(), Accuracy: make(map[usage.Accuracy]int64)}
	if err := s.readHandle().QueryRowContext(ctx, overviewTotalsQuery).Scan(
		&total,
		&result.EstimatedCost.Amount,
		&result.EstimatedCost.PricedTokens,
		&result.EstimatedCost.UnpricedTokens,
		&result.Cache.CachedTokens,
		&eligibleTokens,
		&result.Threads,
		&newestEvent,
		&result.Composition.InputTokens,
		&result.Composition.UncachedInputTokens,
		&result.Composition.CachedInputTokens,
		&result.Composition.OutputTokens,
		&result.Composition.UnclassifiedTokens,
	); err != nil {
		return Overview{}, err
	}
	// The timestamp column is stored as RFC3339Nano text; MAX(timestamp)
	// surfaces it as a string, so parse rather than rely on driver conversion.
	if newestEvent.Valid && newestEvent.String != "" {
		parsed, err := time.Parse(time.RFC3339Nano, newestEvent.String)
		if err != nil {
			return Overview{}, fmt.Errorf("parse newest event timestamp: %w", err)
		}
		result.NewestEvent = &parsed
	}
	result.LifetimeTokens = total
	result.Evolution = evolution.SnapshotFor(total)
	result.Cache.EligibleTokens = eligibleTokens
	today := s.dateOnly(time.Now())
	var err error
	result.Today, err = s.PeriodSummary(ctx, today, today.AddDate(0, 0, 1))
	if err != nil {
		return Overview{}, err
	}
	weekStart := today.AddDate(0, 0, -int(today.Weekday()))
	result.Week, err = s.PeriodSummary(ctx, weekStart, today.AddDate(0, 0, 1))
	if err != nil {
		return Overview{}, err
	}
	if result.Cache.EligibleTokens > 0 {
		result.Cache.HitRate = float64(result.Cache.CachedTokens) / float64(result.Cache.EligibleTokens)
	}
	result.Activity, err = s.Activity(ctx, time.Now())
	if err != nil {
		return Overview{}, err
	}
	// The machine cards and ByMachine totals come from the same machine_id
	// GROUP BY pass so callers that cache the overview pay one scan instead of two.
	result.Machines, result.ByMachine, err = s.machinesAndTotalsAt(ctx, time.Now())
	if err != nil {
		return Overview{}, err
	}
	rows, err := s.readHandle().QueryContext(ctx, `SELECT COALESCE(NULLIF(canonical_model, ''), raw_model),
COUNT(DISTINCT CASE WHEN NULLIF(session_id, '') IS NOT NULL THEN machine_id || char(31) || provider || char(31) || tool || char(31) || session_id END),
COALESCE(SUM(total_tokens), 0), COALESCE(SUM(cost), 0),
COUNT(*), COALESCE(SUM(CASE WHEN total_tokens IS NULL THEN 1 ELSE 0 END), 0)
FROM usage_events GROUP BY 1 ORDER BY 3 DESC`)
	if err != nil {
		return result, err
	}
	for rows.Next() {
		var item ModelTotal
		if err := rows.Scan(&item.Model, &item.Sessions, &item.Tokens, &item.Cost, &item.Events, &item.UnknownEvents); err != nil {
			rows.Close()
			return result, err
		}
		result.ByModel = append(result.ByModel, item)
	}
	if err := rows.Close(); err != nil {
		return result, err
	}
	rows, err = s.readHandle().QueryContext(ctx, `SELECT tool, COALESCE(SUM(total_tokens), 0) FROM usage_events GROUP BY tool ORDER BY 2 DESC`)
	if err != nil {
		return result, err
	}
	for rows.Next() {
		var item ToolTotal
		if err := rows.Scan(&item.Tool, &item.Tokens); err != nil {
			rows.Close()
			return result, err
		}
		result.ByTool = append(result.ByTool, item)
	}
	if err := rows.Close(); err != nil {
		return result, err
	}
	rows, err = s.readHandle().QueryContext(ctx, `SELECT project, COALESCE(SUM(total_tokens), 0),
COUNT(DISTINCT CASE WHEN NULLIF(session_id, '') IS NOT NULL THEN machine_id || char(31) || provider || char(31) || tool || char(31) || session_id END),
COUNT(DISTINCT machine_id)
FROM usage_events GROUP BY project ORDER BY 2 DESC`)
	if err != nil {
		return result, err
	}
	for rows.Next() {
		var item ProjectTotal
		if err := rows.Scan(&item.Project, &item.Tokens, &item.Sessions, &item.Machines); err != nil {
			rows.Close()
			return result, err
		}
		result.ByProject = append(result.ByProject, item)
	}
	if err := rows.Close(); err != nil {
		return result, err
	}
	rows, err = s.readHandle().QueryContext(ctx, `SELECT token_accuracy, COUNT(*) FROM usage_events GROUP BY token_accuracy`)
	if err != nil {
		return result, err
	}
	for rows.Next() {
		var accuracy string
		var count int64
		if err := rows.Scan(&accuracy, &count); err != nil {
			rows.Close()
			return result, err
		}
		result.Accuracy[usage.Accuracy(accuracy)] = count
	}
	return result, rows.Close()
}

func (s *Store) Analytics(ctx context.Context, query AnalyticsQuery) (Analytics, error) {
	result, err := s.AnalyticsWithoutSessions(ctx, query)
	if err != nil {
		return Analytics{}, err
	}
	result.Sessions, err = s.AnalyticsSessions(ctx, query)
	if err != nil {
		return Analytics{}, err
	}
	return result, nil
}

// AnalyticsWithoutSessions is Analytics minus the recent-sessions list, for
// readers that do not show it.
func (s *Store) AnalyticsWithoutSessions(ctx context.Context, query AnalyticsQuery) (Analytics, error) {
	s.observeRead("analytics")
	query, start, end := s.normalizeAnalyticsQuery(query)
	bucketPeriod := query.Period
	if query.From != "" || query.To != "" {
		bucketPeriod = "day"
	}
	result := Analytics{Timezone: s.Timezone(), Filter: query, Bucket: "day"}
	if bucketPeriod == "24h" {
		result.Bucket = "hour"
	} else if bucketPeriod == "all" {
		result.Bucket = "month"
	}
	result.LifetimeTokens, _ = s.LifetimeTokens(ctx)
	if !query.invalidRange {
		result.EndDate = s.dateOnly(end.Add(-time.Nanosecond)).Format("2006-01-02")
		result.StartDate = result.EndDate
		if !start.IsZero() {
			result.StartDate = start.In(s.reportingLocation()).Format("2006-01-02")
		}
	}

	where, args := analyticsWhere(query, start, end)
	var err error
	result.Summary, result.Points, result.Breakdown, result.ShareSeries, result.SharePoints, err = s.analyticsAggregate(ctx, query, where, args, start, end)
	if err != nil {
		return Analytics{}, err
	}
	if !query.invalidRange && !start.IsZero() && end.After(start) {
		previousEnd := start
		previousStart := previousEnd.Add(-end.Sub(start))
		previousWhere, previousArgs := analyticsWhere(query, previousStart, previousEnd)
		// The comparison consumes only token and event totals, so the previous
		// window aggregates in SQL instead of repeating the row-by-row summary
		// scan.
		var previousTokens, previousEvents, previousCached, previousEligible int64
		if err := s.readHandle().QueryRowContext(ctx, `SELECT COALESCE(SUM(total_tokens), 0), COUNT(*),
COALESCE(SUM(CASE WHEN input_tokens IS NOT NULL AND cache_read_tokens IS NOT NULL THEN cache_read_tokens ELSE 0 END), 0),
COALESCE(SUM(CASE WHEN input_tokens IS NOT NULL AND cache_read_tokens IS NOT NULL THEN input_tokens + cache_read_tokens ELSE 0 END), 0)
FROM usage_events WHERE `+previousWhere, previousArgs...).Scan(&previousTokens, &previousEvents, &previousCached, &previousEligible); err != nil {
			return Analytics{}, err
		}
		comparison := &AnalyticsComparison{PreviousTokens: previousTokens, PreviousEvents: previousEvents}
		if previousTokens > 0 {
			change := float64(result.Summary.Tokens-previousTokens) * 100 / float64(previousTokens)
			comparison.TokenChangePercent = &change
		}
		if previousEligible > 0 {
			rate := float64(previousCached) / float64(previousEligible)
			comparison.PreviousCacheHitRate = &rate
		}
		result.Comparison = comparison
	}
	for _, point := range result.Points {
		if point.Tokens > result.MaxTokens {
			result.MaxTokens = point.Tokens
		}
	}
	if bucketPeriod == "all" && len(result.Points) > 0 {
		result.StartDate = result.Points[0].Date
	}
	result.Facets, err = s.Facets(ctx)
	if err != nil {
		return Analytics{}, err
	}
	return result, nil
}

const (
	insightCategoryMomentum      = "momentum"
	insightCategoryRhythm        = "rhythm"
	insightCategoryConcentration = "concentration"
	insightCategoryComposition   = "composition"
	insightCategoryConfidence    = "confidence"
)

type insightCandidate struct {
	card  InsightCard
	score float64
}

type insightAggregate struct {
	hourTokens      [24]int64
	hourEvents      [24]int64
	weekdayTokens   [7]int64
	weekdayEvents   [7]int64
	knownEvents     int64
	unknownEvents   int64
	knownTokens     int64
	componentEvents int64
	inputTokens     int64
	cachedTokens    int64
	outputTokens    int64
	unclassified    int64
	accuracy        map[usage.Accuracy]int64
}

// InsightsOptions controls which sections Store.InsightsWithOptions computes.
type InsightsOptions struct {
	// Analytics optionally supplies a pre-computed (e.g. cached) Analytics result
	// for the same query to avoid re-scanning usage_events when cards are needed.
	Analytics         *Analytics
	IncludeCards      bool
	IncludeArchetypes bool
	IncludeEfficiency bool
	IncludeValue      bool
}

// Insights computes deterministic, privacy-safe cards over the same window
// and filters used by Analytics. It intentionally does not use an all-time
// prior for the "all" period: without an equal prior window, growth is not a
// defensible conclusion.
func (s *Store) Insights(ctx context.Context, query AnalyticsQuery) (Insights, error) {
	return s.InsightsWithOptions(ctx, query, InsightsOptions{
		IncludeCards:      true,
		IncludeArchetypes: true,
		IncludeEfficiency: true,
		IncludeValue:      true,
	})
}

// InsightsWithOptions computes only the requested Insights sections for query.
func (s *Store) InsightsWithOptions(ctx context.Context, query AnalyticsQuery, opts InsightsOptions) (Insights, error) {
	canonical, start, end := s.normalizeAnalyticsQuery(query)
	where, args := analyticsWhere(canonical, start, end)

	var (
		analytics Analytics
		aggregate insightAggregate
		quality   InsightDataQuality
		startDate string
		endDate   string
		err       error
	)

	if opts.IncludeCards {
		if opts.Analytics != nil {
			analytics = *opts.Analytics
		} else {
			analytics, err = s.AnalyticsWithoutSessions(ctx, query)
			if err != nil {
				return Insights{}, err
			}
		}
		aggregate, err = s.insightsAggregate(ctx, where, args)
		if err != nil {
			return Insights{}, err
		}
		quality = insightQuality(analytics.Summary.Events, analytics.Summary.Tokens, aggregate.unknownEvents, aggregate.accuracy)
		startDate = analytics.StartDate
		endDate = analytics.EndDate
	} else {
		quality, err = s.insightsDataQuality(ctx, where, args)
		if err != nil {
			return Insights{}, err
		}
		if !canonical.invalidRange {
			endDate = s.dateOnly(end.Add(-time.Nanosecond)).Format("2006-01-02")
			startDate = endDate
			if !start.IsZero() {
				startDate = start.In(s.reportingLocation()).Format("2006-01-02")
			}
		}
	}

	var forensics *InsightsForensics
	if opts.IncludeArchetypes || opts.IncludeEfficiency || opts.IncludeValue {
		forensicsQuery := canonical
		forensicsQuery.Now = query.Now
		forensics, err = s.insightsForensicsWithOptions(ctx, where, args, forensicsQuery, start, end, opts)
		if err != nil {
			return Insights{}, err
		}
	}

	result := Insights{
		Period:      canonical.Period,
		Timezone:    s.Timezone(),
		Scope:       canonical,
		Filter:      canonical,
		StartDate:   startDate,
		EndDate:     endDate,
		DataQuality: quality,
		Forensics:   forensics,
	}
	if !opts.IncludeCards {
		return result, nil
	}

	result.Qualifiers = insightQualifiers(quality, aggregate, analytics.Summary)
	result.Hourly, result.PeakHour = insightHourly(aggregate, aggregate.knownTokens, s.reportingLocation())
	result.Weekdays, result.PeakWeekday = insightWeekdays(aggregate, aggregate.knownTokens)

	url := analyticsInsightURL(canonical)
	candidates := make([]insightCandidate, 0, 5)
	if card, score, ok := insightMomentumCard(canonical, analytics, quality, url); ok {
		candidates = append(candidates, insightCandidate{card: card, score: score})
	}
	if card, score, ok := insightRhythmCard(canonical, aggregate, quality, result.PeakHour, result.PeakWeekday, url); ok {
		candidates = append(candidates, insightCandidate{card: card, score: score})
	}
	if card, score, ok := insightConcentrationCard(canonical, analytics, quality, url); ok {
		candidates = append(candidates, insightCandidate{card: card, score: score})
	}
	if card, score, ok := insightCompositionCard(canonical, aggregate, analytics.Summary, quality, url); ok {
		candidates = append(candidates, insightCandidate{card: card, score: score})
	}
	if card, score, ok := insightConfidenceCard(canonical, aggregate, analytics.Summary, quality, url); ok {
		candidates = append(candidates, insightCandidate{card: card, score: score})
	}

	sort.SliceStable(candidates, func(left, right int) bool {
		if candidates[left].score != candidates[right].score {
			return candidates[left].score > candidates[right].score
		}
		return candidates[left].card.ID < candidates[right].card.ID
	})
	if len(candidates) > 5 {
		candidates = candidates[:5]
	}
	result.Cards = make([]InsightCard, len(candidates))
	for index, candidate := range candidates {
		candidate.card.DataQuality = quality
		candidate.card.AnalyticsQuery.Now = time.Time{}
		result.Cards[index] = candidate.card
	}
	return result, nil
}

func (s *Store) insightsDataQuality(ctx context.Context, where string, args []any) (InsightDataQuality, error) {
	accuracy := make(map[usage.Accuracy]int64)
	rows, err := s.readHandle().QueryContext(ctx, `SELECT token_accuracy, COUNT(*),
COALESCE(SUM(CASE WHEN total_tokens IS NOT NULL THEN total_tokens ELSE 0 END), 0),
COALESCE(SUM(CASE WHEN total_tokens IS NULL THEN 1 ELSE 0 END), 0)
FROM usage_events WHERE `+where+` GROUP BY token_accuracy`, args...)
	if err != nil {
		return InsightDataQuality{}, err
	}
	defer rows.Close()
	var totalEvents, totalTokens, unknownEvents int64
	for rows.Next() {
		var acc string
		var cnt, tok, unk int64
		if err := rows.Scan(&acc, &cnt, &tok, &unk); err != nil {
			return InsightDataQuality{}, err
		}
		accuracy[usage.Accuracy(acc)] += cnt
		totalEvents += cnt
		totalTokens += tok
		unknownEvents += unk
	}
	if err := rows.Err(); err != nil {
		return InsightDataQuality{}, err
	}
	return insightQuality(totalEvents, totalTokens, unknownEvents, accuracy), nil
}

func (s *Store) insightsAggregate(ctx context.Context, where string, args []any) (insightAggregate, error) {
	result := insightAggregate{accuracy: make(map[usage.Accuracy]int64)}
	rows, err := s.readHandle().QueryContext(ctx, `SELECT timestamp, total_tokens,
input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, token_accuracy
FROM usage_events WHERE `+where, args...)
	if err != nil {
		return result, err
	}
	defer rows.Close()
	for rows.Next() {
		var timestamp, accuracy string
		var total, input, output, cached, cacheWrite sql.NullInt64
		if err := rows.Scan(&timestamp, &total, &input, &output, &cached, &cacheWrite, &accuracy); err != nil {
			return result, err
		}
		result.accuracy[usage.Accuracy(accuracy)]++
		parsed, err := timeParse(timestamp)
		if err != nil {
			return result, err
		}
		local := parsed.In(s.reportingLocation())
		hour := local.Hour()
		weekday := int(local.Weekday())
		result.hourEvents[hour]++
		result.weekdayEvents[weekday]++
		if !total.Valid {
			result.unknownEvents++
			continue
		}
		result.knownEvents++
		result.knownTokens += total.Int64
		result.hourTokens[hour] += total.Int64
		result.weekdayTokens[weekday] += total.Int64

		if input.Valid || output.Valid || cached.Valid || cacheWrite.Valid {
			result.componentEvents++
		}
		if input.Valid {
			result.inputTokens += input.Int64
		}
		if cached.Valid {
			result.cachedTokens += cached.Int64
		}
		if cacheWrite.Valid {
			result.cachedTokens += cacheWrite.Int64
		}
		if output.Valid {
			result.outputTokens += output.Int64
		}
		knownComponents := int64(0)
		if input.Valid {
			knownComponents += input.Int64
		}
		if cached.Valid {
			knownComponents += cached.Int64
		}
		if cacheWrite.Valid {
			knownComponents += cacheWrite.Int64
		}
		if output.Valid {
			knownComponents += output.Int64
		}
		if remainder := total.Int64 - knownComponents; remainder > 0 {
			result.unclassified += remainder
		}
	}
	if err := rows.Err(); err != nil {
		return result, err
	}
	return result, nil
}

func insightQuality(events, tokens, unknown int64, accuracy map[usage.Accuracy]int64) InsightDataQuality {
	known := events - unknown
	if known < 0 {
		known = 0
	}
	coverage := float64(0)
	if events > 0 {
		coverage = float64(known) / float64(events)
	}
	confidence := "unknown"
	switch {
	case events > 0 && coverage >= 0.99:
		confidence = "high"
	case events > 0 && coverage >= 0.9:
		confidence = "medium"
	case events > 0:
		confidence = "limited"
	}
	qualifier := ""
	switch confidence {
	case "high":
		qualifier = "all event totals are available in this window"
	case "medium", "limited":
		qualifier = "some event totals are unavailable; token aggregates exclude them"
	default:
		qualifier = "no token-total coverage is available"
	}
	copyAccuracy := make(map[usage.Accuracy]int64, len(accuracy))
	for key, value := range accuracy {
		copyAccuracy[key] = value
	}
	return InsightDataQuality{
		KnownEvents:   known,
		UnknownEvents: unknown,
		KnownTokens:   tokens,
		EventCoverage: coverage,
		Confidence:    confidence,
		Qualifier:     qualifier,
		Accuracy:      copyAccuracy,
	}
}

func insightQualifiers(quality InsightDataQuality, aggregate insightAggregate, summary AnalyticsSummary) []string {
	qualifiers := make([]string, 0, 4)
	if quality.UnknownEvents > 0 {
		qualifiers = append(qualifiers, fmt.Sprintf("%d event(s) have unavailable token totals; token aggregates exclude them", quality.UnknownEvents))
	}
	if aggregate.componentEvents < quality.KnownEvents {
		qualifiers = append(qualifiers, "token components are incomplete for some events with totals")
	}
	if summary.EstimatedCost.PricedTokens == 0 {
		qualifiers = append(qualifiers, "cost coverage is unavailable in this window")
	} else if summary.EstimatedCost.UnpricedTokens > 0 {
		qualifiers = append(qualifiers, "cost coverage is partial; unpriced tokens remain excluded")
	}
	if len(qualifiers) == 0 {
		qualifiers = append(qualifiers, "all event totals are available for this window")
	}
	return qualifiers
}

func insightHourly(aggregate insightAggregate, total int64, location *time.Location) ([]InsightDistribution, string) {
	result := make([]InsightDistribution, 24)
	peak := -1
	for hour := 0; hour < len(result); hour++ {
		result[hour] = InsightDistribution{Label: fmt.Sprintf("%02d:00", hour), Tokens: aggregate.hourTokens[hour], Events: aggregate.hourEvents[hour]}
		if total > 0 {
			result[hour].Share = float64(result[hour].Tokens) / float64(total)
		}
		if result[hour].Tokens > 0 && (peak < 0 || result[hour].Tokens > aggregate.hourTokens[peak]) {
			peak = hour
		}
	}
	if peak < 0 {
		return result, ""
	}
	// Formatting through the configured location makes the timezone contract
	// explicit while avoiding any raw event timestamp in the result.
	return result, time.Date(2000, 1, 1, peak, 0, 0, 0, location).Format("15:04")
}

func insightWeekdays(aggregate insightAggregate, total int64) ([]InsightDistribution, string) {
	result := make([]InsightDistribution, 7)
	peak := -1
	for weekday := 0; weekday < len(result); weekday++ {
		label := time.Weekday(weekday).String()
		result[weekday] = InsightDistribution{Label: label, Tokens: aggregate.weekdayTokens[weekday], Events: aggregate.weekdayEvents[weekday]}
		if total > 0 {
			result[weekday].Share = float64(result[weekday].Tokens) / float64(total)
		}
		if result[weekday].Tokens > 0 && (peak < 0 || result[weekday].Tokens > aggregate.weekdayTokens[peak]) {
			peak = weekday
		}
	}
	if peak < 0 {
		return result, ""
	}
	return result, time.Weekday(peak).String()
}

func insightMomentumCard(query AnalyticsQuery, analytics Analytics, quality InsightDataQuality, analyticsURL string) (InsightCard, float64, bool) {
	if query.Period == "all" || quality.KnownEvents <= 0 || analytics.Summary.Tokens <= 0 || analytics.Comparison == nil || analytics.Comparison.PreviousTokens <= 0 {
		return InsightCard{}, 0, false
	}
	change := float64(analytics.Summary.Tokens-analytics.Comparison.PreviousTokens) * 100 / float64(analytics.Comparison.PreviousTokens)
	direction := "steady"
	if change > 0 {
		direction = "up"
	} else if change < 0 {
		direction = "down"
	}
	qualifiers := []string{"comparison uses available totals in equal-length windows"}
	if quality.UnknownEvents > 0 {
		qualifiers = append(qualifiers, fmt.Sprintf("%d unknown-total event(s) are excluded", quality.UnknownEvents))
	}
	card := InsightCard{
		ID:             "momentum-vs-prior",
		Category:       insightCategoryMomentum,
		Title:          "Change from previous period",
		Narrative:      fmt.Sprintf("Token volume is %s relative to the equal prior window; this is a volume comparison, not a productivity or causal claim.", direction),
		Observation:    fmt.Sprintf("%+.1f%% change in tokens", change),
		Evidence:       fmt.Sprintf("Tokens: %d current vs %d equal prior (%+.1f%%).", analytics.Summary.Tokens, analytics.Comparison.PreviousTokens, change),
		Basis:          "(current tokens - equal-prior tokens) / equal-prior tokens; unavailable totals excluded",
		AnalyticsURL:   analyticsURL,
		AnalyticsQuery: query,
		Qualifiers:     qualifiers,
	}
	return card, absFloat(change) / 100, true
}

func insightRhythmCard(query AnalyticsQuery, aggregate insightAggregate, quality InsightDataQuality, peakHour, peakWeekday, analyticsURL string) (InsightCard, float64, bool) {
	if aggregate.knownTokens <= 0 || peakHour == "" || peakWeekday == "" {
		return InsightCard{}, 0, false
	}
	var hourTokens, dayTokens int64
	for hour := 0; hour < 24; hour++ {
		if fmt.Sprintf("%02d:00", hour) == peakHour {
			hourTokens = aggregate.hourTokens[hour]
			break
		}
	}
	for weekday := 0; weekday < 7; weekday++ {
		if time.Weekday(weekday).String() == peakWeekday {
			dayTokens = aggregate.weekdayTokens[weekday]
			break
		}
	}
	hourShare := float64(hourTokens) / float64(aggregate.knownTokens)
	dayShare := float64(dayTokens) / float64(aggregate.knownTokens)
	qualifiers := []string{"local-time aggregate; timing alone does not establish intent or productivity"}
	if quality.UnknownEvents > 0 {
		qualifiers = append(qualifiers, fmt.Sprintf("%d unknown-total event(s) are excluded", quality.UnknownEvents))
	}
	card := InsightCard{
		ID:             "rhythm-peak-time",
		Category:       insightCategoryRhythm,
		Title:          "Peak hour and day",
		Narrative:      fmt.Sprintf("The largest token buckets occur around %s local time and on %s; this describes timing only.", peakHour, peakWeekday),
		Observation:    fmt.Sprintf("%s local time · %s", peakHour, peakWeekday),
		Evidence:       fmt.Sprintf("Peak local hour %s: %d tokens (%.1f%%); peak local day %s: %d tokens (%.1f%%).", peakHour, hourTokens, hourShare*100, peakWeekday, dayTokens, dayShare*100),
		Basis:          "tokens grouped by event timestamp converted to the configured timezone; ties use earliest hour and Sunday-first weekday order",
		AnalyticsURL:   analyticsURL,
		AnalyticsQuery: query,
		Qualifiers:     qualifiers,
		PeakHour:       peakHour,
		PeakWeekday:    peakWeekday,
	}
	return card, maxFloat(hourShare, dayShare), true
}

func insightConcentrationCard(query AnalyticsQuery, analytics Analytics, quality InsightDataQuality, analyticsURL string) (InsightCard, float64, bool) {
	if analytics.Summary.Tokens <= 0 || len(analytics.Breakdown) == 0 {
		return InsightCard{}, 0, false
	}
	top := analytics.Breakdown[0]
	if top.Tokens <= 0 {
		return InsightCard{}, 0, false
	}
	share := float64(top.Tokens) / float64(analytics.Summary.Tokens)
	dimension := analyticsDimensionName(query.Dimension)
	qualifiers := []string{"share is calculated from available token totals"}
	if quality.UnknownEvents > 0 {
		qualifiers = append(qualifiers, fmt.Sprintf("%d unknown-total event(s) are excluded", quality.UnknownEvents))
	}
	card := InsightCard{
		ID:             "dimension-concentration",
		Category:       insightCategoryConcentration,
		Title:          dimension + " by token share",
		Narrative:      fmt.Sprintf("%s accounts for %.1f%% of tokens in the selected %s dimension.", top.Name, share*100, strings.ToLower(dimension)),
		Observation:    fmt.Sprintf("%s: %.1f%% of tokens", top.Name, share*100),
		Evidence:       fmt.Sprintf("Top %s %q: %d tokens (%.1f%% of %d tokens).", strings.ToLower(dimension), top.Name, top.Tokens, share*100, analytics.Summary.Tokens),
		Basis:          "dimension token total / window token total; rows with unavailable totals do not contribute",
		AnalyticsURL:   analyticsURL,
		AnalyticsQuery: query,
		Qualifiers:     qualifiers,
	}
	return card, share, true
}

func insightCompositionCard(query AnalyticsQuery, aggregate insightAggregate, summary AnalyticsSummary, quality InsightDataQuality, analyticsURL string) (InsightCard, float64, bool) {
	if aggregate.knownTokens <= 0 || aggregate.componentEvents == 0 {
		return InsightCard{}, 0, false
	}
	componentTotal := aggregate.inputTokens + aggregate.cachedTokens + aggregate.outputTokens + aggregate.unclassified
	if componentTotal <= 0 {
		return InsightCard{}, 0, false
	}
	inputShare := float64(aggregate.inputTokens) / float64(componentTotal)
	cachedShare := float64(aggregate.cachedTokens) / float64(componentTotal)
	outputShare := float64(aggregate.outputTokens) / float64(componentTotal)
	costCoverage := float64(0)
	if summary.EstimatedCost.PricedTokens+summary.EstimatedCost.UnpricedTokens > 0 {
		costCoverage = float64(summary.EstimatedCost.PricedTokens) / float64(summary.EstimatedCost.PricedTokens+summary.EstimatedCost.UnpricedTokens)
	}
	cacheText := "cache data unavailable"
	if summary.Cache.EligibleTokens > 0 {
		cacheText = fmt.Sprintf("cache hit %.1f%%", summary.Cache.HitRate*100)
	}
	costText := "cost coverage unavailable"
	if summary.EstimatedCost.PricedTokens+summary.EstimatedCost.UnpricedTokens > 0 {
		costText = fmt.Sprintf("cost coverage %.1f%%", costCoverage*100)
	}
	qualifiers := []string{"component shares are based on reported component fields; unclassified remainder is retained"}
	if summary.EstimatedCost.UnpricedTokens > 0 || summary.EstimatedCost.PricedTokens == 0 {
		qualifiers = append(qualifiers, "estimated cost is partial or unavailable")
	}
	if quality.UnknownEvents > 0 {
		qualifiers = append(qualifiers, fmt.Sprintf("%d unknown-total event(s) are excluded", quality.UnknownEvents))
	}
	card := InsightCard{
		ID:             "token-composition",
		Category:       insightCategoryComposition,
		Title:          "Token mix",
		Narrative:      fmt.Sprintf("Component fields are split %.1f%% input, %.1f%% cached input, and %.1f%% output; %s and %s.", inputShare*100, cachedShare*100, outputShare*100, cacheText, costText),
		Observation:    fmt.Sprintf("Input %.1f%% · cached %.1f%% · output %.1f%%", inputShare*100, cachedShare*100, outputShare*100),
		Evidence:       fmt.Sprintf("Component totals: input %d, cached %d, output %d, unclassified %d; %s; %s.", aggregate.inputTokens, aggregate.cachedTokens, aggregate.outputTokens, aggregate.unclassified, cacheText, costText),
		Basis:          "component / (input + cached + output + unclassified); cache hit = cached eligible tokens / eligible input+cache tokens; cost coverage = priced tokens / priced+unpriced tokens",
		AnalyticsURL:   analyticsURL,
		AnalyticsQuery: query,
		Qualifiers:     qualifiers,
	}
	score := maxFloat(cachedShare, outputShare)
	if costCoverage < 1 {
		score = maxFloat(score, 1-costCoverage)
	}
	return card, score, true
}

func insightConfidenceCard(query AnalyticsQuery, aggregate insightAggregate, summary AnalyticsSummary, quality InsightDataQuality, analyticsURL string) (InsightCard, float64, bool) {
	if summary.Events <= 0 {
		return InsightCard{}, 0, false
	}
	accuracyLabel := "accuracy classification unavailable"
	if len(quality.Accuracy) > 0 {
		parts := make([]string, 0, len(quality.Accuracy))
		for _, key := range []usage.Accuracy{usage.AccuracyReported, usage.AccuracyDerived, usage.AccuracyEstimated, usage.AccuracyUnknown} {
			if count := quality.Accuracy[key]; count > 0 {
				parts = append(parts, fmt.Sprintf("%d %s", count, key))
			}
		}
		if len(parts) > 0 {
			accuracyLabel = strings.Join(parts, ", ")
		}
	}
	narrative := fmt.Sprintf("%d of %d events include token totals (%.1f%% coverage); data confidence is %s.", quality.KnownEvents, summary.Events, quality.EventCoverage*100, quality.Confidence)
	if quality.UnknownEvents > 0 {
		narrative += " Unknown totals are excluded from token-volume conclusions."
	}
	card := InsightCard{
		ID:             "data-confidence",
		Category:       insightCategoryConfidence,
		Title:          "Data confidence",
		Narrative:      narrative,
		Observation:    fmt.Sprintf("%.1f%% of events include token totals", quality.EventCoverage*100),
		Evidence:       fmt.Sprintf("Events with totals: %d; events without totals: %d; token accuracy classes: %s.", quality.KnownEvents, quality.UnknownEvents, accuracyLabel),
		Basis:          "events with totals / all events; unavailable totals remain unavailable and do not become zero",
		AnalyticsURL:   analyticsURL,
		AnalyticsQuery: query,
		Qualifiers:     []string{quality.Qualifier},
	}
	score := 1 - quality.EventCoverage
	if aggregate.componentEvents < quality.KnownEvents {
		score = maxFloat(score, float64(quality.KnownEvents-aggregate.componentEvents)/float64(maxInt64(1, quality.KnownEvents)))
	}
	return card, score, true
}

func analyticsInsightURL(query AnalyticsQuery) string {
	values := url.Values{}
	values.Set("period", query.Period)
	values.Set("dimension", query.Dimension)
	if query.From != "" {
		values.Set("from", query.From)
	}
	if query.To != "" {
		values.Set("to", query.To)
	}
	if query.Machine != "" {
		values.Set("machine", query.Machine)
	}
	if query.Provider != "" {
		values.Set("provider", query.Provider)
	}
	if query.Model != "" {
		values.Set("model", query.Model)
	}
	if query.Tool != "" {
		values.Set("tool", query.Tool)
	}
	if query.Project != "" {
		values.Set("project", query.Project)
	}
	if query.Search != "" {
		values.Set("q", query.Search)
	}
	return "/analytics?" + values.Encode()
}

func analyticsDimensionName(dimension string) string {
	switch dimension {
	case "harnesses":
		return "Harnesses"
	case "providers":
		return "Providers"
	case "models":
		return "Models"
	case "machines":
		return "Machines"
	default:
		return "Projects"
	}
}

func absFloat(value float64) float64 {
	if value < 0 {
		return -value
	}
	return value
}

func maxFloat(left, right float64) float64 {
	if left > right {
		return left
	}
	return right
}

func maxInt64(left, right int64) int64 {
	if left > right {
		return left
	}
	return right
}

func parseLocalDay(raw string, loc *time.Location) (time.Time, error) {
	if len(raw) != 10 {
		return time.Time{}, fmt.Errorf("invalid date %q", raw)
	}
	parsed, err := time.ParseInLocation("2006-01-02", raw, loc)
	if err != nil {
		return time.Time{}, err
	}
	if parsed.Format("2006-01-02") != raw {
		return time.Time{}, fmt.Errorf("invalid date %q", raw)
	}
	return time.Date(parsed.Year(), parsed.Month(), parsed.Day(), 0, 0, 0, 0, loc), nil
}

func escapeLikePattern(value string) string {
	replacer := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return "%" + replacer.Replace(value) + "%"
}

func (s *Store) normalizeAnalyticsQuery(query AnalyticsQuery) (AnalyticsQuery, time.Time, time.Time) {
	query.Period = strings.TrimSpace(query.Period)
	query.Dimension = strings.TrimSpace(query.Dimension)
	query.Machine = strings.TrimSpace(query.Machine)
	query.Provider = strings.TrimSpace(query.Provider)
	query.Model = strings.TrimSpace(query.Model)
	query.Tool = strings.TrimSpace(query.Tool)
	query.Project = strings.TrimSpace(query.Project)
	query.Search = strings.TrimSpace(query.Search)
	query.From = strings.TrimSpace(query.From)
	query.To = strings.TrimSpace(query.To)
	query.invalidRange = false

	switch query.Period {
	case "24h", "7d", "30d", "90d", "all":
	default:
		query.Period = "30d"
	}
	switch query.Dimension {
	case "projects", "harnesses", "providers", "models", "machines":
	default:
		query.Dimension = "projects"
	}
	loc := s.reportingLocation()
	now := query.Now.In(loc)
	if query.Now.IsZero() {
		now = time.Now().In(loc)
	}
	today := s.dateOnly(now)

	if query.From != "" || query.To != "" {
		var fromDay, toDay time.Time
		if query.From != "" {
			parsed, err := parseLocalDay(query.From, loc)
			if err != nil {
				query.invalidRange = true
				query.Now = time.Time{}
				return query, time.Time{}, time.Time{}
			}
			fromDay = parsed
		}
		if query.To != "" {
			parsed, err := parseLocalDay(query.To, loc)
			if err != nil {
				query.invalidRange = true
				query.Now = time.Time{}
				return query, time.Time{}, time.Time{}
			}
			toDay = parsed
		}
		var start, end time.Time
		switch {
		case query.From != "" && query.To != "":
			start = fromDay
			end = toDay.AddDate(0, 0, 1)
		case query.From != "":
			start = fromDay
			end = today.AddDate(0, 0, 1)
		default:
			start = toDay
			end = toDay.AddDate(0, 0, 1)
		}
		if !end.After(start) {
			query.invalidRange = true
		}
		query.Now = time.Time{}
		return query, start, end
	}

	end := today.AddDate(0, 0, 1)
	start := time.Time{}
	switch query.Period {
	case "24h":
		end = now
		start = now.Add(-24 * time.Hour)
	case "7d":
		start = today.AddDate(0, 0, -6)
	case "30d":
		start = today.AddDate(0, 0, -29)
	case "90d":
		start = today.AddDate(0, 0, -89)
	}
	query.Now = time.Time{}
	return query, start, end
}

func timestampWindowPredicate(start, end time.Time) (string, []any) {
	paddedStart := start.Add(-24 * time.Hour).UTC().Format("2006-01-02T15:04:05")
	paddedEnd := end.Add(24 * time.Hour).UTC().Format("2006-01-02T15:04:05")
	startEpoch := float64(start.UnixNano()) / 1e9
	endEpoch := float64(end.UnixNano()) / 1e9
	if start.Nanosecond() == 0 && end.Nanosecond() == 0 {
		startNoZ := start.UTC().Format("2006-01-02T15:04:05")
		endNoZ := end.UTC().Format("2006-01-02T15:04:05")
		return "(timestamp >= ? AND timestamp < ? AND ((substr(timestamp, -1) = 'Z' AND timestamp >= ? AND timestamp < ?) OR (substr(timestamp, -1) != 'Z' AND unixepoch(timestamp, 'subsec') >= ? AND unixepoch(timestamp, 'subsec') < ?)))",
			[]any{paddedStart, paddedEnd, startNoZ, endNoZ, startEpoch, endEpoch}
	}
	return "(timestamp >= ? AND timestamp < ? AND unixepoch(timestamp, 'subsec') >= ? AND unixepoch(timestamp, 'subsec') < ?)",
		[]any{paddedStart, paddedEnd, startEpoch, endEpoch}
}

func analyticsWhere(query AnalyticsQuery, start, end time.Time) (string, []any) {
	if query.invalidRange || (!start.IsZero() && !end.IsZero() && !end.After(start)) {
		return "1 = 0", nil
	}
	conditions := []string{"1 = 1"}
	args := make([]any, 0, 14)
	switch {
	case !start.IsZero() && !end.IsZero():
		pred, windowArgs := timestampWindowPredicate(start, end)
		conditions = append(conditions, pred)
		args = append(args, windowArgs...)
	case !end.IsZero():
		paddedEnd := end.Add(24 * time.Hour).UTC().Format("2006-01-02T15:04:05")
		endNoZ := end.UTC().Format("2006-01-02T15:04:05")
		endEpoch := float64(end.UnixNano()) / 1e9
		conditions = append(conditions, "(timestamp < ? AND ((substr(timestamp, -1) = 'Z' AND timestamp < ?) OR (substr(timestamp, -1) != 'Z' AND unixepoch(timestamp, 'subsec') < ?)))")
		args = append(args, paddedEnd, endNoZ, endEpoch)
	}
	if query.Machine != "" {
		conditions = append(conditions, "machine_id = ?")
		args = append(args, query.Machine)
	}
	if query.Provider != "" {
		conditions = append(conditions, "provider = ?")
		args = append(args, query.Provider)
	}
	if query.Model != "" {
		conditions = append(conditions, "COALESCE(NULLIF(canonical_model, ''), raw_model) = ?")
		args = append(args, query.Model)
	}
	if query.Tool != "" {
		conditions = append(conditions, "tool = ?")
		args = append(args, query.Tool)
	}
	if query.Project == UnknownProjectFilter {
		conditions = append(conditions, "project = ''")
	} else if query.Project != "" {
		conditions = append(conditions, "project = ?")
		args = append(args, query.Project)
	}
	if query.Search != "" {
		pattern := escapeLikePattern(query.Search)
		conditions = append(conditions, `(session_id LIKE ? ESCAPE '\' OR project LIKE ? ESCAPE '\')`)
		args = append(args, pattern, pattern)
	}
	return strings.Join(conditions, " AND "), args
}

func analyticsDimensionValue(dimension, machine, provider, effectiveModel, tool, project string) string {
	var val string
	switch dimension {
	case "harnesses":
		val = tool
	case "providers":
		val = provider
	case "models":
		val = effectiveModel
	case "machines":
		val = machine
	default:
		val = project
	}
	if val == "" {
		return "Unknown"
	}
	return val
}

func (s *Store) analyticsBuckets(timestamp, period string, loc *time.Location) (dayKey, bucketKey string, err error) {
	if loc == time.UTC && isCanonicalUTCTimestamp(timestamp) {
		dayKey = timestamp[:10]
		switch period {
		case "24h":
			bucketKey = timestamp[:13] + ":00:00Z"
		case "all":
			bucketKey = timestamp[:7] + "-01"
		default:
			bucketKey = dayKey
		}
		return dayKey, bucketKey, nil
	}
	parsed, err := timeParse(timestamp)
	if err != nil {
		return "", "", err
	}
	local := parsed.In(loc)
	dayKey = local.Format("2006-01-02")
	bucketKey = analyticsBucketKey(local, period)
	return dayKey, bucketKey, nil
}

// analyticsAggregate computes Summary, Points, Breakdown, ShareSeries, and
// SharePoints in a single streaming pass over usage_events so filtered
// analytics views read the matching rows once instead of four times.
func (s *Store) analyticsAggregate(ctx context.Context, query AnalyticsQuery, where string, args []any, start, end time.Time) (AnalyticsSummary, []AnalyticsPoint, []AnalyticsBreakdown, []AnalyticsShareSeries, []AnalyticsSharePoint, error) {
	rows, err := s.readHandle().QueryContext(ctx, `SELECT timestamp, total_tokens, cost,
input_tokens, cache_read_tokens, cache_write_tokens, output_tokens,
session_id, machine_id, provider, tool, project, COALESCE(NULLIF(canonical_model, ''), raw_model)
FROM usage_events WHERE `+where, args...)
	if err != nil {
		return AnalyticsSummary{}, nil, nil, nil, nil, err
	}
	defer rows.Close()

	loc := s.reportingLocation()
	bucketPeriod := query.Period
	if query.From != "" || query.To != "" {
		bucketPeriod = "day"
	}
	var summary AnalyticsSummary
	days := make(map[string]struct{})
	threads := make(map[string]struct{})
	pointsByBucket := make(map[string]AnalyticsPoint)

	type breakdownAccum struct {
		tokens              int64
		events              int64
		sessions            map[string]struct{}
		cachedTokens        int64
		eligibleCacheTokens int64
		cost                float64
		pricedTokens        int64
		hasCost             bool
		cacheSavings        float64
		hasCacheSavings     bool
	}
	breakdownByName := make(map[string]*breakdownAccum)
	bucketDimTokens := make(map[string]map[string]int64)

	type modelSavingsInfo struct {
		eligible          bool
		savingsPerMillion float64
	}
	modelSavingsCache := make(map[string]modelSavingsInfo)
	lookupSavings := func(modelID string) modelSavingsInfo {
		if info, ok := modelSavingsCache[modelID]; ok {
			return info
		}
		var info modelSavingsInfo
		if s.catalog != nil && modelID != "" {
			if _, model, ok := s.catalog.Resolve(modelID); ok {
				p := model.Pricing
				if p.Mode == "standard" && p.InputPricePerMillion != nil && p.CacheReadPricePerMillion != nil {
					diff := *p.InputPricePerMillion - *p.CacheReadPricePerMillion
					if diff < 0 {
						diff = 0
					}
					info = modelSavingsInfo{eligible: true, savingsPerMillion: diff}
				}
			}
		}
		modelSavingsCache[modelID] = info
		return info
	}

	for rows.Next() {
		var timestamp, machine, provider, tool, project, effectiveModel string
		var total, input, cacheRead, cacheWrite, output sql.NullInt64
		var cost sql.NullFloat64
		var session sql.NullString
		if err := rows.Scan(&timestamp, &total, &cost, &input, &cacheRead, &cacheWrite, &output,
			&session, &machine, &provider, &tool, &project, &effectiveModel); err != nil {
			return AnalyticsSummary{}, nil, nil, nil, nil, err
		}
		dayKey, bucketKey, err := s.analyticsBuckets(timestamp, bucketPeriod, loc)
		if err != nil {
			return AnalyticsSummary{}, nil, nil, nil, nil, err
		}

		days[dayKey] = struct{}{}
		summary.Events++
		if !total.Valid {
			summary.UnknownEvents++
		} else {
			summary.Tokens += total.Int64
			if cost.Valid {
				summary.EstimatedCost.PricedTokens += total.Int64
			} else {
				summary.EstimatedCost.UnpricedTokens += total.Int64
			}
		}
		if cost.Valid {
			summary.EstimatedCost.Amount += cost.Float64
		}
		if input.Valid && cacheRead.Valid {
			summary.Cache.CachedTokens += cacheRead.Int64
			summary.Cache.EligibleTokens += input.Int64 + cacheRead.Int64
		}
		var threadKey string
		hasSessionNonEmpty := session.Valid && session.String != ""
		hasSessionTrimmed := hasSessionNonEmpty && strings.TrimSpace(session.String) != ""
		if hasSessionNonEmpty {
			threadKey = machine + "\x1f" + provider + "\x1f" + tool + "\x1f" + session.String
		}
		if hasSessionTrimmed {
			if total.Valid {
				summary.SessionTokens += total.Int64
			}
			threads[threadKey] = struct{}{}
		}

		point := pointsByBucket[bucketKey]
		point.Date = bucketKey
		point.Events++
		if total.Valid {
			point.Tokens += total.Int64
		} else {
			point.UnknownEvents++
		}
		if input.Valid {
			point.InputTokens += input.Int64
		}
		if cacheRead.Valid {
			point.CachedTokens += cacheRead.Int64
		}
		if cacheWrite.Valid {
			point.CachedTokens += cacheWrite.Int64
		}
		if output.Valid {
			point.OutputTokens += output.Int64
		}
		pointsByBucket[bucketKey] = point

		dimName := analyticsDimensionValue(query.Dimension, machine, provider, effectiveModel, tool, project)
		bd := breakdownByName[dimName]
		if bd == nil {
			bd = &breakdownAccum{sessions: make(map[string]struct{})}
			breakdownByName[dimName] = bd
		}
		bd.events++
		if total.Valid {
			bd.tokens += total.Int64
			dimMap := bucketDimTokens[bucketKey]
			if dimMap == nil {
				dimMap = make(map[string]int64)
				bucketDimTokens[bucketKey] = dimMap
			}
			dimMap[dimName] += total.Int64
		}
		if hasSessionNonEmpty {
			bd.sessions[threadKey] = struct{}{}
		}
		if input.Valid && cacheRead.Valid {
			bd.cachedTokens += cacheRead.Int64
			bd.eligibleCacheTokens += input.Int64 + cacheRead.Int64
		}
		if cost.Valid {
			bd.cost += cost.Float64
			bd.hasCost = true
			if total.Valid {
				bd.pricedTokens += total.Int64
			}
		}
		if info := lookupSavings(effectiveModel); info.eligible && cacheRead.Valid && cost.Valid && total.Valid {
			saving := float64(cacheRead.Int64) * info.savingsPerMillion / 1_000_000
			summary.CacheSavings += saving
			summary.HasCacheSavings = true
			summary.CacheSavingsPricedTokens += total.Int64
			bd.cacheSavings += saving
			bd.hasCacheSavings = true
		}
	}
	if err := rows.Err(); err != nil {
		return AnalyticsSummary{}, nil, nil, nil, nil, err
	}

	summary.ActiveDays = int64(len(days))
	summary.Threads = int64(len(threads))
	if summary.ActiveDays > 0 {
		summary.AverageActiveDay = float64(summary.Tokens) / float64(summary.ActiveDays)
	}
	if summary.Cache.EligibleTokens > 0 {
		summary.Cache.HitRate = float64(summary.Cache.CachedTokens) / float64(summary.Cache.EligibleTokens)
	}
	if rate, ok := summary.EffectiveRatePerMillion(); ok {
		summary.EffectiveCostPerMillion = rate
		summary.HasEffectiveCost = true
	}
	if summary.EstimatedCost.PricedTokens <= 0 {
		summary.CacheSavings = 0
		summary.HasCacheSavings = false
		summary.CacheSavingsPricedTokens = 0
	}

	rawPoints := make([]AnalyticsPoint, 0, len(pointsByBucket))
	for _, point := range pointsByBucket {
		point.Label = analyticsPointLabel(point.Date, bucketPeriod, loc)
		rawPoints = append(rawPoints, point)
	}
	sort.Slice(rawPoints, func(left, right int) bool { return rawPoints[left].Date < rawPoints[right].Date })
	points := s.fillAnalyticsPoints(rawPoints, query, start, end)

	var breakdown []AnalyticsBreakdown
	if len(breakdownByName) > 0 {
		breakdown = make([]AnalyticsBreakdown, 0, len(breakdownByName))
		for name, bd := range breakdownByName {
			item := AnalyticsBreakdown{
				Name:                name,
				Tokens:              bd.tokens,
				Events:              bd.events,
				Sessions:            int64(len(bd.sessions)),
				CachedTokens:        bd.cachedTokens,
				EligibleCacheTokens: bd.eligibleCacheTokens,
				PricedTokens:        bd.pricedTokens,
			}
			if summary.Tokens > 0 {
				item.Share = float64(item.Tokens) / float64(summary.Tokens)
			}
			if bd.eligibleCacheTokens > 0 {
				item.CacheHitRate = float64(bd.cachedTokens) / float64(bd.eligibleCacheTokens)
				item.HasCacheRate = true
			}
			if bd.hasCost {
				item.Cost = bd.cost
				item.HasCost = true
			}
			if rate, ok := item.EffectiveRatePerMillion(); ok {
				item.EffectiveCostPerMillion = rate
				item.HasEffectiveCost = true
			}
			if bd.hasCacheSavings && bd.pricedTokens > 0 {
				item.CacheSavings = bd.cacheSavings
				item.HasCacheSavings = true
			}
			breakdown = append(breakdown, item)
		}
		sort.Slice(breakdown, func(left, right int) bool {
			if breakdown[left].Tokens == breakdown[right].Tokens {
				return breakdown[left].Name < breakdown[right].Name
			}
			return breakdown[left].Tokens > breakdown[right].Tokens
		})
	}

	const visibleSeries = 5
	var series []AnalyticsShareSeries
	var sharePoints []AnalyticsSharePoint
	if len(breakdown) > 0 {
		series = make([]AnalyticsShareSeries, 0, visibleSeries+1)
		selected := make(map[string]int, visibleSeries)
		for _, item := range breakdown {
			if len(series) >= visibleSeries {
				break
			}
			selected[item.Name] = len(series)
			entry := AnalyticsShareSeries{Name: item.Name, Tokens: item.Tokens}
			if summary.Tokens > 0 {
				entry.Share = float64(item.Tokens) / float64(summary.Tokens)
			}
			series = append(series, entry)
		}
		if len(breakdown) > visibleSeries {
			other := AnalyticsShareSeries{Name: "Other"}
			for _, item := range breakdown[visibleSeries:] {
				other.Tokens += item.Tokens
			}
			if summary.Tokens > 0 {
				other.Share = float64(other.Tokens) / float64(summary.Tokens)
			}
			series = append(series, other)
		}
		shareByDate := make(map[string]AnalyticsSharePoint, len(pointsByBucket))
		for bucketKey, pt := range pointsByBucket {
			sp := AnalyticsSharePoint{
				Date:          bucketKey,
				Tokens:        pt.Tokens,
				UnknownEvents: pt.UnknownEvents,
				Values:        make([]AnalyticsShareSeries, len(series)),
			}
			copy(sp.Values, series)
			for index := range sp.Values {
				sp.Values[index].Tokens = 0
				sp.Values[index].Share = 0
			}
			for name, tokens := range bucketDimTokens[bucketKey] {
				index, ok := selected[name]
				if !ok && len(series) > visibleSeries {
					index = len(series) - 1
					ok = true
				}
				if ok {
					sp.Values[index].Tokens += tokens
				}
			}
			shareByDate[bucketKey] = sp
		}
		sharePoints = s.fillAnalyticsSharePoints(shareByDate, series, query, start, end)
	}

	return summary, points, breakdown, series, sharePoints, nil
}

func (s *Store) fillAnalyticsPoints(points []AnalyticsPoint, query AnalyticsQuery, start, end time.Time) []AnalyticsPoint {
	if len(points) == 0 || query.invalidRange || (!start.IsZero() && !end.IsZero() && !end.After(start)) {
		return points
	}
	bucketPeriod := query.Period
	if query.From != "" || query.To != "" {
		bucketPeriod = "day"
	}
	byDate := make(map[string]AnalyticsPoint, len(points))
	for _, point := range points {
		byDate[point.Date] = point
	}

	location := s.reportingLocation()
	var first, last time.Time
	var step func(time.Time) time.Time
	switch bucketPeriod {
	case "24h":
		startLocal := start.In(location)
		endLocal := end.In(location)
		first = truncateLocalHour(startLocal)
		last = truncateLocalHour(endLocal).Add(time.Hour)
		step = func(value time.Time) time.Time { return value.Add(time.Hour) }
	case "all":
		parsed, err := time.Parse("2006-01-02", points[0].Date)
		if err != nil {
			return points
		}
		first = time.Date(parsed.Year(), parsed.Month(), 1, 0, 0, 0, 0, location)
		endDate := end.Add(-time.Nanosecond).In(location)
		last = time.Date(endDate.Year(), endDate.Month(), 1, 0, 0, 0, 0, location).AddDate(0, 1, 0)
		step = func(value time.Time) time.Time { return value.AddDate(0, 1, 0) }
	default:
		first = s.dateOnly(start)
		last = s.dateOnly(end)
		step = func(value time.Time) time.Time { return value.AddDate(0, 0, 1) }
	}

	result := make([]AnalyticsPoint, 0, len(points))
	for cursor := first; cursor.Before(last); cursor = step(cursor) {
		key := cursor.Format("2006-01-02")
		if bucketPeriod == "24h" {
			key = cursor.UTC().Format(time.RFC3339)
		} else if bucketPeriod == "all" {
			key = cursor.Format("2006-01-02")
		}
		point, ok := byDate[key]
		if !ok {
			point = AnalyticsPoint{Date: key}
		}
		point.Label = analyticsPointLabel(point.Date, bucketPeriod, location)
		result = append(result, point)
	}
	return result
}

func analyticsPointLabel(date, period string, location *time.Location) string {
	if period == "24h" {
		parsed, err := time.Parse(time.RFC3339, date)
		if err != nil {
			return date
		}
		return parsed.In(location).Format("Jan 2 15:00")
	}
	parsed, err := time.Parse("2006-01-02", date)
	if err != nil {
		return date
	}
	if period == "all" {
		return parsed.Format("Jan 2006")
	}
	return parsed.Format("Jan 2")
}

func truncateLocalHour(t time.Time) time.Time {
	return t.Add(-time.Duration(t.Minute())*time.Minute - time.Duration(t.Second())*time.Second - time.Duration(t.Nanosecond()))
}

func analyticsBucketKey(local time.Time, period string) string {
	switch period {
	case "24h":
		return truncateLocalHour(local).UTC().Format(time.RFC3339)
	case "all":
		return local.Format("2006-01") + "-01"
	default:
		return local.Format("2006-01-02")
	}
}

func (s *Store) fillAnalyticsSharePoints(byDate map[string]AnalyticsSharePoint, series []AnalyticsShareSeries, query AnalyticsQuery, start, end time.Time) []AnalyticsSharePoint {
	if len(byDate) == 0 {
		return nil
	}
	bucketPeriod := query.Period
	if query.From != "" || query.To != "" {
		bucketPeriod = "day"
	}
	seed := make([]AnalyticsPoint, 0, len(byDate))
	for _, point := range byDate {
		seed = append(seed, AnalyticsPoint{Date: point.Date})
	}
	sort.Slice(seed, func(left, right int) bool { return seed[left].Date < seed[right].Date })
	filled := s.fillAnalyticsPoints(seed, query, start, end)
	result := make([]AnalyticsSharePoint, 0, len(filled))
	for _, base := range filled {
		point, ok := byDate[base.Date]
		if !ok {
			point = AnalyticsSharePoint{Date: base.Date, Values: make([]AnalyticsShareSeries, len(series))}
			copy(point.Values, series)
			for index := range point.Values {
				point.Values[index].Tokens = 0
				point.Values[index].Share = 0
			}
		}
		point.Label = analyticsPointLabel(point.Date, bucketPeriod, s.reportingLocation())
		if point.Tokens > 0 {
			for index := range point.Values {
				point.Values[index].Share = float64(point.Values[index].Tokens) / float64(point.Tokens)
			}
		}
		result = append(result, point)
	}
	return result
}

// AnalyticsSessions returns the recent sessions matching query.
func (s *Store) AnalyticsSessions(ctx context.Context, query AnalyticsQuery) ([]AnalyticsSession, error) {
	s.observeRead("analytics-sessions")
	query, start, end := s.normalizeAnalyticsQuery(query)
	where, args := analyticsWhere(query, start, end)
	return s.analyticsSessions(ctx, where, args)
}

func (s *Store) analyticsSessions(ctx context.Context, where string, args []any) ([]AnalyticsSession, error) {
	rows, err := s.readHandle().QueryContext(ctx, `SELECT
MAX(timestamp),
MAX(NULLIF(session_id, '')),
machine_id,
provider,
COALESCE(NULLIF(MAX(NULLIF(canonical_model, '')), ''), MAX(raw_model)),
MAX(tool),
MAX(project),
COALESCE(SUM(total_tokens), 0),
COUNT(*),
COALESCE(SUM(CASE WHEN total_tokens IS NULL THEN 1 ELSE 0 END), 0)
FROM usage_events WHERE `+where+` AND NULLIF(session_id, '') IS NOT NULL
GROUP BY COALESCE(NULLIF(session_id, ''), event_id), machine_id, provider, tool
ORDER BY 1 DESC LIMIT 12`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []AnalyticsSession
	for rows.Next() {
		var item AnalyticsSession
		var sessionID, project sql.NullString
		if err := rows.Scan(&item.Timestamp, &sessionID, &item.Machine, &item.Provider, &item.Model, &item.Tool, &project, &item.Tokens, &item.Events, &item.UnknownEvents); err != nil {
			return nil, err
		}
		item.SessionID = sessionID.String
		item.Project = project.String
		result = append(result, item)
	}
	return result, rows.Err()
}

func (s *Store) analyticsFacets(ctx context.Context) (AnalyticsFacets, error) {
	var result AnalyticsFacets
	queries := []struct {
		target     *[]string
		expression string
		sql        string
	}{
		{target: &result.Machines, expression: "NULLIF(machine_id, '')"},
		{target: &result.Providers, expression: "NULLIF(provider, '')"},
		{target: &result.Models, expression: "NULLIF(COALESCE(NULLIF(canonical_model, ''), raw_model), '')"},
		{target: &result.Tools, expression: "NULLIF(tool, '')"},
		{target: &result.Projects, sql: `SELECT DISTINCT project FROM usage_events WHERE project != '' ORDER BY 1`},
	}
	for _, item := range queries {
		querySQL := item.sql
		if querySQL == "" {
			querySQL = `SELECT DISTINCT ` + item.expression + ` FROM usage_events WHERE ` + item.expression + ` IS NOT NULL ORDER BY 1`
		}
		rows, err := s.readHandle().QueryContext(ctx, querySQL)
		if err != nil {
			return AnalyticsFacets{}, err
		}
		for rows.Next() {
			var value string
			if err := rows.Scan(&value); err != nil {
				rows.Close()
				return AnalyticsFacets{}, err
			}
			*item.target = append(*item.target, value)
		}
		if err := rows.Close(); err != nil {
			return AnalyticsFacets{}, err
		}
	}
	return result, nil
}

// facetsCacheTTL bounds how long cached filter facets may be served without
// any ingest writing to the store; the ingest path updates them incrementally.
// The facets are filter-independent distinct-value scans, the single most
// expensive part of Store.Analytics on a large database, and every dashboard
// page needs them — so repeat renders within the TTL reuse one compute.
const facetsCacheTTL = time.Minute

func cloneAnalyticsFacets(facets AnalyticsFacets) AnalyticsFacets {
	return AnalyticsFacets{
		Machines:  slices.Clone(facets.Machines),
		Providers: slices.Clone(facets.Providers),
		Models:    slices.Clone(facets.Models),
		Tools:     slices.Clone(facets.Tools),
		Projects:  slices.Clone(facets.Projects),
	}
}

func insertSortedUnique(existing []string, additions map[string]struct{}) ([]string, bool) {
	if len(additions) == 0 {
		return existing, false
	}
	var missing []string
	for value := range additions {
		if value == "" {
			continue
		}
		if _, found := slices.BinarySearch(existing, value); !found {
			missing = append(missing, value)
		}
	}
	if len(missing) == 0 {
		return existing, false
	}
	merged := make([]string, len(existing)+len(missing))
	copy(merged, existing)
	copy(merged[len(existing):], missing)
	slices.Sort(merged)
	return merged, true
}

// Facets returns the distinct machines, providers, models, and tools present
// in the store. Unlike Analytics it costs only the facet queries, so handlers
// that need just the filter values do not pay for the full aggregation.
func (s *Store) currentFacetsGeneration() uint64 {
	s.facetsMu.RLock()
	gen := s.facetsGeneration
	s.facetsMu.RUnlock()
	return gen
}

func (s *Store) Facets(ctx context.Context) (AnalyticsFacets, error) {
	s.facetsMu.RLock()
	if s.facetsCache != nil && time.Since(s.facetsFetched) < facetsCacheTTL {
		cloned := cloneAnalyticsFacets(*s.facetsCache)
		s.facetsMu.RUnlock()
		return cloned, nil
	}
	s.facetsMu.RUnlock()

	s.facetsMu.Lock()
	defer s.facetsMu.Unlock()
	if s.facetsCache != nil && time.Since(s.facetsFetched) < facetsCacheTTL {
		return cloneAnalyticsFacets(*s.facetsCache), nil
	}
	gen := s.facetsGeneration
	result, err := s.analyticsFacets(ctx)
	if err != nil {
		return AnalyticsFacets{}, err
	}
	if s.facetsGeneration == gen {
		cached := cloneAnalyticsFacets(result)
		s.facetsCache = &cached
		s.facetsFetched = time.Now()
	}
	return cloneAnalyticsFacets(result), nil
}

func (s *Store) mergeFacetsCache(expectedGen uint64, machines, providers, models, tools, projects map[string]struct{}) {
	s.facetsMu.Lock()
	defer s.facetsMu.Unlock()
	if s.facetsGeneration != expectedGen {
		if s.facetsCache != nil {
			s.facetsCache = nil
			s.facetsGeneration++
		}
		return
	}
	if s.facetsCache == nil {
		return
	}
	if time.Since(s.facetsFetched) >= facetsCacheTTL {
		s.facetsCache = nil
		return
	}
	nextMachines, mChanged := insertSortedUnique(s.facetsCache.Machines, machines)
	nextProviders, pChanged := insertSortedUnique(s.facetsCache.Providers, providers)
	nextModels, modChanged := insertSortedUnique(s.facetsCache.Models, models)
	nextTools, tChanged := insertSortedUnique(s.facetsCache.Tools, tools)
	nextProjects, projChanged := insertSortedUnique(s.facetsCache.Projects, projects)
	if !mChanged && !pChanged && !modChanged && !tChanged && !projChanged {
		return
	}
	s.facetsCache = &AnalyticsFacets{
		Machines:  nextMachines,
		Providers: nextProviders,
		Models:    nextModels,
		Tools:     nextTools,
		Projects:  nextProjects,
	}
}

func (s *Store) invalidateFacetsCache() {
	s.facetsMu.Lock()
	s.facetsCache = nil
	s.facetsGeneration++
	s.facetsMu.Unlock()
}

// codexAggregateRows is the SQL form of isAggregateCodexEvent.
const codexAggregateRows = `adapter = 'codex'
AND input_tokens IS NULL AND output_tokens IS NULL
AND cache_read_tokens IS NULL AND cache_write_tokens IS NULL`

// codexDetailedRows selects the rows that rollout events wrote, as opposed to
// thread aggregates.
const codexDetailedRows = `adapter = 'codex'
AND (input_tokens IS NOT NULL OR output_tokens IS NOT NULL OR cache_read_tokens IS NOT NULL OR cache_write_tokens IS NOT NULL)`

// ExportEvents returns the stored events in a form that Ingest can replay into
// another store. A Codex residual row holds only the uncovered part of its
// thread total, but Ingest reads an aggregate event as the whole total, so the
// recorded total is put back. It is capped at what this store still counts for
// the thread, because a purge can remove detailed rows and leave the total.
func (s *Store) ExportEvents(ctx context.Context) ([]usage.Event, error) {
	// One statement, so residual rows and thread totals share a snapshot.
	return s.queryEvents(ctx, `CASE WHEN `+codexAggregateRows+`
AND total_tokens IS NOT NULL
THEN COALESCE((SELECT MIN(t.source_total, usage_events.total_tokens + (
  SELECT COALESCE(SUM(total_tokens), 0) FROM usage_events AS detail
  WHERE detail.machine_id = t.machine_id AND detail.session_id = t.session_id AND `+codexDetailedRows+`))
FROM codex_thread_totals AS t
WHERE t.machine_id = usage_events.machine_id AND t.session_id = usage_events.session_id), total_tokens)
ELSE total_tokens END`)
}

// Events returns the stored rows as accounting sees them.
func (s *Store) Events(ctx context.Context) ([]usage.Event, error) {
	return s.queryEvents(ctx, "total_tokens")
}

func (s *Store) queryEvents(ctx context.Context, totalColumn string) ([]usage.Event, error) {
	rows, err := s.readHandle().QueryContext(ctx, `SELECT event_id, timestamp, machine_id, project, account_key, provider, raw_model, canonical_model, tool,
input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, cache_write_1h_tokens, reasoning_tokens, `+totalColumn+`,
cost, cost_estimated, currency, session_id, duration_ms, token_accuracy, adapter, adapter_version,
user_turns, tool_calls
FROM usage_events ORDER BY timestamp, event_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var events []usage.Event
	for rows.Next() {
		var event usage.Event
		var timestamp string
		var canonicalModel string
		var input, output, cacheRead, cacheWrite, cacheWrite1h, reasoning, total, duration sql.NullInt64
		var cost sql.NullFloat64
		var costEstimated int
		var session sql.NullString
		var accuracy, adapter, adapterVersion string
		var userTurns, toolCalls int64
		if err := rows.Scan(&event.EventID, &timestamp, &event.MachineID, &event.Project, &event.AccountKey, &event.Provider, &event.Model, &canonicalModel, &event.Tool,
			&input, &output, &cacheRead, &cacheWrite, &cacheWrite1h, &reasoning, &total, &cost, &costEstimated, &event.Currency, &session, &duration, &accuracy, &adapter, &adapterVersion,
			&userTurns, &toolCalls); err != nil {
			return nil, err
		}
		parsed, err := timeParse(timestamp)
		if err != nil {
			return nil, err
		}
		event.SchemaVersion = usage.SchemaVersion
		event.Timestamp = parsed
		event.CanonicalModel = canonicalModel
		event.InputTokens = nullInt64(input)
		event.OutputTokens = nullInt64(output)
		event.CacheReadTokens = nullInt64(cacheRead)
		event.CacheWriteTokens = nullInt64(cacheWrite)
		event.CacheWrite1hTokens = nullInt64(cacheWrite1h)
		event.ReasoningTokens = nullInt64(reasoning)
		event.TotalTokens = nullInt64(total)
		event.DurationMS = nullInt64(duration)
		event.Cost = nullFloat64(cost)
		event.CostEstimated = costEstimated != 0
		event.SessionID = session.String
		event.TokenAccuracy = usage.Accuracy(accuracy)
		event.Source = usage.Source{Adapter: adapter, AdapterVersion: adapterVersion}
		if userTurns > 0 || toolCalls > 0 {
			meta := make(map[string]any, 2)
			if userTurns > 0 {
				meta["tokemon_user_turns"] = userTurns
			}
			if toolCalls > 0 {
				meta["tokemon_tool_calls"] = toolCalls
			}
			event.Metadata = meta
		}
		events = append(events, event)
	}
	return events, rows.Err()
}

func timeParse(value string) (time.Time, error) {
	return time.Parse(time.RFC3339Nano, value)
}

func isCanonicalUTCTimestamp(timestamp string) bool {
	if len(timestamp) < 20 || timestamp[10] != 'T' || timestamp[13] != ':' || timestamp[16] != ':' || timestamp[len(timestamp)-1] != 'Z' {
		return false
	}
	if len(timestamp) > 20 {
		if timestamp[19] != '.' || len(timestamp) == 21 || !isASCIIDigits(timestamp[20:len(timestamp)-1]) {
			return false
		}
	}
	return isASCIIDigits(timestamp[0:4]) && timestamp[4] == '-' && isASCIIDigits(timestamp[5:7]) && timestamp[7] == '-' && isASCIIDigits(timestamp[8:10]) &&
		isASCIIDigits(timestamp[11:13]) && isASCIIDigits(timestamp[14:16]) && isASCIIDigits(timestamp[17:19]) &&
		timestamp[11:13] <= "23" && timestamp[14:16] <= "59" && timestamp[17:19] <= "59" &&
		isCalendarDate(timestamp[0:4], timestamp[5:7], timestamp[8:10])
}

// localDayBucket returns the calendar-day key for one stored timestamp.
// Timestamps are always written by this store as UTC RFC3339 (trailing Z), so
// when the reporting location is UTC the day is simply the string's date
// prefix — no per-row parse, location lookup, or format allocation. Any other
// reporting location and any non-canonical value (including legacy rows with
// explicit offsets) take the full-parse path, preserving the previous
// behavior and error reporting for malformed values.
func (s *Store) localDayBucket(timestamp string) (string, error) {
	loc := s.reportingLocation()
	// The guard validates the full canonical shape, including a real calendar
	// date and a plausible time of day: in-range values like 2026-13-01,
	// 2026-02-30, or 2026-11-05T99:99:99Z must fall through to the parse so
	// the previous error behavior is preserved instead of silently bucketing
	// an impossible date.
	if loc == time.UTC && isCanonicalUTCTimestamp(timestamp) {
		return timestamp[:10], nil
	}
	parsed, err := timeParse(timestamp)
	if err != nil {
		return "", err
	}
	return parsed.In(loc).Format("2006-01-02"), nil
}

// isCalendarDate reports whether the year/month/day strings form a real
// calendar date, so the fast path never accepts a value the parser would
// reject (month 13, February 30, non-leap February 29).
func isCalendarDate(year, month, day string) bool {
	if month <= "00" || month > "12" || day <= "00" || day > "31" {
		return false
	}
	var y int
	for index := 0; index < 4; index++ {
		y = y*10 + int(year[index]-'0')
	}
	var m int
	for index := 0; index < 2; index++ {
		m = m*10 + int(month[index]-'0')
	}
	var d int
	for index := 0; index < 2; index++ {
		d = d*10 + int(day[index]-'0')
	}
	daysInMonth := [12]int{31, 28, 31, 30, 31, 30, 31, 31, 30, 31, 30, 31}
	if m == 2 && (y%4 == 0 && (y%100 != 0 || y%400 == 0)) {
		return d <= 29
	}
	return d <= daysInMonth[m-1]
}

func isASCIIDigits(value string) bool {
	for index := 0; index < len(value); index++ {
		if character := value[index]; character < '0' || character > '9' {
			return false
		}
	}
	return true
}

func nullInt64(value sql.NullInt64) *int64 {
	if !value.Valid {
		return nil
	}
	return usage.Int64(value.Int64)
}

func nullFloat64(value sql.NullFloat64) *float64 {
	if !value.Valid {
		return nil
	}
	return usage.Float64(value.Float64)
}

func (s *Store) PurgeBefore(ctx context.Context, before string) (int64, error) {
	if len(before) != 10 {
		return 0, fmt.Errorf("before must be YYYY-MM-DD")
	}
	cutoff, err := time.Parse(time.DateOnly, before)
	if err != nil {
		return 0, fmt.Errorf("before must be YYYY-MM-DD: %w", err)
	}
	paddedCutoff := cutoff.Add(24 * time.Hour).UTC().Format("2006-01-02T15:04:05")
	cutoffNoZ := cutoff.UTC().Format("2006-01-02T15:04:05")
	cutoffEpoch := float64(cutoff.UnixNano()) / 1e9
	result, err := s.db.ExecContext(
		ctx,
		`DELETE FROM usage_events WHERE timestamp < ? AND ((substr(timestamp, -1) = 'Z' AND timestamp < ?) OR (substr(timestamp, -1) != 'Z' AND unixepoch(timestamp, 'subsec') < ?))`,
		paddedCutoff, cutoffNoZ, cutoffEpoch,
	)
	if err != nil {
		return 0, err
	}
	deleted, err := result.RowsAffected()
	if err != nil {
		return 0, err
	}
	if deleted > 0 {
		s.invalidateFacetsCache()
		s.invalidateQuotaCache()
		s.invalidateObservedCache()
		s.invalidateRecentCache()
	}
	return deleted, nil
}
