<?php

// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: MIT

declare(strict_types=1);

namespace LedgerCore\Resources;

use LedgerCore\LedgerCore;

final class LedgerTransfers
{
    public function __construct(private readonly LedgerCore $client)
    {
    }

    /**
     * Moves value between two different ledgers as one posted transaction per
     * ledger, written atomically. Each side (`source`, `target`) names its
     * `ledger_id`, its `due_account_id` (the inter-ledger due-to / due-from
     * account) and its `postings`; the due accounts must eliminate.
     * `idempotency_key` covers the whole transfer (max 240 chars): pass your
     * own to make retries safe, or the SDK generates a UUID v4. `fx`
     * (`quote_id`, `account_id`) prices a conversion between the sides, as in a
     * posting group; a ledger with require_fx_quote on refuses a transfer in
     * more than one asset without it.
     *
     * @param array{source: array{ledger_id: string, due_account_id: string, postings: list<array{account_id: string, direction: string, amount: array{asset: string, amount: string}}>, reference?: string, description?: string, metadata?: array<string, string|int|float|bool>}, target: array{ledger_id: string, due_account_id: string, postings: list<array{account_id: string, direction: string, amount: array{asset: string, amount: string}}>, reference?: string, description?: string, metadata?: array<string, string|int|float|bool>}, idempotency_key?: string, reference?: string, description?: string, effective_at?: string, fx?: array{quote_id: string, account_id: string}} $params
     *
     * @return array<string, mixed> The transfer with its two transactions.
     */
    public function create(array $params): array
    {
        $params['idempotency_key'] ??= LedgerCore::uuid();

        return $this->client->request('POST', '/v1/ledger-transfers', [], $params);
    }

    /** @return array<string, mixed> */
    public function get(string $id): array
    {
        return $this->client->request('GET', '/v1/ledger-transfers/' . rawurlencode($id));
    }
}
