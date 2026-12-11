// Render the Tokemon trailer: scene.html -> frames (headless Chromium, window.__seek(t) per frame) -> video,
// then mix -> master (--mux), then companion cuts & stills (--extras).
//
// Usage:
//   node trailer/build.mjs --at 0.3,4.8,7.6,...   stills at those seconds -> build/stills/t<time>.png
//   node trailer/build.mjs --sample 30            every 30th frame -> build/stills/
//   node trailer/build.mjs                        full 1920x1080 render -> build/video.mp4 + build/sfx.json
//   node trailer/build.mjs --mux                  build/video.mp4 + build/mix.wav (or silent) -> build/tokemon-trailer.mp4 (-14 LUFS)
//   node trailer/build.mjs --extras               square MP4, README MP4/GIF (17.5-23.0s), poster, endcard, social preview
//
// Options:
//   --workers N   parallel Chromium render workers (default: 5)
//   --from S      start time in seconds (default: 0)
//   --to S        end time in seconds (default: window.__TOTAL_DURATION__)
//   --fps N       override frame rate (default: window.__FPS__)
//
// Playwright is loaded from K2 (default ~/repos/k-squared). The Tokemon repo root is resolved from
// TOKEMON_REPO or discovered upward by finding go.mod + site/public/tokemon/token-dex.png.

import { createRequire } from "node:module";
import { createReadStream, existsSync, mkdirSync, rmSync, statSync, writeFileSync } from "node:fs";
import { spawn, spawnSync, execFileSync } from "node:child_process";
import http from "node:http";
import os from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";

const HERE = path.dirname(fileURLToPath(import.meta.url));

function tokemonRoot() {
  if (process.env.TOKEMON_REPO) return path.resolve(process.env.TOKEMON_REPO);
  for (let d = HERE; ; d = path.dirname(d)) {
    if (
      existsSync(path.join(d, "go.mod")) &&
      existsSync(path.join(d, "site", "public", "tokemon", "token-dex.png"))
    ) {
      return d;
    }
    const parent = path.dirname(d);
    if (parent === d) break;
  }
  throw new Error(
    "can't find the Tokemon repository root above this folder (expected go.mod and site/public/tokemon/token-dex.png): set TOKEMON_REPO=/path/to/tokemon"
  );
}

const REPO = tokemonRoot();
const REL_DIR = path.relative(REPO, HERE).split(path.sep).filter(Boolean).join("/");
const BASE = REL_DIR ? `/${REL_DIR}` : "";
const SCENE = `${BASE}/scene.html`;
const SQUARE = `${BASE}/square.html`;
const K2 = process.env.K2 || path.join(os.homedir(), "repos", "k-squared");
const BUILD = path.join(HERE, "build");

function loadChromium() {
  const requireFromK2 = createRequire(path.join(K2, "package.json"));
  return requireFromK2("playwright").chromium;
}

function usage() {
  console.log(`Usage: node build.mjs [options]

Modes:
  (default)             render full 1920x1080 video -> build/video.mp4 + build/sfx.json
  --at T1,T2,...        render stills at comma-separated seconds -> build/stills/t<time>.png
  --sample N            render every Nth frame -> build/stills/
  --mux                 mux build/video.mp4 + build/mix.wav (or silent) -> build/tokemon-trailer.mp4
  --extras              render square MP4, README MP4/GIF, poster, endcard, social-preview

Options:
  --workers N           parallel Chromium workers (default: 5)
  --from S              start time in seconds (default: 0)
  --to S                end time in seconds (default: scene total duration)
  --fps N               override FPS (default: scene FPS)
  -h, --help            show this help`);
}

function nextValue(argv, index, flag) {
  if (index + 1 >= argv.length) throw new Error(`missing value for ${flag}`);
  return argv[index + 1];
}

function parseNumber(raw, flag) {
  const n = Number(raw);
  if (!Number.isFinite(n)) throw new Error(`invalid number for ${flag}: ${raw}`);
  return n;
}

const args = {
  at: null,
  sample: 0,
  workers: 5,
  from: 0,
  to: null,
  fps: null,
  mux: false,
  extras: false,
};

for (let v = process.argv.slice(2), i = 0; i < v.length; i++) {
  const k = v[i];
  if (k === "-h" || k === "--help") {
    usage();
    process.exit(0);
  } else if (k === "--at") {
    const raw = nextValue(v, i++, k);
    args.at = raw.split(",").map((s) => parseNumber(s.trim(), "--at"));
    if (args.at.length === 0) throw new Error("--at requires at least one timestamp");
  } else if (k === "--sample") {
    args.sample = parseNumber(nextValue(v, i++, k), k);
    if (args.sample < 1) throw new Error("--sample must be >= 1");
  } else if (k === "--workers") {
    args.workers = Math.floor(parseNumber(nextValue(v, i++, k), k));
    if (args.workers < 1) throw new Error("--workers must be >= 1");
  } else if (k === "--from") {
    args.from = parseNumber(nextValue(v, i++, k), k);
    if (args.from < 0) throw new Error("--from must be >= 0");
  } else if (k === "--to") {
    args.to = parseNumber(nextValue(v, i++, k), k);
  } else if (k === "--fps") {
    args.fps = parseNumber(nextValue(v, i++, k), k);
    if (args.fps <= 0) throw new Error("--fps must be > 0");
  } else if (k === "--mux") {
    args.mux = true;
  } else if (k === "--extras") {
    args.extras = true;
  } else {
    throw new Error(`unknown argument ${k}`);
  }
}

if (args.to !== null && args.to <= args.from) {
  throw new Error(`--to (${args.to}) must be greater than --from (${args.from})`);
}

const MIME = {
  ".html": "text/html; charset=utf-8",
  ".png": "image/png",
  ".webp": "image/webp",
  ".svg": "image/svg+xml",
  ".woff2": "font/woff2",
  ".wav": "audio/wav",
  ".flac": "audio/flac",
  ".js": "text/javascript; charset=utf-8",
  ".mjs": "text/javascript; charset=utf-8",
  ".json": "application/json; charset=utf-8",
  ".css": "text/css; charset=utf-8",
  ".jpg": "image/jpeg",
};

function serve() {
  const server = http.createServer((req, res) => {
    let pathname;
    try {
      pathname = decodeURIComponent((req.url || "/").split("?")[0]);
    } catch {
      res.writeHead(400);
      return res.end();
    }
    const rel = pathname.replace(/^\/+/, "");
    const f = path.resolve(REPO, rel);
    if (f !== REPO && !f.startsWith(REPO + path.sep)) {
      res.writeHead(403);
      return res.end();
    }
    try {
      if (statSync(f).isFile()) {
        res.writeHead(200, {
          "Content-Type": MIME[path.extname(f).toLowerCase()] || "application/octet-stream",
        });
        return createReadStream(f).pipe(res);
      }
    } catch {}
    res.writeHead(404);
    res.end();
  });
  return new Promise((resolve) => server.listen(0, "127.0.0.1", () => resolve(server)));
}

async function openScenePage(browser, port) {
  const page = await browser.newPage({ viewport: { width: 1920, height: 1080 }, deviceScaleFactor: 1 });
  const errors = [];
  page.on("pageerror", (e) => {
    errors.push(e.message);
    console.error("[pageerror]", e.message);
  });
  page.on("console", (m) => {
    if (m.type() === "error") console.error("[console]", m.text());
  });
  await page.goto(`http://127.0.0.1:${port}${SCENE}?capture=1`, { waitUntil: "load" });
  await page.evaluate(() => window.__ready);
  const hasSeek = await page.evaluate(() => typeof window.__seek === "function");
  if (errors.length || !hasSeek) {
    throw new Error(`scene.html failed to load: ${errors.join("; ") || "window.__seek is missing"}`);
  }
  return page;
}

async function openSquarePage(browser, port) {
  const page = await browser.newPage({ viewport: { width: 1080, height: 1080 }, deviceScaleFactor: 1 });
  const errors = [];
  page.on("pageerror", (e) => {
    errors.push(e.message);
    console.error("[pageerror]", e.message);
  });
  page.on("console", (m) => {
    if (m.type() === "error") console.error("[console]", m.text());
  });
  await page.goto(`http://127.0.0.1:${port}${SQUARE}`, { waitUntil: "load" });
  await page.evaluate(() => window.__ready);
  if (errors.length) {
    throw new Error(`square.html failed to load: ${errors.join("; ")}`);
  }
  return page;
}

async function seekAndShot(page, t, outPath) {
  await page.evaluate((sec) => window.__seek(sec), t);
  await page.evaluate(() => new Promise((r) => requestAnimationFrame(() => r())));
  await page.screenshot({ path: outPath });
}

async function renderStills(browser, port, times) {
  const out = path.join(BUILD, "stills");
  mkdirSync(out, { recursive: true });
  const page = await openScenePage(browser, port);
  try {
    for (const t of times) {
      const file = path.join(out, `t${t.toFixed(3).padStart(7, "0")}.png`);
      await seekAndShot(page, t, file);
    }
  } finally {
    await page.close();
  }
  console.log(`stills  ${times.length} -> ${path.relative(HERE, out)}/`);
}

async function renderChunk(browser, port, f0, f1, fps, file) {
  const page = await openScenePage(browser, port);
  const ff = spawn(
    "ffmpeg",
    [
      "-y", "-hide_banner", "-loglevel", "error",
      "-f", "image2pipe", "-framerate", String(fps), "-c:v", "png", "-i", "-",
      "-c:v", "libx264", "-preset", "medium", "-crf", "12",
      "-pix_fmt", "yuv420p",
      "-color_primaries", "bt709", "-color_trc", "bt709", "-colorspace", "bt709",
      file,
    ],
    { stdio: ["pipe", "inherit", "inherit"] }
  );
  const done = new Promise((resolve, reject) => {
    ff.on("error", reject);
    ff.on("close", (code) => (code ? reject(new Error(`ffmpeg exited with ${code}`)) : resolve()));
  });
  try {
    for (let f = f0; f < f1; f++) {
      await page.evaluate((t) => window.__seek(t), f / fps);
      const buf = await page.screenshot({ type: "png" });
      if (!ff.stdin.write(buf)) await new Promise((resolve) => ff.stdin.once("drain", resolve));
    }
    ff.stdin.end();
    await done;
  } finally {
    await page.close();
  }
}

function measureLoudness(file) {
  const r = spawnSync(
    "ffmpeg",
    ["-hide_banner", "-nostats", "-i", file, "-af", "loudnorm=print_format=json", "-f", "null", "-"],
    { encoding: "utf8" }
  );
  if (r.status !== 0) {
    throw new Error(`ffmpeg loudnorm failed for ${file}: ${r.stderr || r.error?.message || "unknown error"}`);
  }
  const matches = r.stderr.match(/\{[^{}]*\}/g);
  if (!matches || matches.length === 0) {
    throw new Error(`could not parse loudnorm JSON for ${file}`);
  }
  return JSON.parse(matches.at(-1));
}

function runMux() {
  const video = path.join(BUILD, "video.mp4");
  const wav = path.join(BUILD, "mix.wav");
  const out = path.join(BUILD, "tokemon-trailer.mp4");
  if (!existsSync(video)) {
    throw new Error(`missing ${path.relative(HERE, video)}: render frames first with "node build.mjs"`);
  }
  if (!existsSync(wav)) {
    console.log(`mux     ${path.relative(HERE, wav)} not found -> writing silent copy`);
    execFileSync(
      "ffmpeg",
      [
        "-y", "-hide_banner", "-loglevel", "error",
        "-i", video,
        "-map", "0:v", "-c:v", "copy", "-an",
        "-movflags", "+faststart",
        out,
      ],
      { stdio: "inherit" }
    );
    console.log(`master  ${path.relative(HERE, out)} (silent)`);
    return;
  }
  const m = measureLoudness(wav);
  const inputI = parseFloat(m.input_i);
  const inputTp = parseFloat(m.input_tp);
  const gain = Number.isFinite(inputI) && Number.isFinite(inputTp)
    ? Math.min(-14 - inputI, -1.5 - inputTp)
    : 0;
  console.log(`loud    mix ${m.input_i} LUFS, true peak ${m.input_tp} dBTP -> gain ${gain.toFixed(2)} dB`);
  execFileSync(
    "ffmpeg",
    [
      "-y", "-hide_banner", "-loglevel", "error",
      "-i", video, "-i", wav,
      "-map", "0:v", "-map", "1:a",
      "-c:v", "copy",
      "-af", `volume=${gain.toFixed(2)}dB`,
      "-c:a", "aac", "-b:a", "256k", "-ar", "48000",
      "-movflags", "+faststart", "-shortest",
      out,
    ],
    { stdio: "inherit" }
  );
  const finalM = measureLoudness(out);
  console.log(`master  ${path.relative(HERE, out)}: ${finalM.input_i} LUFS, true peak ${finalM.input_tp} dBTP`);
}

async function runExtras() {
  const master = path.join(BUILD, "tokemon-trailer.mp4");
  if (!existsSync(master)) {
    throw new Error(`missing ${path.relative(HERE, master)}: run "node build.mjs && node build.mjs --mux" first`);
  }
  mkdirSync(BUILD, { recursive: true });

  const squareFrame = path.join(BUILD, "square-frame.png");
  const squareOut = path.join(BUILD, "tokemon-trailer-square.mp4");
  const loopMp4 = path.join(BUILD, "readme-loop.mp4");
  const loopGif = path.join(BUILD, "readme-loop.gif");
  const poster = path.join(BUILD, "poster.png");
  const endcard = path.join(BUILD, "endcard.png");
  const socialPreview = path.join(BUILD, "social-preview.png");

  const chromium = loadChromium();
  const server = await serve();
  const port = server.address().port;
  const browser = await chromium.launch({ headless: true });
  try {
    const sqPage = await openSquarePage(browser, port);
    try {
      await sqPage.screenshot({ path: squareFrame, omitBackground: true });
    } finally {
      await sqPage.close();
    }
    console.log(`frame   ${path.relative(HERE, squareFrame)} (1080x1080 transparent cutout)`);

    const scPage = await openScenePage(browser, port);
    try {
      await seekAndShot(scPage, 7.6, poster);
      console.log(`poster  ${path.relative(HERE, poster)} (t=7.6s)`);
      await seekAndShot(scPage, 33.5, endcard);
      console.log(`endcard ${path.relative(HERE, endcard)} (t=33.5s)`);
    } finally {
      await scPage.close();
    }
  } finally {
    await browser.close();
    server.close();
  }

  // 1. Square 1080x1080 @ 60 fps cut (scaled 16:9 master overlaid at y=236 over square-frame.png)
  execFileSync(
    "ffmpeg",
    [
      "-y", "-hide_banner", "-loglevel", "error",
      "-loop", "1", "-framerate", "60", "-i", squareFrame,
      "-i", master,
      "-filter_complex", "[1:v]scale=1080:608:flags=lanczos[vid];[0:v][vid]overlay=0:236:shortest=1[v]",
      "-map", "[v]", "-map", "1:a?",
      "-c:v", "libx264", "-preset", "medium", "-crf", "18",
      "-r", "60",
      "-pix_fmt", "yuv420p",
      "-color_primaries", "bt709", "-color_trc", "bt709", "-colorspace", "bt709",
      "-c:a", "copy",
      "-movflags", "+faststart",
      squareOut,
    ],
    { stdio: "inherit" }
  );
  console.log(`square  ${path.relative(HERE, squareOut)} (1080x1080, 60 fps)`);

  // 2a. README loop MP4 (17.5s -> 23.0s, 960px wide, 30 fps, CRF 24, silent)
  execFileSync(
    "ffmpeg",
    [
      "-y", "-hide_banner", "-loglevel", "error",
      "-ss", "17.5", "-i", master, "-t", "5.5",
      "-an",
      "-vf", "fps=30,scale=960:-2:flags=lanczos",
      "-c:v", "libx264", "-preset", "medium", "-crf", "24",
      "-pix_fmt", "yuv420p",
      "-color_primaries", "bt709", "-color_trc", "bt709", "-colorspace", "bt709",
      "-movflags", "+faststart",
      loopMp4,
    ],
    { stdio: "inherit" }
  );
  console.log(`loop    ${path.relative(HERE, loopMp4)} (17.5-23.0s, 960px, 30 fps, silent)`);

  // 2b. README loop GIF (17.5s -> 23.0s, 720px wide, 15 fps, 48-color diff palette, no dither, silent)
  execFileSync(
    "ffmpeg",
    [
      "-y", "-hide_banner", "-loglevel", "error",
      "-ss", "17.5", "-i", master, "-t", "5.5",
      "-an",
      "-filter_complex",
      "[0:v]fps=15,scale=720:-1:flags=lanczos,split[s0][s1];[s0]palettegen=max_colors=48:stats_mode=diff[p];[s1][p]paletteuse=dither=none",
      "-loop", "0",
      loopGif,
    ],
    { stdio: "inherit" }
  );
  console.log(`loop    ${path.relative(HERE, loopGif)} (17.5-23.0s, 720px, 15 fps, silent)`);

  // 3. GitHub social preview (1280x640 cropped from endcard.png)
  execFileSync(
    "ffmpeg",
    [
      "-y", "-hide_banner", "-loglevel", "error",
      "-i", endcard,
      "-vf", "crop=1920:960:0:60,scale=1280:640:flags=lanczos",
      "-frames:v", "1",
      socialPreview,
    ],
    { stdio: "inherit" }
  );
  console.log(`social  ${path.relative(HERE, socialPreview)} (1280x640)`);
}

if (args.mux) {
  runMux();
  if (!args.extras) process.exit(0);
}

if (args.extras) {
  await runExtras();
  process.exit(0);
}

mkdirSync(BUILD, { recursive: true });
const chromium = loadChromium();
const server = await serve();
const port = server.address().port;
const browser = await chromium.launch({ headless: true });

try {
  const probe = await openScenePage(browser, port);
  let total;
  let fps;
  let sfx;
  try {
    total = await probe.evaluate(() => window.__TOTAL_DURATION__);
    fps = args.fps || (await probe.evaluate(() => window.__FPS__));
    sfx = await probe.evaluate(() => window.__SFX__ ?? []);
  } finally {
    await probe.close();
  }
  writeFileSync(path.join(BUILD, "sfx.json"), JSON.stringify(sfx, null, 0));

  if (args.at) {
    await renderStills(browser, port, args.at);
  } else if (args.sample) {
    const times = [];
    const end = args.to ?? total;
    for (let f = Math.round(args.from * fps); f < Math.round(end * fps); f += args.sample) {
      times.push(f / fps);
    }
    await renderStills(browser, port, times);
  } else {
    const end = args.to ?? total;
    const f0 = Math.round(args.from * fps);
    const f1 = Math.round(end * fps);
    const n = f1 - f0;
    if (n <= 0) throw new Error(`empty frame range: [${f0}, ${f1})`);

    const dir = path.join(BUILD, "chunks");
    rmSync(dir, { recursive: true, force: true });
    mkdirSync(dir, { recursive: true });

    const workerCount = Math.min(args.workers, n);
    const per = Math.ceil(n / workerCount);
    const files = [];
    const t0 = Date.now();
    console.log(`frames  ${n} at ${fps} fps, ${workerCount} workers`);

    await Promise.all(
      Array.from({ length: workerCount }, (_, w) => {
        const s = f0 + w * per;
        const e = Math.min(f1, s + per);
        const file = path.join(dir, `c${w}.mp4`);
        files[w] = file;
        return s < e ? renderChunk(browser, port, s, e, fps, file) : Promise.resolve();
      })
    );

    const listPath = path.join(dir, "list.txt");
    writeFileSync(
      listPath,
      files
        .filter((f) => existsSync(f))
        .map((f) => `file '${f.replace(/'/g, "'\\''")}'`)
        .join("\n") + "\n"
    );

    const videoOut = path.join(BUILD, "video.mp4");
    execFileSync(
      "ffmpeg",
      [
        "-y", "-hide_banner", "-loglevel", "error",
        "-f", "concat", "-safe", "0", "-i", listPath,
        "-c", "copy",
        videoOut,
      ],
      { stdio: "inherit" }
    );
    console.log(`video   ${path.relative(HERE, videoOut)} in ${((Date.now() - t0) / 1000).toFixed(0)} s`);
  }
} finally {
  await browser.close();
  server.close();
}
