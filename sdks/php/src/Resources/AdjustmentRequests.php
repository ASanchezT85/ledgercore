<?php

// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: MIT

declare(strict_types=1);

namespace LedgerCore\Resources;

use LedgerCore\LedgerCore;

/** Maker-checker adjustments of closed accounting periods. */
final class AdjustmentRequests
{
    public function __construct(private readonly LedgerCore $client)
    {
    }

    /**
     * Proposes an adjustment (maker), status `pending`. `idempotency_key` is
     * required by the API: pass your own or the SDK generates a UUID v4.
     *
     * @param array{ledger_id: string, effective_at: string, postings: list<array{account_id: string, direction: string, amount: array{asset: string, amount: string}}>, idempotency_key?: string, reference?: string, description?: string, adjusts_period_id?: string, metadata?: array<string, string|int|float|bool>} $params
     *
     * @return array<string, mixed> The adjustment request.
     */
    public function create(array $params): array
    {
        $params['idempotency_key'] ??= LedgerCore::uuid();

        return $this->client->request('POST', '/v1/adjustment-requests', [], $params);
    }

    /**
     * @param 'pending'|'approved'|'executed'|'rejected'|'cancelled'|null $status
     *
     * @return array<string, mixed> Page: ['data' => AdjustmentRequest[], 'next_cursor' => ?string]
     */
    public function list(string $ledgerId, ?string $status = null, ?int $limit = null, ?string $cursor = null): array
    {
        return $this->client->request('GET', '/v1/adjustment-requests', [
            'ledger_id' => $ledgerId,
            'status' => $status,
            'limit' => $limit,
            'cursor' => $cursor,
        ]);
    }

    /**
     * Iterates every matching request, following next_cursor automatically.
     *
     * @return \Generator<int, array<string, mixed>>
     */
    public function listAll(string $ledgerId, ?string $status = null, ?int $limit = null): \Generator
    {
        $cursor = null;
        do {
            $page = $this->list($ledgerId, $status, $limit, $cursor);
            yield from $page['data'];
            $cursor = $page['next_cursor'] ?? null;
        } while ($cursor !== null);
    }

    /** @return array<string, mixed> The request with its approvals. */
    public function get(string $id): array
    {
        return $this->client->request('GET', '/v1/adjustment-requests/' . rawurlencode($id));
    }

    /**
     * Records your approval (checker) of the `request_hash` you reviewed. The
     * maker cannot approve; the second approval moves the request to
     * `approved`.
     *
     * @return array<string, mixed> The request, with the new approval.
     */
    public function approve(string $id, string $requestHash): array
    {
        return $this->client->request(
            'POST',
            '/v1/adjustment-requests/' . rawurlencode($id) . '/approve',
            [],
            ['request_hash' => $requestHash],
        );
    }

    /**
     * `pending` -> `rejected`, final.
     *
     * @return array<string, mixed>
     */
    public function reject(string $id): array
    {
        return $this->client->request('POST', '/v1/adjustment-requests/' . rawurlencode($id) . '/reject');
    }

    /**
     * `pending` or `approved` -> `cancelled`, final.
     *
     * @return array<string, mixed>
     */
    public function cancel(string $id): array
    {
        return $this->client->request('POST', '/v1/adjustment-requests/' . rawurlencode($id) . '/cancel');
    }

    /**
     * Writes the approved request's transaction (posted). Executing again
     * returns the same transaction.
     *
     * @return array<string, mixed> The adjustment transaction.
     */
    public function execute(string $id): array
    {
        return $this->client->request('POST', '/v1/adjustment-requests/' . rawurlencode($id) . '/execute');
    }
}
