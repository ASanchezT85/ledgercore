// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: MIT

/**
 * Request signing of ADR-023 (scheme LC1-HMAC-SHA256). Pure functions; the
 * client calls them for every request. The normative vectors live in
 * contracts/test-vectors/request-signatures.json and the Go reference in
 * libs/go/reqsig.
 */
import { createHash, createHmac, randomUUID } from "node:crypto";

export const SIGNATURE_VERSION = "LC1-HMAC-SHA256";
/** How far the timestamp may be from the server's clock, either way. */
export const MAX_SKEW_SECONDS = 300;

/** What a signature covers (see ADR-023). */
export interface CanonicalRequestInput {
  method: string;
  /** Host the client connects to, with the port when it is not the default. */
  host: string;
  /** Request path as sent (percent-encoded or not). */
  path: string;
  /** Query string as sent, without the leading "?". */
  rawQuery: string;
  /** Idempotency-Key header value, "" when the request does not set one. */
  idempotencyKey: string;
  apiKey: string;
  /** Unix seconds, decimal. */
  timestamp: string;
  nonce: string;
  /** Lower-case hex SHA-256 of the exact body bytes. */
  bodySha256: string;
}

const encoder = new TextEncoder();
const UPPER_HEX = "0123456789ABCDEF";

/** Lower-case hex SHA-256 of the body ("" hashes the empty input). */
export function bodySha256(body: string | Uint8Array): string {
  return createHash("sha256").update(body).digest("hex");
}

/** Hex HMAC-SHA256 of the canonical string. */
export function signRequest(secret: string, canonical: string): string {
  return createHmac("sha256", secret).update(canonical).digest("hex");
}

/** A fresh 32-char nonce ([0-9a-f]); never reuse one. */
export function newNonce(): string {
  return randomUUID().replaceAll("-", "");
}

/** 16-64 characters of [A-Za-z0-9_-]. */
export function isValidNonce(nonce: string): boolean {
  return /^[A-Za-z0-9_-]{16,64}$/.test(nonce);
}

/** True when `timestamp` (decimal unix seconds) is within +-300 s of `nowSeconds`. */
export function isWithinWindow(timestamp: string, nowSeconds: number): boolean {
  if (!/^[0-9]+$/.test(timestamp)) return false;
  const ts = Number(timestamp);
  return ts > 0 && Math.abs(nowSeconds - ts) <= MAX_SKEW_SECONDS;
}

const isHex = (c: number): boolean =>
  (c >= 0x30 && c <= 0x39) || (c >= 0x41 && c <= 0x46) || (c >= 0x61 && c <= 0x66);

/** Percent-decodes to bytes; `plusIsSpace` is the form-style query rule. Throws on a bad escape. */
function decode(s: string, plusIsSpace: boolean): Uint8Array {
  const src = encoder.encode(s);
  const out: number[] = [];
  for (let i = 0; i < src.length; i++) {
    const c = src[i]!;
    if (c === 0x25) {
      const h = src[i + 1];
      const l = src[i + 2];
      if (h === undefined || l === undefined || !isHex(h) || !isHex(l)) {
        throw new Error("malformed percent-encoding in path or query");
      }
      out.push(parseInt(String.fromCharCode(h, l), 16));
      i += 2;
    } else {
      out.push(plusIsSpace && c === 0x2b ? 0x20 : c);
    }
  }
  return Uint8Array.from(out);
}

/** Percent-encodes every byte except the RFC 3986 unreserved characters (uppercase %XX). */
function encode(bytes: Uint8Array): string {
  let out = "";
  for (const c of bytes) {
    if (
      (c >= 0x61 && c <= 0x7a) || (c >= 0x41 && c <= 0x5a) || (c >= 0x30 && c <= 0x39) ||
      c === 0x2d || c === 0x2e || c === 0x5f || c === 0x7e
    ) {
      out += String.fromCharCode(c);
    } else {
      out += `%${UPPER_HEX[c >> 4]}${UPPER_HEX[c & 15]}`;
    }
  }
  return out;
}

/** Re-encodes the path segment by segment, so "%2F" inside a segment never becomes a separator. */
function canonicalPath(path: string): string {
  if (path === "") return "/";
  return path
    .split("/")
    .map((seg) => encode(decode(seg, false)))
    .join("/");
}

/**
 * Decodes the pairs of a raw query, sorts them by key then value (UTF-8 bytes,
 * not UTF-16 code units) and re-encodes them. Throws on a bad percent-escape.
 */
export function canonicalQuery(rawQuery: string): string {
  const pairs: Array<[Uint8Array, Uint8Array]> = [];
  for (const part of rawQuery.split("&")) {
    if (part === "") continue;
    const eq = part.indexOf("=");
    const k = eq < 0 ? part : part.slice(0, eq);
    const v = eq < 0 ? "" : part.slice(eq + 1);
    pairs.push([decode(k, true), decode(v, true)]);
  }
  pairs.sort(([ka, va], [kb, vb]) => Buffer.compare(ka, kb) || Buffer.compare(va, vb));
  return pairs.map(([k, v]) => `${encode(k)}=${encode(v)}`).join("&");
}

/** Builds the string that is signed. Throws on a malformed percent-escape. */
export function canonicalRequest(input: CanonicalRequestInput): string {
  return [
    SIGNATURE_VERSION,
    input.method.toUpperCase(),
    input.host.toLowerCase(),
    canonicalPath(input.path),
    canonicalQuery(input.rawQuery),
    input.apiKey,
    input.timestamp,
    input.nonce,
    input.idempotencyKey,
    input.bodySha256,
  ].join("\n");
}
