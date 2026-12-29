#!/usr/bin/env python3
"""Mix the Tokemon trailer: align the 120 BPM score so beats land one frame after visual cuts,
apply the 27.0-28.0s tape-stop blackout and 30.0s final chord reverb tail, synthesize all
SFX types from build/sfx.json, sidechain-duck hero SFX, and master to -14.0 LUFS.

usage:
  python3 tools/mix.py [--music music/eleven-tokemon-060.mp3] [--trim SEC] [--sfx build/sfx.json]
                       [--out build/mix.wav] [--stems] [--procedural]
"""
import argparse
import json
import math
import os
import numpy as np
import soundfile as sf
from scipy.signal import butter, sosfilt, fftconvolve, resample_poly
import pyloudnorm as pyln

HERE = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
SR = 48000
TOTAL = 34.0
FRAME = 1 / 60
DROP = 6.0
FINAL = 30.0
CRASH = 27.0
BACK = 28.0

rnd = np.random.default_rng(42)

def db(x):
    return 10 ** (x / 20.0)


def env_exp(n, tau):
    return np.exp(-np.arange(n) / (tau * SR))


def t_(d):
    return np.arange(max(1, int(round(d * SR)))) / SR


def bp(x, lo, hi, order=2):
    return sosfilt(butter(order, [lo, hi], "bandpass", fs=SR, output="sos"), x)


def hp(x, f):
    return sosfilt(butter(2, f, "highpass", fs=SR, output="sos"), x)


def lp(x, f):
    return sosfilt(butter(2, f, "lowpass", fs=SR, output="sos"), x)


def attack(x, ms=0.8):
    """0.5-1 ms attack ramp so transients stay click-free without smearing onset timing."""
    n = max(1, min(len(x), int(ms / 1000.0 * SR)))
    out = x.copy()
    out[:n] *= np.linspace(0.0, 1.0, n)
    return out


def tone(f, d, kind="sine", duty=0.25, glide=None):
    t = t_(d)
    fr = f if glide is None else f * (glide / f) ** (t / d)
    ph = 2 * np.pi * np.cumsum(np.broadcast_to(fr, t.shape)) / SR + np.pi / 2
    if kind == "sine":
        return np.sin(ph)
    if kind == "tri":
        return 2 / np.pi * np.arcsin(np.sin(ph))
    return np.where((ph / (2 * np.pi)) % 1 < duty, 1.0, -1.0) * 0.6


def bell(f, d=0.7, tau=0.22):
    t = t_(d)
    n = len(t)
    sig = (
        np.cos(2 * np.pi * f * t)
        + 0.35 * np.cos(2 * np.pi * f * 2.76 * t) * env_exp(n, tau * 0.4)
    ) * env_exp(n, tau)
    return attack(sig)


def noise(d, rng=None):
    g = rnd if rng is None else rng
    return g.standard_normal(max(1, int(round(d * SR))))


def add_at(dst, src, offset_samples):
    if offset_samples >= len(dst) or len(src) == 0:
        return
    src_start = max(0, -offset_samples)
    dst_start = max(0, offset_samples)
    count = min(len(dst) - dst_start, len(src) - src_start)
    if count > 0:
        dst[dst_start:dst_start + count] += src[src_start:src_start + count]


NOTE = lambda n: 440.0 * 2.0 ** ((n - 69) / 12.0)
PENT = [72, 74, 76, 79, 81, 84, 86, 88, 91, 93, 96]  # C major pentatonic from C5


def make(e):
    k = e["type"]

    if k == "key":
        d = 0.032
        n = int(round(d * SR))
        body = bp(noise(d), 2500, 8000) * env_exp(n, 0.0045) * 0.11
        tick = hp(noise(0.008), 4500) * env_exp(int(round(0.008 * SR)), 0.002) * 0.045
        add_at(body, tick, 0)
        return attack(body), float(e.get("pan", rnd.uniform(-0.1, 0.3)))

    if k == "enter":
        d = 0.065
        t = t_(d)
        f = 170.0 * (75.0 / 170.0) ** (t / d)
        thud = np.cos(2 * np.pi * np.cumsum(f) / SR) * env_exp(len(t), 0.018) * 0.14
        click = bp(noise(d), 1200, 5200) * env_exp(len(t), 0.010) * 0.16
        return attack(thud + click), float(e.get("pan", 0.2))

    if k == "print":
        d = 0.018
        x = bp(noise(d), 3000, 9000) * env_exp(int(round(d * SR)), 0.004) * 0.09
        return attack(x), float(e.get("pan", 0.25))

    if k == "switch":
        d = 0.055
        out = np.zeros(int(round(d * SR)))
        click = bp(noise(0.02), 2200, 7500) * env_exp(int(round(0.02 * SR)), 0.004) * 0.18
        pulse = tone(NOTE(88), d, "pulse", 0.25, glide=NOTE(91)) * env_exp(len(out), 0.016) * 0.085
        add_at(out, click, 0)
        add_at(out, pulse, 0)
        return attack(out), float(e.get("pan", rnd.uniform(-0.25, 0.25)))

    if k == "tick":
        d = 0.022
        n = int(round(d * SR))
        p = tone(1600, d, "pulse", 0.5) * env_exp(n, 0.005) * 0.06
        c = bp(noise(d), 3000, 8000) * env_exp(n, 0.003) * 0.04
        return attack(p + c), float(e.get("pan", 0.25))

    if k == "flap":
        # Tokemon signature: mechanical split-flap odometer clack with randomized micro-pan
        d = 0.048
        t = t_(d)
        lo = 1400.0 + float(rnd.uniform(-100.0, 180.0))
        hi = 5200.0 + float(rnd.uniform(-250.0, 250.0))
        snap = bp(noise(0.032), lo, hi) * env_exp(int(round(0.032 * SR)), 0.0055) * 0.34
        settle = bp(noise(0.018), 1600, 4600) * env_exp(int(round(0.018 * SR)), 0.0035) * 0.085
        f = 180.0 * (90.0 / 180.0) ** (t / d)
        body = np.cos(2 * np.pi * np.cumsum(f) / SR) * env_exp(len(t), 0.011) * 0.22
        out = body.copy()
        add_at(out, snap, 0)
        add_at(out, settle, int(round(0.008 * SR)))
        return attack(out, ms=0.5), float(e.get("pan", rnd.uniform(-0.35, 0.35)))

    if k == "riser":
        d = max(0.05, float(e.get("len", 0.5)))
        t = t_(d)
        ramp = (t / d) ** 2
        x = (
            bp(noise(d), 1400, 9500) * ramp * 0.11
            + tone(360, d, "pulse", 0.35, glide=1560) * ramp * 0.045
        )
        return x, float(e.get("pan", 0.0))

    if k == "whoosh":
        d = max(0.05, float(e.get("len", 0.42)))
        t = t_(d)
        env = np.sin(np.pi * t / d) ** 2
        air = bp(noise(d), 700, 4200) * env * 0.08
        shimmer_band = bp(noise(d), 2200, 6800) * (np.sin(np.pi * t / d) ** 3) * 0.03
        return air + shimmer_band, float(e.get("pan", rnd.uniform(-0.35, 0.45)))

    if k == "swish":
        d = max(0.04, float(e.get("len", 0.2)))
        t = t_(d)
        soft = e.get("soft", 0)
        x = hp(noise(d), 2600) * (np.sin(np.pi * t / d) ** 3) * (0.04 if soft else 0.065)
        default_pan = float(rnd.uniform(-0.5, -0.15)) if soft else 0.28
        return x, float(e.get("pan", default_pan))

    if k == "slam":
        d = max(0.15, float(e.get("len", 0.48)))
        t = t_(d)
        f = 80.0 * (45.0 / 80.0) ** (t / d)
        sub = np.cos(2 * np.pi * np.cumsum(f) / SR) * env_exp(len(t), 0.13) * 0.52
        punch_f = 220.0 * (60.0 / 220.0) ** np.minimum(1.0, t / 0.04)
        punch = np.cos(2 * np.pi * np.cumsum(punch_f) / SR) * env_exp(len(t), 0.025) * 0.20
        click = lp(noise(0.014), 4800) * env_exp(int(round(0.014 * SR)), 0.003) * 0.28
        out = sub + punch
        add_at(out, click, 0)
        return attack(out), float(e.get("pan", 0.0))

    if k == "pop":
        n = int(e.get("n", 0))
        idx = max(0, min(len(PENT) - 1, n + 2))
        f = NOTE(PENT[idx])
        d = 0.095
        sig = (
            tone(f * 0.72, d, "pulse", 0.45, glide=f) * env_exp(int(round(d * SR)), 0.032) * 0.14
            + bell(f, d, 0.03) * 0.05
        )
        default_pan = float(np.clip(-0.4 + n * 0.18, -0.75, 0.75))
        return attack(sig), float(e.get("pan", default_pan))

    if k == "card":
        n = int(e.get("n", 0))
        idx = max(0, min(len(PENT) - 1, 3 + n * 2))
        f = NOTE(PENT[idx])
        d = 0.12
        t = t_(d)
        thump = np.cos(2 * np.pi * np.cumsum(np.linspace(155.0, 70.0, len(t))) / SR) * env_exp(len(t), 0.038) * 0.26
        snap = bp(noise(0.024), 2000, 7200) * env_exp(int(round(0.024 * SR)), 0.005) * 0.36
        pluck = tone(f, d, "pulse", 0.45) * env_exp(len(t), 0.028) * 0.06
        out = thump + pluck
        add_at(out, snap, 0)
        default_pan = float(np.clip(-0.45 + n * 0.45, -0.7, 0.7))
        return attack(out), float(e.get("pan", default_pan))

    if k == "packet":
        # Warm data-packet telemetry ping: clean sine/bell micro-chirp at NOTE(79) -> NOTE(84)
        out = np.zeros(int(round(0.18 * SR)))
        n1 = int(round(0.045 * SR))
        p1 = (
            tone(NOTE(79), 0.045, "sine") * env_exp(n1, 0.016) * 0.13
            + bell(NOTE(79), 0.045, 0.018) * 0.07
        )
        n2 = int(round(0.14 * SR))
        p2 = (
            tone(NOTE(84), 0.14, "sine") * env_exp(n2, 0.042) * 0.14
            + bell(NOTE(84), 0.14, 0.048) * 0.09
        )
        add_at(out, attack(p1), 0)
        add_at(out, attack(p2), int(round(0.028 * SR)))
        return out, float(e.get("pan", rnd.uniform(-0.3, 0.3)))

    if k == "buzz":
        # Refusal error buzz: dissonant low square pair NOTE(40) + NOTE(41), lowpassed 2500 Hz
        d = max(0.08, float(e.get("len", 0.24)))
        t = t_(d)
        sq = (tone(NOTE(40), d, "pulse", 0.5) + tone(NOTE(41), d, "pulse", 0.5)) * 0.5
        fade = np.minimum(1.0, np.maximum(0.0, (d - t) / 0.035)) * env_exp(len(t), 0.28)
        x = lp(sq, 2500) * fade * 0.34
        return attack(x, ms=1.2), float(e.get("pan", 0.0))

    if k == "stamp":
        # Heavy rubber/steel refusal stamp thud (110 -> 50 Hz + noise smack)
        d = max(0.12, float(e.get("len", 0.28)))
        t = t_(d)
        f = 110.0 * (50.0 / 110.0) ** np.minimum(1.0, t / 0.14)
        thud = np.cos(2 * np.pi * np.cumsum(f) / SR) * env_exp(len(t), 0.065) * 0.52
        smack = bp(noise(0.035), 400, 4800) * env_exp(int(round(0.035 * SR)), 0.008) * 0.42
        metal = bp(noise(0.06), 1800, 6200) * env_exp(int(round(0.06 * SR)), 0.012) * 0.14
        out = thud.copy()
        add_at(out, smack, 0)
        add_at(out, metal, 0)
        return attack(out), float(e.get("pan", 0.0))

    if k == "evolve":
        # Tokemon signature: 6-note Cmaj9 -> G ascending pixel-bell + pulse arpeggio with sparkling overtones
        notes = [72, 76, 79, 83, 86, 91]
        step = 0.055
        out = np.zeros(int(round(1.6 * SR)))
        for i, midi in enumerate(notes):
            s = int(round(i * step * SR))
            f = NOTE(midi)
            pulse = attack(tone(f, 0.13, "pulse", 0.25) * env_exp(int(round(0.13 * SR)), 0.055)) * 0.085
            body_bell = bell(f, 0.9, 0.28) * 0.14
            spark_bell = bell(NOTE(midi + 12), 0.65, 0.16) * 0.055
            add_at(out, pulse, s)
            add_at(out, body_bell, s)
            add_at(out, spark_bell, s)
        sh = hp(noise(0.75), 6200) * (np.linspace(1.0, 0.0, int(round(0.75 * SR))) ** 2) * 0.045
        add_at(out, sh, int(round(0.18 * SR)))
        return out, float(e.get("pan", 0.0))

    if k == "success":
        out = np.zeros(int(round(1.35 * SR)))
        notes = [84, 88, 91, 96] + ([100] if e.get("big") else [])
        for i, midi in enumerate(notes):
            s = int(round(i * 0.05 * SR))
            b = bell(NOTE(midi + 12), 0.55, 0.16) * 0.055
            p = attack(tone(NOTE(midi), 0.12, "pulse", 0.25) * env_exp(int(round(0.12 * SR)), 0.05)) * 0.075
            add_at(out, b, s)
            add_at(out, p, s)
        return out, float(e.get("pan", 0.15))

    if k == "crt":
        # Brief power-cut falling pitch whine + soft sub thump
        d = max(0.15, float(e.get("len", 0.36)))
        t = t_(d)
        whine = (
            tone(5200, d, "sine", glide=240) * env_exp(len(t), 0.09) * 0.12
            + tone(2600, d, "tri", glide=120) * env_exp(len(t), 0.08) * 0.075
        )
        sub_f = 95.0 * (38.0 / 95.0) ** (t / d)
        sub = np.cos(2 * np.pi * np.cumsum(sub_f) / SR) * env_exp(len(t), 0.085) * 0.34
        snap = bp(noise(0.015), 1200, 6000) * env_exp(int(round(0.015 * SR)), 0.004) * 0.16
        out = whine + sub
        add_at(out, snap, 0)
        return attack(out), float(e.get("pan", 0.0))

    if k == "boot":
        # Warm rising triangle boot chime NOTE(72) -> NOTE(84)
        d = max(0.2, float(e.get("len", 0.45)))
        t = t_(d)
        glide_t = min(0.16, d * 0.45)
        fr = np.where(
            t < glide_t,
            NOTE(72) * (NOTE(84) / NOTE(72)) ** (t / glide_t),
            NOTE(84),
        )
        ph = 2 * np.pi * np.cumsum(fr) / SR + np.pi / 2
        tri = (2 / np.pi) * np.arcsin(np.sin(ph))
        env = np.minimum(1.0, t / 0.015) * env_exp(len(t), 0.19)
        out = tri * env * 0.22
        bloom_len = max(0.08, d - glide_t)
        bloom = (
            bell(NOTE(84), bloom_len, 0.18) * 0.11
            + bell(NOTE(91), bloom_len, 0.14) * 0.055
        )
        add_at(out, bloom, int(round(glide_t * SR)))
        return attack(out, ms=1.0), float(e.get("pan", 0.0))

    if k == "shimmer":
        d = max(0.5, float(e.get("len", 3.6)))
        out = np.zeros(int(round(d * SR)))
        for midi in (72, 79, 83, 84, 88):
            b = bell(NOTE(midi), d, 1.15)
            add_at(out, b * 0.042, 0)
        for i in range(24):
            at = (i / 24.0) ** 1.6 * max(0.1, d - 0.6)
            midi = PENT[int(rnd.integers(3, len(PENT)))] + 12
            b = bell(NOTE(midi), 0.5, 0.12) * 0.032 * (1.0 - at / d)
            add_at(out, b, int(round(at * SR)))
        return out, float(e.get("pan", 0.0))

    if k == "bonk":
        # Hollow wooden knock with a springy tail
        d = 0.42
        t = t_(d)
        knock = np.sin(2 * np.pi * np.cumsum(520.0 * (260.0 / 520.0) ** np.minimum(1.0, t / 0.05)) / SR) * env_exp(len(t), 0.045) * 0.5
        boing = np.sin(2 * np.pi * np.cumsum(330.0 + 90.0 * np.sin(2 * np.pi * 17.0 * t)) / SR) * env_exp(len(t), 0.12) * 0.16
        return attack(knock + boing), float(e.get("pan", 0.0))

    if k == "crack":
        # Eggshell: a few dry snaps, more of them each time
        n = int(e.get("n", 0))
        d = 0.16
        x = np.zeros(int(d * SR))
        for i in range(3 + 2 * n):
            snap = hp(noise(0.02), 1500) * env_exp(int(0.02 * SR), 0.003)
            add_at(x, snap * (0.55 if i == 0 else 0.3), int(i * 0.018 * SR))
        return attack(x, ms=0.3), float(e.get("pan", -0.3))

    if k == "gulp":
        # Swallow: a short pitch dip, then a round upward pop
        d = 0.13
        t = t_(d)
        base = 210.0 * 2.0 ** (float(e.get("n", 0)) / 12.0)
        f = np.where(t < 0.045, base * (1.0 - 7.0 * t), base * 0.69 * 2.6 ** ((t - 0.045) / 0.085))
        out = np.sin(2 * np.pi * np.cumsum(f) / SR) * np.sin(np.pi * np.minimum(1.0, t / d)) ** 0.6 * 0.42
        return attack(out), float(e.get("pan", 0.12))

    if k == "burp":
        d = 0.34
        t = t_(d)
        f = 92.0 + 26.0 * np.sin(np.pi * t / d) + 7.0 * np.sin(2 * np.pi * 31.0 * t)
        saw = 2.0 * ((np.cumsum(f) / SR) % 1.0) - 1.0
        out = (bp(saw, 180, 900) + 0.5 * bp(saw, 900, 1700)) * np.sin(np.pi * t / d) ** 0.5 * 0.6
        return attack(out, ms=8.0), float(e.get("pan", 0.12))

    if k == "tapestop":
        return None, 0.0

    raise ValueError(f"unknown sound {k}")


GAIN = {
    "key": 12,
    "enter": 12,
    "print": 19,
    "switch": 9,
    "tick": 19,
    "flap": 6,
    "riser": 9,
    "whoosh": 12,
    "swish": 12,
    "slam": 1,
    "pop": 3,
    "card": 4,
    "packet": 6,
    "buzz": -1,
    "stamp": 1,
    "evolve": 5,
    "success": 9,
    "crt": 4,
    "boot": 5,
    "shimmer": 0,
    "bonk": 3,
    "gulp": 3,
    "crack": 0,
    "burp": 3,
}

# Score dips -3 dB under hero SFX
DUCK = {"bonk", "burp", "buzz", "stamp", "evolve", "success", "slam", "packet"}


def reverb(x, secs=2.2, wet=0.18, rng=None):
    g = rnd if rng is None else rng
    n = int(round(secs * SR))
    ir = g.standard_normal((n, 2)) * np.exp(-np.arange(n) / (secs / 6.9 * SR))[:, None]
    ir = np.stack([lp(ir[:, 0], 7000), lp(ir[:, 1], 7000)], 1)
    norm = np.sqrt((ir ** 2).sum(0))
    ir /= np.maximum(norm, 1e-9)
    return np.stack([fftconvolve(x[:, c], ir[:, c])[: len(x)] for c in range(2)], 1) * wet


def limiter(x, ceiling=db(-2.8), look=0.003, release=0.08):
    """4x oversampled lookahead true-peak limiter (-2.8 dB ceiling leaves room for AAC encode overshoot)."""
    up = resample_poly(x, 4, 1, axis=0)
    pk = np.abs(up).reshape(-1, 4, 2).max(axis=(1, 2))[: len(x)]
    g = np.minimum(1.0, ceiling / np.maximum(pk, 1e-9))
    la = max(1, int(round(look * SR)))
    nb = -(-len(g) // la)
    blk = np.pad(g, (0, nb * la - len(g)), constant_values=1.0).reshape(nb, la).min(1)
    g = np.repeat(np.minimum(blk, np.append(blk[1:], 1.0)), la)[: len(x)]
    out = np.empty_like(g)
    a = np.exp(-1.0 / (release * SR))
    cur = 1.0
    for i in range(len(g)):
        cur = g[i] if g[i] < cur else a * cur + (1.0 - a) * g[i]
        out[i] = cur
    return x * out[:, None]


def apply_tape_stop(bed, start_t, back_t, stop_dur=0.35):
    """Tape-stop decelerate the score bed at CRASH+FRAME over 0.35 s, hold blackout, snap back at BACK+FRAME."""
    n = len(bed)
    i0 = int(round(start_t * SR))
    i1 = min(n, int(round(back_t * SR)))
    if i0 < 0 or i0 >= n or i1 <= i0:
        return bed
    out = bed.copy()
    ns = min(int(round(stop_dur * SR)), i1 - i0)
    if ns > 1:
        u = np.linspace(0.0, 1.0, ns, endpoint=False)
        speed = (1.0 - u) ** 1.6
        pos = np.clip(i0 + np.cumsum(speed), 0.0, n - 1.0)
        idx = np.arange(n, dtype=np.float64)
        fade = np.minimum(1.0, ((1.0 - u) / 0.18) ** 1.5)
        for ch in range(2):
            out[i0:i0 + ns, ch] = np.interp(pos, idx, bed[:, ch]) * fade
    out[i0 + ns:i1] = 0.0
    ramp = min(int(round(0.005 * SR)), n - i1)
    if ramp > 0:
        out[i1:i1 + ramp] *= np.linspace(0.0, 1.0, ramp)[:, None]
    return out


def synthesize_procedural_bed(duration=36.0):
    """Synthesize a clean tactile 120 BPM indie-electronic score bed (A minor -> C major) for offline runs."""
    prng = np.random.default_rng(77)
    n_total = int(round(duration * SR))
    bed = np.zeros((n_total, 2), dtype=np.float64)

    def place(sig, at_sec, pan=0.0):
        s = int(round(at_sec * SR))
        if s >= n_total or len(sig) == 0:
            return
        L = math.cos((pan + 1.0) * math.pi / 4.0)
        R = math.sin((pan + 1.0) * math.pi / 4.0)
        src_start = max(0, -s)
        dst_start = max(0, s)
        count = min(n_total - dst_start, len(sig) - src_start)
        if count > 0:
            chunk = sig[src_start:src_start + count]
            bed[dst_start:dst_start + count, 0] += chunk * L
            bed[dst_start:dst_start + count, 1] += chunk * R

    def kick(gain=1.0):
        d = 0.24
        t = t_(d)
        f = 135.0 * (46.0 / 135.0) ** np.minimum(1.0, t / 0.055)
        body = np.cos(2 * np.pi * np.cumsum(f) / SR) * env_exp(len(t), 0.105) * 0.62
        click = lp(noise(0.01, prng), 3600) * env_exp(int(round(0.01 * SR)), 0.0025) * 0.22
        add_at(body, click, 0)
        return attack(body, ms=0.5) * gain

    def clap(gain=1.0):
        d = 0.16
        out = np.zeros(int(round(d * SR)))
        for off in (0.0, 0.008, 0.016):
            burst = bp(noise(0.055, prng), 950, 6200) * env_exp(int(round(0.055 * SR)), 0.016) * 0.28
            add_at(out, burst, int(round(off * SR)))
        snare_body = tone(195.0, 0.09, "sine", glide=135.0) * env_exp(int(round(0.09 * SR)), 0.025) * 0.16
        add_at(out, snare_body, 0)
        return attack(out, ms=0.5) * gain

    def hat(gain=1.0, open_hat=False):
        d = 0.14 if open_hat else 0.045
        tau = 0.045 if open_hat else 0.011
        h = hp(noise(d, prng), 6800) * env_exp(int(round(d * SR)), tau) * 0.16
        return attack(h, ms=0.4) * gain

    def bass_pluck(midi, d=0.22, gain=1.0):
        t = t_(d)
        f = NOTE(midi)
        raw = tone(f, d, "tri") * 0.65 + tone(f, d, "pulse", 0.35) * 0.45
        flt = lp(raw, 650) * 0.75 + lp(raw, 1600) * env_exp(len(t), 0.055) * 0.45
        return attack(flt * env_exp(len(t), 0.14), ms=1.0) * 0.34 * gain

    def synth_pluck(midi, d=0.20, gain=1.0, bright=1.0):
        t = t_(d)
        f = NOTE(midi)
        raw = tone(f, d, "pulse", 0.28) * 0.55 + tone(f * 2.0, d, "sine") * 0.22 * bright
        flt = lp(raw, 1800 + 2600 * bright)
        return attack(flt * env_exp(len(t), 0.085), ms=1.0) * 0.17 * gain

    def warm_pad(midis, d, gain=1.0):
        t = t_(d)
        env = np.minimum(1.0, t / 0.12) * np.minimum(1.0, np.maximum(0.0, (d - t) / 0.35))
        left = np.zeros(len(t))
        right = np.zeros(len(t))
        for idx, m in enumerate(midis):
            f = NOTE(m)
            w1 = tone(f * 0.9985, d, "tri") * 0.5 + tone(f, d, "sine") * 0.5
            w2 = tone(f * 1.0015, d, "tri") * 0.5 + tone(f, d, "sine") * 0.5
            pan = -0.35 + 0.7 * (idx / max(1, len(midis) - 1))
            left += lp(w1, 1800) * math.cos((pan + 1.0) * math.pi / 4.0)
            right += lp(w2, 1800) * math.sin((pan + 1.0) * math.pi / 4.0)
        scale = gain * 0.11 / max(1, len(midis) ** 0.5)
        return np.stack([left * env * scale, right * env * scale], axis=1)

    step = 0.125  # 16th note at 120 BPM

    # [Intro] 0.0 - 6.0s: A minor ticking hats, staccato hardware arp, snare roll + riser in last second
    intro_arp = [57, 60, 64, 67, 69, 64, 60, 59]
    for i in range(int(6.0 / step)):
        t_s = i * step
        prog = t_s / 6.0
        accent = 1.0 if i % 4 == 0 else (0.72 if i % 2 == 0 else 0.45)
        place(hat(gain=accent * (0.45 + 0.55 * prog)), t_s, pan=-0.2 + 0.4 * ((i % 2) == 1))
        place(
            synth_pluck(intro_arp[i % len(intro_arp)], d=0.14, gain=0.45 + 0.45 * prog, bright=0.4 + 0.6 * prog),
            t_s,
            pan=-0.25 if i % 2 == 0 else 0.25,
        )
        if i % 8 == 0:
            place(bass_pluck(45, d=0.35, gain=0.55 + 0.25 * prog), t_s, pan=0.0)

    # Last-second intro snare roll + riser (5.0 - 6.0s)
    for j in range(4):
        place(clap(gain=0.35 + 0.12 * j), 5.0 + j * 0.125, pan=0.0)
    for j in range(8):
        place(clap(gain=0.55 + 0.06 * j), 5.5 + j * 0.0625, pan=0.0)
    t_r = t_(1.0)
    riser_sig = bp(noise(1.0, prng), 1200, 9000) * (t_r ** 2) * 0.18
    place(riser_sig, 5.0, pan=0.0)

    # [Drop] 6.0 - 14.0s, [Groove] 14.0 - 22.0s, [Lift] 22.0 - 28.0s (C major)
    bass_prog = [48, 55, 45, 53]  # C3, G3, A2, F3
    hook_drop = [72, 76, 79, 83, 81, 79, 76, 74, 72, 76, 79, 84, 83, 79, 76, 74]
    hook_groove = [72, 79, 76, 79, 81, 79, 76, 72]
    lift_chords = [
        (22.0, 2.0, [60, 64, 67, 71, 74]),  # Cmaj9 (bar 9, root C)
        (24.0, 2.0, [62, 67, 71, 76]),      # G6    (bar 10, root G)
        (26.0, 2.0, [64, 69, 72, 76, 79]),  # Am9   (bar 11, root A -> tape-stop at 27s)
    ]

    for start_t, dur_c, chord in lift_chords:
        p = warm_pad(chord, dur_c + 0.2, gain=0.95)
        s0 = int(round(start_t * SR))
        cnt = min(n_total - s0, len(p))
        if cnt > 0:
            bed[s0:s0 + cnt] += p[:cnt]

    for i in range(int(6.0 / step), int(28.0 / step)):
        t_s = i * step
        bar_idx = int((t_s - 6.0) // 2.0) % len(bass_prog)
        in_bar = i % 16
        in_beat = i % 4
        if t_s < 14.0:
            sec = "drop"
            drum_g, lead_g, bass_g = 1.0, 1.0, 1.0
        elif t_s < 22.0:
            sec = "groove"
            lift_g = 0.72 + 0.28 * max(0.0, (t_s - 18.0) / 4.0)
            drum_g, lead_g, bass_g = 0.76 * lift_g, 0.58 * lift_g, 0.88
        else:
            sec = "lift"
            drum_g, lead_g, bass_g = 1.02, 1.08, 1.0

        # Four-on-the-floor kick on every beat, claps on 2 & 4
        if in_beat == 0:
            place(kick(gain=drum_g), t_s, pan=0.0)
        if in_bar in (4, 12):
            place(clap(gain=drum_g * 0.92), t_s, pan=0.0)
        if in_beat == 2:
            place(hat(gain=drum_g * 0.85, open_hat=(sec != "groove")), t_s, pan=0.18)
        elif in_beat in (1, 3):
            place(hat(gain=drum_g * 0.42), t_s, pan=-0.18)

        # Bouncy plucky bass on syncopated 8ths/16ths
        if in_bar in (0, 3, 6, 8, 10, 14):
            midi_b = bass_prog[bar_idx] - 12 + (12 if in_bar in (6, 14) else 0)
            place(bass_pluck(midi_b, d=0.22, gain=bass_g), t_s, pan=0.0)

        # Arpeggiated hardware-synth lead hook
        if sec == "drop" and in_bar % 2 == 0:
            midi_l = hook_drop[(i // 2) % len(hook_drop)]
            place(synth_pluck(midi_l, d=0.22, gain=lead_g, bright=1.0), t_s, pan=-0.22 if (i // 2) % 2 == 0 else 0.22)
        elif sec == "groove" and in_bar in (0, 4, 6, 10, 12):
            midi_l = hook_groove[(i // 2) % len(hook_groove)]
            place(synth_pluck(midi_l, d=0.18, gain=lead_g, bright=0.75), t_s, pan=0.25 if in_bar % 4 == 0 else -0.25)
        elif sec == "lift" and in_bar % 2 == 0:
            midi_l = hook_drop[(i // 2) % len(hook_drop)]
            place(synth_pluck(midi_l, d=0.22, gain=lead_g, bright=1.1), t_s, pan=-0.28)
            place(synth_pluck(midi_l + 12, d=0.16, gain=lead_g * 0.42, bright=1.2), t_s, pan=0.28)

    # [Break] 28.0 - 30.0s: sudden strip-back to warm tactile pad on beat 1 + quick percussive pickup
    break_pad = warm_pad([60, 67, 71, 74, 76], 2.2, gain=1.05)
    s_break = int(round(28.0 * SR))
    cnt_break = min(n_total - s_break, len(break_pad))
    if cnt_break > 0:
        bed[s_break:s_break + cnt_break] += break_pad[:cnt_break]
    for j in range(4):
        place(hat(gain=0.45 + 0.14 * j), 29.5 + j * 0.125, pan=-0.15 + 0.1 * j)
    place(clap(gain=0.75), 29.75, pan=0.0)
    place(clap(gain=0.90), 29.875, pan=0.0)

    # [Ending] 30.0s final chord hit + sparkly crystalline arpeggio ringing out cleanly through end card
    end_pad = warm_pad([60, 64, 67, 71, 74, 76], 4.2, gain=1.15)
    s_end = int(round(FINAL * SR))
    cnt_end = min(n_total - s_end, len(end_pad))
    if cnt_end > 0:
        bed[s_end:s_end + cnt_end] += end_pad[:cnt_end]
    place(kick(gain=0.95), FINAL, pan=0.0)
    place(bass_pluck(36, d=1.2, gain=1.0), FINAL, pan=0.0)
    for k_i, midi_c in enumerate([72, 76, 79, 83, 86, 91, 96]):
        b = bell(NOTE(midi_c), 2.2, 0.65) * 0.11
        place(b, FINAL + k_i * 0.085, pan=-0.45 + 0.15 * k_i)

    bed += reverb(bed, 1.5, 0.08, rng=prng)
    pk = float(np.max(np.abs(bed)))
    if pk > 0:
        bed *= 0.75 / pk
    return bed


def load_music(path, use_procedural, default_music):
    if use_procedural or not path or (path == default_music and not os.path.exists(path)):
        if not use_procedural:
            print(f"score   {path} not found -> synthesizing procedural 120 BPM bed")
        else:
            print("score   synthesizing procedural 120 BPM bed")
        return synthesize_procedural_bed(), True
    music, sr = sf.read(path, always_2d=True)
    if music.shape[1] == 1:
        music = np.repeat(music, 2, axis=1)
    elif music.shape[1] > 2:
        music = music[:, :2]
    if sr != SR:
        g = math.gcd(SR, sr)
        music = resample_poly(music, SR // g, sr // g, axis=0)
    return music.astype(np.float64), False


def resolve_trim(is_procedural, trim_arg, music_path):
    """Never trim the built-in procedural bed; default to 2.0 s for eleven-tokemon-060.mp3."""
    if is_procedural:
        return 0.0
    if trim_arg is not None:
        return float(trim_arg)
    return 2.0 if os.path.basename(music_path) == "eleven-tokemon-060.mp3" else 0.0


def main():
    default_music = os.path.join(HERE, "music", "eleven-tokemon-060.mp3")
    default_sfx = os.path.join(HERE, "build", "sfx.json")
    default_out = os.path.join(HERE, "build", "mix.wav")

    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--music", default=default_music)
    ap.add_argument(
        "--trim",
        type=float,
        default=None,
        help="seconds to trim from external music start before beat alignment (default 2.0 for eleven-tokemon-060.mp3; ignored for --procedural)",
    )
    ap.add_argument(
        "--jump",
        type=float,
        default=8.0,
        help="seconds of score skipped inside the 27-28 s blackout, so a longer take still ends on the end card",
    )
    ap.add_argument("--sfx", default=default_sfx)
    ap.add_argument("--out", default=default_out)
    ap.add_argument("--stems", action="store_true")
    ap.add_argument("--procedural", action="store_true", help="synthesize built-in 120 BPM electronic bed")
    a = ap.parse_args()

    music, is_procedural = load_music(a.music, a.procedural, default_music)
    trim_s = resolve_trim(is_procedural, a.trim, a.music)

    # Apply manual trim before beat-phase alignment (never on procedural bed)
    if trim_s > 0:
        cut = int(round(trim_s * SR))
        music = music[cut:] if cut < len(music) else np.zeros((SR, 2))
        print(f"score   trimmed {trim_s:+.2f} s from start before beat alignment")
    elif trim_s < 0:
        pad_n = int(round(-trim_s * SR))
        music = np.concatenate([np.zeros((pad_n, 2)), music], axis=0)
        print(f"score   trimmed {trim_s:+.2f} s from start before beat alignment")

    # Spectral-flux 120 BPM beat-phase alignment between DROP and FINAL (5 ms hops)
    m = music.mean(1)
    hop, nfft = 240, 1024
    win = np.hanning(nfft)
    pad = np.pad(m, (nfft // 2, nfft // 2))
    idx = np.arange(0, max(1, len(m) - 1), hop)
    F = np.log1p(10 * np.abs(np.fft.rfft(np.stack([pad[i:i + nfft] * win for i in idx]), axis=1)))
    flux = np.concatenate([[0.0], np.maximum(0.0, np.diff(F, axis=0)).sum(1)])
    times = idx / SR
    beats = np.arange(DROP, FINAL + 1e-6, 0.5)
    beats = beats[beats < times[-1] - 0.25]
    offs = np.arange(-0.24, 0.25, 0.001)
    if len(beats) > 0:
        scores = [np.interp(beats + o, times, flux).sum() for o in offs]
        phase = float(offs[int(np.argmax(scores))])
    else:
        phase = 0.0
    shift = phase - FRAME
    s = int(round(shift * SR))
    music = music[s:] if s > 0 else np.concatenate([np.zeros((-s, 2)), music], axis=0)
    print(
        f"score   beats sit {phase * 1000:+.0f} ms off the 0.5 s grid -> "
        f"shifted {-shift * 1000:+.1f} ms, so they land a frame after each cut"
    )

    n = int(round(TOTAL * SR))
    bed = np.zeros((n, 2), dtype=np.float64)
    bed[: min(n, len(music))] = music[:n]
    if a.jump and not is_procedural:
        i0, j = int(round(BACK * SR)), int(round((BACK + a.jump) * SR))
        seg = music[j : j + n - i0]
        bed[i0:] = 0.0
        bed[i0 : i0 + len(seg)] = seg

    # Tape-stop on music bed from CRASH+FRAME (27.0) to BACK+FRAME (28.0) over 0.35 s
    bed = apply_tape_stop(bed, CRASH + FRAME, BACK + FRAME, stop_dur=0.35)

    # Reverb tail on final chord (FINAL = 30.0) ringing softly through the 4-second end card
    tail = np.zeros_like(bed)
    i0 = int(round((FINAL - 0.05) * SR))
    i1 = min(n, i0 + int(round(1.2 * SR)))
    if i1 > i0:
        tail[i0:i1] = bed[i0:i1]
    bed += reverb(tail, 2.6, 0.5)

    # Load and render SFX events
    if os.path.exists(a.sfx):
        with open(a.sfx, encoding="utf-8") as fh:
            events = json.load(fh)
    elif a.procedural and a.sfx == default_sfx:
        print(f"sfx     {a.sfx} not found -> mixing procedural score with 0 SFX events")
        events = []
    else:
        raise FileNotFoundError(f"SFX schedule not found: {a.sfx}")

    fx = np.zeros((n, 2), dtype=np.float64)
    duck = np.ones(n, dtype=np.float64)
    for e in events:
        i = int(round((float(e["t"]) + FRAME) * SR))
        if e["type"] == "duck":
            a0 = max(0, i)
            a1 = min(n, i + int(round(float(e.get("len", 0.3)) * SR)))
            if a1 > a0:
                ramp = min(int(round(0.03 * SR)), max(1, (a1 - a0) // 2))
                depth = db(float(e.get("db", -6.0)))
                duck[a0:a1] = np.minimum(
                    duck[a0:a1],
                    np.interp(np.arange(a0, a1), [a0, a0 + ramp, a1 - ramp, a1], [1.0, depth, depth, 1.0]),
                )
            continue

        x, pan = make(e)
        if x is None:
            continue
        x = x * db(GAIN.get(e["type"], 0.0) + float(e.get("g", 0.0)))

        if e["type"] in DUCK and 0 <= i < n:
            a0 = max(0, i - int(round(0.02 * SR)))
            a1 = min(n, i + int(round(0.35 * SR)))
            if a1 > a0:
                shape = np.interp(
                    np.arange(a0, a1),
                    [a0, i, i + int(round(0.12 * SR)), a1],
                    [1.0, db(-3.0), db(-3.0), 1.0],
                )
                duck[a0:a1] = np.minimum(duck[a0:a1], shape)

        if i >= n:
            continue
        src_start = max(0, -i)
        dst_start = max(0, i)
        count = min(n - dst_start, len(x) - src_start)
        if count <= 0:
            continue
        seg = x[src_start:src_start + count]
        L = math.cos((pan + 1.0) * math.pi / 4.0) * 1.414
        R = math.sin((pan + 1.0) * math.pi / 4.0) * 1.414
        fx[dst_start:dst_start + count, 0] += seg * L
        fx[dst_start:dst_start + count, 1] += seg * R

    fx += reverb(fx, 1.2, 0.12)
    bed *= duck[:, None]
    mix = bed * db(-1.5) + fx * db(1.5)

    # Fades: 20 ms fade-in, 0.5 s squared fade-out
    fi = int(round(0.02 * SR))
    mix[:fi] *= np.linspace(0.0, 1.0, fi)[:, None]
    fo = int(round(0.5 * SR))
    mix[-fo:] *= (np.linspace(1.0, 0.0, fo) ** 2)[:, None]

    # Iterative loudness matching to -14.0 LUFS with 4x oversampled lookahead true-peak limiter (-2.8 dB)
    meter = pyln.Meter(SR)
    for _ in range(3):
        L = meter.integrated_loudness(limiter(mix))
        if np.isfinite(L):
            mix = mix * db(-14.0 - L)
    mix = limiter(mix)
    final_lufs = meter.integrated_loudness(mix)
    print(f"loud    {final_lufs:.1f} LUFS after the limiter")

    os.makedirs(os.path.dirname(os.path.abspath(a.out)), exist_ok=True)
    sf.write(a.out, mix.astype(np.float32), SR, subtype="FLOAT")
    if a.stems:
        stem_base, stem_ext = os.path.splitext(a.out)
        stem_ext = stem_ext or ".wav"
        sf.write(f"{stem_base}-score{stem_ext}", (bed * db(-1.5)).astype(np.float32), SR, subtype="FLOAT")
        sf.write(f"{stem_base}-fx{stem_ext}", (fx * db(1.5)).astype(np.float32), SR, subtype="FLOAT")
    print(f"mix     {len(events)} sound events -> {os.path.relpath(a.out, HERE)} ({TOTAL:.1f} s)")


if __name__ == "__main__":
    main()
