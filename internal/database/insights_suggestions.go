package database

import (
	"database/sql"
	"fmt"
	"sort"
	"strings"
	"time"
)

// UsageSuggestion is one deterministic, metadata-only action ranked by the
// tokens it involves. It is computed exclusively from per-request usage
// metadata (token counts, timestamps, session/machine/tool labels); prompts,
// responses, tool names, and conversation titles are never inspected.
// Tool and Machine narrow the /sessions URL that opens the sessions behind
// the suggestion; they are empty when the evidence spans the whole filter.
type UsageSuggestion struct {
	Rule           string `json:"rule"`
	Title          string `json:"title"`
	Evidence       string `json:"evidence"`
	TokensInvolved int64  `json:"tokens_involved"`
	Tool           string `json:"tool,omitempty"`
	Machine        string `json:"machine,omitempty"`
}

// Suggestion rule thresholds. Each rule fires only on a lower-bound token sum
// or a minimum event/session count, so thin or partially unknown evidence can
// suppress a suggestion but never fabricate one.
const (
	suggestionMaxCount = 3

	// Rule "start-fresh-sooner": prompt input above this many tokens marks an
	// oversized request; the rule fires when enough such events hold a
	// meaningful share of all evaluated prompt tokens.
	suggestionLargePromptTokens    = 200_000
	suggestionLargePromptMinEvents = 3
	suggestionLargePromptMinShare  = 0.10

	// Rule "trim-startup-context": first-request prompt re-sent by every
	// follow-up request; fires on enough multi-request sessions and total
	// re-sent tokens.
	suggestionStartupMinSessions = 3
	suggestionStartupMinTokens   = 1_000_000

	// Rule "compare-machines": the same tool starts sessions with a
	// substantially larger first prompt on one machine than another.
	suggestionMachineMinSessions    = 3
	suggestionMachineMinRatio       = 2.0
	suggestionMachineMinDeltaTokens = 50_000

	// Rule "avoid-cold-resumes": a request after this much idle time inside a
	// session has lost its prompt cache and re-pays uncached input and cache
	// writes.
	suggestionColdGap       = time.Hour
	suggestionColdMinEvents = 3
	suggestionColdMinTokens = 200_000
)

// aggregateOnlySuggestionSources lists adapter and tool labels whose events
// are multi-request session/model aggregates rather than individual requests
// (verified against internal/adapters: opencode session snapshots, copilot-cli
// usage aggregates, zcode session aggregates, hermes-agent per-model and
// session-residual rows). Both spellings are matched because older rows may
// carry the short tool label. Codex aggregate thread-snapshot/residual rows
// are excluded separately: they carry no per-request token breakdown.
var aggregateOnlySuggestionSources = map[string]struct{}{
	"opencode":     {},
	"copilot":      {},
	"copilot-cli":  {},
	"zcode":        {},
	"hermes":       {},
	"hermes-agent": {},
}

// isPerRequestSuggestionEvent reports whether one usage_events row represents
// an individual request whose token metadata can back a suggestion.
func isPerRequestSuggestionEvent(tool, adapter string, input, cacheRead, cacheWrite sql.NullInt64) bool {
	if _, ok := aggregateOnlySuggestionSources[strings.ToLower(strings.TrimSpace(tool))]; ok {
		return false
	}
	if _, ok := aggregateOnlySuggestionSources[strings.ToLower(strings.TrimSpace(adapter))]; ok {
		return false
	}
	// Total-only rows (Codex thread-snapshot/residual aggregates) carry no
	// per-request breakdown and are not requests.
	return input.Valid || cacheRead.Valid || cacheWrite.Valid
}

// suggestionPromptTokens sums the reported prompt components of one request.
// NULL cache components count as zero: every rule fires on a lower-bound sum
// or a minimum count, so unreported components can only shrink a suggestion,
// never fabricate one. cache_write_1h_tokens is deliberately not added: it is
// a subset of cache_write_tokens (internal/catalog Estimate subtracts it
// before pricing), so adding it would double-count one-hour cache writes.
func suggestionPromptTokens(input, cacheRead, cacheWrite sql.NullInt64) int64 {
	var total int64
	if input.Valid {
		total += input.Int64
	}
	if cacheRead.Valid {
		total += cacheRead.Int64
	}
	if cacheWrite.Valid {
		total += cacheWrite.Int64
	}
	return total
}

// suggestionTokenLabel formats a token count compactly for evidence strings.
func suggestionTokenLabel(value int64) string {
	switch {
	case value >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(value)/1_000_000)
	case value >= 1_000:
		return fmt.Sprintf("%.0fK", float64(value)/1_000)
	default:
		return fmt.Sprintf("%d", value)
	}
}

// dominantSuggestionKey returns the key with the largest count, breaking ties
// lexicographically so the result is deterministic. Empty when counts is empty.
func dominantSuggestionKey(counts map[string]int64) string {
	best := ""
	bestCount := int64(-1)
	for key, count := range counts {
		if count > bestCount || (count == bestCount && key < best) {
			best, bestCount = key, count
		}
	}
	return best
}

// dominantSuggestionPair returns the tool and machine of the
// tool + "\x1f" + machine key with the largest weight, breaking ties
// lexicographically. Because the pair is tracked jointly, a populated tool
// and machine always co-occur in the underlying events. Either component is
// empty when the winning events never reported it.
func dominantSuggestionPair(pairs map[string]int64) (tool, machine string) {
	best := dominantSuggestionKey(pairs)
	if best == "" {
		return "", ""
	}
	tool, machine, _ = strings.Cut(best, "\x1f")
	return tool, machine
}

// suggestionMachineStarts accumulates first-request prompt sizes for one
// (tool, machine) pair.
type suggestionMachineStarts struct {
	sessions int64
	sum      int64
}

// suggestionAccumulator evaluates the four suggestion rules over one ordered
// scan of usage_events. The scan must be ordered by machine_id, tool,
// session_id, timestamp, event_id (the InsightsForensics session ordering) so
// each session's rows are contiguous and chronological.
type suggestionAccumulator struct {
	// Rule "start-fresh-sooner".
	rule1Events       int64
	rule1PromptTokens int64
	rule1LargeEvents  int64
	rule1LargeTokens  int64
	// rule1Pairs attributes oversized events jointly by tool + "\x1f" +
	// machine, weighted by prompt tokens, so the sessions URL never combines
	// a tool and a machine that never co-occur.
	rule1Pairs map[string]int64

	// Rule "trim-startup-context".
	rule2Sessions  int64
	rule2Followups int64
	rule2Tokens    int64
	rule2Tools     map[string]int64

	// Rule "compare-machines", keyed by tool + "\x1f" + machine.
	rule3 map[string]*suggestionMachineStarts

	// Rule "avoid-cold-resumes".
	rule4Events int64
	rule4Tokens int64
	rule4Tools  map[string]int64

	// Current session state (rules 2, 3, 4).
	sessionActive      bool
	sessionKey         string
	sessionTool        string
	sessionMachine     string
	sessionRequests    int64
	sessionFirstPrompt int64
	sessionFirstKnown  bool
	sessionLastTime    time.Time
	sessionHasLastTime bool
}

func newSuggestionAccumulator() *suggestionAccumulator {
	return &suggestionAccumulator{
		rule1Pairs: make(map[string]int64),
		rule2Tools: make(map[string]int64),
		rule3:      make(map[string]*suggestionMachineStarts),
		rule4Tools: make(map[string]int64),
	}
}

// observe folds one scanned row into the accumulator. Rows that are not
// per-request events are ignored entirely.
func (a *suggestionAccumulator) observe(parsedAt time.Time, parseErr error, machine, tool, adapter, sessionID string, input, cacheRead, cacheWrite sql.NullInt64) {
	if !isPerRequestSuggestionEvent(tool, adapter, input, cacheRead, cacheWrite) {
		return
	}
	toolNorm := strings.ToLower(strings.TrimSpace(tool))
	machine = strings.TrimSpace(machine)

	// Rule 1 evaluates every eligible request with a reported input component.
	if input.Valid {
		prompt := suggestionPromptTokens(input, cacheRead, cacheWrite)
		a.rule1Events++
		a.rule1PromptTokens += prompt
		if prompt > suggestionLargePromptTokens {
			a.rule1LargeEvents++
			a.rule1LargeTokens += prompt
			a.rule1Pairs[toolNorm+"\x1f"+machine] += prompt
		}
	}

	if sessionID == "" {
		a.flushSession()
		return
	}
	sessionKey := machine + "\x1f" + tool + "\x1f" + sessionID
	if !a.sessionActive || a.sessionKey != sessionKey {
		a.flushSession()
		a.sessionActive = true
		a.sessionKey = sessionKey
		a.sessionTool = toolNorm
		a.sessionMachine = machine
	}
	a.sessionRequests++
	if a.sessionRequests == 1 && input.Valid {
		a.sessionFirstPrompt = suggestionPromptTokens(input, cacheRead, cacheWrite)
		a.sessionFirstKnown = true
	}

	// Rule 4: a request after a >= 1h idle gap inside the session re-pays
	// uncached input plus cache writes. Requires a reported input component;
	// an unreported cache-write component counts as zero (lower bound).
	if a.sessionHasLastTime && parseErr == nil && input.Valid {
		gap := parsedAt.Sub(a.sessionLastTime)
		if gap < 0 {
			gap = 0
		}
		if gap >= suggestionColdGap {
			coldTokens := input.Int64
			if cacheWrite.Valid {
				coldTokens += cacheWrite.Int64
			}
			a.rule4Events++
			a.rule4Tokens += coldTokens
			if toolNorm != "" {
				a.rule4Tools[toolNorm]++
			}
		}
	}
	if parseErr == nil {
		a.sessionLastTime = parsedAt
		a.sessionHasLastTime = true
	}
}

// flushSession closes the current session, folding it into rules 2 and 3.
func (a *suggestionAccumulator) flushSession() {
	if !a.sessionActive {
		return
	}
	if a.sessionFirstKnown {
		// Rule 3: every session with a known opening prompt votes for its
		// (tool, machine) starting context.
		key := a.sessionTool + "\x1f" + a.sessionMachine
		starts := a.rule3[key]
		if starts == nil {
			starts = &suggestionMachineStarts{}
			a.rule3[key] = starts
		}
		starts.sessions++
		starts.sum += a.sessionFirstPrompt

		// Rule 2: the opening prompt is re-sent by every follow-up request.
		if a.sessionRequests >= 2 {
			followups := a.sessionRequests - 1
			tokens := a.sessionFirstPrompt * followups
			a.rule2Sessions++
			a.rule2Followups += followups
			a.rule2Tokens += tokens
			if a.sessionTool != "" {
				a.rule2Tools[a.sessionTool] += tokens
			}
		}
	}
	a.sessionActive = false
	a.sessionKey = ""
	a.sessionRequests = 0
	a.sessionFirstPrompt = 0
	a.sessionFirstKnown = false
	a.sessionLastTime = time.Time{}
	a.sessionHasLastTime = false
}

// build evaluates the four rules and returns at most suggestionMaxCount
// suggestions ranked by tokens involved (descending), then by rule ID for a
// stable order. It returns nil when no rule has enough evidence.
func (a *suggestionAccumulator) build() []UsageSuggestion {
	a.flushSession()
	var candidates []UsageSuggestion

	// Rule 1: oversized prompt input share.
	if a.rule1LargeEvents >= suggestionLargePromptMinEvents && a.rule1PromptTokens > 0 &&
		float64(a.rule1LargeTokens)/float64(a.rule1PromptTokens) >= suggestionLargePromptMinShare {
		share := float64(a.rule1LargeTokens) / float64(a.rule1PromptTokens)
		tool, machine := dominantSuggestionPair(a.rule1Pairs)
		candidates = append(candidates, UsageSuggestion{
			Rule:  "start-fresh-sooner",
			Title: "Start fresh sooner",
			Evidence: fmt.Sprintf("%d of %d per-request events hold more than %s tokens of prompt input (%.0f%% of prompt tokens); %s tokens involved",
				a.rule1LargeEvents, a.rule1Events, suggestionTokenLabel(suggestionLargePromptTokens), share*100, suggestionTokenLabel(a.rule1LargeTokens)),
			TokensInvolved: a.rule1LargeTokens,
			Tool:           tool,
			Machine:        machine,
		})
	}

	// Rule 2: opening context re-sent by follow-up requests.
	if a.rule2Sessions >= suggestionStartupMinSessions && a.rule2Tokens >= suggestionStartupMinTokens {
		candidates = append(candidates, UsageSuggestion{
			Rule:  "trim-startup-context",
			Title: "Trim what loads at startup",
			Evidence: fmt.Sprintf("%d sessions re-send their opening context across %d follow-up requests; %s tokens involved",
				a.rule2Sessions, a.rule2Followups, suggestionTokenLabel(a.rule2Tokens)),
			TokensInvolved: a.rule2Tokens,
			Tool:           dominantSuggestionKey(a.rule2Tools),
		})
	}

	// Rule 3: same tool, substantially larger opening context on one machine.
	type machineCandidate struct {
		tool, machine string
		avg           float64
		sessions      int64
	}
	bestRule3Tokens := int64(0)
	var bestRule3 *UsageSuggestion
	byTool := make(map[string][]machineCandidate)
	for key, starts := range a.rule3 {
		tool, machine, _ := strings.Cut(key, "\x1f")
		if tool == "" || machine == "" {
			// Events missing a tool or machine label cannot produce
			// meaningful comparison evidence.
			continue
		}
		if starts.sessions < suggestionMachineMinSessions {
			continue
		}
		byTool[tool] = append(byTool[tool], machineCandidate{
			tool: tool, machine: machine,
			avg:      float64(starts.sum) / float64(starts.sessions),
			sessions: starts.sessions,
		})
	}
	tools := make([]string, 0, len(byTool))
	for tool := range byTool {
		tools = append(tools, tool)
	}
	sort.Strings(tools)
	for _, tool := range tools {
		machines := byTool[tool]
		if len(machines) < 2 {
			continue
		}
		sort.Slice(machines, func(i, j int) bool {
			if machines[i].avg != machines[j].avg {
				return machines[i].avg > machines[j].avg
			}
			return machines[i].machine < machines[j].machine
		})
		high, low := machines[0], machines[len(machines)-1]
		delta := high.avg - low.avg
		if high.avg < suggestionMachineMinRatio*low.avg || delta < suggestionMachineMinDeltaTokens {
			continue
		}
		tokens := int64(delta * float64(high.sessions))
		if tokens <= bestRule3Tokens {
			continue
		}
		bestRule3Tokens = tokens
		bestRule3 = &UsageSuggestion{
			Rule:  "compare-machines",
			Title: "Compare machines",
			Evidence: fmt.Sprintf("%s sessions open with about %s tokens on %s versus %s on %s; %s tokens involved",
				tool, suggestionTokenLabel(int64(high.avg)), high.machine, suggestionTokenLabel(int64(low.avg)), low.machine, suggestionTokenLabel(tokens)),
			TokensInvolved: tokens,
			Tool:           tool,
			Machine:        high.machine,
		}
	}
	if bestRule3 != nil {
		candidates = append(candidates, *bestRule3)
	}

	// Rule 4: cold resumes after >= 1h idle gaps.
	if a.rule4Events >= suggestionColdMinEvents && a.rule4Tokens >= suggestionColdMinTokens {
		candidates = append(candidates, UsageSuggestion{
			Rule:  "avoid-cold-resumes",
			Title: "Don't resume cold sessions",
			Evidence: fmt.Sprintf("%d requests followed an idle gap of at least 1h and re-sent uncached input plus cache writes; %s tokens involved",
				a.rule4Events, suggestionTokenLabel(a.rule4Tokens)),
			TokensInvolved: a.rule4Tokens,
			Tool:           dominantSuggestionKey(a.rule4Tools),
		})
	}

	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].TokensInvolved != candidates[j].TokensInvolved {
			return candidates[i].TokensInvolved > candidates[j].TokensInvolved
		}
		return candidates[i].Rule < candidates[j].Rule
	})
	if len(candidates) > suggestionMaxCount {
		candidates = candidates[:suggestionMaxCount]
	}
	return candidates
}
