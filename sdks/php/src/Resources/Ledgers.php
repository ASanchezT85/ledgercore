<?php

// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: MIT

declare(strict_types=1);

namespace LedgerCore\Resources;

use LedgerCore\LedgerCore;

final class Ledgers
{
    public function __construct(private readonly LedgerCore $client)
    {
    }

    /**
     * @param array{name: string, description?: string, metadata?: array<string, string|int|float|bool>} $params
     *
     * @return array<string, mixed> The created ledger.
     */
    public function create(array $params): array
    {
        return $this->client->request('POST', '/v1/ledgers', [], $params);
    }

    /**
     * @return array<string, mixed> Page: ['data' => Ledger[], 'next_cursor' => ?string]
     */
    public function list(?int $limit = null, ?string $cursor = null): array
    {
        return $this->client->request('GET', '/v1/ledgers', ['limit' => $limit, 'cursor' => $cursor]);
    }

    /** @return array<string, mixed> */
    public function get(string $id): array
    {
        return $this->client->request('GET', '/v1/ledgers/' . rawurlencode($id));
    }

    /**
     * Replaces the ledger's metadata allowlists. A list left out (or null)
     * removes it; an empty list accepts no key. Audited; repeating the
     * current policy is a no-op.
     *
     * @param array{transaction_keys?: list<string>|null, account_keys?: list<string>|null} $policy
     *
     * @return array<string, mixed> The ledger with its new policy.
     */
    public function setMetadataPolicy(string $id, array $policy): array
    {
        return $this->client->request('PUT', '/v1/ledgers/' . rawurlencode($id) . '/metadata-policy', [], $policy);
    }

    /**
     * Turns require_fx_quote on or off: while on, a transaction in more than
     * one asset is refused (fx_quote_required); convert with a posting group,
     * or a ledger transfer with `fx`. Audited; repeating the value is a no-op.
     *
     * @return array<string, mixed> The ledger with its new policy.
     */
    public function setFxPolicy(string $id, bool $requireFxQuote): array
    {
        return $this->client->request('PUT', '/v1/ledgers/' . rawurlencode($id) . '/fx-policy', [], ['require_fx_quote' => $requireFxQuote]);
    }

    /**
     * Customer-class assets vs. customer-class liabilities, per asset.
     *
     * @return array<string, mixed> ['ledger_id' => string, 'covered' => bool, 'data' => CoverageRow[]]
     */
    public function coverage(string $id): array
    {
        return $this->client->request('GET', '/v1/ledgers/' . rawurlencode($id) . '/coverage');
    }

    /**
     * Iterates every ledger, following next_cursor automatically.
     *
     * @return \Generator<int, array<string, mixed>>
     */
    public function listAll(?int $limit = null): \Generator
    {
        $cursor = null;
        do {
            $page = $this->list($limit, $cursor);
            yield from $page['data'];
            $cursor = $page['next_cursor'] ?? null;
        } while ($cursor !== null);
    }
}
