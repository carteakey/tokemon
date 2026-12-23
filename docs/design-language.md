# Design language

Tokemon is a creature you raise by using tokens. The interface takes its look
from that creature. The shared styles live in `web/static/tokemon/base.css`;
section 25 of [the spec](tokemon-spec-v0.2.md) sets the product rules.

## Why it looks like this

The earlier dashboard used sage green on near-black, a pixel font for headings,
and small all-caps labels in bordered boxes. Each piece was reasonable, but none
of them came from the creature, which is dark plum with ember-orange seams. The
page and its main character looked like two different products.

So the rule is: **the creature sets the style, and the page follows it.**

## Colour

The palette is based on the creature art.

| Token | Value | Use |
| --- | --- | --- |
| `--bg` | `#17141d` | Page background, dark plum |
| `--surface` | `#211d2a` | Panels |
| `--surface-raised` | `#2b2636` | Rows and readouts inside a panel |
| `--text` | `#fff1e3` | Main text, warm off-white |
| `--muted` | `#c3b5c4` | Secondary text |
| `--accent` | `#ff9a6b` | Ember: selection, links, progress, main data |
| `--warm` | `#ffd37a` | Output tokens, peaks, low quota |
| `--good` | `#7fe3b4` | Quota that is left, and nothing else |
| `--danger` | `#ff7d8a` | Errors and nearly empty quota |

Use the tokens in CSS. Charts drawn in Go use the same values.

## Type

- **Fredoka** (`--font-display`) for the wordmark, navigation, creature names,
  headings, and headline figures. It is round and chunky like the creatures, and
  it stays readable.
- **System sans-serif** (`--font-ui`) for everything else, with tabular figures
  so numbers line up.
- **System monospace** (`--font-code`) for code only.

Write labels in sentence case. Nothing is smaller than 11px. Do not use a pixel
font: pixel art belongs in shapes and creatures, not in lettering.

## Shape

- Panels have pixel-stepped corners, cut with `clip-path` on `.panel`. This
  carries the pixel-art style without affecting the text.
- Panels have no border. Separate things with space and surface colour first,
  then a thin line. Keep borders for controls.
- `clip-path` also cuts off anything that hangs outside a panel, so tooltips and
  menus must fit inside it or live outside it.

## Signature pieces

- **The hero.** The creature stands in the open with its name, beside the
  lifetime counter. It has no frame.
- **The next form.** A black silhouette with an ember edge waits at the end of
  the evolution bar. It hints at the next creature without showing it.
- **Energy cells.** Quotas show as ten cells: mint when there is plenty, yellow
  when low, red when nearly empty. The number is always written beside them.
- **Recharging.** Used-up quotas fold away under one line, so the list shows
  what you can use now.
- **Pixel icons.** The stats beside the trend chart keep the small pixel-art
  icons from the first design.

## Motion and access

- Motion shows a change, such as the counter rolling or a bar filling. Nothing
  loops for decoration, and `prefers-reduced-motion` is respected.
- Text meets WCAG AA contrast. Colour is never the only signal.
- On narrow screens, scrolled-to controls stay clear of the fixed bottom bar.

## Before you add something

1. Would it look at home next to the creature?
2. Is it the plan or project name first, with IDs small and muted?
3. Could space do the job of the box or label you are about to add?
4. Does it work at 390px wide?

## Earlier designs

Kept for reference, all with sample data:

- [July 2026, the first dashboard](design-history/2026-07-first.png)
- [November 2026, v0.5](design-history/2026-11-v0.5.png)
- [December 2026, just before v0.6](design-history/2026-12-before-0.6.png), with
  its [Insights](design-history/2026-12-before-0.6-insights.png) and
  [phone](design-history/2026-12-before-0.6-phone.png) views
