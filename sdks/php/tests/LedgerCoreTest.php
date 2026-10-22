<?php

// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: MIT

declare(strict_types=1);

namespace LedgerCore\Tests;

use LedgerCore\Exception\AuthenticationException;
use LedgerCore\Exception\LedgerCoreException;
use LedgerCore\ErrorCode;
use LedgerCore\LedgerCore;
use PHPUnit\Framework\TestCase;

final class LedgerCoreTest extends TestCase
{
    private const KEY = 'lk_sandbox_test';
    private const BASE = 'http://api.test';

    private FakeTransport $transport;
    private int $now = 1_753_000_000;

    protected function setUp(): void
    {
        $this->transport = new FakeTransport();
    }

    /** Legacy (lk_) client; its once-per-instance deprecation notice is silenced here. */
    private function client(): LedgerCore
    {
        return @new LedgerCore([
            'api_key' => self::KEY,
            'base_url' => self::BASE,
            'transport' => $this->transport,
            'clock' => fn (): int => $this->now,
        ]);
    }

    public function testExchangesApiKeyOnceAndCachesJwt(): void
    {
        $this->transport->queueToken('jwt-1');
        $this->transport->queue(200, ['data' => []]);
        $this->transport->queue(200, ['data' => []]);

        $lc = $this->client();
        $lc->ledgers->list();
        $lc->ledgers->list();

        self::assertCount(3, $this->transport->calls);
        self::assertSame(self::BASE . '/v1/auth/token', $this->transport->calls[0]['url']);
        self::assertSame(['api_key' => self::KEY], $this->transport->calls[0]['body']);
        self::assertSame('Bearer jwt-1', $this->transport->calls[1]['headers']['Authorization']);
        self::assertSame('Bearer jwt-1', $this->transport->calls[2]['headers']['Authorization']);
    }

    public function testRenewsTokenWhenUnderSixtySecondsRemain(): void
    {
        $this->transport->queueToken('jwt-1', 900);
        $this->transport->queue(200, ['data' => []]);
        $this->transport->queueToken('jwt-2', 900);
        $this->transport->queue(200, ['data' => []]);

        $lc = $this->client();
        $lc->ledgers->list();
        $this->now += 841; // 59 s of validity left -> under the 60 s skew
        $lc->ledgers->list();

        self::assertSame(self::BASE . '/v1/auth/token', $this->transport->calls[2]['url']);
        self::assertSame('Bearer jwt-2', $this->transport->calls[3]['headers']['Authorization']);
    }

    public function testRetriesExactlyOnceWithFreshTokenOn401(): void
    {
        $this->transport->queueToken('jwt-1');
        $this->transport->queue(401, ['error' => ['code' => 'unauthorized', 'message' => 'expired']]);
        $this->transport->queueToken('jwt-2');
        $this->transport->queue(200, ['data' => [['id' => 'l1']]]);

        $page = $this->client()->ledgers->list();

        self::assertCount(1, $page['data']);
        self::assertSame('Bearer jwt-2', $this->transport->calls[3]['headers']['Authorization']);
    }

    public function testDoesNotLoopOnRepeated401s(): void
    {
        $this->transport->queueToken('jwt-1');
        $this->transport->queue(401, ['error' => ['code' => 'unauthorized', 'message' => 'nope']]);
        $this->transport->queueToken('jwt-2');
        $this->transport->queue(401, ['error' => ['code' => 'unauthorized', 'message' => 'nope']]);

        try {
            $this->client()->ledgers->list();
            self::fail('expected LedgerCoreException');
        } catch (LedgerCoreException $e) {
            self::assertSame(401, $e->status);
            self::assertSame('unauthorized', $e->errorCode);
        }
        self::assertCount(4, $this->transport->calls);
    }

    public function testRaisesAuthenticationExceptionWhenKeyIsRejected(): void
    {
        $this->transport->queue(401, ['error' => ['code' => 'unauthorized', 'message' => 'bad key']]);

        $this->expectException(AuthenticationException::class);
        $this->client()->ledgers->list();
    }

    public function testSendsCallerIdempotencyKeyAsIs(): void
    {
        $this->transport->queueToken();
        $this->transport->queue(201, ['id' => 't1']);

        $this->client()->transactions->create([
            'ledger_id' => 'l1',
            'idempotency_key' => 'dep-2026-0001',
            'postings' => [],
        ]);

        self::assertSame('dep-2026-0001', $this->transport->calls[1]['body']['idempotency_key']);
    }

    public function testGeneratesUuidV4WhenNoIdempotencyKeyGiven(): void
    {
        $this->transport->queueToken();
        $this->transport->queue(201, ['id' => 't1']);

        $this->client()->transactions->create(['ledger_id' => 'l1', 'postings' => []]);

        $sent = $this->transport->calls[1]['body']['idempotency_key'];
        self::assertMatchesRegularExpression(
            '/^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/',
            $sent,
        );
    }

    public function testSurfacesTypedErrorWithStatusCodeAndRequestIdFromErrorBody(): void
    {
        $this->transport->queueToken();
        $this->transport->queue(
            422,
            ['error' => ['code' => 'unbalanced_transaction', 'message' => 'debits != credits', 'request_id' => 'req-42']],
        );

        try {
            $this->client()->transactions->create(['ledger_id' => 'l1', 'postings' => []]);
            self::fail('expected LedgerCoreException');
        } catch (LedgerCoreException $e) {
            self::assertSame(422, $e->status);
            self::assertSame('unbalanced_transaction', $e->errorCode);
            self::assertSame('debits != credits', $e->getMessage());
            self::assertSame('req-42', $e->requestId);
        }
    }

    public function testFallsBackToRequestIdHeaderWhenBodyLacksIt(): void
    {
        $this->transport->queueToken();
        $this->transport->queue(
            503,
            ['error' => ['code' => 'service_unavailable', 'message' => 'down']],
            ['x-request-id' => 'req-h'],
        );

        try {
            $this->client()->ledgers->list();
            self::fail('expected LedgerCoreException');
        } catch (LedgerCoreException $e) {
            self::assertSame('service_unavailable', $e->errorCode);
            self::assertSame('req-h', $e->requestId);
        }
    }

    public function testSurfacesInvalidCursorForMalformedPaginationCursor(): void
    {
        $this->transport->queueToken();
        $this->transport->queue(
            400,
            ['error' => ['code' => 'invalid_cursor', 'message' => 'malformed cursor', 'request_id' => 'req-c']],
        );

        try {
            $this->client()->ledgers->list(cursor: 'garbage');
            self::fail('expected LedgerCoreException');
        } catch (LedgerCoreException $e) {
            self::assertSame(400, $e->status);
            self::assertSame('invalid_cursor', $e->errorCode);
            self::assertSame('req-c', $e->requestId);
        }
    }

    public function testWebhookListPassesLimitAndCursor(): void
    {
        $this->transport->queueToken();
        $this->transport->queue(200, ['data' => [['id' => 's1']], 'next_cursor' => 'c2']);

        $page = $this->client()->webhooks->list(limit: 1, cursor: 'c1');

        self::assertSame(self::BASE . '/v1/webhook-subscriptions?limit=1&cursor=c1', $this->transport->calls[1]['url']);
        self::assertSame('c2', $page['next_cursor']);
    }

    public function testListAllFollowsNextCursorUntilNull(): void
    {
        $this->transport->queueToken();
        $this->transport->queue(200, ['data' => [['id' => 'l1'], ['id' => 'l2']], 'next_cursor' => 'c2']);
        $this->transport->queue(200, ['data' => [['id' => 'l3']], 'next_cursor' => null]);

        $ids = [];
        foreach ($this->client()->ledgers->listAll(limit: 2) as $ledger) {
            $ids[] = $ledger['id'];
        }

        self::assertSame(['l1', 'l2', 'l3'], $ids);
        self::assertSame(self::BASE . '/v1/ledgers?limit=2', $this->transport->calls[1]['url']);
        self::assertSame(self::BASE . '/v1/ledgers?limit=2&cursor=c2', $this->transport->calls[2]['url']);
    }

    public function testRotateSecretExposesPreviousSecretExpiresAt(): void
    {
        $this->transport->queueToken();
        $this->transport->queue(200, [
            'id' => 'ws1',
            'secret' => 'lcwh_new',
            'previous_secret_expires_at' => '2026-07-29T12:00:00Z',
        ]);

        $rotated = $this->client()->webhooks->rotateSecret('ws1');

        self::assertSame('lcwh_new', $rotated['secret']);
        self::assertSame('2026-07-29T12:00:00Z', $rotated['previous_secret_expires_at']);
    }

    public function testAccountUpdateSendsPatchWithGivenFields(): void
    {
        $this->transport->queueToken();
        $this->transport->queue(200, ['id' => 'a1', 'status' => 'frozen', 'allow_negative' => false]);

        $account = $this->client()->accounts->update('a1', ['status' => 'frozen']);

        self::assertSame('frozen', $account['status']);
        self::assertSame('PATCH', $this->transport->calls[1]['method']);
        self::assertSame(self::BASE . '/v1/accounts/a1', $this->transport->calls[1]['url']);
        self::assertSame(['status' => 'frozen'], $this->transport->calls[1]['body']);
    }

    public function testAccountFreezeAndUnfreezePostTheReasonToTheSubtreeEndpoints(): void
    {
        $this->transport->queueToken();
        $this->transport->queue(200, ['data' => [['id' => 'p1', 'status' => 'frozen', 'freeze_mode' => 'debits']]]);
        $this->transport->queue(200, ['data' => [['id' => 'p1', 'status' => 'active']]]);

        $accounts = $this->client()->accounts;
        $frozen = $accounts->freeze('p1', ['mode' => 'debits', 'reason' => 'court order', 'case_ref' => 'CASE-7']);
        $thawed = $accounts->unfreeze('p1', ['reason' => 'cleared']);

        self::assertSame('debits', $frozen['data'][0]['freeze_mode']);
        self::assertSame('POST', $this->transport->calls[1]['method']);
        self::assertSame(self::BASE . '/v1/accounts/p1/freeze', $this->transport->calls[1]['url']);
        self::assertSame(['mode' => 'debits', 'reason' => 'court order', 'case_ref' => 'CASE-7'], $this->transport->calls[1]['body']);
        self::assertSame('active', $thawed['data'][0]['status']);
        self::assertSame(self::BASE . '/v1/accounts/p1/unfreeze', $this->transport->calls[2]['url']);
        self::assertSame(['reason' => 'cleared'], $this->transport->calls[2]['body']);
    }

    public function testLedgerProviderFreezeAndUnfreezePostToTheProviderEndpoints(): void
    {
        $this->transport->queueToken();
        $this->transport->queue(200, ['data' => [['id' => 'c1', 'status' => 'frozen']]]);
        $this->transport->queue(200, ['data' => [['id' => 'c1', 'status' => 'active']]]);

        $ledgers = $this->client()->ledgers;
        $frozen = $ledgers->freezeProvider('l1', 'psp_z', ['reason' => 'insolvency', 'case_ref' => 'CASE-12']);
        $thawed = $ledgers->unfreezeProvider('l1', 'psp_z', ['reason' => 'reinstated']);

        self::assertSame('frozen', $frozen['data'][0]['status']);
        self::assertSame('POST', $this->transport->calls[1]['method']);
        self::assertSame(self::BASE . '/v1/ledgers/l1/providers/psp_z/freeze', $this->transport->calls[1]['url']);
        self::assertSame(['reason' => 'insolvency', 'case_ref' => 'CASE-12'], $this->transport->calls[1]['body']);
        self::assertSame('active', $thawed['data'][0]['status']);
        self::assertSame(self::BASE . '/v1/ledgers/l1/providers/psp_z/unfreeze', $this->transport->calls[2]['url']);
    }

    public function testLedgerMetadataPolicyAndCoverage(): void
    {
        $this->transport->queueToken();
        $this->transport->queue(200, ['id' => 'l1', 'metadata_policy' => ['transaction_keys' => ['order_id'], 'account_keys' => null]]);
        $this->transport->queue(200, ['ledger_id' => 'l1', 'covered' => true, 'data' => []]);

        $lc = $this->client();
        $ledger = $lc->ledgers->setMetadataPolicy('l1', ['transaction_keys' => ['order_id']]);
        $coverage = $lc->ledgers->coverage('l1');

        self::assertSame(['order_id'], $ledger['metadata_policy']['transaction_keys']);
        self::assertSame('PUT', $this->transport->calls[1]['method']);
        self::assertSame(self::BASE . '/v1/ledgers/l1/metadata-policy', $this->transport->calls[1]['url']);
        self::assertSame(['transaction_keys' => ['order_id']], $this->transport->calls[1]['body']);
        self::assertTrue($coverage['covered']);
        self::assertSame(self::BASE . '/v1/ledgers/l1/coverage', $this->transport->calls[2]['url']);
    }

    public function testLedgerCoverageAsOfAndSnapshots(): void
    {
        $snap = ['id' => 's1', 'ledger_id' => 'l1', 'as_of' => '2026-09-30T23:59:59Z', 'snapshot_hash' => 'ab', 'covered' => true, 'data' => []];
        $this->transport->queueToken();
        $this->transport->queue(200, ['ledger_id' => 'l1', 'as_of' => '2026-09-30T23:59:59Z', 'covered' => true, 'data' => []]);
        $this->transport->queue(201, $snap);
        $this->transport->queue(200, ['data' => [$snap], 'next_cursor' => null]);
        $this->transport->queue(200, $snap);

        $lc = $this->client();
        $report = $lc->ledgers->coverage('l1', '2026-09-30T23:59:59Z');
        $created = $lc->ledgers->createCoverageSnapshot('l1', '2026-09-30T23:59:59Z');
        $page = $lc->ledgers->listCoverageSnapshots('l1');
        $got = $lc->ledgers->getCoverageSnapshot('s1');

        self::assertSame('2026-09-30T23:59:59Z', $report['as_of']);
        self::assertSame(self::BASE . '/v1/ledgers/l1/coverage?as_of=2026-09-30T23%3A59%3A59Z', $this->transport->calls[1]['url']);
        self::assertSame('POST', $this->transport->calls[2]['method']);
        self::assertSame(self::BASE . '/v1/ledgers/l1/coverage-snapshots', $this->transport->calls[2]['url']);
        self::assertSame(['as_of' => '2026-09-30T23:59:59Z'], $this->transport->calls[2]['body']);
        self::assertSame('ab', $created['snapshot_hash']);
        self::assertSame('s1', $page['data'][0]['id']);
        self::assertSame(self::BASE . '/v1/coverage-snapshots/s1', $this->transport->calls[4]['url']);
        self::assertSame('s1', $got['id']);
    }

    public function testLedgerSetFxPolicy(): void
    {
        $this->transport->queueToken();
        $this->transport->queue(200, ['id' => 'l1', 'require_fx_quote' => true]);

        $ledger = $this->client()->ledgers->setFxPolicy('l1', true);

        self::assertTrue($ledger['require_fx_quote']);
        self::assertSame('PUT', $this->transport->calls[1]['method']);
        self::assertSame(self::BASE . '/v1/ledgers/l1/fx-policy', $this->transport->calls[1]['url']);
        self::assertSame(['require_fx_quote' => true], $this->transport->calls[1]['body']);
    }

    public function testTransactionDiscardPostsToDiscard(): void
    {
        $this->transport->queueToken();
        $this->transport->queue(200, ['id' => 't1', 'status' => 'discarded', 'posted_at' => null]);

        $txn = $this->client()->transactions->discard('t1');

        self::assertSame('discarded', $txn['status']);
        self::assertSame('POST', $this->transport->calls[1]['method']);
        self::assertSame(self::BASE . '/v1/transactions/t1/discard', $this->transport->calls[1]['url']);
    }

    private const UUID_V4 = '/^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/';

    public function testHoldCreateGeneratesIdempotencyKeyAndKeepsGivenOne(): void
    {
        $this->transport->queueToken();
        $this->transport->queue(201, ['id' => 'h1', 'status' => 'active']);
        $this->transport->queue(200, ['id' => 'h1', 'status' => 'active']);

        $lc = $this->client();
        $params = ['account_id' => 'a1', 'amount' => ['asset' => 'USD', 'amount' => '2500']];
        $lc->holds->create($params);
        $lc->holds->create($params + ['idempotency_key' => 'auth-1']);

        self::assertSame('POST', $this->transport->calls[1]['method']);
        self::assertSame(self::BASE . '/v1/holds', $this->transport->calls[1]['url']);
        self::assertMatchesRegularExpression(self::UUID_V4, $this->transport->calls[1]['body']['idempotency_key']);
        self::assertSame($params['amount'], $this->transport->calls[1]['body']['amount']);
        self::assertSame('auth-1', $this->transport->calls[2]['body']['idempotency_key']);
    }

    public function testHoldGetCaptureAndRelease(): void
    {
        $this->transport->queueToken();
        $this->transport->queue(200, ['id' => 'h1', 'status' => 'active']);
        $this->transport->queue(200, ['id' => 'h1', 'status' => 'captured', 'transaction_id' => 't1']);
        $this->transport->queue(200, ['id' => 'h1', 'status' => 'released']);

        $lc = $this->client();
        $lc->holds->get('h1');
        $captured = $lc->holds->capture('h1', ['amount' => ['asset' => 'USD', 'amount' => '2000'], 'transaction_id' => 't1']);
        $released = $lc->holds->release('h1');

        self::assertSame('captured', $captured['status']);
        self::assertSame('released', $released['status']);
        self::assertSame(self::BASE . '/v1/holds/h1', $this->transport->calls[1]['url']);
        self::assertSame('POST', $this->transport->calls[2]['method']);
        self::assertSame(self::BASE . '/v1/holds/h1/capture', $this->transport->calls[2]['url']);
        self::assertSame(
            ['amount' => ['asset' => 'USD', 'amount' => '2000'], 'transaction_id' => 't1'],
            $this->transport->calls[2]['body'],
        );
        self::assertSame(self::BASE . '/v1/holds/h1/release', $this->transport->calls[3]['url']);
        self::assertNull($this->transport->calls[3]['body']);
    }

    public function testTaggedWritesSendTheMovement(): void
    {
        $mv = ['id' => 'm1', 'stage' => 'fail'];
        $this->transport->queueToken();
        $this->transport->queue(201, ['id' => 'r1', 'status' => 'posted', 'movement' => $mv]);
        $this->transport->queue(201, ['id' => 'h1', 'status' => 'active', 'movement' => ['id' => 'm1', 'stage' => 'authorize']]);
        $this->transport->queue(200, ['id' => 'h1', 'status' => 'captured']);
        $this->transport->queue(200, ['id' => 'h1', 'status' => 'released']);

        $lc = $this->client();
        $reversed = $lc->transactions->reverse('t1', ['idempotency_key' => 'undo-1', 'movement' => $mv]);
        $lc->holds->create(['account_id' => 'a1', 'amount' => ['asset' => 'USD', 'amount' => '100'], 'movement' => ['id' => 'm1', 'stage' => 'authorize']]);
        $lc->holds->capture('h1', ['movement' => ['id' => 'm1', 'stage' => 'capture']]);
        $lc->holds->release('h1', ['movement' => $mv]);

        self::assertSame($mv, $reversed['movement']);
        self::assertSame($mv, $this->transport->calls[1]['body']['movement']);
        self::assertSame(['id' => 'm1', 'stage' => 'authorize'], $this->transport->calls[2]['body']['movement']);
        self::assertSame(['movement' => ['id' => 'm1', 'stage' => 'capture']], $this->transport->calls[3]['body']);
        self::assertSame(self::BASE . '/v1/holds/h1/release', $this->transport->calls[4]['url']);
        self::assertSame(['movement' => $mv], $this->transport->calls[4]['body']);
    }

    public function testMovementErrorCodesAreInTheCatalog(): void
    {
        foreach (['movement_stage_invalid', 'movement_closed', 'movement_required', 'movement_transit_overdrawn'] as $code) {
            self::assertContains($code, ErrorCode::ALL);
        }
    }

    public function testTransactionCreatePassesHoldIdAndAdjustsPeriodId(): void
    {
        $this->transport->queueToken();
        $this->transport->queue(201, ['id' => 't1', 'status' => 'posted', 'adjusts_period_id' => 'p1']);

        $this->client()->transactions->create([
            'ledger_id' => 'l1',
            'postings' => [],
            'hold_id' => 'h1',
            'adjusts_period_id' => 'p1',
        ]);

        self::assertSame('h1', $this->transport->calls[1]['body']['hold_id']);
        self::assertSame('p1', $this->transport->calls[1]['body']['adjusts_period_id']);
    }

    public function testPeriodsCreateListAndTransition(): void
    {
        $this->transport->queueToken();
        $this->transport->queue(201, ['id' => 'p1', 'status' => 'open']);
        $this->transport->queue(200, ['data' => [['id' => 'p1']], 'next_cursor' => null]);
        $this->transport->queue(200, ['id' => 'p1', 'status' => 'hard_closed']);

        $lc = $this->client();
        $body = ['ledger_id' => 'l1', 'name' => '2026-09', 'starts_at' => '2026-09-01T00:00:00Z', 'ends_at' => '2026-10-01T00:00:00Z'];
        $lc->periods->create($body);
        $page = $lc->periods->list('l1', limit: 5);
        $closed = $lc->periods->transition('p1', 'hard_closed');

        self::assertSame(self::BASE . '/v1/periods', $this->transport->calls[1]['url']);
        self::assertSame($body, $this->transport->calls[1]['body']);
        self::assertCount(1, $page['data']);
        self::assertSame(self::BASE . '/v1/periods?ledger_id=l1&limit=5', $this->transport->calls[2]['url']);
        self::assertSame('hard_closed', $closed['status']);
        self::assertSame('PATCH', $this->transport->calls[3]['method']);
        self::assertSame(self::BASE . '/v1/periods/p1', $this->transport->calls[3]['url']);
        self::assertSame(['status' => 'hard_closed'], $this->transport->calls[3]['body']);
    }

    public function testAdjustmentRequestCreateGeneratesIdempotencyKey(): void
    {
        $this->transport->queueToken();
        $this->transport->queue(201, ['id' => 'r1', 'status' => 'pending', 'request_hash' => 'ab']);

        $this->client()->adjustmentRequests->create([
            'ledger_id' => 'l1',
            'effective_at' => '2026-09-30T23:00:00Z',
            'adjusts_period_id' => 'p1',
            'postings' => [
                ['account_id' => 'a1', 'direction' => 'DEBIT', 'amount' => ['asset' => 'USD', 'amount' => '5000']],
                ['account_id' => 'a2', 'direction' => 'CREDIT', 'amount' => ['asset' => 'USD', 'amount' => '5000']],
            ],
        ]);

        self::assertSame(self::BASE . '/v1/adjustment-requests', $this->transport->calls[1]['url']);
        self::assertMatchesRegularExpression(self::UUID_V4, $this->transport->calls[1]['body']['idempotency_key']);
        self::assertSame('p1', $this->transport->calls[1]['body']['adjusts_period_id']);
    }

    public function testAdjustmentRequestListAllFiltersByStatusAndFollowsCursor(): void
    {
        $this->transport->queueToken();
        $this->transport->queue(200, ['data' => [['id' => 'r1']], 'next_cursor' => 'c1']);
        $this->transport->queue(200, ['data' => [['id' => 'r2']], 'next_cursor' => null]);

        $ids = [];
        foreach ($this->client()->adjustmentRequests->listAll('l1', 'pending', 1) as $request) {
            $ids[] = $request['id'];
        }

        self::assertSame(['r1', 'r2'], $ids);
        self::assertSame(self::BASE . '/v1/adjustment-requests?ledger_id=l1&status=pending&limit=1', $this->transport->calls[1]['url']);
        self::assertSame(self::BASE . '/v1/adjustment-requests?ledger_id=l1&status=pending&limit=1&cursor=c1', $this->transport->calls[2]['url']);
    }

    public function testAdjustmentRequestGetApproveRejectCancelExecute(): void
    {
        $this->transport->queueToken();
        $this->transport->queue(200, ['id' => 'r1', 'status' => 'pending']);
        $this->transport->queue(200, ['id' => 'r1', 'status' => 'pending']);
        $this->transport->queue(200, ['id' => 'r1', 'status' => 'rejected']);
        $this->transport->queue(200, ['id' => 'r1', 'status' => 'cancelled']);
        $this->transport->queue(201, ['id' => 't1', 'status' => 'posted', 'adjusts_period_id' => 'p1']);

        $lc = $this->client();
        $hash = str_repeat('a', 64);
        $lc->adjustmentRequests->get('r1');
        $lc->adjustmentRequests->approve('r1', $hash);
        $lc->adjustmentRequests->reject('r1');
        $lc->adjustmentRequests->cancel('r1');
        $txn = $lc->adjustmentRequests->execute('r1');

        self::assertSame('p1', $txn['adjusts_period_id']);
        $seen = array_map(
            static fn (array $c): string => $c['method'] . ' ' . $c['url'],
            array_slice($this->transport->calls, 1),
        );
        self::assertSame([
            'GET ' . self::BASE . '/v1/adjustment-requests/r1',
            'POST ' . self::BASE . '/v1/adjustment-requests/r1/approve',
            'POST ' . self::BASE . '/v1/adjustment-requests/r1/reject',
            'POST ' . self::BASE . '/v1/adjustment-requests/r1/cancel',
            'POST ' . self::BASE . '/v1/adjustment-requests/r1/execute',
        ], $seen);
        self::assertSame(['request_hash' => $hash], $this->transport->calls[2]['body']);
    }

    public function testAccountEntriesAndEntriesAll(): void
    {
        $this->transport->queueToken();
        $this->transport->queue(200, ['data' => [['id' => 'e1']], 'next_cursor' => 'c1']);
        $this->transport->queue(200, ['data' => [['id' => 'e2']], 'next_cursor' => 'c2']);
        $this->transport->queue(200, ['data' => [['id' => 'e3']], 'next_cursor' => null]);

        $lc = $this->client();
        $page = $lc->accounts->entries('a1', 'USD', 1);
        $ids = [];
        foreach ($lc->accounts->entriesAll('a1', 'USD', 1) as $entry) {
            $ids[] = $entry['id'];
        }

        self::assertSame('c1', $page['next_cursor']);
        self::assertSame(self::BASE . '/v1/accounts/a1/entries?asset=USD&limit=1', $this->transport->calls[1]['url']);
        self::assertSame(['e2', 'e3'], $ids);
        self::assertSame(self::BASE . '/v1/accounts/a1/entries?asset=USD&limit=1&cursor=c2', $this->transport->calls[3]['url']);
    }

    public function testFxQuotesCreateAndGet(): void
    {
        $this->transport->queueToken();
        $this->transport->queue(201, ['id' => 'q1', 'base_asset' => 'USD', 'quote_asset' => 'EUR', 'rate' => '0.9213']);
        $this->transport->queue(200, ['id' => 'q1']);

        $lc = $this->client();
        $params = ['base_asset' => 'USD', 'quote_asset' => 'EUR', 'rate' => '0.9213', 'source' => 'desk', 'expires_at' => '2026-10-19T12:05:00Z'];
        $created = $lc->fxQuotes->create($params);
        $lc->fxQuotes->get('q1');

        self::assertSame('0.9213', $created['rate']);
        self::assertSame('POST', $this->transport->calls[1]['method']);
        self::assertSame(self::BASE . '/v1/fx-quotes', $this->transport->calls[1]['url']);
        self::assertSame($params, $this->transport->calls[1]['body']);
        self::assertSame(self::BASE . '/v1/fx-quotes/q1', $this->transport->calls[2]['url']);
    }

    public function testPostingGroupCreateGeneratesIdempotencyKeyAndKeepsGivenOne(): void
    {
        $group = ['id' => 'g1', 'fx' => null, 'transactions' => [['id' => 't1', 'posting_group_id' => 'g1']]];
        $this->transport->queueToken();
        $this->transport->queue(201, $group);
        $this->transport->queue(200, $group);

        $lc = $this->client();
        $member = static fn (string $asset): array => ['postings' => [
            ['account_id' => 'a1', 'direction' => 'DEBIT', 'amount' => ['asset' => $asset, 'amount' => '100']],
            ['account_id' => 'a2', 'direction' => 'CREDIT', 'amount' => ['asset' => $asset, 'amount' => '100']],
        ]];
        $params = [
            'ledger_id' => 'l1',
            'fx' => ['quote_id' => 'q1', 'account_id' => 'fx1'],
            'transactions' => [$member('USD'), $member('EUR')],
        ];
        $created = $lc->postingGroups->create($params);
        $lc->postingGroups->create($params + ['idempotency_key' => 'fx-1']);

        self::assertSame('g1', $created['transactions'][0]['posting_group_id']);
        self::assertSame('POST', $this->transport->calls[1]['method']);
        self::assertSame(self::BASE . '/v1/posting-groups', $this->transport->calls[1]['url']);
        self::assertMatchesRegularExpression(self::UUID_V4, $this->transport->calls[1]['body']['idempotency_key']);
        self::assertSame($params['fx'], $this->transport->calls[1]['body']['fx']);
        self::assertSame($params['transactions'], $this->transport->calls[1]['body']['transactions']);
        self::assertSame('fx-1', $this->transport->calls[2]['body']['idempotency_key']);
    }

    public function testPostingGroupGet(): void
    {
        $this->transport->queueToken();
        $this->transport->queue(200, ['id' => 'g1']);

        $this->client()->postingGroups->get('g1');

        self::assertSame(self::BASE . '/v1/posting-groups/g1', $this->transport->calls[1]['url']);
    }

    public function testPostingRulesCreateListAndGet(): void
    {
        $rule = ['id' => 'r1', 'event_type' => 'card.settled', 'version' => 1, 'rule_hash' => 'ab'];
        $this->transport->queueToken();
        $this->transport->queue(201, $rule);
        $this->transport->queue(200, ['data' => [$rule], 'next_cursor' => null]);
        $this->transport->queue(200, $rule);

        $lc = $this->client();
        $params = ['ledger_id' => 'l1', 'event_type' => 'card.settled', 'lines' => [
            ['account' => 'clearing', 'direction' => 'DEBIT', 'amount' => 'gross'],
            ['account' => 'wallet', 'direction' => 'CREDIT', 'amount' => 'gross'],
        ]];
        $created = $lc->postingRules->create($params);
        $page = $lc->postingRules->list('l1', 'card.settled', 10);
        $lc->postingRules->get('r1');

        self::assertSame(1, $created['version']);
        self::assertCount(1, $page['data']);
        self::assertSame('POST', $this->transport->calls[1]['method']);
        self::assertSame(self::BASE . '/v1/posting-rules', $this->transport->calls[1]['url']);
        self::assertSame($params, $this->transport->calls[1]['body']);
        self::assertSame(self::BASE . '/v1/posting-rules?ledger_id=l1&event_type=card.settled&limit=10', $this->transport->calls[2]['url']);
        self::assertSame(self::BASE . '/v1/posting-rules/r1', $this->transport->calls[3]['url']);
    }

    public function testPostingEventCreateGeneratesIdempotencyKeyAndKeepsGivenOne(): void
    {
        $event = ['id' => 'e1', 'rule_version' => 1, 'transaction' => ['id' => 't1', 'posting_rule_id' => 'r1']];
        $this->transport->queueToken();
        $this->transport->queue(201, $event);
        $this->transport->queue(200, $event);

        $lc = $this->client();
        $params = [
            'ledger_id' => 'l1',
            'event_type' => 'card.settled',
            'asset' => 'USD',
            'amounts' => ['gross' => '10000'],
            'accounts' => ['clearing' => 'a1', 'wallet' => 'a2'],
        ];
        $created = $lc->postingEvents->create($params);
        $lc->postingEvents->create($params + ['idempotency_key' => 'settle-1']);

        self::assertSame('r1', $created['transaction']['posting_rule_id']);
        self::assertSame('POST', $this->transport->calls[1]['method']);
        self::assertSame(self::BASE . '/v1/posting-events', $this->transport->calls[1]['url']);
        self::assertMatchesRegularExpression(self::UUID_V4, $this->transport->calls[1]['body']['idempotency_key']);
        self::assertSame($params['amounts'], $this->transport->calls[1]['body']['amounts']);
        self::assertSame($params['accounts'], $this->transport->calls[1]['body']['accounts']);
        self::assertSame('settle-1', $this->transport->calls[2]['body']['idempotency_key']);
    }

    public function testPostingEventGet(): void
    {
        $this->transport->queueToken();
        $this->transport->queue(200, ['id' => 'e1']);

        $this->client()->postingEvents->get('e1');

        self::assertSame(self::BASE . '/v1/posting-events/e1', $this->transport->calls[1]['url']);
    }

    public function testLedgerTransferCreateGeneratesIdempotencyKeyAndKeepsGivenOne(): void
    {
        $transfer = ['id' => 'x1', 'source' => ['transaction' => ['id' => 't1', 'transfer_id' => 'x1']]];
        $this->transport->queueToken();
        $this->transport->queue(201, $transfer);
        $this->transport->queue(200, $transfer);

        $lc = $this->client();
        $side = static fn (string $ledger, string $due): array => [
            'ledger_id' => $ledger,
            'due_account_id' => $due,
            'postings' => [
                ['account_id' => 'a1', 'direction' => 'DEBIT', 'amount' => ['asset' => 'USD', 'amount' => '100']],
                ['account_id' => $due, 'direction' => 'CREDIT', 'amount' => ['asset' => 'USD', 'amount' => '100']],
            ],
        ];
        $params = ['source' => $side('l1', 'd1'), 'target' => $side('l2', 'd2')];
        $created = $lc->ledgerTransfers->create($params);
        $lc->ledgerTransfers->create($params + ['idempotency_key' => 'xfer-1']);

        self::assertSame('x1', $created['source']['transaction']['transfer_id']);
        self::assertSame('POST', $this->transport->calls[1]['method']);
        self::assertSame(self::BASE . '/v1/ledger-transfers', $this->transport->calls[1]['url']);
        self::assertMatchesRegularExpression(self::UUID_V4, $this->transport->calls[1]['body']['idempotency_key']);
        self::assertSame($params['source'], $this->transport->calls[1]['body']['source']);
        self::assertSame($params['target'], $this->transport->calls[1]['body']['target']);
        self::assertSame('xfer-1', $this->transport->calls[2]['body']['idempotency_key']);
    }

    public function testLedgerTransferForwardsFx(): void
    {
        $this->transport->queueToken();
        $this->transport->queue(201, ['id' => 'x1']);
        $side = ['ledger_id' => 'l1', 'due_account_id' => 'd1', 'postings' => []];
        $fx = ['quote_id' => 'q1', 'account_id' => 'c1'];

        $this->client()->ledgerTransfers->create(['source' => $side, 'target' => $side, 'fx' => $fx]);

        self::assertSame($fx, $this->transport->calls[1]['body']['fx']);
    }

    public function testLedgerTransferGet(): void
    {
        $this->transport->queueToken();
        $this->transport->queue(200, ['id' => 'x1']);

        $this->client()->ledgerTransfers->get('x1');

        self::assertSame(self::BASE . '/v1/ledger-transfers/x1', $this->transport->calls[1]['url']);
    }

    public function testMovementOpenGeneratesIdempotencyKeyAndKeepsGivenOne(): void
    {
        $movement = ['id' => 'm1', 'ledger_id' => 'l1', 'type' => 'remittance', 'reference' => 'order-1', 'status' => 'open', 'fx_quote_id' => null, 'closed_at' => null, 'metadata' => []];
        $this->transport->queueToken();
        $this->transport->queue(201, $movement);
        $this->transport->queue(200, $movement);

        $lc = $this->client();
        $params = ['ledger_id' => 'l1', 'type' => 'remittance', 'reference' => 'order-1', 'metadata' => ['corridor' => 'US-MX']];
        $opened = $lc->movements->open($params);
        $replayed = $lc->movements->open($params + ['idempotency_key' => 'order-1:open']);

        self::assertSame('open', $opened['status']);
        self::assertSame('m1', $replayed['id']);
        self::assertSame('POST', $this->transport->calls[1]['method']);
        self::assertSame(self::BASE . '/v1/movements', $this->transport->calls[1]['url']);
        self::assertMatchesRegularExpression(self::UUID_V4, $this->transport->calls[1]['body']['idempotency_key']);
        self::assertSame('remittance', $this->transport->calls[1]['body']['type']);
        self::assertSame(['corridor' => 'US-MX'], $this->transport->calls[1]['body']['metadata']);
        self::assertSame('order-1:open', $this->transport->calls[2]['body']['idempotency_key']);
    }

    public function testMovementGet(): void
    {
        $this->transport->queueToken();
        $this->transport->queue(200, ['id' => 'm1']);

        $this->client()->movements->get('m1');

        self::assertSame('GET', $this->transport->calls[1]['method']);
        self::assertSame(self::BASE . '/v1/movements/m1', $this->transport->calls[1]['url']);
    }

    public function testMovementClosePostsTheOutcome(): void
    {
        $this->transport->queueToken();
        $this->transport->queue(200, ['id' => 'm1', 'status' => 'failed']);

        $this->client()->movements->close('m1', 'failed');

        self::assertSame('POST', $this->transport->calls[1]['method']);
        self::assertSame(self::BASE . '/v1/movements/m1/close', $this->transport->calls[1]['url']);
        self::assertSame(['outcome' => 'failed'], $this->transport->calls[1]['body']);
    }

    public function testMovementListTurnsFiltersIntoQueryParametersAndListAllPages(): void
    {
        $this->transport->queueToken();
        $this->transport->queue(200, ['data' => [['id' => 'm1']], 'next_cursor' => null]);
        $this->transport->queue(200, ['data' => [['id' => 'm2']], 'next_cursor' => 'c1']);
        $this->transport->queue(200, ['data' => [['id' => 'm3']], 'next_cursor' => null]);

        $lc = $this->client();
        $page = $lc->movements->list('l1', 'open', 'remittance', 'order-1', '2026-10-21T00:00:00Z', '2026-10-01T00:00:00Z', 10, 'c0');
        $ids = [];
        foreach ($lc->movements->listAll('l1', 'open') as $movement) {
            $ids[] = $movement['id'];
        }

        self::assertSame('m1', $page['data'][0]['id']);
        self::assertSame(
            self::BASE . '/v1/movements?ledger_id=l1&status=open&type=remittance&reference=order-1'
                . '&opened_before=2026-10-21T00%3A00%3A00Z&opened_after=2026-10-01T00%3A00%3A00Z&limit=10&cursor=c0',
            $this->transport->calls[1]['url'],
        );
        self::assertSame(['m2', 'm3'], $ids);
        self::assertSame(self::BASE . '/v1/movements?ledger_id=l1&status=open', $this->transport->calls[2]['url']);
        self::assertSame(self::BASE . '/v1/movements?ledger_id=l1&status=open&cursor=c1', $this->transport->calls[3]['url']);
    }

    public function testAccountCreateSendsTransit(): void
    {
        $this->transport->queueToken();
        $this->transport->queue(201, ['id' => 'a1', 'transit' => true]);

        $account = $this->client()->accounts->create(['ledger_id' => 'l1', 'name' => 'transit', 'type' => 'asset', 'normal_balance' => 'DEBIT', 'transit' => true]);

        self::assertTrue($account['transit']);
        self::assertTrue($this->transport->calls[1]['body']['transit']);
    }

    public function testBuildsQueryStringsFromParams(): void
    {
        $this->transport->queueToken();
        $this->transport->queue(200, ['ledger_id' => 'l1', 'as_of' => 'x', 'rows' => [], 'totals' => []]);

        $this->client()->trialBalance->get('l1', '2026-07-01T00:00:00Z');

        self::assertSame(
            self::BASE . '/v1/trial-balance?ledger_id=l1&as_of=2026-07-01T00%3A00%3A00Z',
            $this->transport->calls[1]['url'],
        );
    }

    public function testTrialBalanceSendsFromForAPeriod(): void
    {
        $this->transport->queueToken();
        $this->transport->queue(200, ['ledger_id' => 'l1', 'as_of' => 'x', 'rows' => [], 'totals' => []]);

        $this->client()->trialBalance->get('l1', '2026-10-31T23:59:59Z', '2026-10-01T00:00:00Z');

        self::assertSame(
            self::BASE . '/v1/trial-balance?ledger_id=l1&from=2026-10-01T00%3A00%3A00Z&as_of=2026-10-31T23%3A59%3A59Z',
            $this->transport->calls[1]['url'],
        );
    }

    // ---- Signed requests (ADR-023) ------------------------------------------

    private const AK = 'ak_sandbox_TESTVECTORKEY00001';
    private const SECRET = 'as_sandbox_TESTVECTORSECRETNOTREALxxxxxxxxxxxxxxxxxxxx';

    private function signedClient(string $baseUrl = self::BASE): LedgerCore
    {
        return new LedgerCore([
            'api_key' => self::AK,
            'api_secret' => self::SECRET,
            'base_url' => $baseUrl,
            'transport' => $this->transport,
            'clock' => fn (): int => $this->now,
        ]);
    }

    /**
     * Recomputes the signature without RequestSigner: the canonical is spelled
     * out line by line from the wire data.
     *
     * @param array{method: string, url: string, headers: array<string, string>, body: mixed, raw: ?string} $call
     */
    private static function expectedSignature(array $call, string $host, string $path, string $query, string $idempotencyKey): string
    {
        $h = $call['headers'];
        $canonical = implode("\n", [
            'LC1-HMAC-SHA256',
            $call['method'],
            $host,
            $path,
            $query,
            self::AK,
            $h['X-Timestamp'],
            $h['X-Nonce'],
            $idempotencyKey,
            hash('sha256', $call['raw'] ?? ''),
        ]);

        return hash_hmac('sha256', $canonical, self::SECRET);
    }

    public function testSignedGetCarriesFourHeadersAndNoBearerNorTokenExchange(): void
    {
        $this->transport->queueToken(); // must stay unused
        $this->transport->queue(200, ['data' => []]);

        $this->signedClient()->transactions->list('l1', 'posted', 10);

        self::assertCount(1, $this->transport->calls);
        $call = $this->transport->calls[0];
        self::assertSame(self::BASE . '/v1/transactions?ledger_id=l1&status=posted&limit=10', $call['url']);
        $h = $call['headers'];
        self::assertArrayNotHasKey('Authorization', $h);
        self::assertSame(self::AK, $h['X-Api-Key']);
        self::assertSame((string) $this->now, $h['X-Timestamp']);
        self::assertMatchesRegularExpression('/\A[A-Za-z0-9_-]{16,64}\z/', $h['X-Nonce']);
        self::assertSame(
            self::expectedSignature($call, 'api.test', '/v1/transactions', 'ledger_id=l1&limit=10&status=posted', ''),
            $h['X-Signature'],
        );
        self::assertNull($call['raw']);
    }

    public function testSignedPostSignsExactBodyAndIdempotencyKeyHeader(): void
    {
        $this->transport->queue(201, ['id' => 't1']);

        $this->signedClient()->request('POST', '/v1/transactions', [], ['ledger_id' => 'l1', 'description' => 'Cuentas ñandú'], false, 'dep-0001');

        $call = $this->transport->calls[0];
        self::assertSame('dep-0001', $call['headers']['Idempotency-Key']);
        self::assertSame('application/json', $call['headers']['Content-Type']);
        self::assertSame('{"ledger_id":"l1","description":"Cuentas \u00f1and\u00fa"}', $call['raw']);
        self::assertSame(
            self::expectedSignature($call, 'api.test', '/v1/transactions', '', 'dep-0001'),
            $call['headers']['X-Signature'],
        );
    }

    public function testSignedPostWithoutIdempotencyHeaderSignsEmptyLine(): void
    {
        $this->transport->queue(201, ['id' => 't1']);

        $this->signedClient()->transactions->create(['ledger_id' => 'l1', 'postings' => []]);

        $call = $this->transport->calls[0];
        self::assertArrayNotHasKey('Idempotency-Key', $call['headers']);
        self::assertSame(
            self::expectedSignature($call, 'api.test', '/v1/transactions', '', ''),
            $call['headers']['X-Signature'],
        );
    }

    public function testSignedPathIsSignedAsSentWithEncodedSegments(): void
    {
        $this->transport->queue(200, ['id' => 'l1']);

        $this->signedClient()->ledgers->get('a b/c');

        $call = $this->transport->calls[0];
        self::assertSame(self::BASE . '/v1/ledgers/a%20b%2Fc', $call['url']);
        self::assertSame(
            self::expectedSignature($call, 'api.test', '/v1/ledgers/a%20b%2Fc', '', ''),
            $call['headers']['X-Signature'],
        );
    }

    public function testSignedHostFollowsHostHeaderRules(): void
    {
        foreach ([
            ['http://API.Test:8080', 'api.test:8080'],
            ['http://api.test:80', 'api.test'],
            ['https://api.test:443', 'api.test'],
            ['https://Api.Test', 'api.test'],
            ['http://127.0.0.1:8080', '127.0.0.1:8080'],
        ] as [$base, $host]) {
            $this->transport = new FakeTransport();
            $this->transport->queue(200, ['data' => []]);
            $this->signedClient($base)->ledgers->list();
            $call = $this->transport->calls[0];
            self::assertSame(
                self::expectedSignature($call, $host, '/v1/ledgers', '', ''),
                $call['headers']['X-Signature'],
                $base,
            );
        }
    }

    public function testEveryAttemptGetsAFreshNonceAndTimestamp(): void
    {
        $this->transport->queue(200, ['data' => []]);
        $this->transport->queue(200, ['data' => []]);
        $lc = $this->signedClient();

        $lc->ledgers->list();
        $this->now += 7;
        $lc->ledgers->list();

        [$a, $b] = $this->transport->calls;
        self::assertNotSame($a['headers']['X-Nonce'], $b['headers']['X-Nonce']);
        self::assertSame((string) ($this->now - 7), $a['headers']['X-Timestamp']);
        self::assertSame((string) $this->now, $b['headers']['X-Timestamp']);
        self::assertNotSame($a['headers']['X-Signature'], $b['headers']['X-Signature']);
    }

    public function testSignedModeDoesNotRetryOn401AndSurfacesTheTypedError(): void
    {
        $this->transport->queue(401, ['error' => ['code' => 'timestamp_skew', 'message' => 'clock off', 'request_id' => 'r1']]);

        try {
            $this->signedClient()->ledgers->list();
            self::fail('expected AuthenticationException');
        } catch (AuthenticationException $e) {
            self::assertSame(401, $e->status);
            self::assertSame(ErrorCode::TIMESTAMP_SKEW, $e->errorCode);
            self::assertSame('r1', $e->requestId);
        }
        self::assertCount(1, $this->transport->calls);
    }

    public function testEnvironmentMismatchIs403AuthenticationException(): void
    {
        $this->transport->queue(403, ['error' => ['code' => 'environment_mismatch', 'message' => 'sandbox key on live']]);

        try {
            $this->signedClient()->ledgers->list();
            self::fail('expected AuthenticationException');
        } catch (AuthenticationException $e) {
            self::assertSame(403, $e->status);
            self::assertSame(ErrorCode::ENVIRONMENT_MISMATCH, $e->errorCode);
        }
    }

    public function testIpNotAllowedIs403AuthenticationException(): void
    {
        $this->transport->queue(403, ['error' => ['code' => 'ip_not_allowed', 'message' => 'this credential may not be used from 198.51.100.9']]);

        try {
            $this->signedClient()->ledgers->list();
            self::fail('expected AuthenticationException');
        } catch (AuthenticationException $e) {
            self::assertSame(403, $e->status);
            self::assertSame(ErrorCode::IP_NOT_ALLOWED, $e->errorCode);
        }
    }

    public function testPlainForbiddenStaysLedgerCoreException(): void
    {
        $this->transport->queue(403, ['error' => ['code' => 'forbidden', 'message' => 'scope']]);

        try {
            $this->signedClient()->ledgers->list();
            self::fail('expected LedgerCoreException');
        } catch (LedgerCoreException $e) {
            self::assertNotInstanceOf(AuthenticationException::class, $e);
        }
    }

    public function testNewErrorCodesAreInTheCatalog(): void
    {
        foreach (['signature_missing', 'signature_invalid', 'timestamp_skew', 'nonce_reused', 'credential_expired', 'credential_revoked', 'environment_mismatch', 'ip_not_allowed', 'legacy_credential_retired'] as $code) {
            self::assertContains($code, ErrorCode::ALL);
        }
    }

    public function testConstructorRejectsMismatchedCredentialParts(): void
    {
        $cases = [
            'ak without secret' => ['api_key' => self::AK],
            'ak with empty secret' => ['api_key' => self::AK, 'api_secret' => ''],
            'secret with lk key' => ['api_key' => 'lk_sandbox_x', 'api_secret' => self::SECRET],
        ];
        foreach ($cases as $name => $options) {
            try {
                new LedgerCore($options + ['transport' => $this->transport]);
                self::fail("expected InvalidArgumentException: {$name}");
            } catch (\InvalidArgumentException $e) {
                self::assertStringContainsString('api_secret', $e->getMessage(), $name);
                self::assertStringNotContainsString(self::SECRET, $e->getMessage(), $name);
            }
        }
    }

    public function testSignedModeNeedsAnAbsoluteBaseUrl(): void
    {
        $this->expectException(\InvalidArgumentException::class);
        $this->signedClient('not a url');
    }

    /** @return list<array{int, string}> */
    private function captureErrors(callable $fn): array
    {
        $seen = [];
        set_error_handler(static function (int $no, string $str) use (&$seen): bool {
            $seen[] = [$no, $str];

            return true;
        });
        try {
            $fn();
        } finally {
            restore_error_handler();
        }

        return $seen;
    }

    public function testLegacyKeyStillWorksAndWarnsOncePerInstance(): void
    {
        $this->transport->queueToken('jwt-1');
        $this->transport->queue(200, ['data' => []]);
        $this->transport->queue(200, ['data' => []]);

        $seen = $this->captureErrors(function (): void {
            $lc = new LedgerCore([
                'api_key' => self::KEY,
                'base_url' => self::BASE,
                'transport' => $this->transport,
                'clock' => fn (): int => $this->now,
            ]);
            $lc->ledgers->list();
            $lc->ledgers->list();
        });

        self::assertCount(1, $seen);
        self::assertSame(E_USER_DEPRECATED, $seen[0][0]);
        self::assertStringContainsString('2027-02-01', $seen[0][1]);
        self::assertSame('Bearer jwt-1', $this->transport->calls[1]['headers']['Authorization']);
        self::assertArrayNotHasKey('X-Signature', $this->transport->calls[1]['headers']);
    }

    public function testSignedModeRaisesNoDeprecation(): void
    {
        self::assertSame([], $this->captureErrors(fn () => $this->signedClient()));
    }

    public function testSecretNeverLeaksIntoMessagesOrDumps(): void
    {
        $lc = $this->signedClient();
        self::assertStringNotContainsString(self::SECRET, print_r($lc, true));
        self::assertStringNotContainsString(self::SECRET, var_export($lc->__debugInfo(), true));

        foreach ([[401, 'signature_invalid'], [500, 'internal']] as [$status, $code]) {
            $this->transport->queue($status, ['error' => ['code' => $code, 'message' => 'nope']]);
            try {
                $lc->ledgers->list();
                self::fail('expected an exception');
            } catch (LedgerCoreException $e) {
                self::assertStringNotContainsString(self::SECRET, $e->getMessage());
            }
        }
        foreach ($this->transport->calls as $call) {
            self::assertStringNotContainsString(self::SECRET, json_encode($call, JSON_THROW_ON_ERROR));
        }
    }
}
