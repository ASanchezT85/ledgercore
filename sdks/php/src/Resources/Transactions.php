<?php

// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: MIT

declare(strict_types=1);

namespace LedgerCore\Resources;

use LedgerCore\LedgerCore;

final class Transactions
{
    public function __construct(private readonly LedgerCore $client)
    {
    }

    /**
     * Creates a balanced transaction. `idempotency_key` is first-class: pass
     * your own to make retries safe, or the SDK generates a UUID v4.
     *
     * `hold_id` settles an active hold with this payment (only with
     * `status: posted`): the hold is captured and linked in the same database
     * transaction. `adjusts_period_id` makes it an adjustment of a closed
     * period; the server only accepts those through an executed adjustment
     * request (otherwise 422 `approval_required`).
     *
     * @param array{ledger_id: string, idempotency_key?: string, reference?: string, description?: string, status?: string, postings: list<array{account_id: string, direction: string, amount: array{asset: string, amount: string}}>, effective_at?: string, metadata?: array<string, string|int|float|bool>, hold_id?: string, adjusts_period_id?: string, movement?: array{id: string, stage: string}} $params
     *        `movement` writes the transaction as a stage of a staged movement
     *        (only with `status: posted`).
     *
     * @return array<string, mixed> The created (posted) transaction.
     */
    public function create(array $params): array
    {
        $params['idempotency_key'] ??= LedgerCore::uuid();

        return $this->client->request('POST', '/v1/transactions', [], $params);
    }

    /**
     * @return array<string, mixed> Page: ['data' => Transaction[], 'next_cursor' => ?string]
     */
    public function list(?string $ledgerId = null, ?string $status = null, ?int $limit = null, ?string $cursor = null): array
    {
        return $this->client->request('GET', '/v1/transactions', [
            'ledger_id' => $ledgerId,
            'status' => $status,
            'limit' => $limit,
            'cursor' => $cursor,
        ]);
    }

    /**
     * Iterates every matching transaction, following next_cursor automatically.
     *
     * @return \Generator<int, array<string, mixed>>
     */
    public function listAll(?string $ledgerId = null, ?string $status = null, ?int $limit = null): \Generator
    {
        $cursor = null;
        do {
            $page = $this->list($ledgerId, $status, $limit, $cursor);
            yield from $page['data'];
            $cursor = $page['next_cursor'] ?? null;
        } while ($cursor !== null);
    }

    /** @return array<string, mixed> */
    public function get(string $id): array
    {
        return $this->client->request('GET', '/v1/transactions/' . rawurlencode($id));
    }

    /** Posts a draft transaction. @return array<string, mixed> */
    public function post(string $id): array
    {
        return $this->client->request('POST', '/v1/transactions/' . rawurlencode($id) . '/post');
    }

    /**
     * Discards a draft (terminal `discarded`): its pending amounts are
     * released and it never enters the journal. Idempotent; a posted or
     * reversed transaction is a 409.
     *
     * @return array<string, mixed>
     */
    public function discard(string $id): array
    {
        return $this->client->request('POST', '/v1/transactions/' . rawurlencode($id) . '/discard');
    }

    /**
     * Reverses a posted transaction with a compensating one.
     *
     * @param array{idempotency_key?: string, reason?: string, frozen_override?: array{reason: string}, metadata?: array<string, string|int|float|bool>, movement?: array{id: string, stage: string}} $params
     *        `frozen_override` reverses onto frozen accounts (scope
     *        `ledger:frozen_override`, reason required, audited). `metadata`
     *        is copied onto the reversal, under the ledger's allowlist.
     *        `movement` writes the reversal under a staged movement (it does
     *        not inherit the original's).
     *
     * @return array<string, mixed> The reversal transaction.
     */
    public function reverse(string $id, array $params = []): array
    {
        $params['idempotency_key'] ??= LedgerCore::uuid();

        return $this->client->request('POST', '/v1/transactions/' . rawurlencode($id) . '/reverse', [], $params);
    }
}
