// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: MIT

/** Typed errors raised by the SDK. */

/**
 * Stable machine-readable error codes answered by the API
 * (`{"error":{"code","message","request_id"}}`).
 */
export const ERROR_CODES = [
  "validation_failed",
  "invalid_cursor",
  "unauthorized",
  "forbidden",
  "signature_missing",
  "signature_invalid",
  "timestamp_skew",
  "nonce_reused",
  "credential_expired",
  "credential_revoked",
  "environment_mismatch",
  "ip_not_allowed",
  "legacy_credential_retired",
  "not_found",
  "conflict",
  "idempotency_conflict",
  "unbalanced_transaction",
  "insufficient_funds",
  "account_inactive",
  "account_not_postable",
  "parent_account_has_activity",
  "period_closed",
  "fx_quote_expired",
  "fx_rate_mismatch",
  "fx_quote_required",
  "transfer_unbalanced",
  "approval_required",
  "self_approval",
  "request_hash_mismatch",
  "hold_expired",
  "movement_stage_invalid",
  "movement_closed",
  "movement_required",
  "movement_transit_overdrawn",
  "metadata_not_scalar",
  "metadata_too_large",
  "metadata_pii_detected",
  "metadata_key_not_allowed",
  "rate_limited",
  "service_unavailable",
  "internal",
] as const;

export type ErrorCode = (typeof ERROR_CODES)[number];

/**
 * An error answered by the LedgerCore API (any non-2xx response).
 * `code` is the stable snake_case machine code from the error envelope
 * (see ERROR_CODES); `requestId` comes from `error.request_id` (also in
 * the X-Request-Id header).
 */
export class LedgerCoreError extends Error {
  readonly status: number;
  readonly code: string;
  readonly requestId: string | null;

  constructor(options: {
    status: number;
    code: string;
    message: string;
    requestId?: string | null;
  }) {
    super(options.message);
    this.name = "LedgerCoreError";
    this.status = options.status;
    this.code = options.code;
    this.requestId = options.requestId ?? null;
  }
}

/**
 * Any 401: the API key was rejected during token exchange, or a signed request
 * failed authentication (signature_missing, signature_invalid, timestamp_skew,
 * nonce_reused, credential_expired, credential_revoked, legacy_credential_retired).
 * environment_mismatch and ip_not_allowed (the credential has an IP allow-list and
 * this request came from outside it) are 403s and stay plain LedgerCoreErrors.
 */
export class AuthenticationError extends LedgerCoreError {
  constructor(options: { status: number; code: string; message: string; requestId?: string | null }) {
    super(options);
    this.name = "AuthenticationError";
  }
}

/** The API could not be reached (network failure or timeout). */
export class ConnectionError extends Error {
  readonly cause?: unknown;
  constructor(message: string, cause?: unknown) {
    super(message);
    this.name = "ConnectionError";
    this.cause = cause;
  }
}
