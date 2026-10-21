<?php

// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: MIT

declare(strict_types=1);

namespace LedgerCore\Resources;

use LedgerCore\LedgerCore;

final class TrialBalance
{
    public function __construct(private readonly LedgerCore $client)
    {
    }

    /**
     * Trial balance of a ledger, optionally reconstructed as of an instant.
     * With $from, each row sums only the movements in [$from, $asOf] ($asOf
     * defaults to now): a period result.
     *
     * @return array<string, mixed> ['ledger_id', 'from'?, 'as_of', 'rows', 'totals']
     */
    public function get(string $ledgerId, ?string $asOf = null, ?string $from = null): array
    {
        return $this->client->request('GET', '/v1/trial-balance', [
            'ledger_id' => $ledgerId,
            'from' => $from,
            'as_of' => $asOf,
        ]);
    }
}
