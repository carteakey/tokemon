package api

import (
	"fmt"
	"html/template"
	"strings"
)

// knownProviderIcons maps normalized provider keys to embedded SVG filenames
// under web/static/tokemon/providers/.
var knownProviderIcons = map[string]string{
	"openai":       "openai.svg",
	"openai-codex": "openai.svg",
	"anthropic":    "anthropic.svg",
	"google":       "google.svg",
	"deepseek":     "deepseek.svg",
	"zai":          "zhipu.svg",
	"z.ai":         "zhipu.svg",
	"zhipu":        "zhipu.svg",
	"alibaba":      "alibaba.svg",
	"qwen":         "alibaba.svg",
	"moonshot":     "moonshot.svg",
	"minimax":      "minimax.svg",
	"meta":         "meta.svg",
	"mistral":      "mistral.svg",
	"xai":          "xai.svg",
	"spacexai":     "spacexai.svg",
	"nvidia":       "nvidia.svg",
	"github":       "github.svg",
	"opencode":     "opencode.svg",
	"opencode-go":  "opencode.svg",
}

// canonicalProviderKey maps provider strings (including account-prefixed or
// harness-scoped forms) to a clean provider identifier for icons and labels.
func canonicalProviderKey(provider, model string) string {
	p := strings.ToLower(strings.TrimSpace(provider))
	if strings.HasPrefix(p, "account:") {
		rest := strings.TrimPrefix(p, "account:")
		switch {
		case strings.Contains(rest, "zai") || strings.Contains(rest, "zhipu"):
			return "zai"
		case strings.Contains(rest, "anthropic") || strings.Contains(rest, "claude"):
			return "anthropic"
		case strings.Contains(rest, "openai") || strings.Contains(rest, "codex"):
			return "openai"
		case strings.Contains(rest, "google") || strings.Contains(rest, "gemini"):
			return "google"
		}
	}
	if _, ok := knownProviderIcons[p]; ok {
		return p
	}
	// Infer from model prefix when provider is absent, generic, or a proxy/router
	// (e.g. mistral routing deepseek, opencode-go routing glm/gpt).
	m := strings.ToLower(strings.TrimSpace(model))
	if idx := strings.IndexByte(m, '/'); idx >= 0 {
		prefix := m[:idx]
		if prefix == "deepseek-ai" {
			return "deepseek"
		}
		if _, ok := knownProviderIcons[prefix]; ok {
			return prefix
		}
		m = m[idx+1:]
	}
	switch {
	case strings.HasPrefix(m, "claude-") || strings.HasPrefix(m, "opus") || strings.HasPrefix(m, "sonnet") || strings.HasPrefix(m, "haiku") || strings.HasPrefix(m, "fable"):
		return "anthropic"
	case strings.HasPrefix(m, "gemini-"):
		return "google"
	case strings.HasPrefix(m, "gpt-") || strings.HasPrefix(m, "codex-") || strings.HasPrefix(m, "o1") || strings.HasPrefix(m, "o3") || strings.HasPrefix(m, "o4"):
		return "openai"
	case strings.HasPrefix(m, "deepseek"):
		return "deepseek"
	case strings.HasPrefix(m, "glm-"):
		return "zai"
	case strings.HasPrefix(m, "qwen"):
		return "alibaba"
	case strings.HasPrefix(m, "kimi-"):
		return "moonshot"
	case strings.HasPrefix(m, "minimax-"):
		return "minimax"
	case strings.HasPrefix(m, "grok-"):
		return "xai"
	case strings.HasPrefix(m, "muse-") || strings.HasPrefix(m, "llama"):
		return "meta"
	case strings.HasPrefix(m, "mistral") || strings.HasPrefix(m, "codestral"):
		return "mistral"
	case strings.HasPrefix(m, "nemotron"):
		return "nvidia"
	}
	return p
}

// providerDisplayLabel returns a clean human-friendly provider label.
func providerDisplayLabel(provider string) string {
	p := strings.ToLower(strings.TrimSpace(provider))
	switch {
	case p == "openai" || p == "openai-codex":
		return "OpenAI"
	case p == "anthropic":
		return "Anthropic"
	case p == "google":
		return "Google"
	case p == "deepseek":
		return "DeepSeek"
	case p == "zai" || p == "z.ai" || p == "zhipu" || strings.Contains(p, "zai"):
		return "Z.ai"
	case p == "alibaba" || p == "qwen":
		return "Alibaba"
	case p == "moonshot":
		return "Moonshot"
	case p == "minimax":
		return "MiniMax"
	case p == "meta":
		return "Meta"
	case p == "mistral":
		return "Mistral"
	case p == "xai" || p == "spacexai":
		return "xAI"
	case p == "nvidia":
		return "NVIDIA"
	case p == "github":
		return "GitHub"
	case p == "opencode":
		return "OpenCode"
	case p == "opencode-go":
		return "OpenCode Go"
	case p == "":
		return "Unknown"
	default:
		return provider
	}
}

func providerIconAssetPath(provider, model string) string {
	// Prefer model-family icon when provider is a router/proxy (opencode-go, mistral hosting deepseek, github hosting gpt, etc.)
	key := canonicalProviderKey("", model)
	if _, ok := knownProviderIcons[key]; !ok {
		key = canonicalProviderKey(provider, model)
	}
	file, ok := knownProviderIcons[key]
	if !ok {
		return ""
	}
	return "/static/tokemon/providers/" + file
}

func renderProviderIcon(provider, model, assetVersion string, size int) template.HTML {
	if size <= 0 {
		size = 16
	}
	path := providerIconAssetPath(provider, model)
	if path == "" {
		return ""
	}
	src := staticAssetURL(path, assetVersion)
	key := canonicalProviderKey("", model)
	if _, ok := knownProviderIcons[key]; !ok {
		key = canonicalProviderKey(provider, model)
	}
	return template.HTML(fmt.Sprintf(
		`<span class="provider-icon provider-%s" aria-hidden="true"><img src="%s" alt="" width="%d" height="%d" loading="lazy" decoding="async"></span>`,
		template.HTMLEscapeString(key),
		template.HTMLEscapeString(src),
		size, size,
	))
}
