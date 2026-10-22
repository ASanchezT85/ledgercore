// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: MIT

import { createHash, createHmac } from "node:crypto";
import { inspect } from "node:util";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { LedgerCore } from "../src/client.js";
import { AuthenticationError, LedgerCoreError } from "../src/errors.js";

interface Call {
  url: string;
  method: string;
  headers: Record<string, string>;
  body: unknown;
}

/** Scripted fetch mock: each queued responder handles one request in order. */
function makeFetch(responders: Array<(call: Call) => Response>) {
  const calls: Call[] = [];
  const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const call: Call = {
      url: String(input),
      method: init?.method ?? "GET",
      headers: Object.fromEntries(
        Object.entries((init?.headers ?? {}) as Record<string, string>),
      ),
      body: init?.body ? JSON.parse(String(init.body)) : undefined,
    };
    calls.push(call);
    const responder = responders.shift();
    if (!responder) throw new Error(`unexpected request: ${call.method} ${call.url}`);
    return responder(call);
  });
  return { fetchMock: fetchMock as unknown as typeof fetch, calls };
}

function json(status: number, body: unknown, headers: Record<string, string> = {}): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { "Content-Type": "application/json", ...headers },
  });
}

function tokenResponse(token = "jwt-1", expiresIn = 900): Response {
  return json(200, { access_token: token, token_type: "Bearer", expires_in: expiresIn });
}

const KEY = "lk_sandbox_test";

// Legacy-key clients warn on construction; keep the legacy tests quiet.
beforeEach(() => {
  vi.spyOn(console, "warn").mockImplementation(() => {});
});
afterEach(() => vi.restoreAllMocks());

describe("auth", () => {
  beforeEach(() => vi.useFakeTimers());
  afterEach(() => vi.useRealTimers());

  it("exchanges the API key once and caches the JWT", async () => {
    const { fetchMock, calls } = makeFetch([
      () => tokenResponse("jwt-1"),
      () => json(200, { data: [] }),
      () => json(200, { data: [] }),
    ]);
    const lc = new LedgerCore({ apiKey: KEY, baseUrl: "http://api.test", fetch: fetchMock });
    await lc.ledgers.list();
    await lc.ledgers.list();
    expect(calls).toHaveLength(3);
    expect(calls[0]!.url).toBe("http://api.test/v1/auth/token");
    expect(calls[0]!.body).toEqual({ api_key: KEY });
    expect(calls[1]!.headers.Authorization).toBe("Bearer jwt-1");
    expect(calls[2]!.headers.Authorization).toBe("Bearer jwt-1");
  });

  it("renews the token when less than 60s of validity remain", async () => {
    const { fetchMock, calls } = makeFetch([
      () => tokenResponse("jwt-1", 900),
      () => json(200, { data: [] }),
      () => tokenResponse("jwt-2", 900),
      () => json(200, { data: [] }),
    ]);
    const lc = new LedgerCore({ apiKey: KEY, baseUrl: "http://api.test", fetch: fetchMock });
    await lc.ledgers.list();
    vi.advanceTimersByTime(841_000); // 900s - 59s left -> under the 60s skew
    await lc.ledgers.list();
    expect(calls.map((c) => c.url)).toEqual([
      "http://api.test/v1/auth/token",
      "http://api.test/v1/ledgers",
      "http://api.test/v1/auth/token",
      "http://api.test/v1/ledgers",
    ]);
    expect(calls[3]!.headers.Authorization).toBe("Bearer jwt-2");
  });

  it("retries exactly once with a fresh token on 401", async () => {
    const { fetchMock, calls } = makeFetch([
      () => tokenResponse("jwt-1"),
      () => json(401, { error: { code: "unauthorized", message: "expired", request_id: "r1" } }),
      () => tokenResponse("jwt-2"),
      () => json(200, { data: [{ id: "l1" }] }),
    ]);
    const lc = new LedgerCore({ apiKey: KEY, baseUrl: "http://api.test", fetch: fetchMock });
    const page = await lc.ledgers.list();
    expect(page.data).toHaveLength(1);
    expect(calls[3]!.headers.Authorization).toBe("Bearer jwt-2");
  });

  it("does not loop on repeated 401s", async () => {
    const reject = () =>
      json(401, { error: { code: "unauthorized", message: "nope", request_id: "r2" } });
    const { fetchMock, calls } = makeFetch([
      () => tokenResponse("jwt-1"),
      reject,
      () => tokenResponse("jwt-2"),
      reject,
    ]);
    const lc = new LedgerCore({ apiKey: KEY, baseUrl: "http://api.test", fetch: fetchMock });
    await expect(lc.ledgers.list()).rejects.toMatchObject({ status: 401, code: "unauthorized" });
    expect(calls).toHaveLength(4);
  });

  it("raises AuthenticationError when the key itself is rejected", async () => {
    const { fetchMock } = makeFetch([
      () => json(401, { error: { code: "unauthorized", message: "bad key", request_id: "r3" } }),
    ]);
    const lc = new LedgerCore({ apiKey: "lk_bad", baseUrl: "http://api.test", fetch: fetchMock });
    await expect(lc.ledgers.list()).rejects.toBeInstanceOf(AuthenticationError);
  });
});

describe("idempotency", () => {
  it("sends the caller's idempotency key as-is", async () => {
    const { fetchMock, calls } = makeFetch([
      () => tokenResponse(),
      (call) => json(201, { id: "t1", ...(call.body as object) }),
    ]);
    const lc = new LedgerCore({ apiKey: KEY, baseUrl: "http://api.test", fetch: fetchMock });
    await lc.transactions.create({
      ledger_id: "l1",
      idempotencyKey: "dep-2026-0001",
      postings: [],
    });
    expect((calls[1]!.body as { idempotency_key: string }).idempotency_key).toBe("dep-2026-0001");
  });

  it("generates a UUID v4 when no key is given", async () => {
    const { fetchMock, calls } = makeFetch([
      () => tokenResponse(),
      () => json(201, { id: "t1" }),
    ]);
    const lc = new LedgerCore({ apiKey: KEY, baseUrl: "http://api.test", fetch: fetchMock });
    await lc.transactions.create({ ledger_id: "l1", postings: [] });
    const sent = (calls[1]!.body as { idempotency_key: string }).idempotency_key;
    expect(sent).toMatch(/^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/);
  });
});

describe("errors and queries", () => {
  it("surfaces LedgerCoreError with status, code and requestId from the error body", async () => {
    const { fetchMock } = makeFetch([
      () => tokenResponse(),
      () =>
        json(422, {
          error: {
            code: "unbalanced_transaction",
            message: "debits != credits",
            request_id: "req-42",
          },
        }),
    ]);
    const lc = new LedgerCore({ apiKey: KEY, baseUrl: "http://api.test", fetch: fetchMock });
    const err = await lc.transactions
      .create({ ledger_id: "l1", postings: [] })
      .catch((e: unknown) => e);
    expect(err).toBeInstanceOf(LedgerCoreError);
    expect(err).toMatchObject({
      status: 422,
      code: "unbalanced_transaction",
      message: "debits != credits",
      requestId: "req-42",
    });
  });

  it("falls back to the X-Request-Id header when the error body is not JSON", async () => {
    const { fetchMock } = makeFetch([
      () => tokenResponse(),
      () => new Response("boom", { status: 503, headers: { "X-Request-Id": "req-h" } }),
    ]);
    const lc = new LedgerCore({ apiKey: KEY, baseUrl: "http://api.test", fetch: fetchMock });
    await expect(lc.ledgers.list()).rejects.toMatchObject({
      status: 503,
      code: "http_503",
      requestId: "req-h",
    });
  });

  it("surfaces invalid_cursor for malformed pagination cursors", async () => {
    const { fetchMock } = makeFetch([
      () => tokenResponse(),
      () =>
        json(400, {
          error: { code: "invalid_cursor", message: "malformed cursor", request_id: "req-c" },
        }),
    ]);
    const lc = new LedgerCore({ apiKey: KEY, baseUrl: "http://api.test", fetch: fetchMock });
    await expect(lc.ledgers.list({ cursor: "garbage" })).rejects.toMatchObject({
      status: 400,
      code: "invalid_cursor",
      requestId: "req-c",
    });
  });

  it("builds query strings from camelCase params", async () => {
    const { fetchMock, calls } = makeFetch([
      () => tokenResponse(),
      () => json(200, { ledger_id: "l1", as_of: "x", rows: [], totals: [] }),
    ]);
    const lc = new LedgerCore({ apiKey: KEY, baseUrl: "http://api.test", fetch: fetchMock });
    await lc.trialBalance.get({ ledgerId: "l1", asOf: "2026-07-01T00:00:00Z" });
    expect(calls[1]!.url).toBe(
      "http://api.test/v1/trial-balance?ledger_id=l1&as_of=2026-07-01T00%3A00%3A00Z",
    );
  });

  it("sends from for a period trial balance", async () => {
    const { fetchMock, calls } = makeFetch([
      () => tokenResponse(),
      () => json(200, { ledger_id: "l1", as_of: "x", rows: [], totals: [] }),
    ]);
    const lc = new LedgerCore({ apiKey: KEY, baseUrl: "http://api.test", fetch: fetchMock });
    await lc.trialBalance.get({ ledgerId: "l1", from: "2026-10-01T00:00:00Z", asOf: "2026-10-31T23:59:59Z" });
    expect(calls[1]!.url).toBe(
      "http://api.test/v1/trial-balance?ledger_id=l1&from=2026-10-01T00%3A00%3A00Z&as_of=2026-10-31T23%3A59%3A59Z",
    );
  });
});

describe("pagination", () => {
  it("passes limit and cursor and returns next_cursor", async () => {
    const { fetchMock, calls } = makeFetch([
      () => tokenResponse(),
      () => json(200, { data: [{ id: "s1" }], next_cursor: "c2" }),
    ]);
    const lc = new LedgerCore({ apiKey: KEY, baseUrl: "http://api.test", fetch: fetchMock });
    const page = await lc.webhooks.list({ limit: 1, cursor: "c1" });
    expect(calls[1]!.url).toBe("http://api.test/v1/webhook-subscriptions?limit=1&cursor=c1");
    expect(page.next_cursor).toBe("c2");
  });

  it("listAll follows next_cursor until null", async () => {
    const { fetchMock, calls } = makeFetch([
      () => tokenResponse(),
      () => json(200, { data: [{ id: "l1" }, { id: "l2" }], next_cursor: "c2" }),
      () => json(200, { data: [{ id: "l3" }], next_cursor: null }),
    ]);
    const lc = new LedgerCore({ apiKey: KEY, baseUrl: "http://api.test", fetch: fetchMock });
    const ids: string[] = [];
    for await (const ledger of lc.ledgers.listAll({ limit: 2 })) ids.push(ledger.id);
    expect(ids).toEqual(["l1", "l2", "l3"]);
    expect(calls[1]!.url).toBe("http://api.test/v1/ledgers?limit=2");
    expect(calls[2]!.url).toBe("http://api.test/v1/ledgers?limit=2&cursor=c2");
  });
});

describe("accounts", () => {
  it("update sends a PATCH with only the given fields", async () => {
    const { fetchMock, calls } = makeFetch([
      () => tokenResponse(),
      () => json(200, { id: "a1", status: "frozen", allow_negative: false }),
    ]);
    const lc = new LedgerCore({ apiKey: KEY, baseUrl: "http://api.test", fetch: fetchMock });
    const account = await lc.accounts.update("a1", { status: "frozen" });
    expect(account.status).toBe("frozen");
    expect(calls[1]!.method).toBe("PATCH");
    expect(calls[1]!.url).toBe("http://api.test/v1/accounts/a1");
    expect(calls[1]!.body).toEqual({ status: "frozen" });
  });

  it("freeze and unfreeze POST the reason to the subtree endpoints", async () => {
    const { fetchMock, calls } = makeFetch([
      () => tokenResponse(),
      () => json(200, { data: [{ id: "p1", status: "frozen", freeze_mode: "debits", freeze_reason: "court order" }] }),
      () => json(200, { data: [{ id: "p1", status: "active" }] }),
    ]);
    const lc = new LedgerCore({ apiKey: KEY, baseUrl: "http://api.test", fetch: fetchMock });
    const frozen = await lc.accounts.freeze("p1", { mode: "debits", reason: "court order", case_ref: "CASE-7" });
    expect(frozen.data[0]!.freeze_mode).toBe("debits");
    expect(calls[1]!.method).toBe("POST");
    expect(calls[1]!.url).toBe("http://api.test/v1/accounts/p1/freeze");
    expect(calls[1]!.body).toEqual({ mode: "debits", reason: "court order", case_ref: "CASE-7" });

    const thawed = await lc.accounts.unfreeze("p1", { reason: "cleared" });
    expect(thawed.data[0]!.status).toBe("active");
    expect(calls[2]!.url).toBe("http://api.test/v1/accounts/p1/unfreeze");
    expect(calls[2]!.body).toEqual({ reason: "cleared" });
  });
});

describe("provider freeze", () => {
  it("freezeProvider and unfreezeProvider POST to the provider endpoints", async () => {
    const { fetchMock, calls } = makeFetch([
      () => tokenResponse(),
      () => json(200, { data: [{ id: "c1", status: "frozen", freeze_mode: "all" }] }),
      () => json(200, { data: [{ id: "c1", status: "active" }] }),
    ]);
    const lc = new LedgerCore({ apiKey: KEY, baseUrl: "http://api.test", fetch: fetchMock });
    const frozen = await lc.ledgers.freezeProvider("l1", "psp z", { reason: "insolvency", case_ref: "CASE-12" });
    expect(frozen.data[0]!.status).toBe("frozen");
    expect(calls[1]!.method).toBe("POST");
    expect(calls[1]!.url).toBe("http://api.test/v1/ledgers/l1/providers/psp%20z/freeze");
    expect(calls[1]!.body).toEqual({ reason: "insolvency", case_ref: "CASE-12" });

    const thawed = await lc.ledgers.unfreezeProvider("l1", "psp_z", { reason: "reinstated" });
    expect(thawed.data[0]!.status).toBe("active");
    expect(calls[2]!.url).toBe("http://api.test/v1/ledgers/l1/providers/psp_z/unfreeze");
  });
});

describe("ledgers", () => {
  it("setMetadataPolicy PUTs the policy and coverage GETs the report", async () => {
    const { fetchMock, calls } = makeFetch([
      () => tokenResponse(),
      () => json(200, { id: "l1", metadata_policy: { transaction_keys: ["order_id"], account_keys: null } }),
      () => json(200, { ledger_id: "l1", covered: false, data: [{ asset: "USD", shortfall: "4700", covered: false }] }),
    ]);
    const lc = new LedgerCore({ apiKey: KEY, baseUrl: "http://api.test", fetch: fetchMock });
    const ledger = await lc.ledgers.setMetadataPolicy("l1", { transaction_keys: ["order_id"] });
    expect(ledger.metadata_policy?.transaction_keys).toEqual(["order_id"]);
    expect(calls[1]!.method).toBe("PUT");
    expect(calls[1]!.url).toBe("http://api.test/v1/ledgers/l1/metadata-policy");
    expect(calls[1]!.body).toEqual({ transaction_keys: ["order_id"] });
    const coverage = await lc.ledgers.coverage("l1");
    expect(coverage.covered).toBe(false);
    expect(coverage.data[0]!.shortfall).toBe("4700");
    expect(calls[2]!.url).toBe("http://api.test/v1/ledgers/l1/coverage");
  });

  it("coverage takes asOf and snapshots POST/GET the frozen report", async () => {
    const snap = { id: "s1", ledger_id: "l1", as_of: "2026-09-30T23:59:59Z", snapshot_hash: "ab", covered: true, data: [] };
    const { fetchMock, calls } = makeFetch([
      () => tokenResponse(),
      () => json(200, { ledger_id: "l1", as_of: "2026-09-30T23:59:59Z", covered: true, data: [] }),
      () => json(201, snap),
      () => json(200, { data: [snap], next_cursor: null }),
      () => json(200, snap),
    ]);
    const lc = new LedgerCore({ apiKey: KEY, baseUrl: "http://api.test", fetch: fetchMock });
    const report = await lc.ledgers.coverage("l1", { asOf: "2026-09-30T23:59:59Z" });
    expect(report.as_of).toBe("2026-09-30T23:59:59Z");
    expect(calls[1]!.url).toBe("http://api.test/v1/ledgers/l1/coverage?as_of=2026-09-30T23%3A59%3A59Z");
    const created = await lc.ledgers.createCoverageSnapshot("l1", "2026-09-30T23:59:59Z");
    expect(created.snapshot_hash).toBe("ab");
    expect(calls[2]!.method).toBe("POST");
    expect(calls[2]!.url).toBe("http://api.test/v1/ledgers/l1/coverage-snapshots");
    expect(calls[2]!.body).toEqual({ as_of: "2026-09-30T23:59:59Z" });
    expect((await lc.ledgers.listCoverageSnapshots("l1")).data[0]!.id).toBe("s1");
    expect(calls[3]!.url).toBe("http://api.test/v1/ledgers/l1/coverage-snapshots");
    expect((await lc.ledgers.getCoverageSnapshot("s1")).id).toBe("s1");
    expect(calls[4]!.url).toBe("http://api.test/v1/coverage-snapshots/s1");
  });

  it("setFxPolicy PUTs require_fx_quote", async () => {
    const { fetchMock, calls } = makeFetch([() => tokenResponse(), () => json(200, { id: "l1", require_fx_quote: true })]);
    const lc = new LedgerCore({ apiKey: KEY, baseUrl: "http://api.test", fetch: fetchMock });
    const ledger = await lc.ledgers.setFxPolicy("l1", true);
    expect(ledger.require_fx_quote).toBe(true);
    expect(calls[1]!.method).toBe("PUT");
    expect(calls[1]!.url).toBe("http://api.test/v1/ledgers/l1/fx-policy");
    expect(calls[1]!.body).toEqual({ require_fx_quote: true });
  });
});

describe("transactions", () => {
  it("discard POSTs to /discard with no body", async () => {
    const { fetchMock, calls } = makeFetch([
      () => tokenResponse(),
      () => json(200, { id: "t1", status: "discarded", posted_at: null }),
    ]);
    const lc = new LedgerCore({ apiKey: KEY, baseUrl: "http://api.test", fetch: fetchMock });
    const txn = await lc.transactions.discard("t1");
    expect(txn.status).toBe("discarded");
    expect(calls[1]!.method).toBe("POST");
    expect(calls[1]!.url).toBe("http://api.test/v1/transactions/t1/discard");
  });

  it("reverse sends metadata with the reversal and omits it when not given", async () => {
    const { fetchMock, calls } = makeFetch([
      () => tokenResponse(),
      () => json(201, { id: "r1", status: "posted" }),
      () => json(201, { id: "r2", status: "posted" }),
    ]);
    const lc = new LedgerCore({ apiKey: KEY, baseUrl: "http://api.test", fetch: fetchMock });
    await lc.transactions.reverse("t1", {
      idempotencyKey: "cb-1",
      reason: "chargeback",
      metadata: { settlement_id: "stl_42" },
    });
    expect(calls[1]!.body).toMatchObject({ idempotency_key: "cb-1", metadata: { settlement_id: "stl_42" } });
    await lc.transactions.reverse("t1", { idempotencyKey: "cb-2" });
    expect(calls[2]!.body).not.toHaveProperty("metadata");
  });

  it("tagged writes send the movement and omit it when not given", async () => {
    const mv = { id: "m1", stage: "fail" } as const;
    const { fetchMock, calls } = makeFetch([
      () => tokenResponse(),
      () => json(201, { id: "r1", status: "posted", movement: mv }),
      () => json(201, { id: "t2", status: "posted", movement: { id: "m1", stage: "capture" } }),
      () => json(201, { id: "h1", status: "active", movement: { id: "m1", stage: "authorize" } }),
      () => json(200, { id: "h1", status: "captured" }),
      () => json(200, { id: "h1", status: "released" }),
      () => json(200, { id: "h2", status: "released" }),
    ]);
    const lc = new LedgerCore({ apiKey: KEY, baseUrl: "http://api.test", fetch: fetchMock });
    const reversed = await lc.transactions.reverse("t1", { idempotencyKey: "undo-1", movement: mv });
    expect(reversed.movement).toEqual(mv);
    expect(calls[1]!.body).toMatchObject({ idempotency_key: "undo-1", movement: mv });

    await lc.transactions.create({
      ledger_id: "l1",
      idempotencyKey: "cap-1",
      postings: [],
      movement: { id: "m1", stage: "capture" },
    });
    expect(calls[2]!.body).toMatchObject({ movement: { id: "m1", stage: "capture" } });

    const hold = await lc.holds.create({
      account_id: "a1",
      amount: { asset: "USD", amount: "100" },
      movement: { id: "m1", stage: "authorize" },
    });
    expect(hold.movement).toEqual({ id: "m1", stage: "authorize" });
    expect(calls[3]!.body).toMatchObject({ movement: { id: "m1", stage: "authorize" } });

    await lc.holds.capture("h1", { movement: { id: "m1", stage: "capture" } });
    expect(calls[4]!.body).toEqual({ movement: { id: "m1", stage: "capture" } });

    await lc.holds.release("h1", { movement: mv });
    expect(calls[5]!.url).toBe("http://api.test/v1/holds/h1/release");
    expect(calls[5]!.body).toEqual({ movement: mv });
    await lc.holds.release("h2");
    expect(calls[6]!.body).toBeUndefined();
  });

  it("knows the movement error codes", async () => {
    const { ERROR_CODES } = await import("../src/errors.js");
    for (const code of ["movement_stage_invalid", "movement_closed", "movement_required", "movement_transit_overdrawn"]) {
      expect(ERROR_CODES).toContain(code);
    }
  });
});

describe("webhooks", () => {
  it("rotateSecret returns previous_secret_expires_at typed", async () => {
    const { fetchMock } = makeFetch([
      () => tokenResponse(),
      () =>
        json(200, {
          id: "ws1",
          secret: "lcwh_new",
          previous_secret_expires_at: "2026-07-29T12:00:00Z",
        }),
    ]);
    const lc = new LedgerCore({ apiKey: KEY, baseUrl: "http://api.test", fetch: fetchMock });
    const rotated = await lc.webhooks.rotateSecret("ws1");
    expect(rotated.previous_secret_expires_at).toBe("2026-07-29T12:00:00Z");
    expect(rotated.secret).toBe("lcwh_new");
  });
});

const UUID_V4 = /^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/;

describe("holds", () => {
  it("create auto-generates the idempotency key and keeps a given one", async () => {
    const hold = { id: "h1", status: "active", transaction_id: null };
    const { fetchMock, calls } = makeFetch([
      () => tokenResponse(),
      () => json(201, hold),
      () => json(200, hold),
    ]);
    const lc = new LedgerCore({ apiKey: KEY, baseUrl: "http://api.test", fetch: fetchMock });
    const params = { account_id: "a1", amount: { asset: "USD", amount: "2500" } };
    await lc.holds.create(params);
    await lc.holds.create({ ...params, idempotencyKey: "auth-1" });
    expect(calls[1]!.method).toBe("POST");
    expect(calls[1]!.url).toBe("http://api.test/v1/holds");
    expect((calls[1]!.body as { idempotency_key: string }).idempotency_key).toMatch(UUID_V4);
    expect(calls[1]!.body).toMatchObject(params);
    expect((calls[2]!.body as { idempotency_key: string }).idempotency_key).toBe("auth-1");
  });

  it("get, capture and release hit the right paths", async () => {
    const { fetchMock, calls } = makeFetch([
      () => tokenResponse(),
      () => json(200, { id: "h1", status: "active" }),
      () => json(200, { id: "h1", status: "captured", transaction_id: "t1" }),
      () => json(200, { id: "h1", status: "released" }),
    ]);
    const lc = new LedgerCore({ apiKey: KEY, baseUrl: "http://api.test", fetch: fetchMock });
    await lc.holds.get("h1");
    const captured = await lc.holds.capture("h1", {
      amount: { asset: "USD", amount: "2000" },
      transaction_id: "t1",
    });
    const released = await lc.holds.release("h1");
    expect(captured.status).toBe("captured");
    expect(released.status).toBe("released");
    expect(calls[1]!.url).toBe("http://api.test/v1/holds/h1");
    expect(calls[2]!.method).toBe("POST");
    expect(calls[2]!.url).toBe("http://api.test/v1/holds/h1/capture");
    expect(calls[2]!.body).toEqual({ amount: { asset: "USD", amount: "2000" }, transaction_id: "t1" });
    expect(calls[3]!.url).toBe("http://api.test/v1/holds/h1/release");
    expect(calls[3]!.body).toBeUndefined();
  });

  it("transactions.create passes hold_id and adjusts_period_id through", async () => {
    const { fetchMock, calls } = makeFetch([
      () => tokenResponse(),
      () => json(201, { id: "t1", status: "posted", adjusts_period_id: "p1" }),
    ]);
    const lc = new LedgerCore({ apiKey: KEY, baseUrl: "http://api.test", fetch: fetchMock });
    const txn = await lc.transactions.create({
      ledger_id: "l1",
      postings: [],
      hold_id: "h1",
      adjusts_period_id: "p1",
    });
    expect(txn.adjusts_period_id).toBe("p1");
    expect(calls[1]!.body).toMatchObject({ hold_id: "h1", adjusts_period_id: "p1" });
  });
});

describe("periods", () => {
  it("create, list (ledger_id) and transition (PATCH status)", async () => {
    const { fetchMock, calls } = makeFetch([
      () => tokenResponse(),
      () => json(201, { id: "p1", status: "open" }),
      () => json(200, { data: [{ id: "p1" }], next_cursor: null }),
      () => json(200, { id: "p1", status: "hard_closed" }),
    ]);
    const lc = new LedgerCore({ apiKey: KEY, baseUrl: "http://api.test", fetch: fetchMock });
    const body = {
      ledger_id: "l1",
      name: "2026-09",
      starts_at: "2026-09-01T00:00:00Z",
      ends_at: "2026-10-01T00:00:00Z",
    };
    await lc.periods.create(body);
    const page = await lc.periods.list({ ledgerId: "l1", limit: 5 });
    const closed = await lc.periods.transition("p1", "hard_closed");
    expect(calls[1]!.url).toBe("http://api.test/v1/periods");
    expect(calls[1]!.body).toEqual(body);
    expect(page.data).toHaveLength(1);
    expect(calls[2]!.url).toBe("http://api.test/v1/periods?ledger_id=l1&limit=5");
    expect(closed.status).toBe("hard_closed");
    expect(calls[3]!.method).toBe("PATCH");
    expect(calls[3]!.url).toBe("http://api.test/v1/periods/p1");
    expect(calls[3]!.body).toEqual({ status: "hard_closed" });
  });
});

describe("adjustmentRequests", () => {
  it("create auto-generates the idempotency key", async () => {
    const { fetchMock, calls } = makeFetch([
      () => tokenResponse(),
      () => json(201, { id: "r1", status: "pending", request_hash: "ab" }),
    ]);
    const lc = new LedgerCore({ apiKey: KEY, baseUrl: "http://api.test", fetch: fetchMock });
    await lc.adjustmentRequests.create({
      ledger_id: "l1",
      effective_at: "2026-09-30T23:00:00Z",
      adjusts_period_id: "p1",
      postings: [
        { account_id: "a1", direction: "DEBIT", amount: { asset: "USD", amount: "5000" } },
        { account_id: "a2", direction: "CREDIT", amount: { asset: "USD", amount: "5000" } },
      ],
    });
    expect(calls[1]!.url).toBe("http://api.test/v1/adjustment-requests");
    expect(calls[1]!.method).toBe("POST");
    expect((calls[1]!.body as { idempotency_key: string }).idempotency_key).toMatch(UUID_V4);
    expect(calls[1]!.body).toMatchObject({ adjusts_period_id: "p1" });
  });

  it("list filters by ledger_id and status; listAll follows next_cursor", async () => {
    const { fetchMock, calls } = makeFetch([
      () => tokenResponse(),
      () => json(200, { data: [{ id: "r1" }], next_cursor: "c1" }),
      () => json(200, { data: [{ id: "r2" }], next_cursor: null }),
    ]);
    const lc = new LedgerCore({ apiKey: KEY, baseUrl: "http://api.test", fetch: fetchMock });
    const ids: string[] = [];
    for await (const r of lc.adjustmentRequests.listAll({ ledgerId: "l1", status: "pending", limit: 1 })) {
      ids.push(r.id);
    }
    expect(ids).toEqual(["r1", "r2"]);
    expect(calls[1]!.url).toBe("http://api.test/v1/adjustment-requests?ledger_id=l1&status=pending&limit=1");
    expect(calls[2]!.url).toBe(
      "http://api.test/v1/adjustment-requests?ledger_id=l1&status=pending&limit=1&cursor=c1",
    );
  });

  it("get, approve, reject, cancel and execute hit the right paths", async () => {
    const { fetchMock, calls } = makeFetch([
      () => tokenResponse(),
      () => json(200, { id: "r1", status: "pending" }),
      () => json(200, { id: "r1", status: "pending", approvals: [{ approver: "api_key:x" }] }),
      () => json(200, { id: "r1", status: "rejected" }),
      () => json(200, { id: "r1", status: "cancelled" }),
      () => json(201, { id: "t1", status: "posted", adjusts_period_id: "p1" }),
    ]);
    const lc = new LedgerCore({ apiKey: KEY, baseUrl: "http://api.test", fetch: fetchMock });
    const hash = "a".repeat(64);
    await lc.adjustmentRequests.get("r1");
    await lc.adjustmentRequests.approve("r1", hash);
    await lc.adjustmentRequests.reject("r1");
    await lc.adjustmentRequests.cancel("r1");
    const txn = await lc.adjustmentRequests.execute("r1");
    expect(txn.adjusts_period_id).toBe("p1");
    expect(calls.slice(1).map((c) => `${c.method} ${c.url}`)).toEqual([
      "GET http://api.test/v1/adjustment-requests/r1",
      "POST http://api.test/v1/adjustment-requests/r1/approve",
      "POST http://api.test/v1/adjustment-requests/r1/reject",
      "POST http://api.test/v1/adjustment-requests/r1/cancel",
      "POST http://api.test/v1/adjustment-requests/r1/execute",
    ]);
    expect(calls[2]!.body).toEqual({ request_hash: hash });
  });
});

describe("account entries", () => {
  it("entries sends asset/limit/cursor and entriesAll follows next_cursor", async () => {
    const { fetchMock, calls } = makeFetch([
      () => tokenResponse(),
      () => json(200, { data: [{ id: "e1" }], next_cursor: "c1" }),
      () => json(200, { data: [{ id: "e2" }], next_cursor: "c2" }),
      () => json(200, { data: [{ id: "e3" }], next_cursor: null }),
    ]);
    const lc = new LedgerCore({ apiKey: KEY, baseUrl: "http://api.test", fetch: fetchMock });
    const page = await lc.accounts.entries("a1", { asset: "USD", limit: 1 });
    expect(page.next_cursor).toBe("c1");
    expect(calls[1]!.url).toBe("http://api.test/v1/accounts/a1/entries?asset=USD&limit=1");
    const ids: string[] = [];
    for await (const e of lc.accounts.entriesAll("a1", { asset: "USD", limit: 1 })) ids.push(e.id);
    expect(ids).toEqual(["e2", "e3"]);
    expect(calls[2]!.url).toBe("http://api.test/v1/accounts/a1/entries?asset=USD&limit=1");
    expect(calls[3]!.url).toBe("http://api.test/v1/accounts/a1/entries?asset=USD&limit=1&cursor=c2");
  });
});

describe("fxQuotes", () => {
  it("create posts the quote as is and get hits the right path", async () => {
    const quote = { id: "q1", base_asset: "USD", quote_asset: "EUR", rate: "0.9213" };
    const { fetchMock, calls } = makeFetch([
      () => tokenResponse(),
      () => json(201, quote),
      () => json(200, quote),
    ]);
    const lc = new LedgerCore({ apiKey: KEY, baseUrl: "http://api.test", fetch: fetchMock });
    const params = {
      base_asset: "USD",
      quote_asset: "EUR",
      rate: "0.9213",
      source: "desk",
      expires_at: "2026-10-19T12:05:00Z",
    };
    const created = await lc.fxQuotes.create(params);
    await lc.fxQuotes.get("q1");
    expect(created.rate).toBe("0.9213");
    expect(calls[1]!.method).toBe("POST");
    expect(calls[1]!.url).toBe("http://api.test/v1/fx-quotes");
    expect(calls[1]!.body).toEqual(params);
    expect(calls[2]!.url).toBe("http://api.test/v1/fx-quotes/q1");
  });
});

describe("postingGroups", () => {
  it("create auto-generates the idempotency key and keeps a given one", async () => {
    const group = { id: "g1", fx: null, transactions: [{ id: "t1", posting_group_id: "g1" }] };
    const { fetchMock, calls } = makeFetch([
      () => tokenResponse(),
      () => json(201, group),
      () => json(200, group),
    ]);
    const lc = new LedgerCore({ apiKey: KEY, baseUrl: "http://api.test", fetch: fetchMock });
    const member = (asset: string) => ({
      postings: [
        { account_id: "a1", direction: "DEBIT" as const, amount: { asset, amount: "100" } },
        { account_id: "a2", direction: "CREDIT" as const, amount: { asset, amount: "100" } },
      ],
    });
    const params = {
      ledger_id: "l1",
      fx: { quote_id: "q1", account_id: "fx1" },
      transactions: [member("USD"), member("EUR")],
    };
    const created = await lc.postingGroups.create(params);
    await lc.postingGroups.create({ ...params, idempotencyKey: "fx-1" });
    expect(created.transactions[0]!.posting_group_id).toBe("g1");
    expect(calls[1]!.method).toBe("POST");
    expect(calls[1]!.url).toBe("http://api.test/v1/posting-groups");
    expect((calls[1]!.body as { idempotency_key: string }).idempotency_key).toMatch(UUID_V4);
    expect(calls[1]!.body).toMatchObject(params);
    expect((calls[2]!.body as { idempotency_key: string }).idempotency_key).toBe("fx-1");
  });

  it("get hits the right path", async () => {
    const { fetchMock, calls } = makeFetch([() => tokenResponse(), () => json(200, { id: "g1" })]);
    const lc = new LedgerCore({ apiKey: KEY, baseUrl: "http://api.test", fetch: fetchMock });
    await lc.postingGroups.get("g1");
    expect(calls[1]!.url).toBe("http://api.test/v1/posting-groups/g1");
  });
});

describe("postingRules", () => {
  it("create posts the rule as is, list sends the filters and get hits the right path", async () => {
    const rule = { id: "r1", event_type: "card.settled", version: 1, rule_hash: "ab" };
    const { fetchMock, calls } = makeFetch([
      () => tokenResponse(),
      () => json(201, rule),
      () => json(200, { data: [rule], next_cursor: null }),
      () => json(200, rule),
    ]);
    const lc = new LedgerCore({ apiKey: KEY, baseUrl: "http://api.test", fetch: fetchMock });
    const params = {
      ledger_id: "l1",
      event_type: "card.settled",
      lines: [
        { account: "clearing", direction: "DEBIT" as const, amount: "gross" },
        { account: "wallet", direction: "CREDIT" as const, amount: "gross" },
      ],
    };
    const created = await lc.postingRules.create(params);
    const page = await lc.postingRules.list({ ledgerId: "l1", eventType: "card.settled", limit: 10 });
    await lc.postingRules.get("r1");
    expect(created.version).toBe(1);
    expect(page.data).toHaveLength(1);
    expect(calls[1]!.method).toBe("POST");
    expect(calls[1]!.url).toBe("http://api.test/v1/posting-rules");
    expect(calls[1]!.body).toEqual(params);
    expect(calls[2]!.url).toBe("http://api.test/v1/posting-rules?ledger_id=l1&event_type=card.settled&limit=10");
    expect(calls[3]!.url).toBe("http://api.test/v1/posting-rules/r1");
  });
});

describe("postingEvents", () => {
  it("create auto-generates the idempotency key and keeps a given one", async () => {
    const event = { id: "e1", rule_version: 1, transaction: { id: "t1", posting_rule_id: "r1" } };
    const { fetchMock, calls } = makeFetch([
      () => tokenResponse(),
      () => json(201, event),
      () => json(200, event),
    ]);
    const lc = new LedgerCore({ apiKey: KEY, baseUrl: "http://api.test", fetch: fetchMock });
    const params = {
      ledger_id: "l1",
      event_type: "card.settled",
      asset: "USD",
      amounts: { gross: "10000" },
      accounts: { clearing: "a1", wallet: "a2" },
    };
    const created = await lc.postingEvents.create(params);
    await lc.postingEvents.create({ ...params, idempotencyKey: "settle-1" });
    expect(created.transaction.posting_rule_id).toBe("r1");
    expect(calls[1]!.method).toBe("POST");
    expect(calls[1]!.url).toBe("http://api.test/v1/posting-events");
    expect((calls[1]!.body as { idempotency_key: string }).idempotency_key).toMatch(UUID_V4);
    expect(calls[1]!.body).toMatchObject(params);
    expect((calls[2]!.body as { idempotency_key: string }).idempotency_key).toBe("settle-1");
  });

  it("get hits the right path", async () => {
    const { fetchMock, calls } = makeFetch([() => tokenResponse(), () => json(200, { id: "e1" })]);
    const lc = new LedgerCore({ apiKey: KEY, baseUrl: "http://api.test", fetch: fetchMock });
    await lc.postingEvents.get("e1");
    expect(calls[1]!.url).toBe("http://api.test/v1/posting-events/e1");
  });
});

describe("ledgerTransfers", () => {
  it("create auto-generates the idempotency key and keeps a given one", async () => {
    const transfer = {
      id: "x1",
      source: { ledger_id: "l1", due_account_id: "d1", transaction: { id: "t1", transfer_id: "x1" } },
      target: { ledger_id: "l2", due_account_id: "d2", transaction: { id: "t2", transfer_id: "x1" } },
    };
    const { fetchMock, calls } = makeFetch([
      () => tokenResponse(),
      () => json(201, transfer),
      () => json(200, transfer),
    ]);
    const lc = new LedgerCore({ apiKey: KEY, baseUrl: "http://api.test", fetch: fetchMock });
    const side = (ledger_id: string, due_account_id: string) => ({
      ledger_id,
      due_account_id,
      postings: [
        { account_id: "a1", direction: "DEBIT" as const, amount: { asset: "USD", amount: "100" } },
        { account_id: due_account_id, direction: "CREDIT" as const, amount: { asset: "USD", amount: "100" } },
      ],
    });
    const params = { source: side("l1", "d1"), target: side("l2", "d2") };
    const created = await lc.ledgerTransfers.create(params);
    await lc.ledgerTransfers.create({ ...params, idempotencyKey: "xfer-1" });
    expect(created.source.transaction.transfer_id).toBe("x1");
    expect(calls[1]!.method).toBe("POST");
    expect(calls[1]!.url).toBe("http://api.test/v1/ledger-transfers");
    expect((calls[1]!.body as { idempotency_key: string }).idempotency_key).toMatch(UUID_V4);
    expect(calls[1]!.body).toMatchObject(params);
    expect((calls[2]!.body as { idempotency_key: string }).idempotency_key).toBe("xfer-1");
  });

  it("create forwards fx to price a conversion", async () => {
    const { fetchMock, calls } = makeFetch([() => tokenResponse(), () => json(201, { id: "x1" })]);
    const lc = new LedgerCore({ apiKey: KEY, baseUrl: "http://api.test", fetch: fetchMock });
    const side = { ledger_id: "l1", due_account_id: "d1", postings: [] };
    await lc.ledgerTransfers.create({ source: side, target: { ...side, ledger_id: "l2" }, fx: { quote_id: "q1", account_id: "c1" } });
    expect((calls[1]!.body as { fx: unknown }).fx).toEqual({ quote_id: "q1", account_id: "c1" });
  });

  it("get hits the right path", async () => {
    const { fetchMock, calls } = makeFetch([() => tokenResponse(), () => json(200, { id: "x1" })]);
    const lc = new LedgerCore({ apiKey: KEY, baseUrl: "http://api.test", fetch: fetchMock });
    await lc.ledgerTransfers.get("x1");
    expect(calls[1]!.url).toBe("http://api.test/v1/ledger-transfers/x1");
  });
});

// ---- API credentials: signed requests (ADR-023) ----------------------------

const AK = "ak_sandbox_TESTVECTORKEY00001";
// Fake secret from contracts/test-vectors/request-signatures.json.
const SECRET = "as_sandbox_TESTVECTORSECRETNOTREALxxxxxxxxxxxxxxxxxxxx";
const NOW_MS = 1_700_000_000_000;

interface Raw {
  url: string;
  method: string;
  headers: Record<string, string>;
  body: string | undefined;
}

/** Records the exact bytes sent; answers every request with `respond`. */
function rawFetch(respond: (n: number) => Response = () => json(200, { data: [] })) {
  const calls: Raw[] = [];
  const fetchMock = (async (input: RequestInfo | URL, init?: RequestInit) => {
    calls.push({
      url: String(input),
      method: init?.method ?? "GET",
      headers: { ...(init?.headers as Record<string, string>) },
      body: init?.body as string | undefined,
    });
    return respond(calls.length);
  }) as typeof fetch;
  return { fetchMock, calls };
}

/** Rebuilds the canonical string from what was actually sent, by hand. */
function canonicalOf(call: Raw): string {
  const u = new URL(call.url);
  const sorted = u.search
    .slice(1)
    .split("&")
    .filter(Boolean)
    .map((p) => p.split("=").map((s) => decodeURIComponent(s.replace(/\+/g, " "))) as [string, string])
    .sort((a, b) => (a[0] === b[0] ? (a[1] < b[1] ? -1 : 1) : a[0] < b[0] ? -1 : 1))
    .map(([k, v]) => `${encodeURIComponent(k)}=${encodeURIComponent(v)}`)
    .join("&");
  return [
    "LC1-HMAC-SHA256",
    call.method,
    u.host.toLowerCase(),
    u.pathname,
    sorted,
    call.headers["X-Api-Key"],
    call.headers["X-Timestamp"],
    call.headers["X-Nonce"],
    call.headers["Idempotency-Key"] ?? "",
    createHash("sha256").update(call.body ?? "").digest("hex"),
  ].join("\n");
}

const hmac = (canonical: string) => createHmac("sha256", SECRET).update(canonical).digest("hex");

describe("signing mode (apiKey + apiSecret)", () => {
  it("signs a GET with a query and sends no Authorization or token exchange", async () => {
    const { fetchMock, calls } = rawFetch();
    const lc = new LedgerCore({ apiKey: AK, apiSecret: SECRET, baseUrl: "http://api.test", fetch: fetchMock, now: () => NOW_MS });
    await lc.transactions.list({ ledgerId: "l1", status: "posted", limit: 10 });
    expect(calls).toHaveLength(1);
    const c = calls[0]!;
    expect(c.url).toBe("http://api.test/v1/transactions?ledger_id=l1&status=posted&limit=10");
    expect(c.headers.Authorization).toBeUndefined();
    expect(c.headers["X-Api-Key"]).toBe(AK);
    expect(c.headers["X-Timestamp"]).toBe("1700000000");
    expect(c.headers["X-Nonce"]).toMatch(/^[A-Za-z0-9_-]{16,64}$/);
    const canonical = canonicalOf(c);
    expect(canonical).toBe(
      `LC1-HMAC-SHA256\nGET\napi.test\n/v1/transactions\nledger_id=l1&limit=10&status=posted\n${AK}\n1700000000\n${c.headers["X-Nonce"]}\n\n${createHash("sha256").update("").digest("hex")}`,
    );
    expect(c.headers["X-Signature"]).toBe(hmac(canonical));
  });

  it("signs the exact JSON body and the Idempotency-Key header of a POST", async () => {
    const { fetchMock, calls } = rawFetch(() => json(201, { id: "t1" }));
    const lc = new LedgerCore({ apiKey: AK, apiSecret: SECRET, baseUrl: "https://API.Test:8443/", fetch: fetchMock, now: () => NOW_MS + 999 });
    await lc.transactions.create({ ledger_id: "l1", description: "Cuentas ñandú — 日本", postings: [], idempotencyKey: "dep-1" });
    // The internal path that also sets the Idempotency-Key header.
    await (lc as unknown as { request: (p: string, o: object) => Promise<unknown> }).request("/v1/holds", {
      method: "POST",
      body: { a: 1 },
      idempotencyKey: "hdr-1",
    });
    const [post, hdr] = calls as [Raw, Raw];
    expect(post.url).toBe("https://api.test:8443/v1/transactions");
    expect(post.body).toContain("Cuentas ñandú — 日本");
    expect(post.headers["X-Timestamp"]).toBe("1700000000");
    expect(post.headers["X-Signature"]).toBe(hmac(canonicalOf(post)));
    expect(hdr.headers["Idempotency-Key"]).toBe("hdr-1");
    expect(canonicalOf(hdr).split("\n")[8]).toBe("hdr-1");
    expect(hdr.headers["X-Signature"]).toBe(hmac(canonicalOf(hdr)));
  });

  it("uses a fresh nonce and timestamp on every attempt", async () => {
    let now = NOW_MS;
    const { fetchMock, calls } = rawFetch();
    const lc = new LedgerCore({ apiKey: AK, apiSecret: SECRET, baseUrl: "http://api.test", fetch: fetchMock, now: () => now });
    await lc.ledgers.list();
    now += 2000;
    await lc.ledgers.list();
    expect(calls[0]!.headers["X-Nonce"]).not.toBe(calls[1]!.headers["X-Nonce"]);
    expect(calls[0]!.headers["X-Timestamp"]).toBe("1700000000");
    expect(calls[1]!.headers["X-Timestamp"]).toBe("1700000002");
    expect(calls[0]!.headers["X-Signature"]).not.toBe(calls[1]!.headers["X-Signature"]);
  });

  it("does not retry a 401 and surfaces the typed error", async () => {
    const { fetchMock, calls } = rawFetch(() =>
      json(401, { error: { code: "timestamp_skew", message: "clock off", request_id: "r9" } }),
    );
    const lc = new LedgerCore({ apiKey: AK, apiSecret: SECRET, baseUrl: "http://api.test", fetch: fetchMock });
    const err = await lc.ledgers.list().catch((e: unknown) => e);
    expect(err).toBeInstanceOf(AuthenticationError);
    expect(err).toMatchObject({ status: 401, code: "timestamp_skew", requestId: "r9" });
    expect(calls).toHaveLength(1);
  });

  it("environment_mismatch is a 403 LedgerCoreError", async () => {
    const { fetchMock } = rawFetch(() =>
      json(403, { error: { code: "environment_mismatch", message: "sandbox key on live", request_id: "r8" } }),
    );
    const lc = new LedgerCore({ apiKey: AK, apiSecret: SECRET, baseUrl: "http://api.test", fetch: fetchMock });
    const err = await lc.ledgers.list().catch((e: unknown) => e);
    expect(err).toBeInstanceOf(LedgerCoreError);
    expect(err).not.toBeInstanceOf(AuthenticationError);
    expect(err).toMatchObject({ status: 403, code: "environment_mismatch" });
  });

  it("ip_not_allowed is a 403 LedgerCoreError", async () => {
    const { fetchMock } = rawFetch(() =>
      json(403, { error: { code: "ip_not_allowed", message: "this credential may not be used from 198.51.100.9", request_id: "r10" } }),
    );
    const lc = new LedgerCore({ apiKey: AK, apiSecret: SECRET, baseUrl: "http://api.test", fetch: fetchMock });
    const err = await lc.ledgers.list().catch((e: unknown) => e);
    expect(err).toBeInstanceOf(LedgerCoreError);
    expect(err).not.toBeInstanceOf(AuthenticationError);
    expect(err).toMatchObject({ status: 403, code: "ip_not_allowed", requestId: "r10" });
  });

  it("never exposes the secret in errors, strings or serialization", async () => {
    const { fetchMock } = rawFetch(() =>
      json(401, { error: { code: "signature_invalid", message: "bad signature", request_id: "r7" } }),
    );
    const lc = new LedgerCore({ apiKey: AK, apiSecret: SECRET, baseUrl: "http://api.test", fetch: fetchMock });
    const err = (await lc.ledgers.list().catch((e: unknown) => e)) as Error;
    for (const text of [err.message, String(err), JSON.stringify(err), JSON.stringify(lc), inspect(lc, { depth: 5 })]) {
      expect(text).not.toContain(SECRET);
    }
    const down = new LedgerCore({
      apiKey: AK,
      apiSecret: SECRET,
      baseUrl: "http://api.test",
      fetch: (async () => {
        throw new Error("down");
      }) as typeof fetch,
    });
    const connErr = (await down.ledgers.list().catch((e: unknown) => e)) as Error;
    expect(`${connErr.message} ${String(connErr)}`).not.toContain(SECRET);
  });
});

describe("constructor credential checks", () => {
  const message = (opts: ConstructorParameters<typeof LedgerCore>[0]) => {
    try {
      new LedgerCore(opts);
    } catch (e) {
      expect(e).toBeInstanceOf(TypeError);
      return (e as Error).message;
    }
    throw new Error("expected the constructor to throw");
  };

  it("rejects a secret without an ak_ key", () => {
    expect(message({ apiKey: "lk_sandbox_x", apiSecret: SECRET })).not.toContain(SECRET);
  });

  it("rejects an ak_ key without its secret", () => {
    expect(message({ apiKey: AK })).toMatch(/apiSecret/);
    expect(message({ apiKey: AK, apiSecret: "" })).toMatch(/apiSecret/);
  });
});

describe("legacy lk_ keys", () => {
  it("still exchange a token, and warn exactly once per client", async () => {
    const warn = vi.spyOn(console, "warn").mockImplementation(() => {});
    const { fetchMock, calls } = makeFetch([
      () => tokenResponse("jwt-1"),
      () => json(200, { data: [] }),
      () => json(200, { data: [] }),
    ]);
    const lc = new LedgerCore({ apiKey: KEY, baseUrl: "http://api.test", fetch: fetchMock });
    await lc.ledgers.list();
    await lc.ledgers.list();
    expect(calls[1]!.headers.Authorization).toBe("Bearer jwt-1");
    expect(calls[1]!.headers["X-Signature"]).toBeUndefined();
    expect(warn).toHaveBeenCalledTimes(1);
    expect(String(warn.mock.calls[0]![0])).toMatch(/2027-02-01/);
  });

  it("does not warn in signing mode", () => {
    const warn = vi.spyOn(console, "warn").mockImplementation(() => {});
    new LedgerCore({ apiKey: AK, apiSecret: SECRET });
    expect(warn).not.toHaveBeenCalled();
  });
});

describe("movements", () => {
  const movement = { id: "m1", ledger_id: "l1", type: "remittance", reference: "order-1", status: "open", fx_quote_id: null, closed_at: null, metadata: {} };

  it("open auto-generates the idempotency key and keeps a given one (200 on replay)", async () => {
    const { fetchMock, calls } = makeFetch([
      () => tokenResponse(),
      () => json(201, movement),
      () => json(200, movement, { "X-Idempotent-Replay": "true" }),
    ]);
    const lc = new LedgerCore({ apiKey: KEY, baseUrl: "http://api.test", fetch: fetchMock });
    const params = { ledger_id: "l1", type: "remittance", reference: "order-1", metadata: { corridor: "US-MX" } };
    const opened = await lc.movements.open(params);
    const replayed = await lc.movements.open({ ...params, idempotencyKey: "order-1:open" });
    expect(opened.status).toBe("open");
    expect(replayed.id).toBe("m1");
    expect(calls[1]!.method).toBe("POST");
    expect(calls[1]!.url).toBe("http://api.test/v1/movements");
    expect((calls[1]!.body as { idempotency_key: string }).idempotency_key).toMatch(UUID_V4);
    expect(calls[1]!.body).toMatchObject(params);
    expect((calls[2]!.body as { idempotency_key: string }).idempotency_key).toBe("order-1:open");
  });

  it("close posts the outcome", async () => {
    const closed = { ...movement, status: "failed", transit_residual: [{ asset: "USD", amount: "400" }] };
    const { fetchMock, calls } = makeFetch([() => tokenResponse(), () => json(200, closed)]);
    const lc = new LedgerCore({ apiKey: KEY, baseUrl: "http://api.test", fetch: fetchMock });
    const got = await lc.movements.close("m1", "failed");
    expect(got.transit_residual).toEqual([{ asset: "USD", amount: "400" }]);
    expect(calls[1]!.method).toBe("POST");
    expect(calls[1]!.url).toBe("http://api.test/v1/movements/m1/close");
    expect(calls[1]!.body).toEqual({ outcome: "failed" });
  });

  it("get hits the right path", async () => {
    const { fetchMock, calls } = makeFetch([() => tokenResponse(), () => json(200, movement)]);
    const lc = new LedgerCore({ apiKey: KEY, baseUrl: "http://api.test", fetch: fetchMock });
    expect((await lc.movements.get("m1")).id).toBe("m1");
    expect(calls[1]!.method).toBe("GET");
    expect(calls[1]!.url).toBe("http://api.test/v1/movements/m1");
  });

  it("list turns the filters into query parameters", async () => {
    const { fetchMock, calls } = makeFetch([
      () => tokenResponse(),
      () => json(200, { data: [movement], next_cursor: null }),
      () => json(200, { data: [], next_cursor: null }),
    ]);
    const lc = new LedgerCore({ apiKey: KEY, baseUrl: "http://api.test", fetch: fetchMock });
    expect((await lc.movements.list({
      ledgerId: "l1",
      status: "open",
      type: "remittance",
      reference: "order-1",
      openedBefore: "2026-10-21T00:00:00Z",
      openedAfter: "2026-10-01T00:00:00Z",
      limit: 10,
      cursor: "c1",
    })).data[0]!.id).toBe("m1");
    const url = new URL(calls[1]!.url);
    expect(url.pathname).toBe("/v1/movements");
    expect(Object.fromEntries(url.searchParams)).toEqual({
      ledger_id: "l1",
      status: "open",
      type: "remittance",
      reference: "order-1",
      opened_before: "2026-10-21T00:00:00Z",
      opened_after: "2026-10-01T00:00:00Z",
      limit: "10",
      cursor: "c1",
    });
    await lc.movements.list();
    expect(calls[2]!.url).toBe("http://api.test/v1/movements");
  });

  it("listAll follows next_cursor", async () => {
    const { fetchMock, calls } = makeFetch([
      () => tokenResponse(),
      () => json(200, { data: [{ id: "m1" }], next_cursor: "c1" }),
      () => json(200, { data: [{ id: "m2" }], next_cursor: null }),
    ]);
    const lc = new LedgerCore({ apiKey: KEY, baseUrl: "http://api.test", fetch: fetchMock });
    const ids: string[] = [];
    for await (const m of lc.movements.listAll({ status: "open" })) ids.push(m.id);
    expect(ids).toEqual(["m1", "m2"]);
    expect(calls[1]!.url).toBe("http://api.test/v1/movements?status=open");
    expect(calls[2]!.url).toBe("http://api.test/v1/movements?status=open&cursor=c1");
  });
});

describe("transit accounts", () => {
  it("accounts.create sends transit as given", async () => {
    const { fetchMock, calls } = makeFetch([() => tokenResponse(), () => json(201, { id: "a1", transit: true })]);
    const lc = new LedgerCore({ apiKey: KEY, baseUrl: "http://api.test", fetch: fetchMock });
    const account = await lc.accounts.create({ ledger_id: "l1", name: "transit", type: "asset", normal_balance: "DEBIT", transit: true });
    expect(account.transit).toBe(true);
    expect(calls[1]!.body).toMatchObject({ transit: true });
  });
});
