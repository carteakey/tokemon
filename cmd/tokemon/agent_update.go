package main

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/tokemon/tokemon/internal/version"
)

// agentUpdateRepo is the GitHub repository that publishes agent releases.
const agentUpdateRepo = "carteakey/tokemon"

const (
	agentUpdateAPIBase         = "https://api.github.com"
	agentUpdateDownloadBase    = "https://github.com"
	agentUpdateMaxArchiveMB    = 1024
	agentUpdateMaxBinaryMB     = 1024
	agentUpdateDownloadTimeout = 10 * time.Minute
)

// agentUpdateHTTPClient is the subset of net/http used by the updater, so
// tests can substitute a client (or a real httptest server) freely.
type agentUpdateHTTPClient interface {
	Do(req *http.Request) (*http.Response, error)
}

// agentArchiveExtractor turns a release archive stream into the tokemon
// binary bytes. It is a field on agentUpdater so tests can inject a fake
// extractor without building tarballs.
type agentArchiveExtractor func(archive io.Reader) ([]byte, error)

// agentUpdater performs a Beszel-style release check and checksum-verified
// self-update of the running tokemon binary. All externally variable inputs
// (HTTP client, base URLs, platform, executable path, extractor, output) are
// fields so unit tests can drive the whole flow against an httptest server.
type agentUpdater struct {
	client         agentUpdateHTTPClient
	apiBaseURL     string
	downloadBase   string
	repo           string
	currentVersion string
	goos           string
	goarch         string
	executablePath string
	extract        agentArchiveExtractor
	out            io.Writer
}

func newAgentUpdater() *agentUpdater {
	executable, err := os.Executable()
	if err == nil {
		if resolved, resolveErr := filepath.EvalSymlinks(executable); resolveErr == nil {
			executable = resolved
		}
	}
	return &agentUpdater{
		client:         &http.Client{Timeout: agentUpdateDownloadTimeout},
		apiBaseURL:     agentUpdateAPIBase,
		downloadBase:   agentUpdateDownloadBase,
		repo:           agentUpdateRepo,
		currentVersion: version.Current().Version,
		goos:           runtime.GOOS,
		goarch:         runtime.GOARCH,
		executablePath: executable,
		extract:        extractTokemonBinary,
		out:            os.Stdout,
	}
}

func runAgentUpdate(args []string) error {
	return newAgentUpdater().run(args)
}

func (u *agentUpdater) run(args []string) error {
	flags := flag.NewFlagSet("agent update", flag.ContinueOnError)
	check := flags.Bool("check", false, "only report whether a newer release is available")
	versionFlag := flags.String("version", "", "release version to install (for example 0.5.0 or v0.5.0)")
	dryRun := flags.Bool("dry-run", false, "verify the release download but do not replace the current binary")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("usage: tokemon agent update [--check] [--version VERSION] [--dry-run]")
	}
	return u.execute(*check, *versionFlag, *dryRun)
}

func (u *agentUpdater) outWriter() io.Writer {
	if u.out != nil {
		return u.out
	}
	return os.Stdout
}

func (u *agentUpdater) execute(check bool, requestedVersion string, dryRun bool) error {
	if !supportedAgentPlatform(u.goos, u.goarch) {
		return fmt.Errorf("tokemon agent update: no release archive is published for %s/%s", u.goos, u.goarch)
	}
	target, err := u.resolveTargetVersion(requestedVersion)
	if err != nil {
		return err
	}
	current := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(u.currentVersion), "v"))
	if normalized, err := normalizeAgentVersion(u.currentVersion); err == nil {
		current = normalized
	}
	if target == current {
		fmt.Fprintf(u.outWriter(), "tokemon agent is up to date (v%s)\n", target)
		return nil
	}
	if check {
		fmt.Fprintf(u.outWriter(), "update available: current v%s, latest v%s\n", current, target)
		fmt.Fprintln(u.outWriter(), "run 'tokemon agent update' to install it")
		return nil
	}
	return u.install(target, dryRun)
}

// resolveTargetVersion returns the normalized version to act on: the pinned
// --version when given, otherwise the latest GitHub release tag.
func (u *agentUpdater) resolveTargetVersion(requested string) (string, error) {
	if strings.TrimSpace(requested) != "" {
		normalized, err := normalizeAgentVersion(requested)
		if err != nil {
			return "", err
		}
		return normalized, nil
	}
	tag, err := u.fetchLatestTag()
	if err != nil {
		return "", err
	}
	normalized, err := normalizeAgentVersion(tag)
	if err != nil {
		return "", fmt.Errorf("latest release tag %q is not a usable version: %w", tag, err)
	}
	return normalized, nil
}

func (u *agentUpdater) fetchLatestTag() (string, error) {
	url := strings.TrimRight(u.apiBaseURL, "/") + "/repos/" + u.repo + "/releases/latest"
	body, err := u.get(url)
	if err != nil {
		return "", fmt.Errorf("fetch latest release: %w", err)
	}
	var release struct {
		TagName string `json:"tag_name"`
	}
	if err := json.Unmarshal(body, &release); err != nil {
		return "", fmt.Errorf("decode latest release: %w", err)
	}
	if strings.TrimSpace(release.TagName) == "" {
		return "", errors.New("latest release response has no tag_name")
	}
	return release.TagName, nil
}

func (u *agentUpdater) install(targetVersion string, dryRun bool) error {
	out := u.outWriter()
	archiveName := agentArchiveName(targetVersion, u.goos, u.goarch)
	releaseBase := strings.TrimRight(u.downloadBase, "/") + "/" + u.repo + "/releases/download/v" + targetVersion

	checksumBody, err := u.get(releaseBase + "/checksums.txt")
	if err != nil {
		return fmt.Errorf("download checksums.txt: %w", err)
	}
	expected, ok := parseAgentChecksums(checksumBody)[archiveName]
	if !ok {
		return fmt.Errorf("checksums.txt has no entry for %s", archiveName)
	}

	destDir := filepath.Dir(u.executablePath)
	tmpArchive, err := os.CreateTemp(destDir, ".tokemon-update-*.tar.gz")
	if err != nil {
		return fmt.Errorf("create temporary download file: %w", err)
	}
	tmpArchivePath := tmpArchive.Name()
	defer os.Remove(tmpArchivePath)

	digest, err := u.downloadToFile(releaseBase+"/"+archiveName, tmpArchive)
	if cerr := tmpArchive.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("download %s: %w", archiveName, err)
	}
	if !strings.EqualFold(digest, expected) {
		return fmt.Errorf("checksum mismatch for %s: checksums.txt says %s, download hashes to %s; refusing to install", archiveName, expected, digest)
	}

	archiveFile, err := os.Open(tmpArchivePath)
	if err != nil {
		return fmt.Errorf("open downloaded archive: %w", err)
	}
	extract := u.extract
	if extract == nil {
		extract = extractTokemonBinary
	}
	binary, err := extract(archiveFile)
	_ = archiveFile.Close()
	if err != nil {
		return fmt.Errorf("extract %s from %s: %w", binaryNameForPlatform(u.goos), archiveName, err)
	}
	if len(binary) == 0 {
		return fmt.Errorf("archive %s contains an empty %s binary; refusing to install", archiveName, binaryNameForPlatform(u.goos))
	}

	if dryRun {
		fmt.Fprintf(out, "dry run: would replace %s with tokemon v%s (%s, %d bytes, sha256 %s verified)\n", u.executablePath, targetVersion, archiveName, len(binary), digest)
		return nil
	}

	if err := replaceExecutableAtomically(u.executablePath, binary); err != nil {
		return err
	}
	fmt.Fprintf(out, "updated tokemon agent to v%s (%s)\n", targetVersion, u.executablePath)
	return nil
}

func (u *agentUpdater) get(url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := u.httpClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil, fmt.Errorf("GET %s: unexpected status %s", url, resp.Status)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 16<<20))
}

// downloadToFile streams the URL to w while computing its SHA-256, returning
// the lowercase hex digest. It refuses archives over agentUpdateMaxArchiveMB.
func (u *agentUpdater) downloadToFile(url string, w io.Writer) (string, error) {
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/octet-stream")
	resp, err := u.httpClient().Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, resp.Body)
		return "", fmt.Errorf("GET %s: unexpected status %s", url, resp.Status)
	}
	hash := sha256.New()
	limited := &io.LimitedReader{R: resp.Body, N: agentUpdateMaxArchiveMB << 20}
	if _, err := io.Copy(io.MultiWriter(w, hash), limited); err != nil {
		return "", err
	}
	if limited.N <= 0 {
		// Confirm EOF: one more byte would mean the cap was exceeded. A zero
		// remaining budget with an empty body still reports EOF cleanly here.
		var extra [1]byte
		n, readErr := resp.Body.Read(extra[:])
		if n > 0 {
			return "", fmt.Errorf("release archive exceeds %d MiB limit", agentUpdateMaxArchiveMB)
		}
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return "", readErr
		}
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func (u *agentUpdater) httpClient() agentUpdateHTTPClient {
	if u.client != nil {
		return u.client
	}
	return &http.Client{Timeout: agentUpdateDownloadTimeout}
}

// replaceExecutableAtomically writes data to a temporary file in the same
// directory as dest and renames it over dest, so a crash mid-write never
// leaves a truncated binary behind. The previous file mode is preserved.
func replaceExecutableAtomically(dest string, data []byte) error {
	dir := filepath.Dir(dest)
	mode := os.FileMode(0o755)
	if info, err := os.Stat(dest); err == nil {
		mode = info.Mode().Perm()
	}
	tmp, err := os.CreateTemp(dir, ".tokemon-replace-*")
	if err != nil {
		return fmt.Errorf("create temporary replacement file: %w", err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write replacement binary: %w", err)
	}
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("set replacement binary permissions: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync replacement binary: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close replacement binary: %w", err)
	}
	if err := os.Rename(tmpPath, dest); err != nil {
		return fmt.Errorf("replace %s: %w", dest, err)
	}
	// Best-effort directory sync so the rename itself is durable.
	if dirFile, err := os.Open(dir); err == nil {
		_ = dirFile.Sync()
		_ = dirFile.Close()
	}
	return nil
}

// extractTokemonBinary reads a .tar.gz release archive and returns the
// contents of its single regular-file "tokemon" entry (the layout produced
// by deploy/build-release.sh). Entries are matched by base name so a leading
// "./" is tolerated; anything else in the archive is ignored.
func extractTokemonBinary(archive io.Reader) ([]byte, error) {
	gzipReader, err := gzip.NewReader(archive)
	if err != nil {
		return nil, fmt.Errorf("open gzip archive: %w", err)
	}
	defer gzipReader.Close()
	tarReader := tar.NewReader(gzipReader)
	for {
		header, err := tarReader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read archive entry: %w", err)
		}
		if path.Base(header.Name) != "tokemon" && path.Base(header.Name) != "tokemon.exe" {
			continue
		}
		if !header.FileInfo().Mode().IsRegular() {
			continue
		}
		if header.Size > agentUpdateMaxBinaryMB<<20 {
			return nil, fmt.Errorf("binary entry %q exceeds %d MiB limit", header.Name, agentUpdateMaxBinaryMB)
		}
		data, err := io.ReadAll(io.LimitReader(tarReader, agentUpdateMaxBinaryMB<<20))
		if err != nil {
			return nil, fmt.Errorf("read binary entry %q: %w", header.Name, err)
		}
		return data, nil
	}
	return nil, errors.New("archive contains no tokemon binary entry")
}

// parseAgentChecksums parses a release checksums.txt body into
// filename -> lowercase hex digest. Lines use the sha256sum format
// "<hex>  <name>" or "<hex> *<name>"; blank and malformed lines are skipped.
func parseAgentChecksums(body []byte) map[string]string {
	checksums := make(map[string]string)
	for _, line := range strings.Split(string(body), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		digest := strings.ToLower(strings.TrimSpace(fields[0]))
		name := strings.TrimPrefix(strings.TrimSpace(fields[1]), "*")
		if len(digest) != sha256.Size*2 || name == "" {
			continue
		}
		if _, err := hex.DecodeString(digest); err != nil {
			continue
		}
		checksums[name] = digest
	}
	return checksums
}

var agentVersionPattern = regexp.MustCompile(`^[0-9A-Za-z._-]+$`)

// normalizeAgentVersion strips a leading "v" and rejects anything that is
// not a plausible release version, mirroring deploy/install-agent.sh.
func normalizeAgentVersion(version string) (string, error) {
	normalized := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(version), "v"))
	if normalized == "" {
		return "", errors.New("version must not be empty")
	}
	if !agentVersionPattern.MatchString(normalized) || strings.Contains(normalized, "..") {
		return "", fmt.Errorf("invalid version %q", version)
	}
	return normalized, nil
}

func supportedAgentPlatform(goos, goarch string) bool {
	switch goos {
	case "darwin", "linux":
	default:
		return false
	}
	switch goarch {
	case "amd64", "arm64":
		return true
	}
	return false
}

func agentArchiveName(versionWithoutV, goos, goarch string) string {
	return fmt.Sprintf("tokemon_%s_%s_%s.tar.gz", versionWithoutV, goos, goarch)
}

func binaryNameForPlatform(goos string) string {
	if goos == "windows" {
		return "tokemon.exe"
	}
	return "tokemon"
}
