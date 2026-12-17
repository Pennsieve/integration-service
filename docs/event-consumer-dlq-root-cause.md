# Event Consumer DLQ: Root-Cause Confirmation (Dev)

Status: partial. The timeouts are confirmed from durations; the stage that uses the 60s is not yet identified.
Related: PR #156 (merged 2026-12-17, stopgap fix), `docs/event-delivery-pipeline-design.md`.

Dev evidence for 2026-12-09 to 2026-12-17 was collected on 2026-12-17, before PR #156 merged, so it shows the pre-fix code. Log group: `/aws/lambda/dev-integration-service-event-consumer-lambda-use1`.

## Confirmed: batches run to the 60s timeout, and the bursts account for the DLQ

| Day (UTC) | Invocations | Avg duration | Max duration |
|---|---|---|---|
| 12/09 | 43 | 37.3s | 60.0s |
| 12/10 | 24 | 55.2s | 60.0s |
| 12/11 | 2,260 | 56.7s | 60.0s |
| 12/14 | 27 | 2.5s | 22.6s |
| 12/15 | 1 | 1.8s | 1.8s |
| 12/16 | 1,409 | 58.4s | 60.0s |

(12/12, 12/13 and 12/17 had no invocations.)

- 3,546 invocations ran longer than 30s. In the first 1,000 of them (12/09 18:26 to 12/11 16:51), 936 lasted exactly 60,000 ms, the Lambda timeout.
- Queue settings match the suspected cause: the event queue has `VisibilityTimeout=30` (below the 60s Lambda timeout) and sends to the DLQ after `maxReceiveCount=3`.
- DLQ growth fits the bursts. With batches of up to 50 and 3 receives per message, 1,409 timed-out invocations on 12/16 could send at most ~23,500 messages to the DLQ. It grew by 19,791 (from 28,065 to 47,856), which works out to ~42 messages per batch. The 2,355 invocations from 12/09 to 12/15 fit the earlier 28,065 the same way (~36 per batch). The DLQ's 14-day retention means none of them have expired. The main queue is empty.

## Not found, and why that doesn't rule anything out

- `Task timed out`: 0 matches. The function uses the `provided.al2023` runtime, which, as far as I know, reports a timeout as `Status: timeout` on the REPORT line instead of logging that message. *Pending: query 5 to confirm.*
- `database initialization failed`: 0 matches. This doesn't clear `EnsureDB`. A ping that hangs runs until the Lambda is killed at the deadline, before the error can be logged.

## Pending: which stage uses the 60s

The webhook theory is still unconfirmed. Before the fix, `Handler` runs `EnsureDB`, logs `Lambda handler invoked`, then runs `Generate` (which logs `Recorded` / `Planned` / `Sent … notification(s)`), `MapWebhookMessages` and `BroadcastMessages`. Successful webhook sends weren't logged, and the HTTP client had no read timeout. For a few slow requestIds from 12/11 16:00–16:51 and 12/16 (query 6):

- No `Lambda handler invoked` line means the time went into init or `EnsureDB`.
- `Attempt N failed for <url>` / `Failed to send webhook` near the end means a failing receiver, which confirms the webhook theory.
- Generator lines, then a long gap until REPORT: either a receiver that is slow but returns 2xx, or slow DB work. Tell them apart by the time gaps between lines. If it's the DB work, it falls in #156's known gap (its deadline bounds only the webhook stage), and #156 doesn't fix it.

Results: _TBD_

## Validating the fix on Dev

After #156 is applied to Dev, repeat the trigger: a burst of uploads into one dataset with a webhook subscribed. If query 6 points at webhooks, use a deliberately slow test receiver. The fix works if all of the following hold:

- Invocations finish in about 55s or less.
- `webhook deadline reached` lines appear instead of timeouts.
- Query 5 shows no `Status: timeout`.
- The DLQ doesn't grow.

Redriving the 47,856 DLQ messages also tests the fix under load. Expect it to send those webhooks again.

Queries (`collect-logs.sh`):
```
1. filter @type="REPORT" | stats count(*) as n, avg(@duration) as avg_ms, max(@duration) as max_ms by bin(1d)
2. filter @type="REPORT" and @duration > 30000 | fields @timestamp, @requestId, @duration | sort @timestamp asc | limit 1000
5. filter @type="REPORT" | parse @message "Status: *\t" as st | stats count(*) by st, bin(1d)
6. filter @requestId = "<id>" | sort @timestamp asc | limit 1000
```
