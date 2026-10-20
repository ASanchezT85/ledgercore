<?php

// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: MIT

declare(strict_types=1);

namespace LedgerCore\Resources;

use LedgerCore\LedgerCore;

final class FxQuotes
{
    public function __construct(private readonly LedgerCore $client)
    {
    }

    /**
     * Records an immutable rate: 1 unit of `base_asset` is `rate` units of
     * `quote_asset`, in major units. `rate` is a decimal string (greater than
     * zero, at most 18 fractional digits), never a float. Not idempotent:
     * every call creates a new quote.
     *
     * @param array{base_asset: string, quote_asset: string, rate: string, source: string, expires_at: string, quoted_at?: string} $params
     *
     * @return array<string, mixed> The quote.
     */
    public function create(array $params): array
    {
        return $this->client->request('POST', '/v1/fx-quotes', [], $params);
    }

    /** @return array<string, mixed> */
    public function get(string $id): array
    {
        return $this->client->request('GET', '/v1/fx-quotes/' . rawurlencode($id));
    }
}
