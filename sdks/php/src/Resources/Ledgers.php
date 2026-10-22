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
     * Customer-class assets vs. customer-class liabilities, per asset. With
     * `$asOf` (RFC 3339) the report is rebuilt as of that instant, with the
     * fund_class each account had then.
     *
     * @return array<string, mixed> ['ledger_id' => string, 'covered' => bool, 'data' => CoverageRow[]]
     */
    public function coverage(string $id, ?string $asOf = null): array
    {
        return $this->client->request('GET', '/v1/ledgers/' . rawurlencode($id) . '/coverage', [
            'as_of' => $asOf,
        ]);
    }

    /**
     * Freezes every account of provider `$provider` (custody, receivable,
     * payable) in one transaction; holders' wallets stay active. Same body as
     * accounts->freeze().
     *
     * @param array{mode?: 'all'|'debits'|'credits', reason: string, case_ref?: string} $params
     *
     * @return array<string, mixed> ['data' => Account[]], the provider's accounts after the change.
     */
    public function freezeProvider(string $id, string $provider, array $params): array
    {
        return $this->client->request('POST', '/v1/ledgers/' . rawurlencode($id) . '/providers/' . rawurlencode($provider) . '/freeze', [], $params);
    }

    /**
     * Unfreezes every account of the provider in one transaction.
     *
     * @param array{reason: string, case_ref?: string} $params
     *
     * @return array<string, mixed> ['data' => Account[]], the provider's accounts after the change.
     */
    public function unfreezeProvider(string $id, string $provider, array $params): array
    {
        return $this->client->request('POST', '/v1/ledgers/' . rawurlencode($id) . '/providers/' . rawurlencode($provider) . '/unfreeze', [], $params);
    }

    /**
     * Freezes the coverage report at `$asOf` (not in the future) as an
     * immutable snapshot with a `snapshot_hash`.
     *
     * @return array<string, mixed> The snapshot.
     */
    public function createCoverageSnapshot(string $id, string $asOf): array
    {
        return $this->client->request('POST', '/v1/ledgers/' . rawurlencode($id) . '/coverage-snapshots', [], ['as_of' => $asOf]);
    }

    /**
     * @return array<string, mixed> Page: ['data' => CoverageSnapshot[], 'next_cursor' => ?string], newest first.
     */
    public function listCoverageSnapshots(string $id, ?int $limit = null, ?string $cursor = null): array
    {
        return $this->client->request('GET', '/v1/ledgers/' . rawurlencode($id) . '/coverage-snapshots', [
            'limit' => $limit,
            'cursor' => $cursor,
        ]);
    }

    /**
     * @return array<string, mixed> The snapshot.
     */
    public function getCoverageSnapshot(string $snapshotId): array
    {
        return $this->client->request('GET', '/v1/coverage-snapshots/' . rawurlencode($snapshotId));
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
