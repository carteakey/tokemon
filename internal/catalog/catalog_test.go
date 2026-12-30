package catalog

import (
	"math"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tokemon/tokemon/internal/usage"
)

func TestResolveAndEstimate(t *testing.T) {
	inputPrice := 10.0
	outputPrice := 20.0
	catalog := MustNew(map[string]Model{
		"test-model": {
			Provider: "test", DisplayName: "Test Model", Aliases: []string{"provider/raw-model"},
			Pricing: Pricing{Currency: "USD", Mode: "standard", VerifiedAt: "2026-07-12", Source: "https://example.com/pricing", InputPricePerMillion: &inputPrice, OutputPricePerMillion: &outputPrice},
		},
	})
	id, model, ok := catalog.Resolve("provider/raw-model")
	if !ok || id != "test-model" || model.DisplayName != "Test Model" {
		t.Fatalf("unexpected resolve result: %q, %+v, %v", id, model, ok)
	}
	event := usage.Event{InputTokens: usage.Int64(1_000_000), OutputTokens: usage.Int64(500_000)}
	cost, ok := Estimate(event, model)
	if !ok || cost == nil || *cost != 20 {
		t.Fatalf("unexpected estimate: %v, %v", cost, ok)
	}
}

func TestEstimatePricesOneHourCacheWrites(t *testing.T) {
	model := Model{Pricing: Pricing{CacheWritePricePerMillion: usage.Float64(5), CacheWrite1hPricePerMillion: usage.Float64(8)}}
	event := usage.Event{CacheWriteTokens: usage.Int64(1_000_000), CacheWrite1hTokens: usage.Int64(600_000)}
	check := func(name string, want float64) {
		t.Helper()
		cost, ok := Estimate(event, model)
		if !ok || cost == nil || math.Abs(*cost-want) > 1e-9 {
			t.Errorf("%s: cost = %v, %v, want %v", name, cost, ok, want)
		}
	}
	check("mixed", 0.4*5+0.6*8)
	event.CacheWrite1hTokens = nil
	check("lifetime unknown", 5)
	event.CacheWrite1hTokens = usage.Int64(600_000)
	model.Pricing.CacheWrite1hPricePerMillion = nil
	check("no one-hour price", 5)
}

func TestBundledAnthropicCacheWritesFollowInputPrice(t *testing.T) {
	cat, err := Load("../../catalog/models.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for id, m := range cat.Models {
		if m.Provider != "anthropic" || m.Pricing.CacheWritePricePerMillion == nil {
			continue
		}
		if p := m.Pricing.CacheWrite1hPricePerMillion; p == nil || math.Abs(*p-2**m.Pricing.InputPricePerMillion) > 1e-9 {
			t.Errorf("%s one-hour cache write = %v, want twice the input price", id, p)
		}
	}
}

func TestEstimateRejectsAggregateOnlyTokens(t *testing.T) {
	inputPrice := 10.0
	model := Model{Pricing: Pricing{InputPricePerMillion: &inputPrice}}
	cost, ok := Estimate(usage.Event{TotalTokens: usage.Int64(1_000_000)}, model)
	if ok || cost != nil {
		t.Fatalf("aggregate-only usage must remain unpriced: %v, %v", cost, ok)
	}
}

func TestBundledCatalogResolvesCurrentCodingModels(t *testing.T) {
	catalog, err := Load(filepath.Join("..", "..", "catalog", "models.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		alias      string
		canonical  string
		inputPrice float64
	}{
		{alias: "gpt-5.5", canonical: "gpt-5.5", inputPrice: 5},
		{alias: "gpt-5.6-sol", canonical: "gpt-5.6-sol", inputPrice: 5},
		{alias: "gpt-5.6-terra", canonical: "gpt-5.6-terra", inputPrice: 2.5},
		{alias: "gpt-5.6-luna", canonical: "gpt-5.6-luna", inputPrice: 1},
		{alias: "claude-opus-4-7", canonical: "claude-opus-4.5-plus", inputPrice: 5},
		{alias: "claude-sonnet-4-6", canonical: "claude-sonnet-4", inputPrice: 3},
		{alias: "gemini-4-neon-xhigh", canonical: "gemini-4-neon", inputPrice: 3},
		{alias: "gemini-4-hydrogen-tiered-high", canonical: "gemini-4-hydrogen", inputPrice: 1.5},
	}
	for _, test := range tests {
		id, model, ok := catalog.Resolve(test.alias)
		if !ok || id != test.canonical || model.Pricing.InputPricePerMillion == nil || *model.Pricing.InputPricePerMillion != test.inputPrice {
			t.Errorf("Resolve(%q) = %q, %+v, %v", test.alias, id, model, ok)
		}
	}
}

func TestNewRejectsAliasConflicts(t *testing.T) {
	price := 1.0
	model := func(name string, aliases ...string) Model {
		return Model{Provider: "test", DisplayName: name, Aliases: aliases, Pricing: Pricing{Currency: "USD", Mode: "standard", VerifiedAt: "2026-07-12", Source: "https://example.com/pricing", InputPricePerMillion: &price, OutputPricePerMillion: &price}}
	}
	_, err := New(map[string]Model{
		"first":  model("First", "shared"),
		"second": model("Second", "shared"),
	})
	if err == nil || err.Error() != `model "second" alias "shared" conflicts with model "first"` {
		t.Fatalf("unexpected conflict error: %v", err)
	}
}

func TestNewValidatesPricingProvenance(t *testing.T) {
	price := 1.0
	_, err := New(map[string]Model{
		"model": {Provider: "test", DisplayName: "Model", Aliases: []string{"raw"}, Pricing: Pricing{Currency: "USD", Mode: "standard", InputPricePerMillion: &price, OutputPricePerMillion: &price}},
	})
	if err == nil || err.Error() != `model "model" verified_at: date is required` {
		t.Fatalf("unexpected provenance error: %v", err)
	}
}

func TestNewAcceptsUnknownPricingMode(t *testing.T) {
	// Observed models without verified public pricing ship with nil rates
	// (mode: unknown) instead of invented numbers; Estimate must treat them
	// as unpriced.
	model := Model{
		Provider: "zai", DisplayName: "GLM-5.3 Flash", Aliases: []string{"glm-5.3-flash"},
		Pricing: Pricing{Currency: "USD", Mode: "unknown", VerifiedAt: "2026-11-07"},
	}
	loaded, err := New(map[string]Model{"glm-5.3-flash": model})
	if err != nil {
		t.Fatalf("unknown pricing mode rejected: %v", err)
	}
	event := usage.Event{InputTokens: usage.Int64(1_000_000), OutputTokens: usage.Int64(500_000)}
	if estimated, ok := Estimate(event, loaded.Models["glm-5.3-flash"]); ok || estimated != nil {
		t.Fatalf("unknown-mode estimate = %v, ok %v, want unpriced", estimated, ok)
	}

	// An optional source on an unknown-mode entry must still be validated.
	bad := model
	bad.Pricing.Source = "not-a-url"
	if _, err := New(map[string]Model{"glm-5.3-flash": bad}); err == nil {
		t.Fatal("unknown-mode entry with a malformed source was accepted")
	}

	// Standard mode still requires both rates and a source.
	strict := Model{
		Provider: "test", DisplayName: "Strict", Aliases: []string{"strict"},
		Pricing: Pricing{Currency: "USD", Mode: "standard", VerifiedAt: "2026-11-07"},
	}
	if _, err := New(map[string]Model{"strict": strict}); err == nil {
		t.Fatal("standard-mode entry without rates was accepted")
	}

	// Unknown modes outside the vocabulary stay rejected.
	badMode := model
	badMode.Pricing.Mode = "guessy"
	if _, err := New(map[string]Model{"glm-5.3-flash": badMode}); err == nil {
		t.Fatal("invalid pricing mode was accepted")
	}
}

func TestNewRejectsNonFinitePrices(t *testing.T) {
	badValues := []struct {
		name string
		val  float64
	}{
		{name: "NaN", val: math.NaN()},
		{name: "+Inf", val: math.Inf(1)},
		{name: "-Inf", val: math.Inf(-1)},
	}

	fields := []struct {
		name string
		set  func(p *Pricing, v *float64)
	}{
		{name: "input", set: func(p *Pricing, v *float64) { p.InputPricePerMillion = v }},
		{name: "output", set: func(p *Pricing, v *float64) { p.OutputPricePerMillion = v }},
		{name: "cached input", set: func(p *Pricing, v *float64) { p.CacheReadPricePerMillion = v }},
		{name: "cache write", set: func(p *Pricing, v *float64) { p.CacheWritePricePerMillion = v }},
	}

	for _, field := range fields {
		for _, bad := range badValues {
			t.Run(field.name+"_"+bad.name, func(t *testing.T) {
				okPrice := 1.0
				badPrice := bad.val
				p := Pricing{
					Currency:              "USD",
					Mode:                  "standard",
					VerifiedAt:            "2026-11-24",
					Source:                "https://example.com/pricing",
					InputPricePerMillion:  &okPrice,
					OutputPricePerMillion: &okPrice,
				}
				field.set(&p, &badPrice)
				_, err := New(map[string]Model{
					"non-finite": {
						Provider:    "test",
						DisplayName: "Non-Finite",
						Aliases:     []string{"non-finite"},
						Pricing:     p,
					},
				})
				if err == nil || !strings.Contains(err.Error(), "must be finite") {
					t.Fatalf("New with %s %s price = %v, want finite error", field.name, bad.name, err)
				}
			})
		}
	}
}

func TestBundledCatalogPricingTiersAndArchiving(t *testing.T) {
	cat, err := Load(filepath.Join("..", "..", "catalog", "models.yaml"))
	if err != nil {
		t.Fatal(err)
	}

	type wantActive struct {
		id         string
		tier       string
		rank       int
		provider   string
		in         float64
		out        float64
		cached     *float64
		cacheWrite *float64
		open       bool
		ctx        int
	}
	f := func(v float64) *float64 { return &v }
	activeChecks := []wantActive{
		{"claude-opus-5-5", "S+", 1, "anthropic", 4, 20, f(0.2), f(5), false, 1000000},
		{"gemini-4-carbon", "S+", 2, "google", 4, 20, f(0.2), nil, false, 1048576},
		{"claude-opus-5-6", "S+", 1, "anthropic", 4, 20, f(0.2), f(5), false, 1000000},
		{"claude-sonnet-5-6", "S", 1, "anthropic", 2, 10, f(0.1), f(2.5), false, 1000000},
		{"gpt-6.3-astra", "S+", 5, "openai", 8, 40, f(0.4), f(10), false, 0},
		{"gemini-helium", "A", 2, "google", 1.5, 7.5, f(0.075), nil, false, 1048576},
		{"mistral-5-0-flash", "A", 7, "mistral", 0.21, 0.6, f(0.025), nil, true, 0},
		{"mistral-5-0-nano", "B", 7, "mistral", 0.105, 0.3, f(0.0125), nil, true, 0},
		{"nemotron-3-ultra-550b-a55b", "B", 6, "nvidia", 0.3, 1.2, f(0.06), nil, true, 0},
		{"claude-fable-5-2", "S+", 3, "anthropic", 8, 40, f(0.2), f(10), false, 1000000},
		{"gemini-4-neon", "S+", 4, "google", 3, 15, f(0.15), nil, false, 1048576},
		{"gpt-6-astra", "S+", 5, "openai", 10, 50, f(1), f(12.5), false, 1050000},
		{"claude-sonnet-5-5", "S", 1, "anthropic", 2, 10, f(0.1), f(2.5), false, 1000000},
		{"gemini-3.8-flash", "S", 2, "google", 0.75, 3.75, f(0.075), nil, false, 1048576},
		{"gpt-6.1-sol", "S", 3, "openai", 2, 10, f(0.1), f(2.5), false, 1050000},
		{"kimi-k3", "S", 4, "moonshot", 3, 15, f(0.3), nil, true, 1048576},
		{"gemini-4-argon", "S", 5, "google", 4, 20, f(0.2), nil, false, 1048576},
		{"grok-4.5", "S", 6, "xai", 2, 6, f(0.3), nil, false, 500000},
		{"glm-5.3-flash", "A", 1, "zai", 0.15, 0.5, f(0.03), nil, true, 1000000},
		{"gemini-4-hydrogen", "A", 2, "google", 1.5, 7.5, f(0.075), nil, false, 1048576},
		{"gpt-6.1-terra", "A", 3, "openai", 1, 5, f(0.05), f(1.25), false, 1050000},
		{"deepseek-v4-pro", "A", 4, "deepseek", 0.435, 0.87, f(0.003625), nil, true, 1000000},
		{"qwen3.8-flash-next", "A", 5, "alibaba", 0.35, 1.4, f(0.05), nil, true, 131072},
		{"minimax-m2.7", "A", 6, "minimax", 0.3, 1.2, f(0.06), nil, true, 204800},
		{"gpt-6-luna", "B", 1, "openai", 0.1, 0.5, f(0.01), f(0.125), false, 1050000},
		{"deepseek-v4-1-flash", "B", 2, "deepseek", 0.15, 0.6, f(0.003), nil, true, 1000000},
		{"claude-haiku-5-5", "B", 3, "anthropic", 0.1, 0.5, f(0.01), f(0.125), false, 500000},
		{"muse-spark-1.2", "B", 4, "meta", 1.25, 4.25, f(0.15), nil, false, 0},
		{"qwen3.8-27b", "B", 5, "alibaba", 0.6, 3.6, nil, nil, true, 262144},
		{"nemotron-3.5-super-vl-120b-a12b", "B", 6, "nvidia", 0.15, 0.5, f(0.02), nil, true, 0},
		{"mistral-large-4-0", "A", 7, "mistral", 0.7, 2.1, f(0.07), nil, true, 0},
		{"muse-ember-1.1", "B", 7, "meta", 0.07, 0.35, f(0.002), nil, false, 1048576},
		{"deepseek-v4-1-flash-mistral", "B", 8, "mistral", 0.3, 1.2, f(0.007), nil, true, 1000000},
	}

	activeCount := 0
	for _, m := range cat.Models {
		if !m.Archived {
			activeCount++
		}
	}
	if activeCount != len(activeChecks) {
		t.Fatalf("active model count = %d, want %d", activeCount, len(activeChecks))
	}

	for _, tc := range activeChecks {
		m, ok := cat.Models[tc.id]
		if !ok {
			t.Fatalf("missing active model %q", tc.id)
		}
		if m.Archived {
			t.Errorf("%s marked archived, want active", tc.id)
		}
		if m.Tier != tc.tier || m.Rank != tc.rank || m.Provider != tc.provider || m.OpenWeights != tc.open || m.ContextWindow != tc.ctx {
			t.Errorf("%s metadata = tier:%q rank:%d prov:%q open:%v ctx:%d, want %+v", tc.id, m.Tier, m.Rank, m.Provider, m.OpenWeights, m.ContextWindow, tc)
		}
		if m.Pricing.Mode != "standard" || m.Pricing.InputPricePerMillion == nil || *m.Pricing.InputPricePerMillion != tc.in || m.Pricing.OutputPricePerMillion == nil || *m.Pricing.OutputPricePerMillion != tc.out {
			t.Errorf("%s pricing = %+v, want in=%v out=%v", tc.id, m.Pricing, tc.in, tc.out)
		}
		if (tc.cached == nil) != (m.Pricing.CacheReadPricePerMillion == nil) || (tc.cached != nil && *m.Pricing.CacheReadPricePerMillion != *tc.cached) {
			t.Errorf("%s cached rate = %v, want %v", tc.id, m.Pricing.CacheReadPricePerMillion, tc.cached)
		}
		if (tc.cacheWrite == nil) != (m.Pricing.CacheWritePricePerMillion == nil) || (tc.cacheWrite != nil && *m.Pricing.CacheWritePricePerMillion != *tc.cacheWrite) {
			t.Errorf("%s cache_write rate = %v, want %v", tc.id, m.Pricing.CacheWritePricePerMillion, tc.cacheWrite)
		}
		if strings.TrimSpace(m.Verdict) == "" {
			t.Errorf("%s missing editorial verdict", tc.id)
		}
	}

	archivedPriced := map[string][2]float64{
		"gpt-5-codex":          {1.25, 10},
		"gpt-5.4":              {2.5, 15},
		"gpt-6-sol":            {2, 10},
		"claude-fable-5-1":     {10, 50},
		"gemini-3-flash":       {0.5, 3},
		"gemini-3.6-flash":     {0.75, 3.75},
		"gemini-3.7-flash":     {0.75, 3.75},
		"gemini-3.1-pro":       {2, 12},
		"mistral-large-latest": {2, 6},
		"codestral-latest":     {0.3, 0.9},
	}
	for id, want := range archivedPriced {
		m, ok := cat.Models[id]
		if !ok || !m.Archived || m.Pricing.Mode != "standard" || *m.Pricing.InputPricePerMillion != want[0] || *m.Pricing.OutputPricePerMillion != want[1] {
			t.Errorf("archived priced %s = %+v (ok=%v), want archived standard %v", id, m, ok, want)
		}
	}

	for _, freeID := range []string{
		"glm-5.3-flash-free", "pulse-alpha-free", "crouton-alpha-free",
		"deepseek-v4-1-flash-free", "deepseek-v4-flash-free", "space-bunny-free",
		"muse-spark-1.2-contributor-free", "seaglass-alpha-free",
		"muse-ember-1.1-free",
	} {
		m, ok := cat.Models[freeID]
		event := usage.Event{InputTokens: usage.Int64(9), OutputTokens: usage.Int64(9), CacheReadTokens: usage.Int64(9), CacheWriteTokens: usage.Int64(9)}
		if cost, priced := Estimate(event, m); !ok || !m.Archived || !priced || *cost != 0 {
			t.Errorf("free model %s = %+v (ok=%v), want archived and priced at $0", freeID, m, ok)
		}
	}

	aliasChecks := map[string]string{
		"moonshot/kimi-k3":             "kimi-k3",
		"grok-4-5":                     "grok-4.5",
		"minimax-m2-7":                 "minimax-m2.7",
		"meta/muse-spark-1.2":          "muse-spark-1.2",
		"qwen3-8-27b":                  "qwen3.8-27b",
		"deepseek-v4-flash":            "deepseek-v4-1-flash",
		"deepseek-v4.1-flash":          "deepseek-v4-1-flash",
		"deepseek-v4-1-flash-1017":     "deepseek-v4-1-flash-mistral",
		"mistral-large-4-0":            "mistral-large-4-0",
		"muse-ember-1.1":               "muse-ember-1.1",
		"anthropic/claude-fable-5-1":   "claude-fable-5-1",
		"opencode/seaglass-alpha-free": "seaglass-alpha-free",
		"gemini-helium-xhigh":          "gemini-helium",
		"claude-sonnet-5-5-medium":     "claude-sonnet-5-5",
	}
	for alias, wantID := range aliasChecks {
		gotID, _, ok := cat.Resolve(alias)
		if !ok || gotID != wantID {
			t.Errorf("Resolve(%q) = %q, %v; want %q", alias, gotID, ok, wantID)
		}
	}

	priceChecks := []struct {
		alias      string
		wantInput  float64
		wantCached float64
		wantOutput float64
	}{
		{"mistral-large-4-0", 0.7, 0.07, 2.1},
		{"muse-ember-1.1", 0.07, 0.002, 0.35},
		{"deepseek-v4-1-flash-1017", 0.3, 0.007, 1.2},
		{"deepseek-v4.1-flash", 0.15, 0.003, 0.6},
	}
	for _, tc := range priceChecks {
		_, m, ok := cat.Resolve(tc.alias)
		if !ok || m.Pricing.InputPricePerMillion == nil || m.Pricing.CacheReadPricePerMillion == nil || m.Pricing.OutputPricePerMillion == nil {
			t.Fatalf("Resolve(%q) missing pricing: ok=%v model=%+v", tc.alias, ok, m)
		}
		if *m.Pricing.InputPricePerMillion != tc.wantInput || *m.Pricing.CacheReadPricePerMillion != tc.wantCached || *m.Pricing.OutputPricePerMillion != tc.wantOutput {
			t.Errorf("Resolve(%q) prices = (%v, %v, %v), want (%v, %v, %v)",
				tc.alias, *m.Pricing.InputPricePerMillion, *m.Pricing.CacheReadPricePerMillion, *m.Pricing.OutputPricePerMillion,
				tc.wantInput, tc.wantCached, tc.wantOutput)
		}
	}
}

func TestNewRejectsNegativeRankAndContextWindow(t *testing.T) {
	price := 1.0
	base := Model{
		Provider: "test", DisplayName: "Test", Aliases: []string{"test"},
		Pricing: Pricing{Currency: "USD", Mode: "standard", VerifiedAt: "2026-12-02", Source: "https://example.com", InputPricePerMillion: &price, OutputPricePerMillion: &price},
	}
	badRank := base
	badRank.Rank = -1
	if _, err := New(map[string]Model{"bad-rank": badRank}); err == nil {
		t.Fatal("negative rank was accepted")
	}
	badCtx := base
	badCtx.ContextWindow = -100
	if _, err := New(map[string]Model{"bad-ctx": badCtx}); err == nil {
		t.Fatal("negative context_window was accepted")
	}
}
