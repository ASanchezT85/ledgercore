// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: MIT

import { AuthenticationError, ConnectionError, LedgerCoreError } from "./errors.js";
import { bodySha256, canonicalRequest, newNonce, signRequest } from "./request-signature.js";
import { verifySignature, type VerifySignatureOptions } from "./webhook-signature.js";
import type {
  Account,
  AccountCreateParams,
  AccountEntry,
  AccountFreezeParams,
  AccountUnfreezeParams,
  AccountUpdateParams,
  AccountType,
  AdjustmentRequest,
  AdjustmentRequestCreateParams,
  AdjustmentStatus,
  Balance,
  Coverage,
  CoverageSnapshot,
  FXQuote,
  FXQuoteCreateParams,
  Hold,
  HoldCaptureParams,
  HoldCreateParams,
  HoldReleaseParams,
  Ledger,
  LedgerCreateParams,
  LedgerTransfer,
  LedgerTransferCreateParams,
  ListMovementsParams,
  MetadataInput,
  MetadataPolicy,
  Movement,
  MovementOutcome,
  MovementRef,
  OpenMovementParams,
  Page,
  Period,
  PeriodCreateParams,
  PeriodStatus,
  PostingEvent,
  PostingEventCreateParams,
  PostingGroup,
  PostingGroupCreateParams,
  PostingRule,
  PostingRuleCreateParams,
  ProviderPositions,
  RotatedSecret,
  Statement,
  Transaction,
  TransactionCreateParams,
  TransactionStatus,
  TrialBalance,
  WebhookDelivery,
  WebhookDeliveryStatus,
  WebhookSubscription,
  WebhookSubscriptionCreateParams,
  WebhookSubscriptionUpdateParams,
  WebhookSubscriptionWithSecret,
} from "./types.js";

export interface LedgerCoreOptions {
  /**
   * API credential key id (ak_sandbox_... / ak_live_...), used together with
   * `apiSecret`. A legacy lk_ key (no secret) still works until 2027-02-01.
   */
  apiKey: string;
  /**
   * API credential secret (as_sandbox_... / as_live_...), shown once when the
   * credential is created. It never leaves the process: every request is
   * signed with it (ADR-023).
   */
  apiSecret?: string;
  /** Clock in epoch milliseconds. Defaults to Date.now; inject one for deterministic tests. */
  now?: () => number;
  /** API gateway base URL. Defaults to http://localhost:8080 (local stack). */
  baseUrl?: string;
  /** Per-request timeout in milliseconds. Default 10 000. */
  timeoutMs?: number;
  /** Custom fetch (for tests / non-standard runtimes). Defaults to globalThis.fetch. */
  fetch?: typeof fetch;
}

interface RequestOptions {
  method?: "GET" | "POST" | "PUT" | "PATCH" | "DELETE";
  query?: Record<string, string | number | undefined>;
  body?: unknown;
  /** Sent as the Idempotency-Key header (and signed with the request). */
  idempotencyKey?: string;
  /** Set on 401 retry to force a fresh token exchange (legacy lk_ keys only). */
  freshToken?: boolean;
}

const DEFAULT_BASE_URL = "http://localhost:8080";

/** Renew the JWT when it has less than this many ms of validity left. */
const REFRESH_SKEW_MS = 60_000;

function uuid(): string {
  if (typeof crypto.randomUUID === "function") return crypto.randomUUID();
  // Fallback RFC 4122 v4 for runtimes without randomUUID (e.g. non-secure contexts).
  const bytes = new Uint8Array(16);
  crypto.getRandomValues(bytes);
  bytes[6] = (bytes[6]! & 0x0f) | 0x40;
  bytes[8] = (bytes[8]! & 0x3f) | 0x80;
  const hex = [...bytes].map((b) => b.toString(16).padStart(2, "0")).join("");
  return `${hex.slice(0, 8)}-${hex.slice(8, 12)}-${hex.slice(12, 16)}-${hex.slice(16, 20)}-${hex.slice(20)}`;
}

/**
 * LedgerCore API client.
 *
 *   const lc = new LedgerCore({ apiKey: "lk_sandbox_..." });
 *   const ledger = await lc.ledgers.create({ name: "main" });
 *
 * Authentication is handled internally. With `{ apiKey: "ak_...", apiSecret:
 * "as_..." }` every request is signed (HMAC-SHA256, ADR-023) and no token is
 * exchanged. With a legacy `lk_` key the key is exchanged for a short-lived
 * (15 min) JWT on first use, cached, renewed before expiry and re-exchanged
 * once on an unexpected 401; that mode stops working on 2027-02-01.
 */
export class LedgerCore {
  private readonly apiKey: string;
  // A #private field: it is not enumerable, so it cannot leak through
  // JSON.stringify, console.log or util.inspect of the client.
  readonly #apiSecret: string | undefined;
  private readonly baseUrl: string;
  private readonly timeoutMs: number;
  private readonly fetchImpl: typeof fetch;
  private readonly now: () => number;

  private token: string | null = null;
  private tokenExpiresAt = 0; // epoch ms
  private tokenExchange: Promise<string> | null = null;

  constructor(options: LedgerCoreOptions) {
    if (!options.apiKey) throw new TypeError("apiKey is required");
    const signing = options.apiKey.startsWith("ak_");
    if (options.apiSecret && !signing) {
      throw new TypeError("apiSecret goes with an ak_ API credential key; an lk_ key has no secret");
    }
    if (signing && !options.apiSecret) {
      throw new TypeError("an ak_ API credential key needs its apiSecret");
    }
    this.apiKey = options.apiKey;
    this.#apiSecret = options.apiSecret || undefined;
    this.baseUrl = (options.baseUrl ?? DEFAULT_BASE_URL).replace(/\/+$/, "");
    this.timeoutMs = options.timeoutMs ?? 10_000;
    this.fetchImpl = options.fetch ?? fetch;
    this.now = options.now ?? (() => Date.now());
    if (!signing) {
      console.warn(
        "[ledgercore] lk_ API keys are deprecated and stop working on 2027-02-01. " +
          "Create an API credential (key + secret) and pass apiKey and apiSecret instead.",
      );
    }
  }

  // ---- Auth ---------------------------------------------------------------

  private async getToken(fresh = false): Promise<string> {
    if (!fresh && this.token && this.now() < this.tokenExpiresAt - REFRESH_SKEW_MS) {
      return this.token;
    }
    // Deduplicate concurrent exchanges.
    this.tokenExchange ??= this.exchangeApiKey().finally(() => {
      this.tokenExchange = null;
    });
    return this.tokenExchange;
  }

  private async exchangeApiKey(): Promise<string> {
    const res = await this.rawFetch(`${this.baseUrl}/v1/auth/token`, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ api_key: this.apiKey }),
    });
    if (!res.ok) throw await this.toError(res);
    const body = (await res.json()) as { access_token: string; expires_in: number };
    this.token = body.access_token;
    this.tokenExpiresAt = this.now() + body.expires_in * 1000;
    return this.token;
  }

  // ---- Transport ----------------------------------------------------------

  private async rawFetch(url: string, init: RequestInit): Promise<Response> {
    try {
      return await this.fetchImpl(url, {
        ...init,
        signal: AbortSignal.timeout(this.timeoutMs),
      });
    } catch (cause) {
      throw new ConnectionError(`could not reach LedgerCore at ${this.baseUrl}`, cause);
    }
  }

  private async toError(res: Response): Promise<LedgerCoreError> {
    let code = `http_${res.status}`;
    let message = `HTTP ${res.status}`;
    let requestId: string | null = null;
    try {
      const body = (await res.json()) as {
        error?: { code?: string; message?: string; request_id?: string };
      };
      if (body.error?.code) code = body.error.code;
      if (body.error?.message) message = body.error.message;
      if (body.error?.request_id) requestId = body.error.request_id;
    } catch {
      /* non-JSON error body */
    }
    const init = { status: res.status, code, message, requestId: requestId ?? res.headers.get("X-Request-Id") };
    return res.status === 401 ? new AuthenticationError(init) : new LedgerCoreError(init);
  }

  /** The four ADR-023 headers for one attempt: fresh timestamp and nonce every time. */
  private signedHeaders(
    method: string,
    url: URL,
    body: string,
    idempotencyKey: string | undefined,
  ): Record<string, string> {
    const timestamp = String(Math.floor(this.now() / 1000));
    const nonce = newNonce();
    const canonical = canonicalRequest({
      method,
      host: url.host,
      path: url.pathname,
      rawQuery: url.search.slice(1),
      idempotencyKey: idempotencyKey ?? "",
      apiKey: this.apiKey,
      timestamp,
      nonce,
      bodySha256: bodySha256(body),
    });
    return {
      "X-Api-Key": this.apiKey,
      "X-Timestamp": timestamp,
      "X-Nonce": nonce,
      "X-Signature": signRequest(this.#apiSecret!, canonical),
    };
  }

  private async request<T>(path: string, options: RequestOptions = {}): Promise<T> {
    const signing = this.#apiSecret !== undefined;
    const token = signing ? null : await this.getToken(options.freshToken ?? false);
    const url = new URL(this.baseUrl + path);
    for (const [key, value] of Object.entries(options.query ?? {})) {
      if (value !== undefined) url.searchParams.set(key, String(value));
    }
    const method = options.method ?? "GET";
    // The exact string that is sent is the string that is hashed.
    const body = options.body !== undefined ? JSON.stringify(options.body) : undefined;
    const headers: Record<string, string> = { Accept: "application/json" };
    if (body !== undefined) headers["Content-Type"] = "application/json";
    if (options.idempotencyKey) headers["Idempotency-Key"] = options.idempotencyKey;
    if (signing) {
      Object.assign(headers, this.signedHeaders(method, url, body ?? "", options.idempotencyKey));
    } else {
      headers.Authorization = `Bearer ${token}`;
    }

    const res = await this.rawFetch(url.toString(), { method, headers, body });

    // Signed requests have no token to refresh: a 401 is final.
    if (res.status === 401 && !signing && !options.freshToken) {
      // The cached token was rejected (revoked key, clock skew...): force a
      // fresh exchange and retry exactly once.
      return this.request<T>(path, { ...options, freshToken: true });
    }
    if (!res.ok) throw await this.toError(res);
    if (res.status === 204) return undefined as T;
    return (await res.json()) as T;
  }

  // ---- Pagination ----------------------------------------------------------

  /**
   * Auto-pagination: walks `{data, next_cursor}` pages until next_cursor is
   * null, yielding each item. Backs every `listAll()` helper.
   */
  private async *paginate<T>(
    fetchPage: (cursor: string | undefined) => Promise<Page<T>>,
  ): AsyncGenerator<T, void, undefined> {
    let cursor: string | undefined;
    do {
      const page = await fetchPage(cursor);
      yield* page.data;
      cursor = page.next_cursor ?? undefined;
    } while (cursor !== undefined);
  }

  // ---- Resources ----------------------------------------------------------

  readonly ledgers = {
    create: (params: LedgerCreateParams): Promise<Ledger> =>
      this.request("/v1/ledgers", { method: "POST", body: params }),
    list: (params: { limit?: number; cursor?: string } = {}): Promise<Page<Ledger>> =>
      this.request("/v1/ledgers", { query: { limit: params.limit, cursor: params.cursor } }),
    get: (id: string): Promise<Ledger> =>
      this.request(`/v1/ledgers/${encodeURIComponent(id)}`),
    /**
     * Replaces the ledger's metadata allowlists; a list left out removes it.
     * Audited; repeating the current policy is a no-op.
     */
    setMetadataPolicy: (id: string, policy: MetadataPolicy): Promise<Ledger> =>
      this.request(`/v1/ledgers/${encodeURIComponent(id)}/metadata-policy`, { method: "PUT", body: policy }),
    /**
     * Turns require_fx_quote on or off: while on, a transaction in more than
     * one asset is refused (fx_quote_required) — convert with a posting group,
     * or a ledger transfer with `fx`. Audited; repeating the value is a no-op.
     */
    setFxPolicy: (id: string, requireFxQuote: boolean): Promise<Ledger> =>
      this.request(`/v1/ledgers/${encodeURIComponent(id)}/fx-policy`, { method: "PUT", body: { require_fx_quote: requireFxQuote } }),
    /**
     * Customer-class assets vs. customer-class liabilities, per asset. With
     * `asOf` (RFC 3339) the report is rebuilt as of that instant, with the
     * fund_class each account had then.
     */
    coverage: (id: string, params: { asOf?: string } = {}): Promise<Coverage> =>
      this.request(`/v1/ledgers/${encodeURIComponent(id)}/coverage`, { query: { as_of: params.asOf } }),
    /**
     * Freezes every account of provider `provider` (custody, receivable,
     * payable) in one transaction; holders' wallets stay active. Same body as
     * `accounts.freeze`. Returns the provider's accounts after the change.
     */
    freezeProvider: (id: string, provider: string, params: AccountFreezeParams): Promise<{ data: Account[] }> =>
      this.request(`/v1/ledgers/${encodeURIComponent(id)}/providers/${encodeURIComponent(provider)}/freeze`, {
        method: "POST",
        body: params,
      }),
    /** Unfreezes every account of the provider in one transaction. */
    unfreezeProvider: (id: string, provider: string, params: AccountUnfreezeParams): Promise<{ data: Account[] }> =>
      this.request(`/v1/ledgers/${encodeURIComponent(id)}/providers/${encodeURIComponent(provider)}/unfreeze`, {
        method: "POST",
        body: params,
      }),
    /** Freezes the coverage report at `asOf` (not in the future) as an immutable, hashed snapshot. */
    createCoverageSnapshot: (id: string, asOf: string): Promise<CoverageSnapshot> =>
      this.request(`/v1/ledgers/${encodeURIComponent(id)}/coverage-snapshots`, { method: "POST", body: { as_of: asOf } }),
    /** A ledger's coverage snapshots, newest first. */
    listCoverageSnapshots: (id: string, params: { limit?: number; cursor?: string } = {}): Promise<Page<CoverageSnapshot>> =>
      this.request(`/v1/ledgers/${encodeURIComponent(id)}/coverage-snapshots`, {
        query: { limit: params.limit, cursor: params.cursor },
      }),
    getCoverageSnapshot: (snapshotId: string): Promise<CoverageSnapshot> =>
      this.request(`/v1/coverage-snapshots/${encodeURIComponent(snapshotId)}`),
    /** Iterates every ledger, following next_cursor automatically. */
    listAll: (params: { limit?: number } = {}): AsyncGenerator<Ledger, void, undefined> =>
      this.paginate((cursor) => this.ledgers.list({ limit: params.limit, cursor })),
  };

  readonly accounts = {
    create: (params: AccountCreateParams): Promise<Account> =>
      this.request("/v1/accounts", { method: "POST", body: params }),
    list: (
      params: { ledgerId?: string; type?: AccountType; limit?: number; cursor?: string } = {},
    ): Promise<Page<Account>> =>
      this.request("/v1/accounts", {
        query: {
          ledger_id: params.ledgerId,
          type: params.type,
          limit: params.limit,
          cursor: params.cursor,
        },
      }),
    get: (id: string): Promise<Account> =>
      this.request(`/v1/accounts/${encodeURIComponent(id)}`),
    /**
     * Freezes, unfreezes or closes the account, or changes its overdraft
     * policy. Repeating a request that is already applied is a no-op.
     */
    update: (id: string, params: AccountUpdateParams): Promise<Account> =>
      this.request(`/v1/accounts/${encodeURIComponent(id)}`, { method: "PATCH", body: params }),
    /**
     * Freezes the account and every account under its path in one database
     * transaction (works on a parent, which `update` refuses). `mode` says
     * which postings stay refused: `debits`, `credits` or `all` (default).
     * Returns the whole subtree after the change; repeating it is a no-op.
     */
    freeze: (id: string, params: AccountFreezeParams): Promise<{ data: Account[] }> =>
      this.request(`/v1/accounts/${encodeURIComponent(id)}/freeze`, { method: "POST", body: params }),
    /** Unfreezes the account and everything under its path in one transaction. */
    unfreeze: (id: string, params: AccountUnfreezeParams): Promise<{ data: Account[] }> =>
      this.request(`/v1/accounts/${encodeURIComponent(id)}/unfreeze`, { method: "POST", body: params }),
    /** Iterates every matching account, following next_cursor automatically. */
    listAll: (
      params: { ledgerId?: string; type?: AccountType; limit?: number } = {},
    ): AsyncGenerator<Account, void, undefined> =>
      this.paginate((cursor) => this.accounts.list({ ...params, cursor })),
    /** For a parent account, `aggregate` is true and the rows sum its subtree. */
    balances: (id: string): Promise<{ data: Balance[]; aggregate: boolean }> =>
      this.request(`/v1/accounts/${encodeURIComponent(id)}/balances`),
    /** Postings that hit the account, newest first; optionally one asset. */
    entries: (
      id: string,
      params: { asset?: string; limit?: number; cursor?: string } = {},
    ): Promise<Page<AccountEntry>> =>
      this.request(`/v1/accounts/${encodeURIComponent(id)}/entries`, {
        query: { asset: params.asset, limit: params.limit, cursor: params.cursor },
      }),
    /** Iterates every entry of the account, following next_cursor automatically. */
    entriesAll: (
      id: string,
      params: { asset?: string; limit?: number } = {},
    ): AsyncGenerator<AccountEntry, void, undefined> =>
      this.paginate((cursor) => this.accounts.entries(id, { ...params, cursor })),
  };

  readonly transactions = {
    /**
     * Creates a balanced transaction. `idempotencyKey` is first-class: pass
     * your own to make retries safe, or let the SDK generate a UUID v4.
     */
    create: (params: TransactionCreateParams): Promise<Transaction> => {
      const { idempotencyKey, ...rest } = params;
      return this.request("/v1/transactions", {
        method: "POST",
        body: { ...rest, idempotency_key: idempotencyKey ?? uuid() },
      });
    },
    list: (
      params: { ledgerId?: string; status?: TransactionStatus; limit?: number; cursor?: string } = {},
    ): Promise<Page<Transaction>> =>
      this.request("/v1/transactions", {
        query: {
          ledger_id: params.ledgerId,
          status: params.status,
          limit: params.limit,
          cursor: params.cursor,
        },
      }),
    get: (id: string): Promise<Transaction> =>
      this.request(`/v1/transactions/${encodeURIComponent(id)}`),
    /** Iterates every matching transaction, following next_cursor automatically. */
    listAll: (
      params: { ledgerId?: string; status?: TransactionStatus; limit?: number } = {},
    ): AsyncGenerator<Transaction, void, undefined> =>
      this.paginate((cursor) => this.transactions.list({ ...params, cursor })),
    post: (id: string): Promise<Transaction> =>
      this.request(`/v1/transactions/${encodeURIComponent(id)}/post`, { method: "POST" }),
    /**
     * Discards a draft (terminal `discarded`): its pending amounts are
     * released and it never enters the journal. Idempotent; a posted or
     * reversed transaction is a 409.
     */
    discard: (id: string): Promise<Transaction> =>
      this.request(`/v1/transactions/${encodeURIComponent(id)}/discard`, { method: "POST" }),
    reverse: (
      id: string,
      params: {
        idempotencyKey?: string;
        reason?: string;
        frozenOverride?: { reason: string };
        metadata?: MetadataInput;
        /** Writes the reversal under a staged movement (it does not inherit the original's). */
        movement?: MovementRef;
      } = {},
    ): Promise<Transaction> =>
      this.request(`/v1/transactions/${encodeURIComponent(id)}/reverse`, {
        method: "POST",
        body: {
          idempotency_key: params.idempotencyKey ?? uuid(),
          reason: params.reason,
          frozen_override: params.frozenOverride,
          metadata: params.metadata,
          movement: params.movement,
        },
      }),
  };

  readonly holds = {
    /**
     * Reserves funds on an account until captured or released.
     * `idempotencyKey` is required by the API: pass your own to make retries
     * safe, or let the SDK generate a UUID v4.
     */
    create: (params: HoldCreateParams): Promise<Hold> => {
      const { idempotencyKey, ...rest } = params;
      return this.request("/v1/holds", {
        method: "POST",
        body: { ...rest, idempotency_key: idempotencyKey ?? uuid() },
      });
    },
    get: (id: string): Promise<Hold> => this.request(`/v1/holds/${encodeURIComponent(id)}`),
    /**
     * Finalizes the hold, fully or partially (the remainder is released).
     * Does not create the transaction: post it and link it via `transaction_id`.
     */
    capture: (id: string, params: HoldCaptureParams = {}): Promise<Hold> =>
      this.request(`/v1/holds/${encodeURIComponent(id)}/capture`, { method: "POST", body: params }),
    /** Frees the reserved funds without moving money. */
    release: (id: string, params: HoldReleaseParams = {}): Promise<Hold> =>
      this.request(`/v1/holds/${encodeURIComponent(id)}/release`, {
        method: "POST",
        ...(params.movement ? { body: params } : {}),
      }),
  };

  readonly periods = {
    /** Appends an `open` period to a ledger; periods are contiguous. */
    create: (params: PeriodCreateParams): Promise<Period> =>
      this.request("/v1/periods", { method: "POST", body: params }),
    list: (params: { ledgerId: string; limit?: number; cursor?: string }): Promise<Page<Period>> =>
      this.request("/v1/periods", {
        query: { ledger_id: params.ledgerId, limit: params.limit, cursor: params.cursor },
      }),
    /** Iterates every period of the ledger, following next_cursor automatically. */
    listAll: (params: { ledgerId: string; limit?: number }): AsyncGenerator<Period, void, undefined> =>
      this.paginate((cursor) => this.periods.list({ ...params, cursor })),
    /**
     * Moves the period forward (open -> soft_closed -> hard_closed). Going
     * back is a 409; repeating the current status is a no-op.
     */
    transition: (id: string, status: PeriodStatus): Promise<Period> =>
      this.request(`/v1/periods/${encodeURIComponent(id)}`, { method: "PATCH", body: { status } }),
  };

  readonly adjustmentRequests = {
    /** Proposes an adjustment (maker). `idempotencyKey` defaults to a UUID v4. */
    create: (params: AdjustmentRequestCreateParams): Promise<AdjustmentRequest> => {
      const { idempotencyKey, ...rest } = params;
      return this.request("/v1/adjustment-requests", {
        method: "POST",
        body: { ...rest, idempotency_key: idempotencyKey ?? uuid() },
      });
    },
    list: (params: {
      ledgerId: string;
      status?: AdjustmentStatus;
      limit?: number;
      cursor?: string;
    }): Promise<Page<AdjustmentRequest>> =>
      this.request("/v1/adjustment-requests", {
        query: {
          ledger_id: params.ledgerId,
          status: params.status,
          limit: params.limit,
          cursor: params.cursor,
        },
      }),
    /** Iterates every matching request, following next_cursor automatically. */
    listAll: (params: {
      ledgerId: string;
      status?: AdjustmentStatus;
      limit?: number;
    }): AsyncGenerator<AdjustmentRequest, void, undefined> =>
      this.paginate((cursor) => this.adjustmentRequests.list({ ...params, cursor })),
    get: (id: string): Promise<AdjustmentRequest> =>
      this.request(`/v1/adjustment-requests/${encodeURIComponent(id)}`),
    /**
     * Records your approval (checker) of the `request_hash` you reviewed. The
     * maker cannot approve; the second approval moves it to `approved`.
     */
    approve: (id: string, requestHash: string): Promise<AdjustmentRequest> =>
      this.request(`/v1/adjustment-requests/${encodeURIComponent(id)}/approve`, {
        method: "POST",
        body: { request_hash: requestHash },
      }),
    /** `pending` -> `rejected`, final. */
    reject: (id: string): Promise<AdjustmentRequest> =>
      this.request(`/v1/adjustment-requests/${encodeURIComponent(id)}/reject`, { method: "POST" }),
    /** `pending` or `approved` -> `cancelled`, final. */
    cancel: (id: string): Promise<AdjustmentRequest> =>
      this.request(`/v1/adjustment-requests/${encodeURIComponent(id)}/cancel`, { method: "POST" }),
    /** Writes the approved request's transaction; repeating returns the same transaction. */
    execute: (id: string): Promise<Transaction> =>
      this.request(`/v1/adjustment-requests/${encodeURIComponent(id)}/execute`, { method: "POST" }),
  };

  readonly fxQuotes = {
    /** Records an immutable rate; not idempotent, every call creates a quote. */
    create: (params: FXQuoteCreateParams): Promise<FXQuote> =>
      this.request("/v1/fx-quotes", { method: "POST", body: params }),
    get: (id: string): Promise<FXQuote> => this.request(`/v1/fx-quotes/${encodeURIComponent(id)}`),
  };

  readonly postingGroups = {
    /**
     * Writes two or more single-asset transactions atomically, optionally
     * priced by an FX quote (`fx`). `idempotencyKey` covers the whole group:
     * pass your own to make retries safe, or let the SDK generate a UUID v4.
     */
    create: (params: PostingGroupCreateParams): Promise<PostingGroup> => {
      const { idempotencyKey, ...rest } = params;
      return this.request("/v1/posting-groups", {
        method: "POST",
        body: { ...rest, idempotency_key: idempotencyKey ?? uuid() },
      });
    },
    get: (id: string): Promise<PostingGroup> =>
      this.request(`/v1/posting-groups/${encodeURIComponent(id)}`),
  };

  readonly postingRules = {
    /** Publishes the next immutable version of the rule for `event_type`; not idempotent. */
    create: (params: PostingRuleCreateParams): Promise<PostingRule> =>
      this.request("/v1/posting-rules", { method: "POST", body: params }),
    /** Versions of a ledger's rules, newest first; `eventType` narrows to one event type. */
    list: (params: {
      ledgerId: string;
      eventType?: string;
      limit?: number;
      cursor?: string;
    }): Promise<Page<PostingRule>> =>
      this.request("/v1/posting-rules", {
        query: {
          ledger_id: params.ledgerId,
          event_type: params.eventType,
          limit: params.limit,
          cursor: params.cursor,
        },
      }),
    get: (id: string): Promise<PostingRule> =>
      this.request(`/v1/posting-rules/${encodeURIComponent(id)}`),
  };

  readonly postingEvents = {
    /**
     * Books a canonical event through its rule into one posted transaction.
     * `idempotencyKey` makes retries safe: pass your own, or let the SDK
     * generate a UUID v4.
     */
    create: (params: PostingEventCreateParams): Promise<PostingEvent> => {
      const { idempotencyKey, ...rest } = params;
      return this.request("/v1/posting-events", {
        method: "POST",
        body: { ...rest, idempotency_key: idempotencyKey ?? uuid() },
      });
    },
    get: (id: string): Promise<PostingEvent> =>
      this.request(`/v1/posting-events/${encodeURIComponent(id)}`),
  };

  readonly ledgerTransfers = {
    /**
     * Moves value between two ledgers as one posted transaction per ledger,
     * atomically; the due accounts must eliminate. `idempotencyKey` covers the
     * whole transfer: pass your own to make retries safe, or let the SDK
     * generate a UUID v4.
     */
    create: (params: LedgerTransferCreateParams): Promise<LedgerTransfer> => {
      const { idempotencyKey, ...rest } = params;
      return this.request("/v1/ledger-transfers", {
        method: "POST",
        body: { ...rest, idempotency_key: idempotencyKey ?? uuid() },
      });
    },
    get: (id: string): Promise<LedgerTransfer> =>
      this.request(`/v1/ledger-transfers/${encodeURIComponent(id)}`),
  };

  readonly movements = {
    /**
     * Opens a staged movement (ADR-019) in status `open`. `idempotencyKey`
     * makes retries safe: the same key and request replays the movement
     * already opened; pass your own, or let the SDK generate a UUID v4.
     */
    open: (params: OpenMovementParams): Promise<Movement> => {
      const { idempotencyKey, ...rest } = params;
      return this.request("/v1/movements", {
        method: "POST",
        body: { ...rest, idempotency_key: idempotencyKey ?? uuid() },
      });
    },
    get: (id: string): Promise<Movement> =>
      this.request(`/v1/movements/${encodeURIComponent(id)}`),
    /**
     * Ends the movement with `outcome`, releasing its active holds and
     * recording any transit left as `transit_residual`. Idempotent by outcome:
     * the same outcome again returns the movement; another is 409
     * `movement_closed`.
     */
    close: (id: string, outcome: MovementOutcome): Promise<Movement> =>
      this.request(`/v1/movements/${encodeURIComponent(id)}/close`, { method: "POST", body: { outcome } }),
    /** The tenant's movements, newest first by `opened_at`; every filter is optional. */
    list: (params: ListMovementsParams = {}): Promise<Page<Movement>> =>
      this.request("/v1/movements", {
        query: {
          ledger_id: params.ledgerId,
          status: params.status,
          type: params.type,
          reference: params.reference,
          opened_before: params.openedBefore,
          opened_after: params.openedAfter,
          limit: params.limit,
          cursor: params.cursor,
        },
      }),
    /** Iterates every matching movement, following next_cursor automatically. */
    listAll: (params: Omit<ListMovementsParams, "cursor"> = {}): AsyncGenerator<Movement, void, undefined> =>
      this.paginate((cursor) => this.movements.list({ ...params, cursor })),
  };

  readonly statements = {
    get: (params: {
      accountId: string;
      from?: string;
      to?: string;
      limit?: number;
      cursor?: string;
    }): Promise<Statement> =>
      this.request("/v1/statements", {
        query: {
          account_id: params.accountId,
          from: params.from,
          to: params.to,
          limit: params.limit,
          cursor: params.cursor,
        },
      }),
  };

  readonly trialBalance = {
    /** With `from`, each row sums only the movements in [from, asOf] (asOf defaults to now). */
    get: (params: { ledgerId: string; asOf?: string; from?: string }): Promise<TrialBalance> =>
      this.request("/v1/trial-balance", {
        query: { ledger_id: params.ledgerId, from: params.from, as_of: params.asOf },
      }),
  };

  readonly providerPositions = {
    /** Without `ledgerId` the positions are consolidated over every ledger of the tenant. */
    get: (params: { ledgerId?: string } = {}): Promise<ProviderPositions> =>
      this.request("/v1/provider-positions", { query: { ledger_id: params.ledgerId } }),
  };

  readonly webhooks = {
    create: (params: WebhookSubscriptionCreateParams): Promise<WebhookSubscriptionWithSecret> =>
      this.request("/v1/webhook-subscriptions", { method: "POST", body: params }),
    list: (params: { limit?: number; cursor?: string } = {}): Promise<Page<WebhookSubscription>> =>
      this.request("/v1/webhook-subscriptions", {
        query: { limit: params.limit, cursor: params.cursor },
      }),
    /** Iterates every subscription, following next_cursor automatically. */
    listAll: (params: { limit?: number } = {}): AsyncGenerator<WebhookSubscription, void, undefined> =>
      this.paginate((cursor) => this.webhooks.list({ limit: params.limit, cursor })),
    get: (id: string): Promise<WebhookSubscription> =>
      this.request(`/v1/webhook-subscriptions/${encodeURIComponent(id)}`),
    update: (id: string, params: WebhookSubscriptionUpdateParams): Promise<WebhookSubscription> =>
      this.request(`/v1/webhook-subscriptions/${encodeURIComponent(id)}`, {
        method: "PATCH",
        body: params,
      }),
    /**
     * Rotates the signing secret. The previous secret keeps verifying until
     * `previous_secret_expires_at` (24h grace): deliveries carry two `v1`
     * entries in that window, and verifySignature accepts either.
     */
    rotateSecret: (id: string): Promise<RotatedSecret> =>
      this.request(`/v1/webhook-subscriptions/${encodeURIComponent(id)}/rotate-secret`, {
        method: "POST",
      }),
    deliveries: {
      list: (
        params: {
          subscriptionId?: string;
          status?: WebhookDeliveryStatus;
          limit?: number;
          cursor?: string;
        } = {},
      ): Promise<Page<WebhookDelivery>> =>
        this.request("/v1/webhook-deliveries", {
          query: {
            subscription_id: params.subscriptionId,
            status: params.status,
            limit: params.limit,
            cursor: params.cursor,
          },
        }),
      /** Iterates every matching delivery, following next_cursor automatically. */
      listAll: (
        params: {
          subscriptionId?: string;
          status?: WebhookDeliveryStatus;
          limit?: number;
        } = {},
      ): AsyncGenerator<WebhookDelivery, void, undefined> =>
        this.paginate((cursor) => this.webhooks.deliveries.list({ ...params, cursor })),
      retry: (id: string): Promise<WebhookDelivery> =>
        this.request(`/v1/webhook-deliveries/${encodeURIComponent(id)}/retry`, {
          method: "POST",
        }),
    },
    /**
     * Verifies an incoming webhook signature (X-LedgerCore-Signature). This
     * is a static helper: it needs no API key and never talks to the network.
     */
    verifySignature: (
      payload: string | Uint8Array,
      header: string | null | undefined,
      secret: string,
      options?: VerifySignatureOptions,
    ): Promise<boolean> => verifySignature(payload, header, secret, options),
  };
}
