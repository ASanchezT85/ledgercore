<?php

// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: MIT

declare(strict_types=1);

namespace LedgerCore\Resources;

use LedgerCore\LedgerCore;

final class PostingEvents
{
    public function __construct(private readonly LedgerCore $client)
    {
    }

    /**
     * Books a canonical event through its rule into one posted transaction.
     * `amounts` maps each amount name to a string-encoded integer (minor
     * units); `accounts` maps each account role to an account id; both must
     * hold exactly what the rule uses. `rule_version` 0 or omitted applies the
     * latest version. `hold_id` settles an active hold with this event: the hold
     * is captured and linked in the same booking. `idempotency_key` (max 240
     * chars): pass your own to make retries safe, or the SDK generates a UUID v4.
     *
     * @param array{ledger_id: string, event_type: string, amounts: array<string, string>, accounts?: array<string, string>, asset?: string, rule_version?: int, hold_id?: string, movement?: array{id: string, stage: string}, idempotency_key?: string, reference?: string, description?: string, effective_at?: string, metadata?: array<string, string|int|float|bool>} $params
     *
     * @return array<string, mixed> The event with the transaction it booked.
     */
    public function create(array $params): array
    {
        $params['idempotency_key'] ??= LedgerCore::uuid();
        // An empty PHP array encodes as a JSON list; the API expects a map.
        if (($params['accounts'] ?? null) === []) {
            $params['accounts'] = new \stdClass();
        }

        return $this->client->request('POST', '/v1/posting-events', [], $params);
    }

    /** @return array<string, mixed> */
    public function get(string $id): array
    {
        return $this->client->request('GET', '/v1/posting-events/' . rawurlencode($id));
    }
}
