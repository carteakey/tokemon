package api

import (
	"encoding/xml"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tokemon/tokemon/internal/evolution"
)

func fieldCardFor(tokens int64) string {
	snap := evolution.SnapshotFor(tokens)
	return renderFieldCardSVG(snap, tokens, fieldSpriteDataURI(snap.Stage))
}

func TestFieldCardRendersEveryStageAsValidSVGWithArt(t *testing.T) {
	dump := os.Getenv("TOKEMON_FIELDCARD_DUMP")
	for _, form := range evolution.Forms() {
		tokens := evolution.SnapshotFor(0).LowerThreshold
		if form.Stage > 0 {
			// Midway into the stage so the progress bar is exercised.
			tokens = lowerThresholdFor(t, form.Stage)
			tokens += tokens / 3
		}
		svg := fieldCardFor(tokens)
		if err := xml.Unmarshal([]byte(svg), new(struct{ XMLName xml.Name })); err != nil {
			t.Fatalf("stage %d: invalid XML: %v", form.Stage, err)
		}
		if !strings.Contains(svg, `href="data:image/png;base64,`) {
			t.Fatalf("stage %d: card is missing the embedded sprite", form.Stage)
		}
		if !strings.Contains(svg, fmt.Sprintf("No.%02d", form.Stage)) || !strings.Contains(svg, form.Name) {
			t.Fatalf("stage %d: card is missing its number or form name %q", form.Stage, form.Name)
		}
		if dump != "" {
			if err := os.WriteFile(filepath.Join(dump, fmt.Sprintf("field-%02d.svg", form.Stage)), []byte(svg), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func lowerThresholdFor(t *testing.T, stage int) int64 {
	t.Helper()
	for tokens := int64(1); tokens > 0 && tokens <= 2_000_000_000_000; tokens *= 2 {
		// Walk powers of two until we land in the stage, then return its floor.
		if snap := evolution.SnapshotFor(tokens); snap.Stage == stage {
			return snap.LowerThreshold
		}
	}
	// Stages narrower than a doubling: fall back to scanning the 1-2-5 ladder.
	for _, base := range []int64{1, 2, 5} {
		for tokens := base; tokens <= 2_000_000_000_000; tokens *= 10 {
			if snap := evolution.SnapshotFor(tokens); snap.Stage == stage {
				return snap.LowerThreshold
			}
		}
	}
	t.Fatalf("no token count reaches stage %d", stage)
	return 0
}

func TestFieldCardIsDeterministic(t *testing.T) {
	a, b := fieldCardFor(412_906_318), fieldCardFor(412_906_318)
	if a != b {
		t.Fatal("field card output differs for the same evolution snapshot")
	}
}

func TestFieldCardCarriesOnlyTheDefaultShareFields(t *testing.T) {
	svg := fieldCardFor(412_906_318)
	for _, want := range []string{"Context Dragon", "No.08", "412,906,318", "UNCOMMON", "LIFETIME TOKENS"} {
		if !strings.Contains(svg, want) {
			t.Fatalf("field card missing %q", want)
		}
	}
	// Issue #21: the default share artifact excludes activity, streaks, cost,
	// projects, machines, models and providers. The renderer is never given
	// them, but guard the labels so a later edit cannot sneak them in.
	lower := strings.ToLower(svg)
	for _, banned := range []string{"streak", "active d", "project", "machine", "model:", "provider", "cost", "$", "session"} {
		if strings.Contains(lower, banned) {
			t.Fatalf("field card contains private-looking field %q", banned)
		}
	}
}

func TestFieldCardFinalFormAndTiers(t *testing.T) {
	svg := fieldCardFor(1_200_000_000_000)
	if !strings.Contains(svg, "FINAL FORM") || !strings.Contains(svg, "MYTHIC") {
		t.Fatal("final-form card should read FINAL FORM with MYTHIC rarity")
	}
	for stage, want := range map[int]string{0: "COMMON", 5: "UNCOMMON", 9: "RARE", 13: "EPIC", 18: "MYTHIC"} {
		if got := fieldTierFor(stage).Name; got != want {
			t.Fatalf("tier for stage %d = %s, want %s", stage, got, want)
		}
	}
}

func TestFieldCardEscapesFormName(t *testing.T) {
	snap := evolution.SnapshotFor(10)
	snap.FormName = `<script>"x"</script>`
	svg := renderFieldCardSVG(snap, 10, "")
	if strings.Contains(svg, "<script>") || !strings.Contains(svg, "ART UNAVAILABLE") {
		t.Fatal("field card must escape the form name and degrade without art")
	}
}
