<?php

// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: MIT

declare(strict_types=1);

namespace LedgerCore\Exception;

/**
 * The credential was rejected: a 401 (`unauthorized`, `signature_missing`, `signature_invalid`,
 * `timestamp_skew`, `nonce_reused`, `credential_expired`, `credential_revoked`,
 * `legacy_credential_retired`) or the 403 `environment_mismatch` / `ip_not_allowed`.
 */
class AuthenticationException extends LedgerCoreException
{
}
