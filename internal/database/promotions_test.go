package database

import (
	"context"
	"errors"
	"math"
	"path/filepath"
	"testing"

	"github.com/tokemon/tokemon/internal/catalog"
)

func TestPromotionStoreCRUD(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "tokemon.db"), catalog.Empty())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()

	// Create with auto-generated ID; RFC3339 offsets normalize to UTC.
	created, err := store.UpsertPromotion(ctx, Promotion{
		Label: "Double Usage", Provider: "OpenAI",
		Start: "2026-12-05T00:00:00-05:00", End: "2026-12-07T00:00:00-05:00",
		UsageMultiplier: 2, SourceURL: "https://example.com/promo",
	})
	if err != nil {
		t.Fatal(err)
	}
	if created.ID == "" {
		t.Fatal("expected auto-generated promotion ID")
	}
	if created.Provider != "openai" {
		t.Fatalf("provider = %q, want normalized openai", created.Provider)
	}
	if created.Start != "2026-12-05T05:00:00Z" || created.End != "2026-12-07T05:00:00Z" {
		t.Fatalf("instants not normalized to UTC: start=%q end=%q", created.Start, created.End)
	}

	got, err := store.GetPromotion(ctx, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Label != "Double Usage" || got.UsageMultiplier != 2 || got.SourceURL != "https://example.com/promo" {
		t.Fatalf("GetPromotion = %+v", got)
	}

	// Update in place keeps a single row.
	created.Label = "Double Usage Extended"
	created.UsageMultiplier = 3
	if _, err := store.UpsertPromotion(ctx, created); err != nil {
		t.Fatal(err)
	}
	list, err := store.ListPromotions(ctx)
	if err != nil || len(list) != 1 {
		t.Fatalf("ListPromotions after update = %+v, err=%v", list, err)
	}
	if list[0].Label != "Double Usage Extended" || list[0].UsageMultiplier != 3 {
		t.Fatalf("update not applied: %+v", list[0])
	}

	// A second promotion lists ordered by start instant.
	later, err := store.UpsertPromotion(ctx, Promotion{
		Label: "Later Promo", Provider: "anthropic",
		Start: "2026-12-10T00:00:00Z", End: "2026-12-11T00:00:00Z",
		UsageMultiplier: 1.5,
	})
	if err != nil {
		t.Fatal(err)
	}
	list, err = store.ListPromotions(ctx)
	if err != nil || len(list) != 2 {
		t.Fatalf("ListPromotions = %+v, err=%v", list, err)
	}
	if list[0].ID != created.ID || list[1].ID != later.ID {
		t.Fatalf("ListPromotions order = %+v", list)
	}

	// Delete removes the row; missing IDs report ErrPromotionNotFound.
	if err := store.DeletePromotion(ctx, later.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.GetPromotion(ctx, later.ID); !errors.Is(err, ErrPromotionNotFound) {
		t.Fatalf("GetPromotion after delete err = %v, want ErrPromotionNotFound", err)
	}
	if err := store.DeletePromotion(ctx, later.ID); !errors.Is(err, ErrPromotionNotFound) {
		t.Fatalf("DeletePromotion missing err = %v, want ErrPromotionNotFound", err)
	}
	if _, err := store.GetPromotion(ctx, "  "); !errors.Is(err, ErrPromotionNotFound) {
		t.Fatalf("GetPromotion empty err = %v, want ErrPromotionNotFound", err)
	}

	// Validation failures never reach the store.
	validStart, validEnd := "2026-12-05T00:00:00Z", "2026-12-07T00:00:00Z"
	bad := []Promotion{
		{Provider: "openai", Start: validStart, End: validEnd, UsageMultiplier: 1},                 // missing label
		{Label: "x", Start: validStart, End: validEnd, UsageMultiplier: 1},                         // missing provider
		{Label: "x", Provider: "openai", Start: "not-a-time", End: validEnd, UsageMultiplier: 1},   // bad start
		{Label: "x", Provider: "openai", Start: validStart, End: "not-a-time", UsageMultiplier: 1}, // bad end
		{Label: "x", Provider: "openai", Start: validEnd, End: validStart, UsageMultiplier: 1},     // end before start
		{Label: "x", Provider: "openai", Start: validStart, End: validEnd, UsageMultiplier: 0},     // zero multiplier
		{Label: "x", Provider: "openai", Start: validStart, End: validEnd, UsageMultiplier: -1},    // negative multiplier
		{Label: "x", Provider: "openai", Start: validStart, End: validEnd, UsageMultiplier: math.NaN()},
	}
	for i, p := range bad {
		if _, err := store.UpsertPromotion(ctx, p); err == nil {
			t.Errorf("case %d: expected validation error for %+v", i, p)
		}
	}
	list, err = store.ListPromotions(ctx)
	if err != nil || len(list) != 1 {
		t.Fatalf("invalid upserts must not persist: %+v, err=%v", list, err)
	}
}
