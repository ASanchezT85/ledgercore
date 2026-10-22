// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: MIT

import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { describe, expect, it } from "vitest";
import {
  bodySha256,
  canonicalQuery,
  canonicalRequest,
  isValidNonce,
  isWithinWindow,
  newNonce,
  signRequest,
} from "../src/request-signature.js";

interface Vectors {
  vectors: Array<{
    name: string;
    secret: string;
    api_key: string;
    timestamp: string;
    nonce: string;
    request: {
      method: string;
      host: string;
      path: string;
      query: string;
      idempotency_key: string;
      body: string;
    };
    expected: { body_sha256: string; canonical: string; signature: string };
  }>;
  query_cases: Array<{ raw: string; canonical: string }>;
  invalid_queries: string[];
  window: { now: number; cases: Array<{ timestamp: string; ok: boolean }> };
  nonces: { valid: string[]; invalid: string[] };
}

const file = fileURLToPath(new URL("../../../contracts/test-vectors/request-signatures.json", import.meta.url));
const data = JSON.parse(readFileSync(file, "utf8")) as Vectors;

describe("request-signatures.json vectors", () => {
  it("has the expected shape", () => {
    expect(data.vectors.length).toBeGreaterThan(0);
  });

  for (const v of data.vectors) {
    it(`reproduces: ${v.name}`, () => {
      const hash = bodySha256(v.request.body);
      expect(hash).toBe(v.expected.body_sha256);
      const canonical = canonicalRequest({
        method: v.request.method,
        host: v.request.host,
        path: v.request.path,
        rawQuery: v.request.query,
        idempotencyKey: v.request.idempotency_key,
        apiKey: v.api_key,
        timestamp: v.timestamp,
        nonce: v.nonce,
        bodySha256: hash,
      });
      expect(canonical).toBe(v.expected.canonical);
      expect(signRequest(v.secret, canonical)).toBe(v.expected.signature);
    });
  }

  for (const c of data.query_cases) {
    it(`canonical query ${JSON.stringify(c.raw)}`, () => {
      expect(canonicalQuery(c.raw)).toBe(c.canonical);
    });
  }

  for (const raw of data.invalid_queries) {
    it(`rejects invalid query ${JSON.stringify(raw)}`, () => {
      expect(() => canonicalQuery(raw)).toThrow();
    });
  }

  for (const c of data.window.cases) {
    it(`window: ${JSON.stringify(c.timestamp)} -> ${c.ok}`, () => {
      expect(isWithinWindow(c.timestamp, data.window.now)).toBe(c.ok);
    });
  }

  for (const n of data.nonces.valid) {
    it(`valid nonce ${JSON.stringify(n)}`, () => expect(isValidNonce(n)).toBe(true));
  }
  for (const n of data.nonces.invalid) {
    it(`invalid nonce ${JSON.stringify(n)}`, () => expect(isValidNonce(n)).toBe(false));
  }
});

describe("canonicalization edge cases", () => {
  it("encodes ! ' ( ) * in the path and the query", () => {
    const base = { method: "GET", host: "h", idempotencyKey: "", apiKey: "k", timestamp: "1", nonce: "n", bodySha256: "b" };
    const canonical = canonicalRequest({ ...base, path: "/a!'()*", rawQuery: "q=!'()*" });
    expect(canonical.split("\n").slice(3, 5)).toEqual(["/a%21%27%28%29%2A", "q=%21%27%28%29%2A"]);
  });

  it("sorts by UTF-8 bytes, not UTF-16 code units", () => {
    // U+FF5E (EF BD 9E) sorts before U+1F600 (F0 9F 98 80) by bytes, after by UTF-16 units.
    expect(canonicalQuery("%F0%9F%98%80=1&%EF%BD%9E=2")).toBe("%EF%BD%9E=2&%F0%9F%98%80=1");
    expect(canonicalQuery("\u{1F600}=1&～=2")).toBe("%EF%BD%9E=2&%F0%9F%98%80=1");
  });

  it("an empty path is /", () => {
    const c = canonicalRequest({ method: "get", host: "H", path: "", rawQuery: "", idempotencyKey: "", apiKey: "k", timestamp: "1", nonce: "n", bodySha256: "b" });
    expect(c.split("\n").slice(1, 4)).toEqual(["GET", "h", "/"]);
  });

  it("newNonce is valid and unique", () => {
    const a = newNonce();
    expect(isValidNonce(a)).toBe(true);
    expect(newNonce()).not.toBe(a);
  });
});
