<?php

// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: MIT

declare(strict_types=1);

namespace LedgerCore;

/**
 * Request signature of ADR-023 (scheme `LC1-HMAC-SHA256`). Pure functions, no
 * I/O: the canonical string and the HMAC must match, byte for byte, the Go
 * reference (libs/go/reqsig) and the shared vectors in
 * contracts/test-vectors/request-signatures.json.
 */
final class RequestSigner
{
    public const VERSION = 'LC1-HMAC-SHA256';

    /** X-Timestamp may differ from the verifier's clock by this many seconds, either way. */
    public const MAX_SKEW_SECONDS = 300;

    private function __construct()
    {
    }

    /** Lower-case hex SHA-256 of the exact body bytes ("" for no body). */
    public static function bodySha256(string $body): string
    {
        return hash('sha256', $body);
    }

    /**
     * Builds the string that is signed. `$path` and `$rawQuery` are the ones
     * sent on the wire (percent-encoded or not; `$rawQuery` without the "?").
     *
     * @throws \InvalidArgumentException on a malformed percent-escape in path or query
     */
    public static function canonicalRequest(
        string $method,
        string $host,
        string $path,
        string $rawQuery,
        string $idempotencyKey,
        string $apiKey,
        string $timestamp,
        string $nonce,
        string $bodySha256,
    ): string {
        return implode("\n", [
            self::VERSION,
            strtoupper($method),
            strtolower($host),
            self::canonicalPath($path),
            self::canonicalQuery($rawQuery),
            $apiKey,
            $timestamp,
            $nonce,
            $idempotencyKey,
            $bodySha256,
        ]);
    }

    /** hex(HMAC-SHA256(secret, canonical)), lower case. */
    public static function sign(string $secret, string $canonical): string
    {
        return hash_hmac('sha256', $canonical, $secret);
    }

    /**
     * Decodes the pairs of a raw query, sorts them by key then value (bytes)
     * and re-encodes them with RFC 3986 unreserved characters only.
     *
     * @throws \InvalidArgumentException on a malformed percent-escape
     */
    public static function canonicalQuery(string $rawQuery): string
    {
        $pairs = [];
        foreach (explode('&', $rawQuery) as $part) {
            if ($part === '') {
                continue;
            }
            $kv = explode('=', $part, 2);
            $pairs[] = [self::decode($kv[0], true), self::decode($kv[1] ?? '', true)];
        }
        usort($pairs, static fn (array $a, array $b): int => strcmp($a[0], $b[0]) ?: strcmp($a[1], $b[1]));

        return implode('&', array_map(
            static fn (array $p): string => rawurlencode($p[0]) . '=' . rawurlencode($p[1]),
            $pairs,
        ));
    }

    /** A 128-bit random nonce: 32 hex characters (the server accepts 16-64 of [A-Za-z0-9_-]). */
    public static function newNonce(): string
    {
        return bin2hex(random_bytes(16));
    }

    public static function isValidNonce(string $nonce): bool
    {
        return preg_match('/\A[A-Za-z0-9_-]{16,64}\z/', $nonce) === 1;
    }

    /** True when `$timestamp` (unix seconds, decimal) is within +-300 s of `$nowSeconds`. */
    public static function isWithinWindow(string $timestamp, int $nowSeconds): bool
    {
        if (preg_match('/\A[0-9]{1,18}\z/', $timestamp) !== 1 || (int) $timestamp <= 0) {
            return false;
        }

        return abs($nowSeconds - (int) $timestamp) <= self::MAX_SKEW_SECONDS;
    }

    /** Re-encodes the path segment by segment, so "%2F" inside a segment never becomes a separator. */
    private static function canonicalPath(string $path): string
    {
        if ($path === '') {
            return '/';
        }

        return implode('/', array_map(
            static fn (string $s): string => rawurlencode(self::decode($s, false)),
            explode('/', $path),
        ));
    }

    /**
     * Percent-decodes `$s`; `$form` also turns "+" into a space (query only).
     * PHP's decoders are lenient with bad escapes, so those are rejected here.
     */
    private static function decode(string $s, bool $form): string
    {
        if (preg_match('/%(?![0-9A-Fa-f]{2})/', $s) === 1) {
            throw new \InvalidArgumentException('malformed percent-encoding in path or query');
        }

        return $form ? urldecode($s) : rawurldecode($s);
    }
}
