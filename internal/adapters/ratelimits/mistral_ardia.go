package ratelimits

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

const ardiaProbeTimeout = 45 * time.Second

// mistralArdiaScript opens the subscription page in a background tab, returns
// its two budgets, and closes the tab. Each budget must be unambiguous.
const mistralArdiaScript = `return await withTab('` + mistralSubscriptionURL + `', (p) => p.evaluate(() => {
  if (location.host !== 'admin.mistral.ai') return { signed_out: true };
  const text = [...document.scripts].map((s) => s.textContent).filter((s) => s.includes('__next_f')).join('\n').replaceAll('\\"', '"');
  const pick = (key) => {
    const found = new Set([...text.matchAll(new RegExp('"' + key + '":(\\{[^{}]*\\})', 'g'))].map((m) => m[1]));
    return found.size === 1 ? JSON.parse([...found][0]) : null;
  };
  return { api_budget: pick('api_budget'), vibe_budget: pick('vibe_budget') };
}));`

// probeMistralArdia asks the running Ardia browser for the budgets. Ardia uses
// its own sign-in, so the agent never sees a cookie.
func (c *Collector) probeMistralArdia(ctx context.Context) ([]byte, error) {
	bin, err := exec.LookPath("ardia")
	if err != nil {
		bin = filepath.Join(c.home, ".local", "bin", "ardia")
	}
	ctx, cancel := context.WithTimeout(ctx, ardiaProbeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "repl", "--close", mistralArdiaScript)
	cmd.WaitDelay = time.Second
	cmd.Env = os.Environ()
	if os.Getenv("ARDIA_DATA_DIR") == "" {
		// Ardia's Linux build keeps its page control socket here, where the
		// command does not look by default.
		dir := filepath.Join(c.home, ".local", "share", "ardia-gpui", "Chromium")
		if _, err := os.Stat(dir); err == nil {
			cmd.Env = append(cmd.Env, "ARDIA_DATA_DIR="+dir)
		}
	}
	out, err := cmd.Output()
	if err != nil {
		return nil, errors.New("the Ardia browser is not running or did not answer")
	}
	return parseArdiaOutput(out)
}

// parseArdiaOutput unwraps the JSON object from Ardia's <page-data> envelope.
func parseArdiaOutput(out []byte) ([]byte, error) {
	start, end := bytes.IndexByte(out, '{'), bytes.LastIndexByte(out, '}')
	if start < 0 || end < start {
		return nil, errors.New("unreadable Ardia output")
	}
	if bytes.Contains(out[start:end], []byte(`"signed_out"`)) {
		return nil, errMistralSignedOut
	}
	return out[start : end+1], nil
}
