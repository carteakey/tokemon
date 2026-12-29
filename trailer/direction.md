# Tokemon trailer: direction

34 s, 1920×1080, 60 fps, 120 BPM. The v0.6.0 cut, in the look from [design-language.md](../docs/design-language.md).

**The idea:** it's a creature, so let it act. An egg sleeps through a rain of wasted tokens, gets bonked awake by one,
and starts eating. Everything the product does is shown as feeding it.

It works muted: big words carry the story, and each shot has one thing to watch.

## Shots

| Time (s) | Shot | The moment |
| --- | --- | --- |
| 0.0–6.0 | Ten agents spill tokens into the dark past a sleeping egg | A stray token bonks it awake at 3.5; it eats that one, then all of them |
| 6.0–8.0 | Title on the drop, ember ground | The next form as a plum shape, not yet shown |
| 8.0–12.0 | Three machines feed one hub | The egg lands on the hub at 9.5 and bounces as it is fed |
| 12.0–17.0 | "Does it eat your prompts?" "Nope. They stay on your machine." "It only eats token counts." | It spits the prompt out at 13.25, gulps four fields, burps at 16.35 |
| 17.0–23.0 | One continuous shot: the egg hatches at 18.0, forms 1–7 pass as sealed shapes, a quarter second each, then the dragon's outline holds (README loop) | Full-screen cards: 100M at 20.5, 20B at 21.5, 1T at 22.25 |
| 23.0–27.0 | Energy cells with 5h and weekly side by side, then usage by project and by model over the pixel-icon stats | "And where it all went." answers 3.0; the dragon peeks over the panel |
| 27.0–28.0 | Lights out: "No cloud." | Score tape-stops; only the ember edge is left |
| 28.0–30.0 | "One binary. Or Docker Compose." and `tokemon status` | |
| 30.0–34.0 | End card: tokemon.lol | One last snack at 32.0 |

## Look

- Colours from `web/static/tokemon/base.css`: plum ground, ember and yellow for full-screen moments, mint for quota only.
- Fredoka for everything said, JetBrains Mono for things a terminal prints.
- Panels keep the dashboard's pixel-stepped corners, doubled in size.
- The egg's face is the art's own pixels, plus lids and a mouth drawn on the same pixel grid.

## True on screen

- The refusal is the real `tokemon inspect` message from `internal/usage/privacy.go`; the status block follows the format
  in `cmd/tokemon/main.go`. The refusal is set in two sizes so the last
  clause reads on a phone. Usage numbers are samples: the day matches the hub shot, and the breakdown adds up to the week.
- The hatch restarts the counter at zero, because form n really does start at 10^n tokens (`internal/evolution`).
- Only the four public forms appear as art. The fifteen sealed ones are the coarse shapes the website already shows.
