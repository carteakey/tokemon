package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
)

// agentUpdateFixture is an httptest server that mimics the two GitHub bases
// the updater talks to: the API latest-release endpoint and the
// /<repo>/releases/download/v<version>/ asset tree.
type agentUpdateFixture struct {
	server        *httptest.Server
	latestTag     string
	versionAssets map[string]map[string][]byte // version -> asset name -> bytes
	checksums     map[string]string            // version -> checksums.txt body override
	archiveHits   atomic.Int32
	latestHits    atomic.Int32
}

func (f *agentUpdateFixture) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/carteakey/tokemon/releases/latest", func(w http.ResponseWriter, r *http.Request) {
		f.latestHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"tag_name":%q}`, f.latestTag)
	})
	mux.HandleFunc("/carteakey/tokemon/releases/download/", func(w http.ResponseWriter, r *http.Request) {
		rest := strings.TrimPrefix(r.URL.Path, "/carteakey/tokemon/releases/download/")
		parts := strings.SplitN(rest, "/", 2)
		if len(parts) != 2 {
			http.NotFound(w, r)
			return
		}
		version := strings.TrimPrefix(parts[0], "v")
		name := parts[1]
		assets := f.versionAssets[version]
		if name == "checksums.txt" {
			if override, ok := f.checksums[version]; ok {
				_, _ = io.WriteString(w, override)
				return
			}
			for assetName, data := range assets {
				sum := sha256.Sum256(data)
				_, _ = fmt.Fprintf(w, "%s  %s\n", hex.EncodeToString(sum[:]), assetName)
			}
			return
		}
		data, ok := assets[name]
		if !ok {
			http.NotFound(w, r)
			return
		}
		f.archiveHits.Add(1)
		_, _ = w.Write(data)
	})
	return mux
}

func (f *agentUpdateFixture) close() { f.server.Close() }

func newAgentUpdateFixture(t *testing.T, latestTag string, versionAssets map[string]map[string][]byte) *agentUpdateFixture {
	t.Helper()
	f := &agentUpdateFixture{
		latestTag:     latestTag,
		versionAssets: versionAssets,
		checksums:     map[string]string{},
	}
	f.server = httptest.NewServer(f.handler())
	return f
}

// tarGzBinary builds a release-style archive holding the given files.
func tarGzBinary(t *testing.T, files map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	for name, data := range files {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(data))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func newTestUpdater(f *agentUpdateFixture, executablePath, currentVersion string, out io.Writer) *agentUpdater {
	return &agentUpdater{
		client:         &http.Client{},
		apiBaseURL:     f.server.URL,
		downloadBase:   f.server.URL,
		repo:           agentUpdateRepo,
		currentVersion: currentVersion,
		goos:           "darwin",
		goarch:         "arm64",
		executablePath: executablePath,
		extract:        extractTokemonBinary,
		out:            out,
	}
}

func writeFakeExecutable(t *testing.T, contents []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "tokemon")
	if err := os.WriteFile(path, contents, 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestAgentUpdateCheckReportsAvailableUpdateWithoutDownloading(t *testing.T) {
	archive := tarGzBinary(t, map[string][]byte{"tokemon": []byte("new-binary")})
	name := agentArchiveName("2.0.0", "darwin", "arm64")
	f := newAgentUpdateFixture(t, "v2.0.0", map[string]map[string][]byte{"2.0.0": {name: archive}})
	defer f.close()

	exe := writeFakeExecutable(t, []byte("old-binary"))
	var out bytes.Buffer
	u := newTestUpdater(f, exe, "1.0.0", &out)
	if err := u.run([]string{"--check"}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"update available", "v1.0.0", "v2.0.0"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("check output %q missing %q", out.String(), want)
		}
	}
	if got := f.archiveHits.Load(); got != 0 {
		t.Fatalf("archive downloads during --check = %d, want 0", got)
	}
	if data, err := os.ReadFile(exe); err != nil || string(data) != "old-binary" {
		t.Fatalf("executable changed during --check: %q, %v", data, err)
	}
}

func TestAgentUpdateCheckReportsUpToDate(t *testing.T) {
	f := newAgentUpdateFixture(t, "v1.0.0", map[string]map[string][]byte{})
	defer f.close()

	exe := writeFakeExecutable(t, []byte("old-binary"))
	var out bytes.Buffer
	u := newTestUpdater(f, exe, "v1.0.0", &out)
	if err := u.run([]string{"--check"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "up to date") || !strings.Contains(out.String(), "v1.0.0") {
		t.Fatalf("up-to-date output = %q", out.String())
	}
}

func TestAgentUpdateCheckWithPinnedVersionSkipsLatestLookup(t *testing.T) {
	f := newAgentUpdateFixture(t, "v9.9.9", map[string]map[string][]byte{})
	defer f.close()

	exe := writeFakeExecutable(t, []byte("old-binary"))
	var out bytes.Buffer
	u := newTestUpdater(f, exe, "1.0.0", &out)
	if err := u.run([]string{"--check", "--version", "v3.0.0"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "v3.0.0") {
		t.Fatalf("pinned check output = %q, want v3.0.0", out.String())
	}
	if got := f.latestHits.Load(); got != 0 {
		t.Fatalf("latest endpoint hits with pinned --version = %d, want 0", got)
	}
}

func TestAgentUpdateInstallsPinnedVersionAtomically(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("atomic rename over an existing executable is not supported on Windows")
	}
	newBinary := []byte("tokemon-v1.5.0-binary")
	archive := tarGzBinary(t, map[string][]byte{"tokemon": newBinary, "README": []byte("ignored")})
	name := agentArchiveName("1.5.0", "darwin", "arm64")
	f := newAgentUpdateFixture(t, "v2.0.0", map[string]map[string][]byte{"1.5.0": {name: archive}})
	defer f.close()

	exe := writeFakeExecutable(t, []byte("old-binary"))
	var out bytes.Buffer
	u := newTestUpdater(f, exe, "1.0.0", &out)
	if err := u.run([]string{"--version", "1.5.0"}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(data, newBinary) {
		t.Fatalf("installed binary = %q, want %q", data, newBinary)
	}
	if !strings.Contains(out.String(), "updated") || !strings.Contains(out.String(), "v1.5.0") {
		t.Fatalf("install output = %q", out.String())
	}
	// No temporary files may survive next to the executable.
	entries, err := os.ReadDir(filepath.Dir(exe))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		names := []string{}
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("leftover files after install: %v", names)
	}
	info, err := os.Stat(exe)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0o100 == 0 {
		t.Fatalf("installed binary not executable: %v", info.Mode())
	}
}

func TestAgentUpdateLatestInstallsLatestRelease(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("atomic rename over an existing executable is not supported on Windows")
	}
	newBinary := []byte("tokemon-v2.0.0-binary")
	archive := tarGzBinary(t, map[string][]byte{"tokemon": newBinary})
	name := agentArchiveName("2.0.0", "darwin", "arm64")
	f := newAgentUpdateFixture(t, "v2.0.0", map[string]map[string][]byte{"2.0.0": {name: archive}})
	defer f.close()

	exe := writeFakeExecutable(t, []byte("old-binary"))
	var out bytes.Buffer
	u := newTestUpdater(f, exe, "1.0.0", &out)
	if err := u.run(nil); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(exe)
	if err != nil || !bytes.Equal(data, newBinary) {
		t.Fatalf("installed binary = %q, err=%v", data, err)
	}
}

func TestAgentUpdateChecksumMismatchIsRejectedAndLeavesBinaryUntouched(t *testing.T) {
	archive := tarGzBinary(t, map[string][]byte{"tokemon": []byte("tampered-binary")})
	name := agentArchiveName("2.0.0", "darwin", "arm64")
	f := newAgentUpdateFixture(t, "v2.0.0", map[string]map[string][]byte{"2.0.0": {name: archive}})
	defer f.close()
	bogus := sha256.Sum256([]byte("different archive"))
	f.checksums["2.0.0"] = fmt.Sprintf("%s  %s\n", hex.EncodeToString(bogus[:]), name)

	exe := writeFakeExecutable(t, []byte("old-binary"))
	var out bytes.Buffer
	u := newTestUpdater(f, exe, "1.0.0", &out)
	err := u.run(nil)
	if err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("checksum mismatch error = %v, want checksum mismatch", err)
	}
	data, readErr := os.ReadFile(exe)
	if readErr != nil || string(data) != "old-binary" {
		t.Fatalf("executable changed after checksum mismatch: %q, %v", data, readErr)
	}
	entries, readErr := os.ReadDir(filepath.Dir(exe))
	if readErr != nil {
		t.Fatal(readErr)
	}
	if len(entries) != 1 {
		t.Fatalf("temporary download leaked after checksum mismatch: %d entries", len(entries))
	}
}

func TestAgentUpdateDryRunVerifiesButDoesNotReplace(t *testing.T) {
	archive := tarGzBinary(t, map[string][]byte{"tokemon": []byte("new-binary")})
	name := agentArchiveName("2.0.0", "darwin", "arm64")
	f := newAgentUpdateFixture(t, "v2.0.0", map[string]map[string][]byte{"2.0.0": {name: archive}})
	defer f.close()

	exe := writeFakeExecutable(t, []byte("old-binary"))
	var out bytes.Buffer
	u := newTestUpdater(f, exe, "1.0.0", &out)
	if err := u.run([]string{"--dry-run"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "dry run") || !strings.Contains(out.String(), "v2.0.0") {
		t.Fatalf("dry-run output = %q", out.String())
	}
	data, err := os.ReadFile(exe)
	if err != nil || string(data) != "old-binary" {
		t.Fatalf("binary replaced during dry run: %q, %v", data, err)
	}
}

func TestAgentUpdateDryRunStillRejectsChecksumMismatch(t *testing.T) {
	archive := tarGzBinary(t, map[string][]byte{"tokemon": []byte("tampered")})
	name := agentArchiveName("2.0.0", "darwin", "arm64")
	f := newAgentUpdateFixture(t, "v2.0.0", map[string]map[string][]byte{"2.0.0": {name: archive}})
	defer f.close()
	bogus := sha256.Sum256([]byte("other"))
	f.checksums["2.0.0"] = fmt.Sprintf("%s  %s\n", hex.EncodeToString(bogus[:]), name)

	exe := writeFakeExecutable(t, []byte("old-binary"))
	var out bytes.Buffer
	u := newTestUpdater(f, exe, "1.0.0", &out)
	err := u.run([]string{"--dry-run"})
	if err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("dry-run checksum error = %v, want checksum mismatch", err)
	}
}

func TestAgentUpdateRejectsArchiveWithoutBinaryEntry(t *testing.T) {
	archive := tarGzBinary(t, map[string][]byte{"not-the-binary": []byte("x")})
	name := agentArchiveName("2.0.0", "darwin", "arm64")
	f := newAgentUpdateFixture(t, "v2.0.0", map[string]map[string][]byte{"2.0.0": {name: archive}})
	defer f.close()

	exe := writeFakeExecutable(t, []byte("old-binary"))
	var out bytes.Buffer
	u := newTestUpdater(f, exe, "1.0.0", &out)
	err := u.run(nil)
	if err == nil || !strings.Contains(err.Error(), "no tokemon binary entry") {
		t.Fatalf("missing-binary error = %v, want no tokemon binary entry", err)
	}
	data, readErr := os.ReadFile(exe)
	if readErr != nil || string(data) != "old-binary" {
		t.Fatalf("executable changed after extraction failure: %q, %v", data, readErr)
	}
}

func TestAgentUpdateRejectsMissingChecksumEntry(t *testing.T) {
	archive := tarGzBinary(t, map[string][]byte{"tokemon": []byte("new")})
	name := agentArchiveName("2.0.0", "darwin", "arm64")
	f := newAgentUpdateFixture(t, "v2.0.0", map[string]map[string][]byte{"2.0.0": {name: archive}})
	defer f.close()
	other := sha256.Sum256(archive)
	f.checksums["2.0.0"] = fmt.Sprintf("%s  tokemon_2.0.0_linux_amd64.tar.gz\n", hex.EncodeToString(other[:]))

	exe := writeFakeExecutable(t, []byte("old-binary"))
	var out bytes.Buffer
	u := newTestUpdater(f, exe, "1.0.0", &out)
	err := u.run(nil)
	if err == nil || !strings.Contains(err.Error(), "no entry") {
		t.Fatalf("missing checksum entry error = %v, want no entry", err)
	}
	if got := f.archiveHits.Load(); got != 0 {
		t.Fatalf("archive downloaded before checksum entry check: %d hits", got)
	}
}

func TestAgentUpdateUsesInjectedExtractor(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("atomic rename over an existing executable is not supported on Windows")
	}
	name := agentArchiveName("2.0.0", "darwin", "arm64")
	f := newAgentUpdateFixture(t, "v2.0.0", map[string]map[string][]byte{"2.0.0": {name: []byte("not really a tarball")}})
	defer f.close()

	exe := writeFakeExecutable(t, []byte("old-binary"))
	var out bytes.Buffer
	u := newTestUpdater(f, exe, "1.0.0", &out)
	u.extract = func(archive io.Reader) ([]byte, error) {
		data, err := io.ReadAll(archive)
		if err != nil {
			return nil, err
		}
		return append([]byte("extracted:"), data...), nil
	}
	if err := u.run(nil); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "extracted:not really a tarball" {
		t.Fatalf("installed binary = %q, want injected extractor output", data)
	}
}

func TestAgentUpdateRejectsUnsupportedPlatform(t *testing.T) {
	f := newAgentUpdateFixture(t, "v2.0.0", map[string]map[string][]byte{})
	defer f.close()

	exe := writeFakeExecutable(t, []byte("old-binary"))
	var out bytes.Buffer
	u := newTestUpdater(f, exe, "1.0.0", &out)
	u.goos = "windows"
	err := u.run(nil)
	if err == nil || !strings.Contains(err.Error(), "no release archive") {
		t.Fatalf("unsupported platform error = %v, want no release archive", err)
	}
	if got := f.latestHits.Load() + f.archiveHits.Load(); got != 0 {
		t.Fatalf("network hits for unsupported platform = %d, want 0", got)
	}
}

func TestAgentUpdateRejectsInvalidVersionAndPositionalArgs(t *testing.T) {
	f := newAgentUpdateFixture(t, "v2.0.0", map[string]map[string][]byte{})
	defer f.close()

	exe := writeFakeExecutable(t, []byte("old-binary"))
	var out bytes.Buffer
	u := newTestUpdater(f, exe, "1.0.0", &out)
	if err := u.run([]string{"--version", "../evil"}); err == nil || !strings.Contains(err.Error(), "invalid version") {
		t.Fatalf("invalid version error = %v, want invalid version", err)
	}
	if err := u.run([]string{"extra"}); err == nil || !strings.Contains(err.Error(), "usage:") {
		t.Fatalf("positional arg error = %v, want usage", err)
	}
}

func TestAgentUpdateDispatchesThroughRunAgent(t *testing.T) {
	// `tokemon agent update --bogus` must reach the update flag parser rather
	// than the long-running agent loop.
	err := run([]string{"agent", "update", "--definitely-not-a-flag"})
	if err == nil {
		t.Fatal("agent update with unknown flag unexpectedly succeeded")
	}
	// The plain agent command still reaches its own flag parser: an unknown
	// flag fails there too, but with the agent (not update) usage text.
	err = run([]string{"agent", "--definitely-not-a-flag"})
	if err == nil || strings.Contains(err.Error(), "agent update") {
		t.Fatalf("plain agent dispatch error = %v, want agent flag error", err)
	}
}

func TestParseAgentChecksums(t *testing.T) {
	sum := sha256.Sum256([]byte("archive"))
	hexSum := hex.EncodeToString(sum[:])
	body := strings.Join([]string{
		hexSum + "  tokemon_1.0.0_darwin_arm64.tar.gz",
		strings.ToUpper(hexSum) + " *tokemon_1.0.0_linux_amd64.tar.gz",
		"",
		"garbage line with too many fields here",
		"not-hex  tokemon_1.0.0_windows_amd64.tar.gz",
	}, "\n")
	got := parseAgentChecksums([]byte(body))
	if got["tokemon_1.0.0_darwin_arm64.tar.gz"] != hexSum {
		t.Fatalf("darwin checksum = %q, want %q", got["tokemon_1.0.0_darwin_arm64.tar.gz"], hexSum)
	}
	if got["tokemon_1.0.0_linux_amd64.tar.gz"] != hexSum {
		t.Fatalf("linux checksum = %q, want lowercase %q", got["tokemon_1.0.0_linux_amd64.tar.gz"], hexSum)
	}
	if _, ok := got["tokemon_1.0.0_windows_amd64.tar.gz"]; ok {
		t.Fatal("malformed checksum line was accepted")
	}
}

func TestNormalizeAgentVersion(t *testing.T) {
	cases := map[string]string{
		"1.2.3":    "1.2.3",
		"v1.2.3":   "1.2.3",
		" v1.2.3 ": "1.2.3",
		"0.5.0":    "0.5.0",
	}
	for input, want := range cases {
		got, err := normalizeAgentVersion(input)
		if err != nil || got != want {
			t.Fatalf("normalizeAgentVersion(%q) = %q, %v; want %q", input, got, err, want)
		}
	}
	for _, input := range []string{"", " ", "v", "../1.0.0", "1.0.0/evil", "1..0"} {
		if _, err := normalizeAgentVersion(input); err == nil {
			t.Fatalf("normalizeAgentVersion(%q) unexpectedly succeeded", input)
		}
	}
}

func TestExtractTokemonBinarySelectsBinaryEntry(t *testing.T) {
	archive := tarGzBinary(t, map[string][]byte{
		"./tokemon": []byte("the-binary"),
		"extra.txt": []byte("ignored"),
	})
	data, err := extractTokemonBinary(bytes.NewReader(archive))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "the-binary" {
		t.Fatalf("extracted = %q, want the-binary", data)
	}
	if _, err := extractTokemonBinary(strings.NewReader("not gzip")); err == nil {
		t.Fatal("non-gzip archive unexpectedly extracted")
	}
}
