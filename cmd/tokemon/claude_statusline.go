package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/tokemon/tokemon/internal/adapters/ratelimits"
)

func runClaudeStatusline(args []string) error {
	return runClaudeStatuslineWithIO(args, os.Stdin, os.Stdout)
}

func runClaudeStatuslineWithIO(args []string, stdin io.Reader, stdout io.Writer) error {
	flags := flag.NewFlagSet("claude-statusline", flag.ContinueOnError)
	outputPath := flags.String("output", envOr("TOKEMON_CLAUDE_RATELIMITS_PATH", ""), "JSONL spool path for captured rate-limit metadata")
	quiet := flags.Bool("quiet", false, "suppress compact status line output")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("usage: tokemon claude-statusline [--output PATH] [--quiet]")
	}
	if stdin == nil {
		return nil
	}

	raw, err := io.ReadAll(io.LimitReader(stdin, ratelimits.MaxClaudeStatuslineInputBytes+1))
	if err != nil || len(raw) == 0 || len(raw) > ratelimits.MaxClaudeStatuslineInputBytes {
		return nil
	}

	rec, ok := ratelimits.ParseClaudeStatuslineInput(raw, time.Now().UTC())
	if !ok {
		return nil
	}

	spoolPath := strings.TrimSpace(*outputPath)
	if spoolPath == "" {
		if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
			spoolPath = ratelimits.ClaudeStatuslineLogPath(home)
		}
	}
	if spoolPath != "" {
		_, _ = ratelimits.AppendClaudeStatuslineRecord(spoolPath, rec)
	}

	if !*quiet && stdout != nil {
		if line := ratelimits.FormatClaudeStatusline(rec); line != "" {
			_, _ = fmt.Fprintln(stdout, line)
		}
	}
	return nil
}
