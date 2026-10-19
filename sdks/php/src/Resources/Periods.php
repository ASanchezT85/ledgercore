<?php

// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: MIT

declare(strict_types=1);

namespace LedgerCore\Resources;

use LedgerCore\LedgerCore;

final class Periods
{
    public function __construct(private readonly LedgerCore $client)
    {
    }

    /**
     * Appends an `open` period `[starts_at, ends_at)` to a ledger. Periods are
     * contiguous: `starts_at` must equal the last period's `ends_at`.
     *
     * @param array{ledger_id: string, name: string, starts_at: string, ends_at: string} $params
     *
     * @return array<string, mixed> The period.
     */
    public function create(array $params): array
    {
        return $this->client->request('POST', '/v1/periods', [], $params);
    }

    /**
     * @return array<string, mixed> Page: ['data' => Period[], 'next_cursor' => ?string]
     */
    public function list(string $ledgerId, ?int $limit = null, ?string $cursor = null): array
    {
        return $this->client->request('GET', '/v1/periods', [
            'ledger_id' => $ledgerId,
            'limit' => $limit,
            'cursor' => $cursor,
        ]);
    }

    /**
     * Iterates every period of the ledger, following next_cursor automatically.
     *
     * @return \Generator<int, array<string, mixed>>
     */
    public function listAll(string $ledgerId, ?int $limit = null): \Generator
    {
        $cursor = null;
        do {
            $page = $this->list($ledgerId, $limit, $cursor);
            yield from $page['data'];
            $cursor = $page['next_cursor'] ?? null;
        } while ($cursor !== null);
    }

    /**
     * Moves the period forward: open -> soft_closed -> hard_closed. Going back
     * is a 409; repeating the current status is a no-op.
     *
     * @param 'open'|'soft_closed'|'hard_closed' $status
     *
     * @return array<string, mixed> The period.
     */
    public function transition(string $id, string $status): array
    {
        return $this->client->request('PATCH', '/v1/periods/' . rawurlencode($id), [], ['status' => $status]);
    }
}
