// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: FSL-1.1-ALv2

// Leak guard for everything the public API portal serves or ships: the OpenAPI
// contracts, the console's copies of them, the portal's guides, the signing
// test vectors and the downloads (Postman collection, sandbox environment).
// A real secret, a private key, an internal host or a person's email in any of
// them fails the gate. Examples must look like examples: use *.example,
// example.com, the RFC 5737 / RFC 3849 documentation addresses, or put
// "leak-guard:allow" on the line when a pattern is a deliberate fake.
//
//   node scripts/leak-guard.mjs              scan the repo
//   node scripts/leak-guard.mjs --self-test  prove each rule still fires
import { readdirSync, readFileSync, statSync } from "node:fs";
import { dirname, join, relative } from "node:path";
import { fileURLToPath } from "node:url";

const root = dirname(dirname(fileURLToPath(import.meta.url)));

/** What is scanned (directories are walked; node_modules and build output skipped). */
const SCAN = [
  "contracts/openapi",
  "contracts/test-vectors",
  "contracts/events",
  "apps/console/public/openapi",
  "apps/console/public/downloads",
  "apps/console/app/docs",
];
const TEXT = /\.(ya?ml|json|md|mdx|ts|tsx|mjs|txt|csv)$/;

const RULES = [
  ["private key", /-----BEGIN [A-Z ]*PRIVATE KEY-----/],
  ["JWT", /eyJ[A-Za-z0-9_-]{10,}\.eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}/],
  ["AWS access key", /AKIA[0-9A-Z]{16}/],
  ["GitHub token", /gh[pousr]_[A-Za-z0-9]{36,}/],
  ["Slack token", /xox[baprs]-[A-Za-z0-9-]{10,}/],
  [
    "secret-looking assignment",
    /(secret|token|password|passwd|api[_-]?key)["']?\s*[:=]\s*["'][A-Za-z0-9+/_=-]{32,}["']/i,
  ],
  ["internal host", /\b[a-z0-9.-]+\.(internal|corp|local|lan)\b|\bhetzner\b|\/opt\/ledgercore\b/i],
  ["private or public IPv4", /(?<![\w.-])(?!127\.|0\.0\.0\.0|192\.0\.2\.|198\.51\.100\.|203\.0\.113\.)(?:\d{1,3}\.){3}\d{1,3}(?![\w.-])/],
];

// An email is fine on an example domain or a ledgercore one.
const EMAIL = /[A-Za-z0-9._%+-]+@([A-Za-z0-9.-]+\.[A-Za-z]{2,})/g;
const OK_DOMAIN = /(^|\.)(example\.(com|org|net)|ledgercore\.(dev|io|com)|example\.test|test|invalid)$/i;

export function scanText(text) {
  const hits = [];
  text.split("\n").forEach((line, i) => {
    // TESTVECTOR marks the signing vectors' fake secrets; SVG path data is not an address.
    if (line.includes("leak-guard:allow") || line.includes("TESTVECTOR") || line.includes(' d="M')) return;
    for (const [name, re] of RULES) if (re.test(line)) hits.push([i + 1, name]);
    for (const m of line.matchAll(EMAIL)) {
      if (!OK_DOMAIN.test(m[1])) hits.push([i + 1, "email on a real domain"]);
    }
  });
  return hits;
}

function* walk(dir) {
  for (const name of readdirSync(dir)) {
    if (name === "node_modules" || name === ".next") continue;
    const p = join(dir, name);
    const st = statSync(p);
    if (st.isDirectory()) yield* walk(p);
    else if (TEXT.test(name)) yield p;
  }
}

function selfTest() {
  // Built from pieces so this file itself is not a finding for the secret scanners.
  const must = {
    "private key": "-----BEGIN RSA " + "PRIVATE KEY-----",
    JWT: ["eyJhbGciOiJIUzI1NiIsInR5", "eyJzdWIiOiIxMjM0NTY3ODkw", "SflKxwRJSMeKKF2QT4fw"].join("."),
    "AWS access key": "AK" + "IA" + "ABCDEFGHIJKLMNOP",
    "GitHub token": "gh" + "p_" + "a".repeat(36),
    "secret-looking assignment": 'api_key: "' + "a1B2".repeat(10) + '"',
    "internal host": "curl https://db.internal/v1",
    "private or public IPv4": "server: http://10.0.0.5:8080",
    "email on a real domain": "contact: someone@gmail.com",
  };
  let bad = 0;
  for (const [rule, sample] of Object.entries(must)) {
    if (!scanText(sample).some(([, n]) => n === rule)) {
      console.error(`self-test: rule "${rule}" did not fire`);
      bad++;
    }
  }
  const clean = ["https://api.example.com/v1", "ops@example.com", "host 192.0.2.7", "http://localhost:8080 // 127.0.0.1", "x: 1 # leak-guard:allow 10.0.0.1"];
  for (const s of clean) {
    if (scanText(s).length) {
      console.error(`self-test: false positive on "${s}"`);
      bad++;
    }
  }
  if (bad) process.exit(1);
  console.log("leak-guard self-test ok");
}

if (process.argv.includes("--self-test")) {
  selfTest();
} else if (process.argv[1] && process.argv[1].endsWith("leak-guard.mjs")) {
  let found = 0;
  for (const dir of SCAN) {
    let files = [];
    try {
      files = [...walk(join(root, dir))];
    } catch {
      continue; // a directory the checkout does not have (yet)
    }
    for (const f of files) {
      for (const [line, name] of scanText(readFileSync(f, "utf8"))) {
        console.error(`leak-guard: ${relative(root, f)}:${line}: ${name}`);
        found++;
      }
    }
  }
  if (found) {
    console.error(`leak-guard: ${found} finding(s). Use an example value or mark a deliberate fake with "leak-guard:allow".`);
    process.exit(1);
  }
  console.log("leak-guard: clean");
}
