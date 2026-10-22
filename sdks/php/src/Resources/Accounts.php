<?php

// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: MIT

declare(strict_types=1);

namespace LedgerCore\Resources;

use LedgerCore\LedgerCore;

final class Accounts
{
    public function __construct(private readonly LedgerCore $client)
    {
    }

    /**
     * @param array{ledger_id: string, name: string, type: string, normal_balance: string, allow_negative?: bool, fund_class?: 'customer'|'own', liquidity?: 'liquid'|'claim', transit?: bool, metadata?: array<string, string|int|float|bool>} $params
     *
     * @return array<string, mixed> The created account.
     */
    public function create(array $params): array
    {
        return $this->client->request('POST', '/v1/accounts', [], $params);
    }

    /**
     * @return array<string, mixed> Page: ['data' => Account[], 'next_cursor' => ?string]
     */
    public function list(?string $ledgerId = null, ?string $type = null, ?int $limit = null, ?string $cursor = null): array
    {
        return $this->client->request('GET', '/v1/accounts', [
            'ledger_id' => $ledgerId,
            'type' => $type,
            'limit' => $limit,
            'cursor' => $cursor,
        ]);
    }

    /**
     * Iterates every matching account, following next_cursor automatically.
     *
     * @return \Generator<int, array<string, mixed>>
     */
    public function listAll(?string $ledgerId = null, ?string $type = null, ?int $limit = null): \Generator
    {
        $cursor = null;
        do {
            $page = $this->list($ledgerId, $type, $limit, $cursor);
            yield from $page['data'];
            $cursor = $page['next_cursor'] ?? null;
        } while ($cursor !== null);
    }

    /** @return array<string, mixed> */
    public function get(string $id): array
    {
        return $this->client->request('GET', '/v1/accounts/' . rawurlencode($id));
    }

    /**
     * Freezes, unfreezes or closes the account, or changes its overdraft
     * policy. Send at least one field. Closed is final and requires an empty
     * account (no balance, holds or pending drafts). Repeating a request that
     * is already applied is a no-op.
     *
     * @param array{status?: 'active'|'frozen'|'closed', allow_negative?: bool, fund_class?: 'customer'|'own', liquidity?: 'liquid'|'claim'} $params
     *
     * @return array<string, mixed> The account after the change.
     */
    public function update(string $id, array $params): array
    {
        return $this->client->request('PATCH', '/v1/accounts/' . rawurlencode($id), [], $params);
    }

    /**
     * Freezes the account and every account under its path in one database
     * transaction (works on a parent, which update() refuses). `mode` says which
     * postings stay refused, read against each posting's direction: 'debits'
     * (DEBIT refused, CREDIT accepted), 'credits' or 'all' (the default).
     * `reason` is required; `case_ref` is optional. Repeating it is a no-op.
     *
     * @param array{mode?: 'all'|'debits'|'credits', reason: string, case_ref?: string} $params
     *
     * @return array<string, mixed> ['data' => Account[]], the subtree after the change.
     */
    public function freeze(string $id, array $params): array
    {
        return $this->client->request('POST', '/v1/accounts/' . rawurlencode($id) . '/freeze', [], $params);
    }

    /**
     * Unfreezes the account and everything under its path in one transaction.
     *
     * @param array{reason: string, case_ref?: string} $params
     *
     * @return array<string, mixed> ['data' => Account[]], the subtree after the change.
     */
    public function unfreeze(string $id, array $params): array
    {
        return $this->client->request('POST', '/v1/accounts/' . rawurlencode($id) . '/unfreeze', [], $params);
    }

    /**
     * For a parent account, `aggregate` is true and the rows sum its subtree.
     *
     * @return array<string, mixed> ['data' => Balance[] (one row per asset), 'aggregate' => bool]
     */
    public function balances(string $id): array
    {
        return $this->client->request('GET', '/v1/accounts/' . rawurlencode($id) . '/balances');
    }

    /**
     * Postings that hit the account, newest first; optionally one asset.
     *
     * @return array<string, mixed> Page: ['data' => AccountEntry[], 'next_cursor' => ?string]
     */
    public function entries(string $id, ?string $asset = null, ?int $limit = null, ?string $cursor = null): array
    {
        return $this->client->request('GET', '/v1/accounts/' . rawurlencode($id) . '/entries', [
            'asset' => $asset,
            'limit' => $limit,
            'cursor' => $cursor,
        ]);
    }

    /**
     * Iterates every entry of the account, following next_cursor automatically.
     *
     * @return \Generator<int, array<string, mixed>>
     */
    public function entriesAll(string $id, ?string $asset = null, ?int $limit = null): \Generator
    {
        $cursor = null;
        do {
            $page = $this->entries($id, $asset, $limit, $cursor);
            yield from $page['data'];
            $cursor = $page['next_cursor'] ?? null;
        } while ($cursor !== null);
    }
}
