package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"time"

	localagent "github.com/tokemon/tokemon/internal/agent"
	"github.com/tokemon/tokemon/internal/database"
	insightai "github.com/tokemon/tokemon/internal/insights"
)

func runInsights(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: tokemon insights <brief|daily|generate|publish|list> [flags]")
	}
	switch args[0] {
	case "brief":
		return runInsightsBrief(args[1:])
	case "daily":
		return runInsightsDaily(args[1:])
	case "generate":
		return runInsightsGenerate(args[1:])
	case "publish":
		return runInsightsPublish(args[1:])
	case "list":
		return runInsightsList(args[1:])
	default:
		return fmt.Errorf("unknown insights subcommand %q (expected brief, daily, generate, publish, or list)", args[0])
	}
}

type insightsTarget struct {
	serverURL   string
	token       string
	dbPath      string
	catalogPath string
	timezone    string
	apiKey      string
	apiModel    string
	apiBaseURL  string
	apiMode     string
}

func resolveInsightsTarget(serverFlag, tokenFlag, dbFlag, catalogFlag, tzFlag string) (insightsTarget, error) {
	home, _ := os.UserHomeDir()
	var cfg map[string]string
	if home != "" {
		cfg, _ = localagent.ReadEnvFile(localagent.DefaultServerConfigPath(home))
	}
	aiCfg := configuredInsightsConfig(cfg)
	t := insightsTarget{
		serverURL:   strings.TrimRight(strings.TrimSpace(serverFlag), "/"),
		token:       strings.TrimSpace(tokenFlag),
		dbPath:      strings.TrimSpace(dbFlag),
		catalogPath: strings.TrimSpace(catalogFlag),
		timezone:    strings.TrimSpace(tzFlag),
		apiKey:      aiCfg.APIKey,
		apiModel:    aiCfg.Model,
		apiBaseURL:  aiCfg.BaseURL,
		apiMode:     aiCfg.APIMode,
	}
	if t.token == "" {
		t.token = configuredSecret(cfg, "TOKEMON_DASHBOARD_TOKEN")
		if t.token == "" {
			t.token = configuredSecret(cfg, "TOKEMON_INGEST_TOKEN")
		}
	}
	if t.serverURL == "" && t.dbPath == "" {
		if addr := configuredValue(cfg, "TOKEMON_SERVER_ADDR"); addr != "" {
			addr = strings.Replace(addr, "0.0.0.0:", "127.0.0.1:", 1)
			addr = strings.Replace(addr, "[::]:", "127.0.0.1:", 1)
			if strings.HasPrefix(addr, ":") {
				addr = "127.0.0.1" + addr
			}
			t.serverURL = "http://" + addr
		} else if db := configuredValue(cfg, "TOKEMON_DATABASE"); db != "" {
			t.dbPath = db
		} else {
			t.dbPath = defaultDatabase
		}
	}
	if t.catalogPath == "" {
		t.catalogPath = configuredValue(cfg, "TOKEMON_MODEL_CATALOG")
		if t.catalogPath == "" {
			t.catalogPath = "catalog/models.yaml"
		}
	}
	if t.timezone == "" {
		t.timezone = configuredValue(cfg, "TOKEMON_ANALYTICS_TIMEZONE")
		if t.timezone == "" {
			t.timezone = "UTC"
		}
	}
	return t, nil
}

func (t insightsTarget) fetchBrief(ctx context.Context, query database.AnalyticsQuery) ([]byte, database.Insights, error) {
	if t.serverURL != "" {
		params := url.Values{}
		if query.Period != "" {
			params.Set("period", query.Period)
		}
		if query.Machine != "" {
			params.Set("machine", query.Machine)
		}
		if query.Provider != "" {
			params.Set("provider", query.Provider)
		}
		if query.Model != "" {
			params.Set("model", query.Model)
		}
		if query.Tool != "" {
			params.Set("tool", query.Tool)
		}
		endpoint := t.serverURL + "/api/v1/insights/brief"
		if enc := params.Encode(); enc != "" {
			endpoint += "?" + enc
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, database.Insights{}, err
		}
		if t.token != "" {
			req.Header.Set("Authorization", "Bearer "+t.token)
		}
		client := &http.Client{Timeout: 30 * time.Second}
		resp, err := client.Do(req)
		if err != nil {
			return nil, database.Insights{}, err
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			return nil, database.Insights{}, err
		}
		if resp.StatusCode != http.StatusOK {
			return nil, database.Insights{}, fmt.Errorf("server returned %s: %s", resp.Status, strings.TrimSpace(string(body)))
		}
		var payload struct {
			Insights database.Insights `json:"insights"`
		}
		_ = json.Unmarshal(body, &payload)
		return body, payload.Insights, nil
	}

	cat, err := loadCatalog(t.catalogPath)
	if err != nil {
		return nil, database.Insights{}, err
	}
	loc, err := loadTimezone(t.timezone)
	if err != nil {
		return nil, database.Insights{}, err
	}
	store, err := database.OpenWithLocation(t.dbPath, cat, loc)
	if err != nil {
		return nil, database.Insights{}, err
	}
	defer store.Close()
	ins, err := store.Insights(ctx, query)
	if err != nil {
		return nil, database.Insights{}, err
	}
	out := map[string]any{
		"schema_version": insightai.ReportSchemaVersion,
		"generated_at":   time.Now().UTC().Format(time.RFC3339),
		"insights":       ins,
		"author_prompt":  insightai.ReportAuthorPrompt,
	}
	raw, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return nil, database.Insights{}, err
	}
	return raw, ins, nil
}

func (t insightsTarget) publishReport(ctx context.Context, generator, model string, spec insightai.ReportSpec) (database.InsightReport, error) {
	validated, err := insightai.ValidateReport(spec)
	if err != nil {
		return database.InsightReport{}, err
	}
	if t.serverURL != "" {
		payload, err := json.Marshal(map[string]any{
			"generator": generator,
			"model":     model,
			"spec":      validated,
		})
		if err != nil {
			return database.InsightReport{}, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.serverURL+"/api/v1/insights/reports", bytes.NewReader(payload))
		if err != nil {
			return database.InsightReport{}, err
		}
		req.Header.Set("Content-Type", "application/json")
		if t.token != "" {
			req.Header.Set("Authorization", "Bearer "+t.token)
		}
		client := &http.Client{Timeout: 30 * time.Second}
		resp, err := client.Do(req)
		if err != nil {
			return database.InsightReport{}, err
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			return database.InsightReport{}, err
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return database.InsightReport{}, fmt.Errorf("publish failed (%s): %s", resp.Status, strings.TrimSpace(string(body)))
		}
		var saved database.InsightReport
		if err := json.Unmarshal(body, &saved); err != nil {
			return database.InsightReport{}, err
		}
		return saved, nil
	}

	cat, err := loadCatalog(t.catalogPath)
	if err != nil {
		return database.InsightReport{}, err
	}
	loc, err := loadTimezone(t.timezone)
	if err != nil {
		return database.InsightReport{}, err
	}
	store, err := database.OpenWithLocation(t.dbPath, cat, loc)
	if err != nil {
		return database.InsightReport{}, err
	}
	defer store.Close()
	return store.SaveInsightReport(ctx, generator, model, validated)
}

func runInsightsBrief(args []string) error {
	flags := flag.NewFlagSet("insights brief", flag.ContinueOnError)
	serverURL := flags.String("server", os.Getenv("TOKEMON_SERVER"), "Tokemon server URL")
	token := flags.String("token", os.Getenv("TOKEMON_DASHBOARD_TOKEN"), "dashboard/ingest bearer token")
	dbPath := flags.String("database", "", "local SQLite database path (used instead of --server)")
	catalogPath := flags.String("catalog", "", "model catalog YAML path")
	timezone := flags.String("timezone", "", "IANA timezone")
	period := flags.String("period", "30d", "window: 24h, 7d, 30d, 90d, or all")
	machine := flags.String("machine", "", "filter by machine ID")
	provider := flags.String("provider", "", "filter by provider")
	model := flags.String("model", "", "filter by model")
	tool := flags.String("tool", "", "filter by harness")
	if err := flags.Parse(args); err != nil {
		return err
	}
	target, err := resolveInsightsTarget(*serverURL, *token, *dbPath, *catalogPath, *timezone)
	if err != nil {
		return err
	}
	raw, _, err := target.fetchBrief(context.Background(), database.AnalyticsQuery{
		Period:   *period,
		Machine:  *machine,
		Provider: *provider,
		Model:    *model,
		Tool:     *tool,
	})
	if err != nil {
		return err
	}
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, raw, "", "  "); err == nil {
		fmt.Println(pretty.String())
	} else {
		fmt.Println(string(raw))
	}
	return nil
}

func runInsightsPublish(args []string) error {
	flags := flag.NewFlagSet("insights publish", flag.ContinueOnError)
	serverURL := flags.String("server", os.Getenv("TOKEMON_SERVER"), "Tokemon server URL")
	token := flags.String("token", os.Getenv("TOKEMON_DASHBOARD_TOKEN"), "dashboard/ingest bearer token")
	dbPath := flags.String("database", "", "local SQLite database path (used instead of --server)")
	catalogPath := flags.String("catalog", "", "model catalog YAML path")
	timezone := flags.String("timezone", "", "IANA timezone")
	generator := flags.String("generator", "agent", "generator label (e.g. claude-code, codex, antigravity)")
	model := flags.String("model", "", "optional model name used to author the report")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 1 {
		return errors.New("usage: tokemon insights publish [flags] <report.json | ->")
	}
	var raw []byte
	var err error
	if flags.Arg(0) == "-" {
		raw, err = io.ReadAll(io.LimitReader(os.Stdin, insightai.MaxReportJSONBytes+64*1024))
	} else {
		raw, err = os.ReadFile(flags.Arg(0))
	}
	if err != nil {
		return err
	}
	spec, err := insightai.ParseAndValidateReport(raw)
	if err != nil {
		return err
	}
	target, err := resolveInsightsTarget(*serverURL, *token, *dbPath, *catalogPath, *timezone)
	if err != nil {
		return err
	}
	saved, err := target.publishReport(context.Background(), *generator, *model, spec)
	if err != nil {
		return err
	}
	fmt.Printf("published report %s (%s) — %s\n", saved.ID, saved.Generator, saved.Title)
	return nil
}

func runInsightsList(args []string) error {
	flags := flag.NewFlagSet("insights list", flag.ContinueOnError)
	serverURL := flags.String("server", os.Getenv("TOKEMON_SERVER"), "Tokemon server URL")
	token := flags.String("token", os.Getenv("TOKEMON_DASHBOARD_TOKEN"), "dashboard/ingest bearer token")
	dbPath := flags.String("database", "", "local SQLite database path")
	catalogPath := flags.String("catalog", "", "model catalog YAML path")
	timezone := flags.String("timezone", "", "IANA timezone")
	if err := flags.Parse(args); err != nil {
		return err
	}
	target, err := resolveInsightsTarget(*serverURL, *token, *dbPath, *catalogPath, *timezone)
	if err != nil {
		return err
	}
	var reports []database.InsightReportSummary
	if target.serverURL != "" {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, target.serverURL+"/api/v1/insights/reports", nil)
		if err != nil {
			return err
		}
		if target.token != "" {
			req.Header.Set("Authorization", "Bearer "+target.token)
		}
		resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		var body struct {
			Reports []database.InsightReportSummary `json:"reports"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			return err
		}
		reports = body.Reports
	} else {
		cat, err := loadCatalog(target.catalogPath)
		if err != nil {
			return err
		}
		store, err := database.Open(target.dbPath, cat)
		if err != nil {
			return err
		}
		defer store.Close()
		reports, err = store.ListInsightReports(context.Background(), 25)
		if err != nil {
			return err
		}
	}
	if len(reports) == 0 {
		fmt.Println("no insight reports published yet")
		return nil
	}
	for _, r := range reports {
		fmt.Printf("%s  %-16s  %-4s  %s\n", r.ID, r.Generator, r.Period, r.Title)
	}
	return nil
}

func runInsightsGenerate(args []string) error {
	flags := flag.NewFlagSet("insights generate", flag.ContinueOnError)
	serverURL := flags.String("server", os.Getenv("TOKEMON_SERVER"), "Tokemon server URL")
	token := flags.String("token", os.Getenv("TOKEMON_DASHBOARD_TOKEN"), "dashboard/ingest bearer token")
	dbPath := flags.String("database", "", "local SQLite database path (used instead of --server)")
	catalogPath := flags.String("catalog", "", "model catalog YAML path")
	timezone := flags.String("timezone", "", "IANA timezone")
	period := flags.String("period", "30d", "window: 24h, 7d, 30d, 90d, or all")
	runner := flags.String("runner", "baseline", "authoring runner: baseline, api, claude, codex, or cmd")
	execCmd := flags.String("exec", "", "shell command for --runner cmd (reads prompt+brief JSON on stdin, outputs report JSON on stdout)")
	model := flags.String("model", "", "optional model override")
	if err := flags.Parse(args); err != nil {
		return err
	}
	target, err := resolveInsightsTarget(*serverURL, *token, *dbPath, *catalogPath, *timezone)
	if err != nil {
		return err
	}
	ctx := context.Background()
	rawBrief, ins, err := target.fetchBrief(ctx, database.AnalyticsQuery{Period: *period})
	if err != nil {
		return err
	}

	var spec insightai.ReportSpec
	var generator, usedModel string

	switch strings.ToLower(strings.TrimSpace(*runner)) {
	case "baseline", "deterministic":
		spec = database.BuildBaselineForensicReport(ins)
		generator = "tokemon-forensics"
		usedModel = "deterministic"

	case "api":
		usedModel = *model
		if usedModel == "" {
			usedModel = target.apiModel
		}
		apiBrief, marshalErr := json.Marshal(map[string]any{
			"schema_version": insightai.ReportSchemaVersion,
			"generated_at":   time.Now().UTC().Format(time.RFC3339),
			"insights":       ins,
		})
		if marshalErr != nil {
			apiBrief = rawBrief
		}
		spec, err = insightai.AuthorReportWithAPI(ctx, insightai.Config{
			APIKey:  target.apiKey,
			Model:   usedModel,
			BaseURL: target.apiBaseURL,
			APIMode: target.apiMode,
		}, apiBrief)
		if err != nil {
			return fmt.Errorf("API report generation failed: %w", err)
		}
		generator = "ai-agent-api"

	case "claude":
		prompt := insightai.ReportAuthorPrompt + "\n\nTELEMETRY BRIEF JSON:\n" + string(rawBrief)
		cmdArgs := []string{"-p", "--output-format", "text"}
		if *model != "" {
			cmdArgs = append(cmdArgs, "--model", *model)
		}
		out, runErr := runAgentSubprocess(ctx, "claude", cmdArgs, prompt)
		if runErr != nil {
			return runErr
		}
		spec, err = insightai.ParseAndValidateReport(out)
		if err != nil {
			return fmt.Errorf("parse claude report: %w", err)
		}
		generator = "claude-code"
		usedModel = *model

	case "codex":
		prompt := insightai.ReportAuthorPrompt + "\n\nTELEMETRY BRIEF JSON:\n" + string(rawBrief)
		cmdArgs := []string{"exec", "-"}
		if *model != "" {
			cmdArgs = append([]string{"-m", *model}, cmdArgs...)
		}
		out, runErr := runAgentSubprocess(ctx, "codex", cmdArgs, prompt)
		if runErr != nil {
			return runErr
		}
		spec, err = insightai.ParseAndValidateReport(out)
		if err != nil {
			return fmt.Errorf("parse codex report: %w", err)
		}
		generator = "codex"
		usedModel = *model

	case "cmd":
		if strings.TrimSpace(*execCmd) == "" {
			return errors.New("--exec is required when --runner cmd is used")
		}
		prompt := insightai.ReportAuthorPrompt + "\n\nTELEMETRY BRIEF JSON:\n" + string(rawBrief)
		out, runErr := runAgentSubprocess(ctx, "sh", []string{"-c", *execCmd}, prompt)
		if runErr != nil {
			return runErr
		}
		spec, err = insightai.ParseAndValidateReport(out)
		if err != nil {
			return fmt.Errorf("parse custom agent report: %w", err)
		}
		generator = "local-agent"
		usedModel = *model

	default:
		return fmt.Errorf("unknown runner %q (expected baseline, api, claude, codex, or cmd)", *runner)
	}

	if spec.Period == "" {
		spec.Period = *period
	}
	saved, err := target.publishReport(ctx, generator, usedModel, spec)
	if err != nil {
		return err
	}
	fmt.Printf("generated and published %s (%s) — %s\n", saved.ID, saved.Generator, saved.Title)
	return nil
}

func runAgentSubprocess(ctx context.Context, binary string, args []string, stdinPrompt string) ([]byte, error) {
	runCtx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(runCtx, binary, args...)
	cmd.Stdin = strings.NewReader(stdinPrompt)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("%s failed: %w (%s)", binary, err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}
