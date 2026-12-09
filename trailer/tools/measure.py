#!/usr/bin/env python3
"""Measure a score take: tempo and 120 BPM beat phase (librosa), percussive share (HPSS),
per-second RMS dB strip, strongest onsets near Tokemon's planned section boundaries, and tail end.

usage:
  python3 tools/measure.py take.wav [take.flac ...]
"""
import sys
import numpy as np
import librosa

SECTIONS = [6, 14, 22, 28, 32]
TAIL_THRESHOLD = 10 ** (-40.0 / 20.0)  # -40 dBFS (0.01)


def measure_file(path):
    y, sr = librosa.load(path, sr=22050, mono=True)
    dur = len(y) / sr
    tempo, beats = librosa.beat.beat_track(y=y, sr=sr, units="time")
    h, p = librosa.effects.hpss(y)
    total_e = float((h ** 2).sum() + (p ** 2).sum())
    perc = float((p ** 2).sum() / total_e) if total_e > 0 else 0.0
    env = librosa.onset.onset_strength(y=y, sr=sr)
    times = librosa.times_like(env, sr=sr)
    n_secs = int(len(y) // sr)
    rms = [
        float(20 * np.log10(np.sqrt(np.mean(y[int(t * sr):int((t + 1) * sr)] ** 2)) + 1e-9))
        for t in range(n_secs)
    ]
    # Beat phase offset relative to the 0.5 s (120 BPM) grid
    if len(beats) > 0:
        ph = float(np.angle(np.mean(np.exp(2j * np.pi * np.asarray(beats) / 0.5))) / (2 * np.pi) * 0.5)
    else:
        ph = 0.0

    bpm = float(np.atleast_1d(tempo)[0])
    print(
        f"== {path} ({dur:.2f}s)\n"
        f" tempo {bpm:.2f} BPM, {len(beats)} beats, grid phase {ph * 1000:+.0f} ms, "
        f"percussive {perc * 100:.1f}%, mean onset {float(env.mean()):.2f}"
    )
    print(" first beats:", [round(float(b), 2) for b in beats[:10]])
    print(" dB/s:", " ".join(f"{t}:{r:.0f}" for t, r in enumerate(rms)))
    for s in SECTIONS:
        m = (times > s - 0.4) & (times < s + 0.4)
        if np.any(m):
            i = int(np.argmax(env[m]))
            print(
                f"  section {s:>2}s: strongest onset at {float(times[m][i]):.3f}s "
                f"(strength {float(env[m][i]):.1f}, mean {float(env.mean()):.1f})"
            )
        else:
            print(f"  section {s:>2}s: (beyond audio duration {dur:.2f}s)")
    above = np.flatnonzero(np.abs(y) > TAIL_THRESHOLD)
    tail_end = float(above[-1] / sr) if len(above) > 0 else 0.0
    print(f" tail: last sound above -40 dB at {tail_end:.2f}s")


def main():
    if len(sys.argv) < 2:
        raise SystemExit("usage: measure.py take.wav [take.flac ...]")
    for path in sys.argv[1:]:
        measure_file(path)


if __name__ == "__main__":
    main()
