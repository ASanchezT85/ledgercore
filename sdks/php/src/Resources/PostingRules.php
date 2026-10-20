<?php

// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: MIT

declare(strict_types=1);

namespace LedgerCore\Resources;

use LedgerCore\LedgerCore;

final class PostingRules
{
    public function __construct(private readonly LedgerCore $client)
    {
    }

    /**
     * Publishes the next immutable version of the rule for `event_type`. Each
     * line has exactly one of `account_id` (fixed account) and `account`
     * (a role the event fills), a `direction`, the name of an event `amount`
     * and, optionally, an `asset`. Not idempotent: every call publishes a new
     * version.
     *
     * @param array{ledger_id: string, event_type: string, lines: list<array{direction: string, amount: string, account_id?: string, account?: string, asset?: string}>, description?: string} $params
     *
     * @return array<string, mixed> The rule version.
     */
    public function create(array $params): array
    {
        return $this->client->request('POST', '/v1/posting-rules', [], $params);
    }

    /**
     * Versions of a ledger's rules, newest first; `$eventType` narrows to one
     * event type.
     *
     * @return array<string, mixed> Page: ['data' => PostingRule[], 'next_cursor' => ?string]
     */
    public function list(string $ledgerId, ?string $eventType = null, ?int $limit = null, ?string $cursor = null): array
    {
        return $this->client->request('GET', '/v1/posting-rules', [
            'ledger_id' => $ledgerId,
            'event_type' => $eventType,
            'limit' => $limit,
            'cursor' => $cursor,
        ]);
    }

    /** @return array<string, mixed> */
    public function get(string $id): array
    {
        return $this->client->request('GET', '/v1/posting-rules/' . rawurlencode($id));
    }
}
