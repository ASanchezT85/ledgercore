<?php

// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: MIT

declare(strict_types=1);

namespace LedgerCore\Resources;

use LedgerCore\LedgerCore;

final class PostingGroups
{
    public function __construct(private readonly LedgerCore $client)
    {
    }

    /**
     * Writes two or more posted, single-asset transactions atomically,
     * optionally priced by an FX quote (`fx`: `quote_id` + the conversion
     * `account_id`). `idempotency_key` covers the whole group (max 240
     * chars): pass your own to make retries safe, or the SDK generates a
     * UUID v4.
     *
     * @param array{ledger_id: string, transactions: list<array{postings: list<array{account_id: string, direction: string, amount: array{asset: string, amount: string}}>, reference?: string, description?: string, metadata?: array<string, string|int|float|bool>}>, idempotency_key?: string, reference?: string, description?: string, effective_at?: string, fx?: array{quote_id: string, account_id: string}, movement?: array{id: string, stage: string}} $params
     *        `movement` writes every member under the movement and stage.
     *
     * @return array<string, mixed> The group with its member transactions.
     */
    public function create(array $params): array
    {
        $params['idempotency_key'] ??= LedgerCore::uuid();

        return $this->client->request('POST', '/v1/posting-groups', [], $params);
    }

    /** @return array<string, mixed> */
    public function get(string $id): array
    {
        return $this->client->request('GET', '/v1/posting-groups/' . rawurlencode($id));
    }
}
