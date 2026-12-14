package database

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/tokemon/tokemon/internal/catalog"
)

func TestViewPreferencesStoreRoundTrip(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "views.db"), catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	prefs, err := store.GetViewPreferences(ctx)
	if err != nil {
		t.Fatalf("default GetViewPreferences failed: %v", err)
	}
	if len(prefs.Disabled) != 0 || prefs.ShowIDs {
		t.Fatalf("unexpected defaults: %+v", prefs)
	}

	saved, err := store.SaveViewPreferences(ctx, []string{"ov.trend", "ins.ai-recap", "ov.trend", " "}, true)
	if err != nil {
		t.Fatalf("SaveViewPreferences failed: %v", err)
	}
	if !saved.ShowIDs || len(saved.Disabled) != 2 || !saved.Disabled["ov.trend"] || !saved.Disabled["ins.ai-recap"] {
		t.Fatalf("unexpected saved prefs: %+v", saved)
	}

	if _, err := store.SetShowViewIDs(ctx, false); err != nil {
		t.Fatalf("SetShowViewIDs failed: %v", err)
	}
	loaded, err := store.GetViewPreferences(ctx)
	if err != nil {
		t.Fatalf("GetViewPreferences after SetShowViewIDs failed: %v", err)
	}
	if loaded.ShowIDs {
		t.Fatal("expected ShowIDs=false after SetShowViewIDs")
	}
	if len(loaded.Disabled) != 2 || !loaded.Disabled["ov.trend"] || !loaded.Disabled["ins.ai-recap"] {
		t.Fatalf("SetShowViewIDs clobbered disabled views: %+v", loaded.Disabled)
	}
}
