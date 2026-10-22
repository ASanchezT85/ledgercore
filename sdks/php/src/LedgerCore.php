<?php

// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: MIT

declare(strict_types=1);

namespace LedgerCore;

use LedgerCore\Exception\AuthenticationException;
use LedgerCore\Exception\LedgerCoreException;
use LedgerCore\Resources\Accounts;
use LedgerCore\Resources\AdjustmentRequests;
use LedgerCore\Resources\FxQuotes;
use LedgerCore\Resources\Holds;
use LedgerCore\Resources\LedgerTransfers;
use LedgerCore\Resources\Ledgers;
use LedgerCore\Resources\Movements;
use LedgerCore\Resources\Periods;
use LedgerCore\Resources\PostingEvents;
use LedgerCore\Resources\PostingGroups;
use LedgerCore\Resources\PostingRules;
use LedgerCore\Resources\ProviderPositions;
use LedgerCore\Resources\Statements;
use LedgerCore\Resources\Transactions;
use LedgerCore\Resources\TrialBalance;
use LedgerCore\Resources\Webhooks;
use LedgerCore\Transport\CurlTransport;
use LedgerCore\Transport\TransportInterface;

/**
 * LedgerCore API client.
 *
 *   $lc = new LedgerCore(['api_key' => 'ak_sandbox_...', 'api_secret' => 'as_sandbox_...']);
 *   $ledger = $lc->ledgers->create(['name' => 'main']);
 *
 * Authentication is handled internally (ADR-023). With an API credential
 * (`api_key` `ak_...` + `api_secret`) every request is signed with
 * HMAC-SHA256 (X-Api-Key, X-Timestamp, X-Nonce, X-Signature); the secret never
 * leaves the process. A legacy `lk_...` key (deprecated, retired on
 * 2027-02-01) is still exchanged for a short-lived (15 min) JWT on first use,
 * cached, renewed before expiry (<60 s left) and re-exchanged once on an
 * unexpected 401.
 */
final class LedgerCore
{
    private const DEFAULT_BASE_URL = 'http://localhost:8080';

    /** Renew the JWT when it has less than this many seconds of validity left. */
    private const REFRESH_SKEW_SECONDS = 60;

    public readonly Ledgers $ledgers;
    public readonly Accounts $accounts;
    public readonly Transactions $transactions;
    public readonly Holds $holds;
    public readonly Periods $periods;
    public readonly AdjustmentRequests $adjustmentRequests;
    public readonly FxQuotes $fxQuotes;
    public readonly PostingGroups $postingGroups;
    public readonly PostingRules $postingRules;
    public readonly PostingEvents $postingEvents;
    public readonly LedgerTransfers $ledgerTransfers;
    public readonly Movements $movements;
    public readonly Statements $statements;
    public readonly TrialBalance $trialBalance;
    public readonly ProviderPositions $providerPositions;
    public readonly Webhooks $webhooks;

    private readonly string $apiKey;
    /** Signing secret; null in legacy (token exchange) mode. Never printed or logged. */
    private readonly ?string $apiSecret;
    private readonly string $baseUrl;
    /** Host header a client sends for baseUrl (lower case, port only when not the scheme default). */
    private readonly string $signedHost;
    private readonly TransportInterface $transport;

    /** @var callable(): int */
    private $clock;

    private ?string $token = null;
    private int $tokenExpiresAt = 0; // epoch seconds

    /**
     * @param array{api_key: string, api_secret?: string, base_url?: string, timeout?: int, transport?: TransportInterface, clock?: callable(): int} $options
     */
    public function __construct(array $options)
    {
        if (($options['api_key'] ?? '') === '') {
            throw new \InvalidArgumentException('api_key is required');
        }
        $this->apiKey = $options['api_key'];
        $secret = ($options['api_secret'] ?? '') === '' ? null : $options['api_secret'];
        $isCredential = str_starts_with($this->apiKey, 'ak_');
        if ($isCredential && $secret === null) {
            throw new \InvalidArgumentException('api_secret is required with an ak_ api_key (it is shown once, when the credential is created)');
        }
        if (!$isCredential && $secret !== null) {
            throw new \InvalidArgumentException('api_secret is only valid with an ak_ api_key');
        }
        $this->apiSecret = $secret;
        $this->baseUrl = rtrim($options['base_url'] ?? self::DEFAULT_BASE_URL, '/');
        $this->signedHost = self::hostOf($this->baseUrl);
        if ($secret === null) {
            // Once per client instance, not per request.
            trigger_error(
                'LedgerCore: legacy lk_ API keys are deprecated and stop working on 2027-02-01; create an API credential (api_key + api_secret) and pass both.',
                E_USER_DEPRECATED,
            );
        }
        $this->transport = $options['transport'] ?? new CurlTransport($options['timeout'] ?? 10);
        $this->clock = $options['clock'] ?? static fn (): int => time();

        $this->ledgers = new Ledgers($this);
        $this->accounts = new Accounts($this);
        $this->transactions = new Transactions($this);
        $this->holds = new Holds($this);
        $this->periods = new Periods($this);
        $this->adjustmentRequests = new AdjustmentRequests($this);
        $this->fxQuotes = new FxQuotes($this);
        $this->postingGroups = new PostingGroups($this);
        $this->postingRules = new PostingRules($this);
        $this->postingEvents = new PostingEvents($this);
        $this->ledgerTransfers = new LedgerTransfers($this);
        $this->movements = new Movements($this);
        $this->statements = new Statements($this);
        $this->trialBalance = new TrialBalance($this);
        $this->providerPositions = new ProviderPositions($this);
        $this->webhooks = new Webhooks($this);
    }

    /** Keeps the secret out of var_dump()/print_r() output. */
    public function __debugInfo(): array
    {
        return ['baseUrl' => $this->baseUrl, 'apiKey' => $this->apiKey, 'signing' => $this->apiSecret !== null];
    }

    /** host[:port] as an HTTP client sends it in the Host header, lower-cased. */
    private static function hostOf(string $baseUrl): string
    {
        $parts = parse_url($baseUrl);
        if ($parts === false || !isset($parts['host'])) {
            throw new \InvalidArgumentException('base_url must be an absolute URL');
        }
        $host = strtolower($parts['host']);
        $port = $parts['port'] ?? null;
        $default = strtolower($parts['scheme'] ?? '') === 'https' ? 443 : 80;

        return $port === null || $port === $default ? $host : "{$host}:{$port}";
    }

    // ---- Auth ---------------------------------------------------------------

    private function getToken(bool $fresh = false): string
    {
        $now = ($this->clock)();
        if (!$fresh && $this->token !== null && $now < $this->tokenExpiresAt - self::REFRESH_SKEW_SECONDS) {
            return $this->token;
        }

        $response = $this->transport->request(
            'POST',
            $this->baseUrl . '/v1/auth/token',
            ['Content-Type' => 'application/json', 'Accept' => 'application/json'],
            json_encode(['api_key' => $this->apiKey], JSON_THROW_ON_ERROR),
        );
        if ($response->status !== 200) {
            throw $this->toException($response);
        }

        /** @var array{access_token: string, expires_in: int} $body */
        $body = json_decode($response->body, true, 512, JSON_THROW_ON_ERROR);
        $this->token = $body['access_token'];
        $this->tokenExpiresAt = ($this->clock)() + (int) $body['expires_in'];

        return $this->token;
    }

    // ---- Transport ----------------------------------------------------------

    private function toException(Transport\TransportResponse $response): LedgerCoreException
    {
        $code = "http_{$response->status}";
        $message = "HTTP {$response->status}";
        $requestId = null;
        $decoded = json_decode($response->body, true);
        if (is_array($decoded) && isset($decoded['error']) && is_array($decoded['error'])) {
            $code = (string) ($decoded['error']['code'] ?? $code);
            $message = (string) ($decoded['error']['message'] ?? $message);
            if (isset($decoded['error']['request_id'])) {
                $requestId = (string) $decoded['error']['request_id'];
            }
        }

        $requestId ??= $response->header('X-Request-Id');
        // Rejected credentials: every 401 (unauthorized, signature_invalid, timestamp_skew,
        // nonce_reused, credential_expired...) and the 403s environment_mismatch and
        // ip_not_allowed (the credential's IP allow-list refused this address).
        if ($response->status === 401 || $code === ErrorCode::ENVIRONMENT_MISMATCH || $code === ErrorCode::IP_NOT_ALLOWED) {
            return new AuthenticationException($message, $response->status, $code, $requestId);
        }

        return new LedgerCoreException($message, $response->status, $code, $requestId);
    }

    /**
     * Performs an authenticated API request. Internal: used by the resource
     * classes; not part of the supported public surface.
     *
     * `$idempotencyKey` is sent as the `Idempotency-Key` header (and signed).
     *
     * @param array<string, string|int|null> $query
     * @param array<string, mixed>|null      $body
     *
     * @return array<string, mixed>
     */
    public function request(string $method, string $path, array $query = [], ?array $body = null, bool $freshToken = false, ?string $idempotencyKey = null): array
    {
        $url = $this->baseUrl . $path;
        $filtered = array_filter($query, static fn ($v) => $v !== null);
        $rawQuery = $filtered === [] ? '' : http_build_query($filtered);
        if ($rawQuery !== '') {
            $url .= '?' . $rawQuery;
        }

        $headers = ['Accept' => 'application/json'];
        $encodedBody = null;
        if ($body !== null) {
            $headers['Content-Type'] = 'application/json';
            $encodedBody = json_encode($body === [] ? new \stdClass() : $body, JSON_THROW_ON_ERROR);
        }
        if ($idempotencyKey !== null) {
            $headers['Idempotency-Key'] = $idempotencyKey;
        }

        if ($this->apiSecret !== null) {
            // Fresh timestamp and nonce on every attempt: a nonce is single-use.
            $headers += $this->signatureHeaders($method, $url, $rawQuery, $idempotencyKey ?? '', $encodedBody ?? '');
        } else {
            $headers['Authorization'] = 'Bearer ' . $this->getToken($freshToken);
        }

        $response = $this->transport->request($method, $url, $headers, $encodedBody);

        if ($response->status === 401 && $this->apiSecret === null && !$freshToken) {
            // The cached token was rejected (revoked key, clock skew...):
            // force a fresh exchange and retry exactly once. A signed request
            // has no token to refresh: the typed error surfaces instead.
            return $this->request($method, $path, $query, $body, true, $idempotencyKey);
        }
        if ($response->status < 200 || $response->status >= 300) {
            throw $this->toException($response);
        }
        if ($response->status === 204 || $response->body === '') {
            return [];
        }

        /** @var array<string, mixed> */
        return json_decode($response->body, true, 512, JSON_THROW_ON_ERROR);
    }

    /**
     * X-Api-Key / X-Timestamp / X-Nonce / X-Signature for one request attempt.
     *
     * @return array<string, string>
     */
    private function signatureHeaders(string $method, string $url, string $rawQuery, string $idempotencyKey, string $body): array
    {
        $timestamp = (string) ($this->clock)();
        $nonce = RequestSigner::newNonce();
        $canonical = RequestSigner::canonicalRequest(
            $method,
            $this->signedHost,
            (string) parse_url($url, PHP_URL_PATH),
            $rawQuery,
            $idempotencyKey,
            $this->apiKey,
            $timestamp,
            $nonce,
            RequestSigner::bodySha256($body),
        );

        return [
            'X-Api-Key' => $this->apiKey,
            'X-Timestamp' => $timestamp,
            'X-Nonce' => $nonce,
            'X-Signature' => RequestSigner::sign((string) $this->apiSecret, $canonical),
        ];
    }

    /** Generates an RFC 4122 UUID v4 (used for default idempotency keys). */
    public static function uuid(): string
    {
        $bytes = random_bytes(16);
        $bytes[6] = chr((ord($bytes[6]) & 0x0F) | 0x40);
        $bytes[8] = chr((ord($bytes[8]) & 0x3F) | 0x80);
        $hex = bin2hex($bytes);

        return sprintf(
            '%s-%s-%s-%s-%s',
            substr($hex, 0, 8),
            substr($hex, 8, 4),
            substr($hex, 12, 4),
            substr($hex, 16, 4),
            substr($hex, 20, 12),
        );
    }
}
