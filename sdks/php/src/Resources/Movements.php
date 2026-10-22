<?php

// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: MIT

declare(strict_types=1);

namespace LedgerCore\Resources;

use LedgerCore\LedgerCore;

final class Movements
{
    public function __construct(private readonly LedgerCore $client)
    {
    }

    /**
     * Opens a staged movement (ADR-019): one operation of the tenant in one
     * ledger, such as a remittance. It starts in status `open`. `type` is the
     * tenant's own label (`^[a-z0-9][a-z0-9._-]{0,63}$`) and `reference` the
     * tenant's id for the operation (max 255 chars, not unique); the ledger
     * gives no meaning to either. `idempotency_key` (max 240 chars) makes
     * retries safe: the same key and request replays the movement already
     * opened; pass your own, or the SDK generates a UUID v4.
     *
     * @param array{ledger_id: string, type: string, idempotency_key?: string, reference?: string, fx_quote_id?: string, metadata?: array<string, string|int|float|bool>} $params
     *
     * @return array<string, mixed> The movement.
     */
    public function open(array $params): array
    {
        $params['idempotency_key'] ??= LedgerCore::uuid();

        return $this->client->request('POST', '/v1/movements', [], $params);
    }

    /** @return array<string, mixed> */
    public function get(string $id): array
    {
        return $this->client->request('GET', '/v1/movements/' . rawurlencode($id));
    }

    /**
     * Ends the movement with `$outcome` (completed, failed or cancelled),
     * releasing its active holds and recording any transit left as
     * `transit_residual`. Idempotent by outcome: the same outcome again
     * returns the movement; another is 409 `movement_closed`.
     *
     * @return array<string, mixed> The movement.
     */
    public function close(string $id, string $outcome): array
    {
        return $this->client->request('POST', '/v1/movements/' . rawurlencode($id) . '/close', [], ['outcome' => $outcome]);
    }

    /**
     * The tenant's movements, newest first by `opened_at`. `$status` is a
     * movement status or `open` (every movement that has not ended);
     * `$reference` is an exact match; `$openedBefore` / `$openedAfter` are
     * RFC 3339 instants, strictly before / after.
     *
     * @return array<string, mixed> Page: ['data' => Movement[], 'next_cursor' => ?string]
     */
    public function list(
        ?string $ledgerId = null,
        ?string $status = null,
        ?string $type = null,
        ?string $reference = null,
        ?string $openedBefore = null,
        ?string $openedAfter = null,
        ?int $limit = null,
        ?string $cursor = null,
    ): array {
        return $this->client->request('GET', '/v1/movements', [
            'ledger_id' => $ledgerId,
            'status' => $status,
            'type' => $type,
            'reference' => $reference,
            'opened_before' => $openedBefore,
            'opened_after' => $openedAfter,
            'limit' => $limit,
            'cursor' => $cursor,
        ]);
    }

    /**
     * Iterates every matching movement, following next_cursor automatically.
     *
     * @return \Generator<int, array<string, mixed>>
     */
    public function listAll(
        ?string $ledgerId = null,
        ?string $status = null,
        ?string $type = null,
        ?string $reference = null,
        ?string $openedBefore = null,
        ?string $openedAfter = null,
        ?int $limit = null,
    ): \Generator {
        $cursor = null;
        do {
            $page = $this->list($ledgerId, $status, $type, $reference, $openedBefore, $openedAfter, $limit, $cursor);
            yield from $page['data'];
            $cursor = $page['next_cursor'] ?? null;
        } while ($cursor !== null);
    }
}
