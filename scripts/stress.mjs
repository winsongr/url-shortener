/**
 * Stress tester — finds the saturation point by ramping concurrency
 * and measuring throughput + latency at each level.
 *
 * Usage:
 *   node scripts/stress.mjs [base_url] [short_code]
 *   node scripts/stress.mjs http://localhost:8080 msdbwBi
 */

import http from "http";

const BASE_URL = process.argv[2] || "http://localhost:8080";
const CODE     = process.argv[3] || "";
const RAMP     = [50, 100, 200, 500, 1000, 2000];
const DURATION = 10_000; // ms per level

const url = new URL(BASE_URL);
const agent = new http.Agent({ keepAlive: true, maxSockets: Infinity });

function request(path) {
  return new Promise((resolve) => {
    const start = performance.now();
    const req = http.request(
      { hostname: url.hostname, port: url.port || 80, path, method: "GET",
        agent, headers: { connection: "keep-alive" } },
      (res) => {
        res.resume();
        res.on("end", () => resolve({ ok: true, status: res.statusCode, ms: performance.now() - start }));
      }
    );
    req.on("error", () => resolve({ ok: false, status: 0, ms: performance.now() - start }));
    req.end();
  });
}

function stats(latencies) {
  const s = [...latencies].sort((a, b) => a - b);
  const p = (pct) => s[Math.floor(s.length * pct / 100)] ?? 0;
  return { p50: p(50), p95: p(95), p99: p(99), min: s[0], max: s[s.length - 1] };
}

function sep() { process.stdout.write("─".repeat(72) + "\n"); }

async function seedCode() {
  return new Promise((resolve, reject) => {
    const body = JSON.stringify({ long_url: "https://github.com/winsongr/url-shortener" });
    const req = http.request(
      { hostname: url.hostname, port: url.port || 80,
        path: "/api/v1/shorten", method: "POST", agent,
        headers: { "Content-Type": "application/json", "Content-Length": Buffer.byteLength(body) } },
      (res) => {
        let data = "";
        res.on("data", (c) => (data += c));
        res.on("end", () => {
          try { resolve(JSON.parse(data).short_code); }
          catch { reject(new Error("seed failed: " + data)); }
        });
      }
    );
    req.on("error", reject);
    req.write(body);
    req.end();
  });
}

async function runLevel(concurrency, path, duration) {
  const deadline = Date.now() + duration;
  let total = 0, errors = 0;
  const latencies = [];

  async function worker() {
    while (Date.now() < deadline) {
      const r = await request(path);
      total++;
      latencies.push(r.ms);
      if (!r.ok || (r.status !== 301 && r.status !== 200)) errors++;
    }
  }

  const workers = Array.from({ length: concurrency }, () => worker());
  await Promise.all(workers);

  const elapsed = duration / 1000;
  const rps = Math.round(total / elapsed);
  const s = stats(latencies);
  return { concurrency, rps, total, errors, ...s };
}

(async () => {
  sep();
  process.stdout.write("  URL SHORTENER — SATURATION STRESS TEST\n");
  sep();
  process.stdout.write(`  Target: ${BASE_URL}\n`);

  let code = CODE;
  if (!code) {
    process.stdout.write("  Seeding URL... ");
    code = await seedCode();
    process.stdout.write(`${code}\n`);
  }

  // Warm the cache
  process.stdout.write("  Warming L1 cache... ");
  await Promise.all(Array.from({ length: 50 }, () => request(`/${code}`)));
  process.stdout.write("done\n");
  sep();

  const path = `/${code}`;
  const results = [];

  process.stdout.write(
    `  ${"VUs".padEnd(6)} ${"req/s".padEnd(10)} ${"p50 ms".padEnd(9)} ${"p95 ms".padEnd(9)} ${"p99 ms".padEnd(9)} ${"errors".padEnd(8)}\n`
  );
  process.stdout.write("  " + "─".repeat(60) + "\n");

  for (const concurrency of RAMP) {
    const r = await runLevel(concurrency, path, DURATION);
    results.push(r);
    process.stdout.write(
      `  ${String(r.concurrency).padEnd(6)} ${String(r.rps).padEnd(10)} ` +
      `${r.p50.toFixed(1).padEnd(9)} ${r.p95.toFixed(1).padEnd(9)} ` +
      `${r.p99.toFixed(1).padEnd(9)} ${String(r.errors).padEnd(8)}\n`
    );

    // Stop if p99 blows past 500ms — we've hit the wall
    if (r.p99 > 500) {
      process.stdout.write("  → p99 > 500ms — saturation ceiling reached\n");
      break;
    }
  }

  sep();
  const peak = results.reduce((a, b) => (a.rps > b.rps ? a : b));
  process.stdout.write(`  Peak throughput: ${peak.rps.toLocaleString()} req/s at ${peak.concurrency} VUs\n`);
  process.stdout.write(`  p99 at peak:     ${peak.p99.toFixed(1)} ms\n`);
  sep();
})();
