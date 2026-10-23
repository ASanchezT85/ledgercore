# Webhooks: what your endpoint can rely on

Delivery is **at-least-once and not ordered**. Your endpoint will see the same
event twice, events out of order, and sometimes not see one at all (it was down,
or the delivery went `dead` after 5 attempts). The contract below is how to
build a correct view anyway.

## What each delivery carries

| Where | Field | Use |
|---|---|---|
| Header `X-LedgerCore-Event-Id` (and `id` in the body) | UUID of the event | **Dedupe key.** Stable across retries, manual retries and NATS redeliveries. |
| Header `X-LedgerCore-Sequence` (and `sequence` in `GET /v1/webhook-deliveries`) | integer, 1, 2, 3... | **Order and gap detection.** Per subscription, gapless, assigned in commit order. |
| Header `X-LedgerCore-Event-Type` | e.g. `ledger.transaction.posted` | Routing. |
| Header `X-LedgerCore-Signature` | `t=<unix>,v1=<hex>` | Authenticity; see [webhooks-rotacion-secretos.md](webhooks-rotacion-secretos.md). |
| Body | the event envelope (`id`, `type`, `tenant_id`, `occurred_at`, `version`, `data`) | The event. |

The sequence is per **subscription**, not global: two subscriptions to the same
events number them independently, and a duplicate or a retry never consumes a
number. `X-LedgerCore-Sequence` is not covered by the signature (the body is);
treat it as a hint and confirm with the listing below when it matters.

## The rules

1. **Verify the signature, then dedupe by event id.** If you have already
   processed that id, answer `2xx` and do nothing. Store processed ids at least
   as long as the retry horizon (backoff is 1m, 5m, 30m, 2h, 12h: about 15 h).
2. **Order by sequence.** Keep `last_applied`. If `sequence == last_applied + 1`
   apply it. If `sequence <= last_applied` it is old or a duplicate: ack and
   ignore. If `sequence > last_applied + 1` there is a **gap**: do not apply it
   yet; park it and go to step 3.
3. **Fill a gap (or catch up after downtime) by asking for what you missed:**

   ```
   GET /v1/webhook-deliveries?subscription_id=<id>&after_sequence=<last_applied>&limit=200
   ```

   It returns that subscription's deliveries with a greater sequence, **oldest
   first**, whatever their status (`delivered`, `failed`, `dead`, `pending`),
   each with its full `payload` (the same signed envelope). Apply them in order
   and repeat with the last sequence you got until the page is empty. This path
   does not use `next_cursor`: advance `after_sequence` instead. Replay
   needs `subscription_id`.
4. **Redelivery of a stuck one:** `POST /v1/webhook-deliveries/{id}/retry`
   re-enqueues a `failed` or `dead` delivery with the same event id and the same
   sequence, so rules 1 and 2 absorb it.
5. **Balances are never rebuilt from events alone.** The ledger is the source
   of truth: if your view is in doubt (long outage, deploy that dropped events,
   anything that smells), re-read the balances and the transaction list from the
   ledger API and resume from the current head of the sequence. Events tell you
   *when to look*; they are not a second copy of the books.

## Minimal receiver

```text
on POST /hook:
  verify signature            -> 401 if bad
  if seen(event_id):          return 200
  seq = header sequence
  if seq == last_applied + 1: apply; last_applied = seq; mark seen; drain parked
  elif seq > last_applied+1:  park(seq, event); catch_up(after=last_applied)
  else:                       return 200            # old
  return 200

catch_up(after):
  loop: page = GET deliveries?subscription_id&after_sequence=after
        apply each in order; after = last sequence; stop when page is empty
```

Answer `2xx` quickly and do the work after; any other status (or a timeout)
counts as a failed attempt.
