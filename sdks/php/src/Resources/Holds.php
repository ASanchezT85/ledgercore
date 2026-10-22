<?php

// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: MIT

declare(strict_types=1);

namespace LedgerCore\Resources;

use LedgerCore\LedgerCore;

final class Holds
{
    public function __construct(private readonly LedgerCore $client)
    {
    }

    /**
     * Reserves funds on an account (reducing `available` without moving
     * money) until captured or released. `idempotency_key` is required by the
     * API: pass your own to make retries safe, or the SDK generates a UUID v4.
     *
     * @param array{account_id: string, amount: array{asset: string, amount: string}, ledger_id?: string, idempotency_key?: string, expires_at?: string, metadata?: array<string, string|int|float|bool>, movement?: array{id: string, stage: string}} $params
     *        `movement` creates the hold as a stage of a staged movement
     *        (usually `authorize` or `dispatch`).
     *
     * @return array<string, mixed> The hold.
     */
    public function create(array $params): array
    {
        $params['idempotency_key'] ??= LedgerCore::uuid();

        return $this->client->request('POST', '/v1/holds', [], $params);
    }

    /** @return array<string, mixed> */
    public function get(string $id): array
    {
        return $this->client->request('GET', '/v1/holds/' . rawurlencode($id));
    }

    /**
     * Finalizes the hold, fully or partially (the remainder is released).
     * Capture does not create the transaction: post it and link it via
     * `transaction_id`.
     *
     * @param array{amount?: array{asset: string, amount: string}, transaction_id?: string, movement?: array{id: string, stage: string}} $params
     *        `movement` is the movement the hold belongs to and the stage of
     *        the capture.
     *
     * @return array<string, mixed> The captured hold.
     */
    public function capture(string $id, array $params = []): array
    {
        return $this->client->request('POST', '/v1/holds/' . rawurlencode($id) . '/capture', [], $params);
    }

    /**
     * Frees the reserved funds without moving money.
     *
     * @param array{movement?: array{id: string, stage: string}} $params
     *        `movement` is the movement the hold belongs to and the stage of
     *        the release.
     *
     * @return array<string, mixed> The released hold.
     */
    public function release(string $id, array $params = []): array
    {
        return $this->client->request('POST', '/v1/holds/' . rawurlencode($id) . '/release', [], $params === [] ? null : $params);
    }
}
