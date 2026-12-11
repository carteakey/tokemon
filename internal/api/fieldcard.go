package api

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"html"
	"image"
	"image/color"
	"image/png"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/tokemon/tokemon/internal/evolution"
	"github.com/tokemon/tokemon/web"
)

// Field card: a portrait, collectible-style share card for the current global
// Tokemon. Its privacy boundary matches issue #21's default share artifact:
// artwork, stage/form, lifetime total, progress to the next form, attribution.
// No projects, machines, models, providers, costs, streaks, or activity.

const (
	fieldCardW      = 360
	fieldCardH      = 504
	fieldCardSprite = 288 // max edge of the embedded, nearest-neighbour sprite
)

type fieldTier struct {
	Name   string
	Pips   int
	Border string
	Foil   string
}

// fieldTierFor maps a stage to a rarity tier. Tiers follow the archive's own
// grouping: early forms, the 100M dragon, the 1B–10B titans, the cosmic forms,
// and the last two.
func fieldTierFor(stage int) fieldTier {
	switch {
	case stage <= 4:
		return fieldTier{"COMMON", 1, "#5f7a63", "#9bbba0"}
	case stage <= 8:
		return fieldTier{"UNCOMMON", 2, "#9bbba0", "#bfdcc2"}
	case stage <= 12:
		return fieldTier{"RARE", 3, "#9a6a43", "#d2a477"}
	case stage <= 16:
		return fieldTier{"EPIC", 4, "#d2a477", "#e9cd8c"}
	default:
		return fieldTier{"MYTHIC", 5, "#e9cd8c", "#f0ede5"}
	}
}

func (s *Server) fieldCardSVG(w http.ResponseWriter, r *http.Request) {
	started := time.Now()
	overview, _, err := s.cachedOverview(r.Context())
	s.metrics.observeDB(started)
	if err != nil {
		if clientGone(err) {
			return
		}
		http.Error(w, "card unavailable", http.StatusInternalServerError)
		return
	}
	svg := renderFieldCardSVG(overview.Evolution, overview.LifetimeTokens, fieldSpriteDataURI(overview.Evolution.Stage))
	w.Header().Set("Content-Type", "image/svg+xml; charset=utf-8")
	if r.URL.Query().Get("download") == "1" {
		w.Header().Set("Content-Disposition", `attachment; filename="tokemon-field-card.svg"`)
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(svg))
}

var fieldSprites sync.Map // stage -> data URI ("" when unavailable)

// fieldSpriteDataURI returns the stage sprite cropped to its opaque bounds and
// nearest-neighbour scaled to fit fieldCardSprite, as a PNG data URI. The
// result is deterministic for a given embedded asset.
func fieldSpriteDataURI(stage int) string {
	if cached, ok := fieldSprites.Load(stage); ok {
		return cached.(string)
	}
	uri := ""
	if data, err := web.StaticFS.ReadFile(fmt.Sprintf("static/tokemon/stage-%02d.png", stage)); err == nil {
		if src, err := png.Decode(bytes.NewReader(data)); err == nil {
			if scaled := fieldSpriteScale(src); scaled != nil {
				var buf bytes.Buffer
				enc := png.Encoder{CompressionLevel: png.BestCompression}
				if enc.Encode(&buf, scaled) == nil {
					uri = "data:image/png;base64," + base64.StdEncoding.EncodeToString(buf.Bytes())
				}
			}
		}
	}
	fieldSprites.Store(stage, uri)
	return uri
}

func fieldSpriteScale(src image.Image) *image.NRGBA {
	b := src.Bounds()
	minX, minY, maxX, maxY := b.Max.X, b.Max.Y, b.Min.X-1, b.Min.Y-1
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			if _, _, _, a := src.At(x, y).RGBA(); a > 0 {
				minX, minY = min(minX, x), min(minY, y)
				maxX, maxY = max(maxX, x), max(maxY, y)
			}
		}
	}
	if maxX < minX {
		return nil
	}
	cw, ch := maxX-minX+1, maxY-minY+1
	scale := float64(fieldCardSprite) / float64(max(cw, ch))
	dw, dh := max(1, int(math.Round(float64(cw)*scale))), max(1, int(math.Round(float64(ch)*scale)))
	dst := image.NewNRGBA(image.Rect(0, 0, dw, dh))
	for y := 0; y < dh; y++ {
		sy := minY + min(ch-1, int(float64(y)/scale))
		for x := 0; x < dw; x++ {
			sx := minX + min(cw-1, int(float64(x)/scale))
			dst.Set(x, y, color.NRGBAModel.Convert(src.At(sx, sy)))
		}
	}
	return dst
}

// fieldNotch is a pixel-notched rectangle outline: corners stepped in `step`
// increments instead of rounded, so the frame reads as 16-bit hardware.
func fieldNotch(x, y, w, h, step int) string {
	s := step
	// Alternating H/V steps clockwise from the top-left notch.
	steps := []int{
		x + w - 2*s, y + s, x + w - s, y + 2*s, x + w,
		y + h - 2*s, x + w - s, y + h - s, x + w - 2*s, y + h,
		x + 2*s, y + h - s, x + s, y + h - 2*s, x,
		y + 2*s, x + s, y + s, x + 2*s,
	}
	var b strings.Builder
	fmt.Fprintf(&b, "M%d %d", x+2*s, y)
	for i, v := range steps {
		axis := "H"
		if i%2 == 1 {
			axis = "V"
		}
		fmt.Fprintf(&b, " %s%d", axis, v)
	}
	b.WriteString(" Z")
	return b.String()
}

func renderFieldCardSVG(evo evolution.Snapshot, lifetime int64, sprite string) string {
	const mono = `ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace`
	tier := fieldTierFor(evo.Stage)
	total := len(evolution.Forms())

	formName := strings.TrimSpace(evo.FormName)
	if formName == "" {
		formName = "Egg"
	}
	progress := evo.Progress
	if math.IsNaN(progress) || progress < 0 {
		progress = 0
	}
	if progress > 1 {
		progress = 1
	}
	const barX, barY, barW = 28, 430, 304
	fill := int(progress * float64(barW-2))
	if progress > 0 && fill < 4 {
		fill = 4
	}
	nextLabel := "FINAL FORM"
	if evo.TokensRemaining != nil {
		nextLabel = compact(*evo.TokensRemaining) + " TO NEXT FORM"
	}
	lifetimeLabel := commas(lifetime)
	numberLabel := fmt.Sprintf("No.%02d", evo.Stage)
	unlockedLabel := "HATCHED AT 0"
	if evo.LowerThreshold > 0 {
		unlockedLabel = "UNLOCKED AT " + compact(evo.LowerThreshold)
	}

	title := fmt.Sprintf("Tokemon field card: %s, stage %d of %d, %s lifetime tokens", formName, evo.Stage, total-1, lifetimeLabel)
	desc := fmt.Sprintf("%s rarity. %s. %s.", strings.ToLower(tier.Name), strings.ToLower(unlockedLabel), strings.ToLower(nextLabel))

	var pips strings.Builder
	for i := 0; i < 5; i++ {
		c := "#30352d"
		if i < tier.Pips {
			c = tier.Foil
		}
		// A 6x6 pixel diamond drawn from three rects.
		px := 320 - (4-i)*12
		fmt.Fprintf(&pips, `<g fill="%s"><rect x="%d" y="37" width="2" height="6"/><rect x="%d" y="39" width="6" height="2"/><rect x="%d" y="38" width="4" height="4"/></g>`,
			c, px+2, px, px+1)
	}

	art := `<text x="180" y="210" text-anchor="middle" fill="#485044" font-family="` + mono + `" font-size="11" letter-spacing="1.2">ART UNAVAILABLE</text>`
	if sprite != "" {
		art = fmt.Sprintf(`<image href="%s" x="44" y="72" width="272" height="272" preserveAspectRatio="xMidYMid meet" style="image-rendering:pixelated" image-rendering="optimizeSpeed"/>`, sprite)
	}

	var b strings.Builder
	fmt.Fprintf(&b, `<svg xmlns="http://www.w3.org/2000/svg" width="%d" height="%d" viewBox="0 0 %d %d" role="img" aria-label="%s">
  <title>%s</title>
  <desc>%s</desc>
  <defs>
    <pattern id="fc-grid" width="8" height="8" patternUnits="userSpaceOnUse"><rect width="8" height="8" fill="#141613"/><rect width="1" height="1" fill="#232720"/></pattern>
    <radialGradient id="fc-glow" cx="50%%" cy="55%%" r="55%%"><stop offset="0" stop-color="%s" stop-opacity="0.22"/><stop offset="1" stop-color="%s" stop-opacity="0"/></radialGradient>
    <linearGradient id="fc-foil" x1="0" y1="0" x2="1" y2="1"><stop offset="0.30" stop-color="#ffffff" stop-opacity="0"/><stop offset="0.46" stop-color="%s" stop-opacity="0.10"/><stop offset="0.52" stop-color="#ffffff" stop-opacity="0.14"/><stop offset="0.58" stop-color="%s" stop-opacity="0.08"/><stop offset="0.72" stop-color="#ffffff" stop-opacity="0"/></linearGradient>
  </defs>
  <path d="%s" fill="#0b0c0a" stroke="%s" stroke-width="2"/>
  <path d="%s" fill="#171916" stroke="#30352d"/>
  <text x="28" y="44" fill="%s" font-family="%s" font-size="11" font-weight="700" letter-spacing="1.4">%s</text>
  <text x="96" y="44" fill="#a2a69b" font-family="%s" font-size="9" font-weight="700" letter-spacing="1.2">%s</text>
  %s
  <rect x="24" y="56" width="312" height="296" fill="url(#fc-grid)" stroke="%s"/>
  <rect x="24" y="56" width="312" height="296" fill="url(#fc-glow)"/>
  %s
  <rect x="24" y="56" width="312" height="296" fill="url(#fc-foil)"/>
  <rect x="24" y="56" width="312" height="296" fill="none" stroke="%s"/>
  <text x="180" y="384" text-anchor="middle" fill="#f0ede5" font-family="%s" font-size="22" font-weight="700">%s</text>
  <text x="180" y="402" text-anchor="middle" fill="%s" font-family="%s" font-size="9" font-weight="700" letter-spacing="1.4">%s · FORM %d / %d</text>
  <text x="28" y="424" fill="#9bbba0" font-family="%s" font-size="9" font-weight="700" letter-spacing="1.2">LIFETIME TOKENS</text>
  <text x="332" y="424" text-anchor="end" fill="#f0ede5" font-family="%s" font-size="13" font-weight="700">%s</text>
  <rect x="%d.5" y="%d.5" width="%d" height="10" fill="#10110f" stroke="#485044"/>
  <rect x="%d" y="%d" width="%d" height="9" fill="#9bbba0"/>
  <text x="28" y="458" fill="#d2a477" font-family="%s" font-size="9" font-weight="700" letter-spacing="1.0">%s</text>
  <text x="332" y="458" text-anchor="end" fill="#858b80" font-family="%s" font-size="9" letter-spacing="0.8">%.0f%%</text>
  <line x1="28" y1="470" x2="332" y2="470" stroke="#30352d" stroke-dasharray="4 3"/>
  <text x="28" y="486" fill="#858b80" font-family="%s" font-size="8" letter-spacing="1.2">TOKEMON FIELD CARD · METADATA ONLY</text>
  <text x="332" y="486" text-anchor="end" fill="#858b80" font-family="%s" font-size="8" letter-spacing="1.2">%02d/%02d</text>
</svg>
`,
		fieldCardW, fieldCardH, fieldCardW, fieldCardH, html.EscapeString(title),
		html.EscapeString(title),
		html.EscapeString(desc),
		tier.Foil, tier.Foil,
		tier.Foil, tier.Border,
		fieldNotch(4, 4, fieldCardW-8, fieldCardH-8, 4), tier.Border,
		fieldNotch(14, 14, fieldCardW-28, fieldCardH-28, 2),
		tier.Foil, mono, numberLabel,
		mono, tier.Name,
		pips.String(),
		"#30352d",
		art,
		tier.Border,
		mono, html.EscapeString(formName),
		tier.Foil, mono, unlockedLabel, evo.Stage, total-1,
		mono,
		mono, lifetimeLabel,
		barX, barY, barW,
		barX+1, barY+1, fill,
		mono, nextLabel,
		mono, progress*100,
		mono,
		mono, evo.Stage, total-1,
	)
	return b.String()
}
