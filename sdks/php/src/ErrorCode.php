<?php

// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: MIT

declare(strict_types=1);

namespace LedgerCore;

/**
 * Stable machine-readable error codes answered by the API
 * (`{"error":{"code","message","request_id"}}`).
 */
final class ErrorCode
{
    public const VALIDATION_FAILED = 'validation_failed';
    public const INVALID_CURSOR = 'invalid_cursor';
    public const UNAUTHORIZED = 'unauthorized';
    public const FORBIDDEN = 'forbidden';
    public const NOT_FOUND = 'not_found';
    public const CONFLICT = 'conflict';
    public const IDEMPOTENCY_CONFLICT = 'idempotency_conflict';
    public const UNBALANCED_TRANSACTION = 'unbalanced_transaction';
    public const INSUFFICIENT_FUNDS = 'insufficient_funds';
    public const ACCOUNT_INACTIVE = 'account_inactive';
    public const ACCOUNT_NOT_POSTABLE = 'account_not_postable';
    public const PARENT_ACCOUNT_HAS_ACTIVITY = 'parent_account_has_activity';
    public const PERIOD_CLOSED = 'period_closed';
    public const FX_QUOTE_EXPIRED = 'fx_quote_expired';
    public const FX_RATE_MISMATCH = 'fx_rate_mismatch';
    public const FX_QUOTE_REQUIRED = 'fx_quote_required';
    public const TRANSFER_UNBALANCED = 'transfer_unbalanced';
    public const APPROVAL_REQUIRED = 'approval_required';
    public const SELF_APPROVAL = 'self_approval';
    public const REQUEST_HASH_MISMATCH = 'request_hash_mismatch';
    public const HOLD_EXPIRED = 'hold_expired';
    public const MOVEMENT_STAGE_INVALID = 'movement_stage_invalid';
    public const MOVEMENT_CLOSED = 'movement_closed';
    public const MOVEMENT_REQUIRED = 'movement_required';
    public const MOVEMENT_TRANSIT_OVERDRAWN = 'movement_transit_overdrawn';
    public const METADATA_NOT_SCALAR = 'metadata_not_scalar';
    public const METADATA_TOO_LARGE = 'metadata_too_large';
    public const METADATA_PII_DETECTED = 'metadata_pii_detected';
    public const METADATA_KEY_NOT_ALLOWED = 'metadata_key_not_allowed';
    public const RATE_LIMITED = 'rate_limited';
    public const SIGNATURE_MISSING = 'signature_missing';
    public const SIGNATURE_INVALID = 'signature_invalid';
    public const TIMESTAMP_SKEW = 'timestamp_skew';
    public const NONCE_REUSED = 'nonce_reused';
    public const CREDENTIAL_EXPIRED = 'credential_expired';
    public const CREDENTIAL_REVOKED = 'credential_revoked';
    public const ENVIRONMENT_MISMATCH = 'environment_mismatch';
    public const IP_NOT_ALLOWED = 'ip_not_allowed';
    public const LEGACY_CREDENTIAL_RETIRED = 'legacy_credential_retired';
    public const SERVICE_UNAVAILABLE = 'service_unavailable';
    public const INTERNAL = 'internal';

    /** @var list<string> The complete catalog. */
    public const ALL = [
        self::VALIDATION_FAILED,
        self::INVALID_CURSOR,
        self::UNAUTHORIZED,
        self::FORBIDDEN,
        self::NOT_FOUND,
        self::CONFLICT,
        self::IDEMPOTENCY_CONFLICT,
        self::UNBALANCED_TRANSACTION,
        self::INSUFFICIENT_FUNDS,
        self::ACCOUNT_INACTIVE,
        self::ACCOUNT_NOT_POSTABLE,
        self::PARENT_ACCOUNT_HAS_ACTIVITY,
        self::PERIOD_CLOSED,
        self::FX_QUOTE_EXPIRED,
        self::FX_RATE_MISMATCH,
        self::FX_QUOTE_REQUIRED,
        self::TRANSFER_UNBALANCED,
        self::APPROVAL_REQUIRED,
        self::SELF_APPROVAL,
        self::REQUEST_HASH_MISMATCH,
        self::HOLD_EXPIRED,
        self::MOVEMENT_STAGE_INVALID,
        self::MOVEMENT_CLOSED,
        self::MOVEMENT_REQUIRED,
        self::MOVEMENT_TRANSIT_OVERDRAWN,
        self::METADATA_NOT_SCALAR,
        self::METADATA_TOO_LARGE,
        self::METADATA_PII_DETECTED,
        self::METADATA_KEY_NOT_ALLOWED,
        self::RATE_LIMITED,
        self::SIGNATURE_MISSING,
        self::SIGNATURE_INVALID,
        self::TIMESTAMP_SKEW,
        self::NONCE_REUSED,
        self::CREDENTIAL_EXPIRED,
        self::CREDENTIAL_REVOKED,
        self::ENVIRONMENT_MISMATCH,
        self::IP_NOT_ALLOWED,
        self::LEGACY_CREDENTIAL_RETIRED,
        self::SERVICE_UNAVAILABLE,
        self::INTERNAL,
    ];

    private function __construct()
    {
    }
}
