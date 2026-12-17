# Event Delivery Pipeline: Splitting Webhook Delivery (and Notifications) Out of the Event Consumer

Status: DRAFT for discussion. No implementation until this is agreed.
Related: PR #156 (stopgap timeouts/DLQ fix), `docs/webhooks-feature-guide.md`.

## 1. Problem

The event consumer Lambda (`event_integration_consumer_lambda`, 60s timeout, SQS batch size 50,
2s batching window) does everything for a batch inline: parse, notification generation (DB work +
enqueue to email-service), webhook mapping, and webhook delivery over HTTP.

When tens of thousands of files are uploaded to a dataset (common, not frequent), a burst of
`FILES` / `CREATE_PACKAGE` events arrives within seconds. Webhook delivery is the slow, externally
dependent step: a slow or failing receiver holds the batch until the Lambda times out, SQS
redelivers the whole batch (re-sending webhooks), and after `maxReceiveCount=3` it lands in the DLQ.

PR #156 bounds each request (10s), stops delivery 5s before the Lambda deadline, and fixes the
visibility timeout. That stops the DLQ churn but makes the loss mode explicit: when a receiver is
slow, its remaining messages are **dropped** (logged). This doc proposes removing that tradeoff.

Evidence (Dev, Logs Insights over 2026-12-09 to 2026-12-17): consumer invocations are pinned at
the 60s Lambda limit. Of 1000 sampled invocations over 30s, 936 ran for exactly 60000 ms. Daily
averages were about 57s on 12/11 (2260 invocations) and 58s on 12/16 (1409 invocations), and the
Dev DLQ grew from 28,065 to 47,856 messages between 12/16 and 12/17. Both the event queue and
its DLQ still have the 30s default visibility timeout, below the 60s Lambda timeout. So batches
are timing out *and* being redelivered while still running, which multiplies the load. #156
addresses both (webhook deadline plus visibility timeout). What the invocations spend the 60s on
(slow webhook receivers vs pre-webhook DB work) is not yet established; follow-up tickets cover
this, and `docs/event-consumer-dlq-root-cause.md` has the full evidence and the queries still to run. This design addresses the remaining problem: with a slow receiver, #156 drops undelivered
webhooks at the deadline.

## 2. Goals / non-goals

Goals
- A slow, failing or rate-limiting receiver never delays event consumption, notifications, or
  other receivers.
- No silent loss: undeliverable webhooks end in a DLQ with an alarm, and can be redriven.
- Same code path for quiet traffic and bursts (no burst-detection branch).
- Per-receiver isolation and bounded concurrency/rate.

Non-goals (here)
- Collapsing/digesting bursts into fewer messages: see section 7, tracked separately.
- Ordering. We make **no ordering guarantees and no ordering claims**: event order reflects
  when each action completed (a 1 KB `b.dat` finishes uploading before a 1 TB `a.dat`, so its
  CREATE_PACKAGE fires first), so there is no meaningful order to preserve. Receivers must not
  assume one. Docs and code comments that imply ordering should be removed.

## 3. Proposed architecture

```
SNS -> event queue (standard) -> consumer Lambda
                                   |-- notifications (unchanged for now)
                                   |-- map -> enqueue webhook jobs
                                              v
                              webhook delivery queue -> delivery Lambda -> receivers
                                   |  (own DLQ + alarm)
```

- **Consumer Lambda** does parse, notifications, mapping, and enqueue only. Bounded work, no
  external HTTP.
- **Delivery queue** carries one job per (message, URL).
- **Delivery Lambda**: own timeout (sized for one request + retries), `maximum_concurrency` on the
  event source mapping, `ReportBatchItemFailures` so one failure redelivers only that job, and a
  visibility timeout of 6x its timeout. Retry/backoff uses SQS redelivery (and per-message
  `ChangeMessageVisibility` for backoff) instead of `time.Sleep`.
- Terraform already contains a commented-out `webhook_integration_queue` + consumer, so this
  matches earlier intent.

### Queue type: standard queue (decided)

No ordering guarantees, so a **standard queue** is used. FIFO (`MessageGroupId = URL`) and an
outbox table were considered; FIFO's only benefit here was per-URL ordering/isolation, which we
don't need, and it adds throughput limits and dedup-ID handling. An outbox table (DynamoDB or
Postgres, with `next_attempt_at` and a circuit breaker) stays an option if we later need per-URL
circuit breaking or replay tooling beyond SQS + DLQ.

Consequence to design for: in #156, serial sending per URL doubles as **pacing** (Slack allows
about one message per second), not just ordering. A standard queue with a concurrent delivery
Lambda loses that. Options: a per-URL rate limiter (token bucket in DynamoDB/Postgres, as
`webhooks.sender_rate_limits` does for inbound), low `maximum_concurrency` as a blunt global cap,
or collapsing bursts (section 7), which reduces the volume at the source. Decide before build.

## 4. Should notifications also get their own queue and Lambda?

Assessment: not now.
- Email is already decoupled: `email.Sender` only enqueues to the email-service SQS queue.
- The remaining notification cost is per-event DB round trips (topic lookup, subscriptions,
  notification inserts, preference lookups): fast, internal, bounded, and under our control.
  See `docs/notification-generator-topic-batch-load-plan.md`: batching those loads is the cheaper
  fix.
- Its failure mode differs from webhooks: failures are ours (DB), not a third party's, so the
  right response is retry/alarm, not isolation.

What does matter: after the split, a notification failure must not block webhook enqueue and vice
versa. Run them as independent steps in the consumer with their own error handling, and report
partial batch failures. Revisit a separate notification queue if notification volume or DB load
becomes the bottleneck, or if in-app and push channels (Pusher) add external dependencies.

## 5. Failure handling

- Retryable (transport error, 5xx, 408, 429): redeliver via SQS with backoff; honor `Retry-After`.
- Non-retryable 4xx: log and drop (as in #156) or send straight to a "poison" DLQ with the status.
- Exhausted retries: webhook DLQ with an alarm and a redrive runbook.
- Idempotency: add a stable delivery ID (event ID + URL) as a header/body field so receivers can
  dedupe redeliveries (standard queues are at-least-once).

## 6. Rollout

1. Merge #156 (stopgap).
2. Add queue, DLQ, alarms, delivery Lambda in Terraform (Dev; Prod pinned by `?ref=`). Check for new
   required variables that need wiring in the infrastructure repo (Dev and Prod leaf folders).
3. Consumer enqueues behind a flag; delivery Lambda processes; compare against inline delivery
   in Dev.
4. Remove inline delivery; remove the drop-at-deadline logic.

## 7. Related idea: collapsing bursts (separate design)

Slack incoming webhooks allow roughly one message per second. Queueing cannot fix that: 30,000 file
events would take hours to deliver. Collapsing a burst into a digest ("N files added to dataset X
in the last T seconds") would. Questions: collapse window and trigger, which event types are
collapsible, payload shape for generic receivers vs Slack, whether it applies to notifications too,
and where state lives (mapper-side per batch, or a time-window aggregator). Tracked as its own task.

## 8. Open questions

- How do we pace per-URL delivery without serial sends (see section 3)?
- Acceptable delivery latency under burst?
- Should dropped/exhausted webhooks be user-visible (webhook delivery log)?
- Do we need per-receiver rate limits configured by users?
