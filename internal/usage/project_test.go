package usage

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"unicode"
)

func createFakeGitRepo(t *testing.T, repoDir string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
}

func createFakeLinkedWorktree(t *testing.T, repoDir, worktreeDir, seatName string, relativeGitDir, includeCommonDir bool) {
	t.Helper()
	wtAdminDir := filepath.Join(repoDir, ".git", "worktrees", seatName)
	if err := os.MkdirAll(wtAdminDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if includeCommonDir {
		if err := os.WriteFile(filepath.Join(wtAdminDir, "commondir"), []byte("../..\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(worktreeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	target := wtAdminDir
	if relativeGitDir {
		rel, err := filepath.Rel(worktreeDir, wtAdminDir)
		if err != nil {
			t.Fatal(err)
		}
		target = rel
	}
	if err := os.WriteFile(filepath.Join(worktreeDir, ".git"), []byte("gitdir: "+target+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestResolveProjectOnDiskLinkedWorktreeWithCommonDir(t *testing.T) {
	root := t.TempDir()
	repoDir := filepath.Join(root, "repos", "L3MS")
	createFakeGitRepo(t, repoDir)

	// Deliberately use a parent directory that does NOT follow the *-wt naming
	// convention so resolution must come from the on-disk .git file + commondir.
	worktreeDir := filepath.Join(root, "seats", "builder-a")
	createFakeLinkedWorktree(t, repoDir, worktreeDir, "builder-a", false, true)

	if got := ResolveProject(worktreeDir); got != "l3ms" {
		t.Fatalf("ResolveProject(%q) = %q, want %q", worktreeDir, got, "l3ms")
	}

	nested := filepath.Join(worktreeDir, "crates", "core", "src")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := ResolveProject(nested); got != "l3ms" {
		t.Fatalf("ResolveProject(%q) = %q, want %q", nested, got, "l3ms")
	}

	fileURI := "file://" + filepath.ToSlash(nested)
	if got := ResolveProject(fileURI); got != "l3ms" {
		t.Fatalf("ResolveProject(%q) = %q, want %q", fileURI, got, "l3ms")
	}
}

func TestResolveProjectOnDiskLinkedWorktreeRelativeAndWithoutCommonDir(t *testing.T) {
	root := t.TempDir()
	repoDir := filepath.Join(root, "repos", "Orcherd")
	createFakeGitRepo(t, repoDir)

	relWorktree := filepath.Join(root, "arbitrary", "neon-review")
	createFakeLinkedWorktree(t, repoDir, relWorktree, "neon-review", true, true)
	if got := ResolveProject(relWorktree); got != "orcherd" {
		t.Fatalf("relative gitdir ResolveProject(%q) = %q, want %q", relWorktree, got, "orcherd")
	}

	noCommonWorktree := filepath.Join(root, "arbitrary", "neon2")
	createFakeLinkedWorktree(t, repoDir, noCommonWorktree, "neon2", false, false)
	if got := ResolveProject(noCommonWorktree); got != "orcherd" {
		t.Fatalf("without commondir ResolveProject(%q) = %q, want %q", noCommonWorktree, got, "orcherd")
	}
}

func TestResolveProjectOnDiskBareRepoWorktree(t *testing.T) {
	root := t.TempDir()
	bareDir := filepath.Join(root, "repos", "Tokemon.git")
	wtAdmin := filepath.Join(bareDir, "worktrees", "w4")
	if err := os.MkdirAll(wtAdmin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtAdmin, "commondir"), []byte("../..\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	wtDir := filepath.Join(root, "seats", "w4")
	if err := os.MkdirAll(wtDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtDir, ".git"), []byte("gitdir: "+wtAdmin+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if got := ResolveProject(wtDir); got != "tokemon" {
		t.Fatalf("bare repo worktree ResolveProject(%q) = %q, want %q", wtDir, got, "tokemon")
	}
}

func TestResolveProjectOnDiskNormalRepoSubdirectory(t *testing.T) {
	root := t.TempDir()
	repoDir := filepath.Join(root, "repos", "Cartebase")
	createFakeGitRepo(t, repoDir)

	subdir := filepath.Join(repoDir, "packages", "web", "components")
	if err := os.MkdirAll(subdir, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := ResolveProject(subdir); got != "cartebase" {
		t.Fatalf("ResolveProject(%q) = %q, want %q", subdir, got, "cartebase")
	}
}

func TestResolveProjectStopsBeforeHomeDotfilesRepo(t *testing.T) {
	fakeHome := filepath.Join(t.TempDir(), "kchauhan")
	createFakeGitRepo(t, fakeHome)
	t.Setenv("HOME", fakeHome)

	// Unrelated directory directly under $HOME must not be swallowed by $HOME/.git.
	notesDir := filepath.Join(fakeHome, "Documents", "notes")
	if err := os.MkdirAll(notesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := ResolveProject(notesDir); got != "notes" {
		t.Fatalf("ResolveProject(%q) = %q, want %q", notesDir, got, "notes")
	}

	// Real repo strictly below $HOME still resolves to its repo root.
	repoSubdir := filepath.Join(fakeHome, "repos", "tokemon", "internal", "usage")
	createFakeGitRepo(t, filepath.Join(fakeHome, "repos", "tokemon"))
	if err := os.MkdirAll(repoSubdir, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := ResolveProject(repoSubdir); got != "tokemon" {
		t.Fatalf("ResolveProject(%q) = %q, want %q", repoSubdir, got, "tokemon")
	}

	// $HOME itself resolves to the home folder name (not filtered).
	if got := ResolveProject(fakeHome); got != "kchauhan" {
		t.Fatalf("ResolveProject(%q) = %q, want %q", fakeHome, got, "kchauhan")
	}
}

func TestResolveProjectDeletedWorktreePatterns(t *testing.T) {
	cases := []struct {
		input string
		want  string
	}{
		{"/home/kchauhan/repos/l3ms-wt/builder-a", "l3ms"},
		{"/home/kchauhan/repos/l3ms-wt/builder-b", "l3ms"},
		{"/home/kchauhan/repos/l3ms-wt/builder-b/sub/dir", "l3ms"},
		{"/home/kchauhan/repos/l3ms-wt/builder-a/crates/core", "l3ms"},
		{"/home/kchauhan/repos/orcherd-wt/neon-review", "orcherd"},
		{"/home/kchauhan/repos/orcherd-wt/neon1", "orcherd"},
		{"/home/kchauhan/repos/orcherd-wt/neon2", "orcherd"},
		{"/home/kchauhan/repos/orcherd-wt/neon3", "orcherd"},
		{"/home/kchauhan/repos/orcherd-wt/neon-reorg", "orcherd"},
		{"/home/kchauhan/repos/orcherd-wt/neon-local-ui", "orcherd"},
		{"/home/kchauhan/repos/orcherd-wt/neon-stack", "orcherd"},
		{"/home/kchauhan/repos/orcherd-wt/neon-site", "orcherd"},
		{"/home/kchauhan/repos/cartebase-wt/agent-trajectories", "cartebase"},
		{"/home/kchauhan/repos/cartebase-wt/apple-pkg", "cartebase"},
		{"/home/kchauhan/repos/cartebase-wt/beszel", "cartebase"},
		{"/home/kchauhan/repos/cartebase-wt/lake-guard", "cartebase"},
		{"/home/kchauhan/repos/cartebase-wt/shell", "cartebase"},
		{"/home/kchauhan/repos/tokemon-wt/w37-herding-r2", "tokemon"},
		{"/Users/kchauhan/.codex/worktrees/9f8a/tokemon", "tokemon"},
		{"/Users/kchauhan/.codex/worktrees/a1b2/tokemon/internal", "tokemon"},
		{"/Users/kchauhan/.orcherd/worktrees/tokemon/w4", "tokemon"},
		{"/Users/kchauhan/.orcherd/worktrees/tokemon/w4/internal/api", "tokemon"},
		{"/Users/kchauhan/repos/tokemon/.worktrees/feature-1", "tokemon"},
		{"/Users/kchauhan/repos/tokemon/.worktrees/slice-1/internal/api", "tokemon"},
		{"/repos/tokemon/worktrees/builder-a", "tokemon"},
		{"/repos/tokemon-worktrees/w1", "tokemon"},
		{"/repos/tokemon-worktree/w1", "tokemon"},
		{"/repos/tokemon_wt/w1", "tokemon"},
		{"/repos/tokemon_worktrees/w1", "tokemon"},
		{"/repos/tokemon_worktree/w1", "tokemon"},
		{"file:///home/kchauhan/repos/l3ms-wt/builder-a", "l3ms"},
		{"file:///Users/alice/repos/My%20Project", "my project"},
		{"file:///C:/Users/alice/repos/TOKEMON", "tokemon"},
		{`C:\Users\alice\repos\l3ms-wt\builder-a`, "l3ms"},
		{`C:\Users\alice\.codex\worktrees\9f8a\tokemon`, "tokemon"},
	}

	for _, tc := range cases {
		if got := ResolveProject(tc.input); got != tc.want {
			t.Errorf("ResolveProject(%q) = %q, want %q", tc.input, got, tc.want)
		}
		if got := NormalizeProject(tc.input); got != tc.want {
			t.Errorf("NormalizeProject(%q) = %q, want %q", tc.input, got, tc.want)
		}
	}
}

func TestResolveProjectFiltersEphemeralAndPreservesLegitimateNames(t *testing.T) {
	ephemeral := []string{
		"draft-1f04e47d-073b-43d1-af53-5a6accb97a25",
		"/Users/kchauhan/draft-1f04e47d-073b-43d1-af53-5a6accb97a25",
		"scratch-2026-10-13-2ab3cc",
		"/tmp/scratch-2026-10-13-2ab3cc",
		"scratch-2026-10-13",
		"https-luna-amazon-ca-claims-home",
		"http-localhost-8080-dashboard",
		"https://luna.amazon.ca/claims/home",
		"http://example.com/project",
		"tmp",
		"/tmp",
		"temp",
		"private",
		"var",
		"/private/var",
	}
	for _, input := range ephemeral {
		if got := ResolveProject(input); got != "" {
			t.Errorf("ResolveProject(%q) = %q, want empty", input, got)
		}
		if got := NormalizeProject(input); got != "" {
			t.Errorf("NormalizeProject(%q) = %q, want empty", input, got)
		}
	}

	legitimate := []string{
		"repos",
		"kchauhan",
		"tokemon",
		"l3ms",
		"orcherd",
		"carteakey.dev",
		"18-dawns",
		"vault-76",
		"k-squared",
		"draft-notes",
		"local_notes",
		"scratchpad",
	}
	for _, input := range legitimate {
		if got := ResolveProject(input); got != input {
			t.Errorf("ResolveProject(%q) = %q, want %q", input, got, input)
		}
		if got := NormalizeProject(input); got != input {
			t.Errorf("NormalizeProject(%q) = %q, want %q", input, got, input)
		}
	}

	if got := NormalizeProject("/home/alice/orca/workspaces/k-squared/cerith"); got != "k-squared" {
		t.Errorf("NormalizeProject(orca workspace) = %q, want k-squared", got)
	}
	if got := NormalizeProject("local_b3a2d2e7-5fc2-4de5-b293-1989793242bb"); got != "" {
		t.Errorf("NormalizeProject(local_uuid) = %q, want empty", got)
	}
}

func TestResolveAndNormalizeProjectPrivacyInvariants(t *testing.T) {
	adversarial := []string{
		"",
		"   ",
		"/",
		"///",
		`\`,
		".",
		"..",
		"/Users/alice/..",
		"/Users/alice/.",
		`C:\`,
		"file:///",
		"file://",
		"file:///Users/alice/foo%2Fbar",
		"file:///Users/alice/foo%5Cbar",
		"file:///Users/alice/bad%00name",
		"/Users/alice/bad\nname",
		"/Users/alice/bad\rname",
		"/Users/alice/bad\tname",
		"/Users/alice/bad\x00name",
		"/Users/alice/-wt/builder",
		"/Users/alice/.codex/worktrees/9f8a",
		"/Users/alice/.orcherd/worktrees",
	}

	for _, input := range adversarial {
		for _, got := range []string{ResolveProject(input), NormalizeProject(input)} {
			if strings.ContainsAny(got, `/\`) {
				t.Errorf("input %q leaked path separator: %q", input, got)
			}
			if got == "." || got == ".." {
				t.Errorf("input %q returned traversal token: %q", input, got)
			}
			for _, r := range got {
				if unicode.IsControl(r) {
					t.Errorf("input %q returned control char %U in %q", input, r, got)
				}
			}
			event := validEventForTest()
			event.Project = got
			if err := event.Validate(); err != nil {
				t.Errorf("input %q produced invalid event project %q: %v", input, got, err)
			}
			if err := ValidateOutbound(event); err != nil {
				t.Errorf("input %q failed ValidateOutbound for project %q: %v", input, got, err)
			}
		}
	}
}

func TestResolveProjectConcurrentCacheSafety(t *testing.T) {
	root := t.TempDir()
	repoDir := filepath.Join(root, "repos", "tokemon")
	createFakeGitRepo(t, repoDir)
	worktreeDir := filepath.Join(root, "seats", "w4")
	createFakeLinkedWorktree(t, repoDir, worktreeDir, "w4", false, true)

	inputs := map[string]string{
		worktreeDir:                                     "tokemon",
		"/home/kchauhan/repos/l3ms-wt/builder-a":        "l3ms",
		"/Users/kchauhan/.codex/worktrees/9f8a/tokemon": "tokemon",
		"draft-1f04e47d-073b-43d1-af53-5a6accb97a25":    "",
	}

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				for in, want := range inputs {
					if got := ResolveProject(in); got != want {
						t.Errorf("ResolveProject(%q) = %q, want %q", in, got, want)
					}
				}
			}
		}()
	}
	wg.Wait()
}
