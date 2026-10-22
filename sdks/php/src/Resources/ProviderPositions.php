<?php

// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: MIT

declare(strict_types=1);

namespace LedgerCore\Resources;

use LedgerCore\LedgerCore;

final class ProviderPositions
{
    public function __construct(private readonly LedgerCore $client)
    {
    }

    /**
     * Net position against every counterparty (provider), per asset. With
     * $ledgerId, that ledger only; without it, consolidated over the tenant.
     *
     * @return array<string, mixed> ['data' => [...], 'hint'?: string]
     */
    public function get(?string $ledgerId = null): array
    {
        return $this->client->request('GET', '/v1/provider-positions', ['ledger_id' => $ledgerId]);
    }
}
