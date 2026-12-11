package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/tokemon/tokemon/internal/api"
	"github.com/tokemon/tokemon/internal/database"
	insightai "github.com/tokemon/tokemon/internal/insights"
)

func runInsightsDaily(args []string) error {
	flags := flag.NewFlagSet("insights daily", flag.ContinueOnError)
	serverURL := flags.String("server", os.Getenv("TOKEMON_SERVER"), "Tokemon server URL")
	token := flags.String("token", os.Getenv("TOKEMON_DASHBOARD_TOKEN"), "dashboard/ingest bearer token")
	dbPath := flags.String("database", "", "local SQLite database path (used instead of --server)")
	catalogPath := flags.String("catalog", "", "model catalog YAML path")
	timezone := flags.String("timezone", "", "IANA timezone")
	date := flags.String("date", "", "local calendar date YYYY-MM-DD (default today)")
	asJSON := flags.Bool("json", false, "output JSON matching /api/v1/summary/daily")
	if err := flags.Parse(args); err != nil {
		return err
	}
	target, err := resolveInsightsTarget(*serverURL, *token, *dbPath, *catalogPath, *timezone)
	if err != nil {
		return err
	}
	return writeInsightsDaily(context.Background(), target, *date, *asJSON, os.Stdout)
}

func (t insightsTarget) fetchDailySummary(ctx context.Context, date string) (api.DailySummaryResponse, error) {
	if t.serverURL != "" {
		endpoint := t.serverURL + "/api/v1/summary/daily"
		if trimmed := strings.TrimSpace(date); trimmed != "" {
			params := url.Values{}
			params.Set("date", trimmed)
			endpoint += "?" + params.Encode()
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return api.DailySummaryResponse{}, err
		}
		if t.token != "" {
			req.Header.Set("Authorization", "Bearer "+t.token)
		}
		client := &http.Client{Timeout: 30 * time.Second}
		resp, err := client.Do(req)
		if err != nil {
			return api.DailySummaryResponse{}, err
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			return api.DailySummaryResponse{}, err
		}
		if resp.StatusCode != http.StatusOK {
			return api.DailySummaryResponse{}, fmt.Errorf("server returned %s: %s", resp.Status, strings.TrimSpace(string(body)))
		}
		var out api.DailySummaryResponse
		if err := json.Unmarshal(body, &out); err != nil {
			return api.DailySummaryResponse{}, err
		}
		return out, nil
	}

	cat, err := loadCatalog(t.catalogPath)
	if err != nil {
		return api.DailySummaryResponse{}, err
	}
	loc, err := loadTimezone(t.timezone)
	if err != nil {
		return api.DailySummaryResponse{}, err
	}
	store, err := database.OpenWithLocation(t.dbPath, cat, loc)
	if err != nil {
		return api.DailySummaryResponse{}, err
	}
	defer store.Close()

	summary, err := store.DailySummary(ctx, date)
	if err != nil {
		return api.DailySummaryResponse{}, err
	}
	bullets := database.BuildDailyBullets(summary)
	narrativeStatus := api.InsightsRecapDisabled
	narrative := ""
	aiCfg := insightai.Config{
		APIKey:  t.apiKey,
		Model:   t.apiModel,
		BaseURL: t.apiBaseURL,
		APIMode: t.apiMode,
	}
	if aiCfg.Enabled() {
		client := insightai.New(aiCfg)
		llmCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		output, synthErr := client.Synthesize(llmCtx, api.AggregateDailyAIInput(summary))
		cancel()
		if synthErr != nil {
			narrativeStatus = api.InsightsRecapUnavailable
		} else {
			narrativeStatus = api.InsightsRecapGenerated
			title := strings.TrimSpace(output.Title)
			body := strings.TrimSpace(output.Summary)
			if title != "" && body != "" {
				narrative = title + " — " + body
			} else if title != "" {
				narrative = title
			} else {
				narrative = body
			}
		}
	}
	return api.DailySummaryResponse{
		Digest:          summary,
		Bullets:         bullets,
		Narrative:       narrative,
		NarrativeStatus: narrativeStatus,
	}, nil
}

func writeInsightsDaily(ctx context.Context, target insightsTarget, date string, asJSON bool, out io.Writer) error {
	resp, err := target.fetchDailySummary(ctx, date)
	if err != nil {
		return err
	}
	if asJSON {
		encoded, err := json.MarshalIndent(resp, "", "  ")
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(out, string(encoded))
		return err
	}

	if _, err := fmt.Fprintf(out, "Daily summary · %s (%s)\n", resp.Digest.Date, resp.Digest.Timezone); err != nil {
		return err
	}
	if resp.NarrativeStatus == api.InsightsRecapGenerated && strings.TrimSpace(resp.Narrative) != "" {
		if _, err := fmt.Fprintf(out, "\n%s\n", resp.Narrative); err != nil {
			return err
		}
	}
	if len(resp.Bullets) > 0 {
		if _, err := fmt.Fprintln(out); err != nil {
			return err
		}
		for _, bullet := range resp.Bullets {
			if _, err := fmt.Fprintf(out, "- %s\n", bullet); err != nil {
				return err
			}
		}
	}
	return nil
}
