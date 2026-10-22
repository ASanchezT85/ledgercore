<?php

// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: MIT

declare(strict_types=1);

namespace LedgerCore\Tests;

use LedgerCore\RequestSigner;
use PHPUnit\Framework\TestCase;

/** Replays the normative vectors shared with Go and TypeScript (ADR-023). */
final class RequestSignerTest extends TestCase
{
    /** @return array<string, mixed> */
    private static function vectors(): array
    {
        $file = __DIR__ . '/../../../contracts/test-vectors/request-signatures.json';
        /** @var array<string, mixed> */
        return json_decode((string) file_get_contents($file), true, 512, JSON_THROW_ON_ERROR);
    }

    /** @return iterable<string, array{array<string, mixed>}> */
    public static function signatureVectors(): iterable
    {
        foreach (self::vectors()['vectors'] as $v) {
            yield $v['name'] => [$v];
        }
    }

    /** @param array<string, mixed> $v */
    #[\PHPUnit\Framework\Attributes\DataProvider('signatureVectors')]
    public function testReproducesVector(array $v): void
    {
        $r = $v['request'];
        $bodyHash = RequestSigner::bodySha256($r['body']);
        self::assertSame($v['expected']['body_sha256'], $bodyHash);

        $canonical = RequestSigner::canonicalRequest(
            $r['method'],
            $r['host'],
            $r['path'],
            $r['query'],
            $r['idempotency_key'],
            $v['api_key'],
            $v['timestamp'],
            $v['nonce'],
            $bodyHash,
        );
        self::assertSame($v['expected']['canonical'], $canonical);
        self::assertSame($v['expected']['signature'], RequestSigner::sign($v['secret'], $canonical));
    }

    /** @return iterable<string, array{string, string}> */
    public static function queryCases(): iterable
    {
        foreach (self::vectors()['query_cases'] as $c) {
            yield "'{$c['raw']}'" => [$c['raw'], $c['canonical']];
        }
    }

    #[\PHPUnit\Framework\Attributes\DataProvider('queryCases')]
    public function testCanonicalQuery(string $raw, string $canonical): void
    {
        self::assertSame($canonical, RequestSigner::canonicalQuery($raw));
    }

    /** @return iterable<string, array{string}> */
    public static function invalidQueries(): iterable
    {
        foreach (self::vectors()['invalid_queries'] as $q) {
            yield $q => [$q];
        }
    }

    #[\PHPUnit\Framework\Attributes\DataProvider('invalidQueries')]
    public function testRejectsMalformedPercentEscapes(string $raw): void
    {
        $this->expectException(\InvalidArgumentException::class);
        RequestSigner::canonicalQuery($raw);
    }

    public function testRejectsMalformedPercentEscapeInPath(): void
    {
        $this->expectException(\InvalidArgumentException::class);
        RequestSigner::canonicalRequest('GET', 'h', '/v1/a%zz', '', '', 'ak_x', '1', 'n', '');
    }

    public function testPathKeepsPlusLiteralAndDefaultsToSlash(): void
    {
        $c = static fn (string $path): string => explode("\n", RequestSigner::canonicalRequest('GET', 'h', $path, '', '', 'k', '1', 'n', 'b'))[3];
        self::assertSame('/', $c(''));
        self::assertSame('/a%2Bb', $c('/a+b'));
        self::assertSame('/a%2Fb/c', $c('/a%2fb/c'));
    }

    public function testWindow(): void
    {
        $w = self::vectors()['window'];
        foreach ($w['cases'] as $case) {
            self::assertSame(
                $case['ok'],
                RequestSigner::isWithinWindow($case['timestamp'], $w['now']),
                "timestamp '{$case['timestamp']}'",
            );
        }
    }

    public function testNonces(): void
    {
        $n = self::vectors()['nonces'];
        foreach ($n['valid'] as $nonce) {
            self::assertTrue(RequestSigner::isValidNonce($nonce), $nonce);
        }
        foreach ($n['invalid'] as $nonce) {
            self::assertFalse(RequestSigner::isValidNonce($nonce), $nonce);
        }
        self::assertFalse(RequestSigner::isValidNonce("0123456789abcdef\n")); // no trailing-newline slip
    }

    public function testNewNonceIsValidAndUnique(): void
    {
        $seen = [];
        for ($i = 0; $i < 50; ++$i) {
            $nonce = RequestSigner::newNonce();
            self::assertTrue(RequestSigner::isValidNonce($nonce));
            $seen[$nonce] = true;
        }
        self::assertCount(50, $seen);
    }
}
