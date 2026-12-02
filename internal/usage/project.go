package usage

import (
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"unicode"
)

const (
	maxGitWalkDepth        = 16
	maxGitMetaBytes        = 4096
	maxProjectCacheEntries = 4096
)

var (
	projectResolveCache      sync.Map
	projectResolveCacheCount atomic.Int64
)

var worktreeContainerSuffixes = []string{
	"-worktrees",
	"-worktree",
	"-wt",
	"_worktrees",
	"_worktree",
	"_wt",
}

// ResolveProject resolves a working directory, file:// URI, or project label
// to a privacy-safe normalized project name.
//
// For existing local absolute paths, it walks upward (bounded to 16 levels,
// stopping before the filesystem root and $HOME) to resolve Git repositories
// and Git linked worktrees to their parent repository name. When the path does
// not exist on disk or is not inside a Git repository, it falls back to
// pure-string path-pattern resolution and ephemeral-label filtering via
// NormalizeProject.
//
// Full filesystem paths, path separators, traversal tokens, and control
// characters never leave this function.
func ResolveProject(rawPath string) string {
	cleaned, ok := cleanProjectInput(rawPath)
	if !ok {
		return ""
	}
	if !isLocalAbsPath(cleaned) {
		return normalizeCleanedProject(cleaned)
	}

	homeDir := cleanedUserHomeDir()
	cacheKey := homeDir + "\x00" + cleaned
	if cached, found := projectResolveCache.Load(cacheKey); found {
		return cached.(string)
	}

	resolved := resolveProjectUncached(cleaned, homeDir)
	if _, loaded := projectResolveCache.LoadOrStore(cacheKey, resolved); !loaded {
		if projectResolveCacheCount.Add(1) > maxProjectCacheEntries {
			projectResolveCache.Clear()
			projectResolveCacheCount.Store(0)
		}
	}
	return resolved
}

func resolveProjectUncached(cleaned, homeDir string) string {
	if repo, ok := resolveProjectOnDisk(cleaned, homeDir); ok {
		return repo
	}
	return normalizeCleanedProject(cleaned)
}

func normalizeProject(value string) string {
	cleaned, ok := cleanProjectInput(value)
	if !ok {
		return ""
	}
	return normalizeCleanedProject(cleaned)
}

func normalizeCleanedProject(cleaned string) string {
	parts := splitSlashParts(cleaned)
	if len(parts) == 0 {
		return ""
	}
	candidate := extractProjectFromParts(parts)
	return finalizeProjectLabel(candidate)
}

// cleanProjectInput trims whitespace, extracts paths from file:// URIs,
// rejects non-file web URLs, and normalizes path separators to '/'.
func cleanProjectInput(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", false
	}

	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
		return "", false
	}

	if strings.HasPrefix(lower, "file://") {
		extracted, ok := parseFileURIPath(trimmed)
		if !ok {
			return "", false
		}
		trimmed = extracted
	}

	cleaned := strings.TrimSpace(strings.ReplaceAll(trimmed, "\\", "/"))
	if cleaned == "" {
		return "", false
	}
	return cleaned, true
}

func parseFileURIPath(rawURI string) (string, bool) {
	parsed, err := url.Parse(rawURI)
	if err != nil {
		// Fall back to stripping the file:// prefix and attempting path unescape.
		rest := rawURI[len("file://"):]
		if unescaped, uerr := url.PathUnescape(rest); uerr == nil {
			rest = unescaped
		}
		rest = stripWindowsURILeadingSlash(rest)
		return rest, strings.TrimSpace(rest) != ""
	}
	if !strings.EqualFold(parsed.Scheme, "file") {
		return "", false
	}

	path := parsed.Path
	if path == "" && parsed.Opaque != "" {
		path = parsed.Opaque
	}
	if parsed.Host != "" && !strings.EqualFold(parsed.Host, "localhost") {
		if isWindowsDriveSegment(parsed.Host) {
			path = parsed.Host + path
		} else {
			path = "/" + parsed.Host + path
		}
	}
	path = stripWindowsURILeadingSlash(path)
	return path, strings.TrimSpace(path) != ""
}

func stripWindowsURILeadingSlash(path string) string {
	if len(path) >= 3 && path[0] == '/' && isASCIIAlphaByte(path[1]) && path[2] == ':' {
		return path[1:]
	}
	return path
}

func isLocalAbsPath(slashPath string) bool {
	if strings.HasPrefix(slashPath, "/") {
		return true
	}
	if len(slashPath) >= 3 && isASCIIAlphaByte(slashPath[0]) && slashPath[1] == ':' && slashPath[2] == '/' {
		return true
	}
	return filepath.IsAbs(filepath.FromSlash(slashPath))
}

func cleanedUserHomeDir() string {
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return ""
	}
	return filepath.Clean(home)
}

func resolveProjectOnDisk(cleaned, homeDir string) (string, bool) {
	nativePath := filepath.Clean(filepath.FromSlash(cleaned))
	if !filepath.IsAbs(nativePath) {
		return "", false
	}
	info, err := os.Stat(nativePath)
	if err != nil || !info.IsDir() {
		return "", false
	}

	homeReal := ""
	if homeDir != "" {
		if resolved, err := filepath.EvalSymlinks(homeDir); err == nil {
			homeReal = filepath.Clean(resolved)
		}
	}

	dir := nativePath
	for depth := 0; depth < maxGitWalkDepth; depth++ {
		parent := filepath.Dir(dir)
		if parent == dir {
			// Stop before filesystem root.
			break
		}
		if homeDir != "" && (dir == homeDir || (homeReal != "" && dir == homeReal)) {
			// Stop at $HOME so a home-directory dotfiles repo never swallows
			// unrelated subdirectories under $HOME.
			break
		}
		if repo, ok := resolveGitDirAt(dir); ok {
			return repo, true
		}
		dir = parent
	}
	return "", false
}

func resolveGitDirAt(dir string) (string, bool) {
	gitPath := filepath.Join(dir, ".git")
	info, err := os.Stat(gitPath)
	if err != nil {
		return "", false
	}

	if info.IsDir() {
		return finalizeProjectLabel(filepath.Base(dir)), true
	}
	if !info.Mode().IsRegular() {
		return "", false
	}

	content, err := readSmallFile(gitPath, maxGitMetaBytes)
	if err != nil {
		return "", false
	}
	target, ok := parseGitDirPointer(string(content))
	if !ok {
		return "", false
	}

	gitDir := filepath.FromSlash(strings.ReplaceAll(target, "\\", "/"))
	if !filepath.IsAbs(gitDir) {
		gitDir = filepath.Join(dir, gitDir)
	}
	gitDir = filepath.Clean(gitDir)

	if repo, ok := resolveWorktreeCommonDir(gitDir); ok {
		return repo, true
	}
	if repo, ok := resolveWorktreeGitDirPath(gitDir); ok {
		return repo, true
	}
	return "", false
}

func parseGitDirPointer(content string) (string, bool) {
	for _, line := range strings.Split(content, "\n") {
		trimmed := strings.TrimSpace(strings.TrimRight(line, "\r"))
		if len(trimmed) < len("gitdir:") {
			continue
		}
		if strings.EqualFold(trimmed[:len("gitdir:")], "gitdir:") {
			target := strings.TrimSpace(trimmed[len("gitdir:"):])
			if target != "" {
				return target, true
			}
		}
	}
	return "", false
}

func resolveWorktreeCommonDir(gitDir string) (string, bool) {
	raw, err := readSmallFile(filepath.Join(gitDir, "commondir"), maxGitMetaBytes)
	if err != nil {
		return "", false
	}
	target := strings.TrimSpace(string(raw))
	if target == "" {
		return "", false
	}
	commonDir := filepath.FromSlash(strings.ReplaceAll(target, "\\", "/"))
	if !filepath.IsAbs(commonDir) {
		commonDir = filepath.Join(gitDir, commonDir)
	}
	commonDir = filepath.Clean(commonDir)
	commonSlash := filepath.ToSlash(commonDir)

	if strings.HasSuffix(commonSlash, "/.git") {
		repoRoot := filepath.Dir(commonDir)
		if filepath.Dir(repoRoot) == repoRoot {
			return "", false
		}
		return finalizeProjectLabel(filepath.Base(repoRoot)), true
	}

	// Bare repository worktree layout (e.g. /repos/tokemon.git).
	base := filepath.Base(commonDir)
	if len(base) > len(".git") && strings.HasSuffix(strings.ToLower(base), ".git") {
		return finalizeProjectLabel(base[:len(base)-len(".git")]), true
	}
	return "", false
}

func resolveWorktreeGitDirPath(gitDir string) (string, bool) {
	slash := filepath.ToSlash(gitDir)
	const marker = "/.git/worktrees/"
	idx := strings.LastIndex(slash, marker)
	if idx <= 0 {
		return "", false
	}
	before := strings.TrimRight(slash[:idx], "/")
	if before == "" {
		return "", false
	}
	lastSlash := strings.LastIndex(before, "/")
	repoName := before[lastSlash+1:]
	if repoName == "" {
		return "", false
	}
	return finalizeProjectLabel(repoName), true
}

func readSmallFile(path string, limit int64) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return io.ReadAll(io.LimitReader(file, limit))
}

func splitSlashParts(slashPath string) []string {
	raw := strings.Split(slashPath, "/")
	parts := make([]string, 0, len(raw))
	for _, seg := range raw {
		if seg == "" {
			continue
		}
		parts = append(parts, seg)
	}
	return parts
}

func extractProjectFromParts(parts []string) string {
	for i := 0; i < len(parts); i++ {
		seg := strings.ToLower(parts[i])

		// .codex/worktrees/<hash>/<repo>[/...]
		if seg == ".codex" && i+1 < len(parts) && isWorktreesDir(parts[i+1]) {
			if i+3 < len(parts) {
				return parts[i+3]
			}
			return ""
		}

		// .orcherd/worktrees/<repo>[/<seat>[/...]]
		if seg == ".orcherd" && i+1 < len(parts) && isWorktreesDir(parts[i+1]) {
			if i+2 < len(parts) {
				return parts[i+2]
			}
			return ""
		}

		// orca/workspaces/<repo>[/<seat>[/...]]
		if seg == "orca" && i+1 < len(parts) && strings.EqualFold(parts[i+1], "workspaces") {
			if i+2 < len(parts) {
				return parts[i+2]
			}
			return ""
		}

		// <repo>-wt/<seat>[/...], <repo>-worktrees/<seat>[/...], etc.
		if i+1 < len(parts) {
			if repo, ok := stripWorktreeContainerSuffix(parts[i]); ok {
				return repo
			}
		}

		// <repo>/.worktrees/<branch>[/...] or <repo>/worktrees/<branch>[/...]
		if i >= 1 && (seg == ".worktrees" || (seg == "worktrees" && i+1 < len(parts))) {
			if strings.EqualFold(parts[i-1], ".git") {
				if i >= 2 {
					return parts[i-2]
				}
				return ""
			}
			return parts[i-1]
		}
	}

	return parts[len(parts)-1]
}

func isWorktreesDir(segment string) bool {
	lower := strings.ToLower(segment)
	return lower == ".worktrees" || lower == "worktrees"
}

func stripWorktreeContainerSuffix(segment string) (string, bool) {
	lower := strings.ToLower(segment)
	for _, suffix := range worktreeContainerSuffixes {
		if strings.HasSuffix(lower, suffix) {
			prefix := strings.TrimSpace(segment[:len(segment)-len(suffix)])
			if prefix != "" && prefix != "." && prefix != ".." {
				return prefix, true
			}
			return "", false
		}
	}
	return "", false
}

func finalizeProjectLabel(candidate string) string {
	name := strings.TrimSpace(candidate)
	if name == "" || name == "." || name == ".." {
		return ""
	}
	if strings.ContainsAny(name, `/\`) {
		return ""
	}
	for _, r := range name {
		if unicode.IsControl(r) {
			return ""
		}
	}
	if isWindowsDriveSegment(name) {
		return ""
	}
	lower := strings.ToLower(name)
	if isEphemeralProject(lower) {
		return ""
	}
	return lower
}

func isWindowsDriveSegment(segment string) bool {
	return len(segment) == 2 && isASCIIAlphaByte(segment[0]) && segment[1] == ':'
}

func isASCIIAlphaByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func isEphemeralProject(lower string) bool {
	switch lower {
	case "tmp", "temp", "private", "var":
		return true
	}
	if isDraftUUID(lower) || isLocalUUID(lower) || isDatedScratch(lower) {
		return true
	}
	if (strings.HasPrefix(lower, "https-") && len(lower) > len("https-")) ||
		(strings.HasPrefix(lower, "http-") && len(lower) > len("http-")) {
		return true
	}
	return false
}

// isDraftUUID matches ephemeral draft folders such as
// "draft-1f04e47d-073b-43d1-af53-5a6accb97a25" (prefix "draft-", total length
// >= 20, remainder consists solely of hex digits and dashes).
func isDraftUUID(lower string) bool {
	return isPrefixedHexUUID(lower, "draft-")
}

// isLocalUUID matches ephemeral Claude local session folders such as
// "local_b3a2d2e7-5fc2-4de5-b293-1989793242bb".
func isLocalUUID(lower string) bool {
	return isPrefixedHexUUID(lower, "local_")
}

func isPrefixedHexUUID(lower, prefix string) bool {
	if !strings.HasPrefix(lower, prefix) || len(lower) < len(prefix)+14 {
		return false
	}
	rest := lower[len(prefix):]
	hexDigits := 0
	for i := 0; i < len(rest); i++ {
		c := rest[i]
		switch {
		case (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f'):
			hexDigits++
		case c == '-':
		default:
			return false
		}
	}
	return hexDigits >= 12
}

// isDatedScratch matches temp scratch folders such as
// "scratch-2026-10-13-2ab3cc" (prefix "scratch-YYYY-MM-DD" optionally followed
// by "-...").
func isDatedScratch(lower string) bool {
	const prefix = "scratch-"
	if !strings.HasPrefix(lower, prefix) || len(lower) < len(prefix)+10 {
		return false
	}
	date := lower[len(prefix) : len(prefix)+10]
	if date[4] != '-' || date[7] != '-' {
		return false
	}
	for _, idx := range []int{0, 1, 2, 3, 5, 6, 8, 9} {
		if date[idx] < '0' || date[idx] > '9' {
			return false
		}
	}
	if len(lower) > len(prefix)+10 && lower[len(prefix)+10] != '-' {
		return false
	}
	return true
}
