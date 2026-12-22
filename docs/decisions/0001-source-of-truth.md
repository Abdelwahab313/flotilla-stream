# 0001 — Source of truth

- Status: accepted (R0, 2026-11-05)
- Amended: R1, 2026-11-11 (the projector resumes from offsets kept in Redis; see "Amendment — R1" below)
- Introduced in: R0

## Context
R0 moves one driver's position from device to map. Several components need it. Today
that is the location projector (latest position and geo index in Redis) and the live
gateway (push to the map). Later come zone detection, dispatch, the history sink and the
checker. Without one ordered record for all of them, each reader would be fed by the
ingest gateway directly. The gateway's reply to the device would then depend on every
reader being up. A position lost from Redis could never be rebuilt, a new reader could
not see the past, and invariant 6 (replay equals live) would have nothing to replay.

Scope: the log is the record for movement and decisions. Data the order service owns
(R4a) is recorded in its own store and reaches the log through the transactional outbox
(decision 7).

What R0 built (verified in code, `abeb343`):
- The ingest gateway writes only to the log: one record per report on
  `position.reported`, key `fleet:driver`, `acks=all`
  (`services/ingest-gateway/main.go:80-84`, `:148`). It has no Redis client. It answers
  202 only after the broker acks, and 503 with `Retry-After` when it cannot
  (`services/ingest-gateway/internal/ingest/ingest.go:72-80`).
- Redis is written only by the projector, from the log. Hash, geo index and the pub/sub
  update all come from one Lua script per record
  (`services/location-projector/internal/projector/projector.go:18-27`).
- The live gateway reads the projector's pub/sub output, never the log or the ingest
  gateway.
- The projector commits offsets only after a whole polled batch is applied
  (`consumer.go:69-81`). A crash resumes from the last committed offset.
- Topic: 6 partitions, 1 replica, `retention.ms` 259200000 (3 days), auto-create off
  (`deploy/base/kafka/topic-position-reported.yaml`, `deploy/base/kafka/kafka.yaml`).

## Options considered
- **Dual write: the ingest gateway writes Redis and Kafka itself.** This is the obvious
  shortcut for R0, because the map would update without a consumer hop. It loses
  because the two writes are not atomic. If Redis succeeds and Kafka fails, the gateway
  has already shown the position, and the 202 or 503 no longer says whether it is
  recorded. The map then shows a position no other reader will ever see. The order
  service faces the same problem in R4a, which is why decision 7 picks an outbox there.
- **The hot store is the record (Redis first, changes published from it).** Loses here
  because Redis is on `emptyDir` in R0 and in memory by design. Making it the record means
  making it durable and ordered, which it is not built for. Every new reader (zones R3,
  history R5) would also need change capture from it.
- **The gateway fans out directly over pub/sub, no log.** Loses because R0's live
  fan-out already uses Redis pub/sub, and it drops messages during a re-subscribe (R0
  Deferred). Using the same mechanism as the record would make that loss permanent.
  There would be no offset to resume from and nothing to replay.

## Decision
An append-only, partitioned event log; stores are projections of it

## Why
Replay rebuilds any view; new consumers join without touching producers; failures become "resume from offset"

## Consequences / trade-off accepted
- Eventual consistency between views. One trace, single-sourced (`756fb689…`): 16.89 ms
  from `ingest.produce` start to `projector.apply` start (the log hop, with `acks=all`),
  and 18.51 ms from the ingest request to `live-gateway.ws_write`.
- Log retention must cover the longest rebuild. In R0 it is 3 days, a placeholder. A
  latest-position view needs only the newest record per driver. With time retention, a
  driver silent for more than 3 days drops out of any rebuild. A compacted companion
  topic, or a snapshot, is the candidate when R3 builds rebuilds.
- Since R1 a Redis wipe or rollback is rebuilt from the log. The projector resumes from the
  offsets it keeps in Redis with the positions they cover, not from Kafka's commit
  (Amendment — R1, below). Rebuild time at target size is R3's and R9's.
- With one replica and `min.insync.replicas` 1 locally, the record is only as durable as
  one broker's disk. Replication is R6a.

## How it was tested
- Only the log writes to the projection. This is structural, verified by reading the
  code, not by a test: the ingest gateway has no Redis client, and the only Redis writer
  is the projector's `Store` (`ApplyChunk` for positions; `Claim` deletes another topic
  incarnation's positions on a reset).
- Redelivery converges: `TestConsumerFailureLeavesBatchUncommittedAndRerunConverges`
  (`services/location-projector/internal/projector/consumer_test.go:385`, `kfake` +
  miniredis). The store fails seq 3 of 5, and the consumer stops with nothing past seq 2
  committed. A second consumer in the same group re-reads the records and reaches seq 5.
  The updates published are exactly `[1 2 3 4 5]`, each once.
  - The test does not show a resume from a committed offset. All five records arrive in
    one poll, so nothing is committed. The rerun starts at the earliest offset, and the
    seq rule drops seq 1 and 2.
- No 202 without the log: `TestHandlerProduceFailure` and
  `TestHandlerAnswersWithinProduceTimeout` (`ingest_test.go:133`, `:169`). A failed or
  blocked produce answers 503 with `Retry-After` within the timeout, never 202.
  - The converse does not hold: after a 503 on timeout the record may still land
    (`services/ingest-gateway/main.go:152-154`). The projector's seq rule absorbs it.
- End to end on kind, Argo-synced at `abeb343` (2026-11-04): trace
  `756fb689faec7b3a65286061712e2c5e`, seven spans in one parent chain. `ingest.produce`
  → `projector.apply` is the log hop, and it ends at `live-gateway.ws_write`. Commands:
  `make gitops-local`, then the Tempo query in `demo/R0.sh`. Raw:
  `docs/results/raw/argo-trace-756fb689faec7b3a65286061712e2c5e.{json,tsv}`. Evidence
  in `docs/releases/R0.md`.
- Command: `go test -race -count=1 -tags integration ./...` (`.github/workflows/ci.yml:42`;
  CI run `41905692944` on `abeb343`, green).
- Shown from R1 for the projection (Amendment — R1): replay from offset zero into an empty
  store (`TestStartsAtLogStartWithoutStoredOffset`, `TestWipeWhileIdleRebuildsWithoutPublishing`,
  fault F1 on compose) and resume from a stored offset
  (`TestResumesFromRedisOffsetNotKafkaCommit`). Not tested: a consumer joining late as a
  different reader. Invariant 6 is asserted by the checker from R3; until then "replay rebuilds
  any view" is shown for the projection only.

## Amendment — R1, 2026-11-11: the projector resumes from offsets kept in Redis

**Context.** Resuming from Kafka's commit never reapplies writes Redis loses, so a driver that
stops reporting stays behind the log and invariant 4's end state fails. Measured 2026-11-10 on
compose, RDB only: a SIGKILL 64 s after the last save sent 50 of 1,000 drivers to an older seq.
AOF `everysec` (`6e8da19`) ended 1,000/1,000 equal in the same test, but still loses up to 1 s
of writes, and everything when the Redis data is gone. Owner's decision, 2026-11-10.

**Options considered.** Kafka's commit plus AOF leaves those two cases open. R3's rebuild
command cannot detect a silent rollback, so nothing would know to run it. An offset written
after each batch cannot tell a Redis that lost writes from one that kept them.

**Decision.** The projector keeps its read position per partition in Redis, written in the same
Lua script as the positions it covers, and resumes from it, never from Kafka's commit.
- One `chunkScript` (`projector.go:47`) per chunk of up to 100 records of one partition
  (`consumer.go:28`) checks the topic ID, the owner generation and the stored offset, applies
  newest-seq-wins per record and moves `projector:offsets[p]` to the chunk's last offset.
- At assignment `claimScript` (`projector.go:100`) takes ownership, writes -1 where no offset is
  stored, and first UNLINKs any other topic incarnation's state (`projector.go:115`).
- Start offsets come from Redis (`consumer.go:108`). A chunk reply or an idle check at most once
  a second (`consumer.go:459`) that finds Redis behind rewinds and replays without publishing up
  to a bound kept in `projector:rebuilding`. Kafka's commit stays for lag and is never moved back.
- A deleted or recreated topic (`consumer.go:286-304`, `:510`) makes the process exit before it
  applies anything, as franz-go v1.22.2 never adopts the new topic ID (`source.go:124-133`). The
  restart binds to the current topic.

**Consequences.** The scripts do not run on Redis Cluster as is, and a topic recreate costs one
blocking KEYS walk (ADR 0005). Records already in the log at a rewind and not yet applied are
applied without publishing, so subscribers see those drivers on their next report. There is one
script call per chunk instead of per record, and R1's step load measures it. Assumed, not
observed: a crash between a chunk and its Kafka commit during a rollback can republish up to 500
records. The open items are in R1's Deferred list.

**How it was tested** (2026-11-11). `go vet ./...`, `go test -race -count=3 ./...` and
staticcheck pass. The kfake + miniredis tests include `TestResumesFromRedisOffsetNotKafkaCommit`,
`TestWipeWhileIdleRebuildsWithoutPublishing`, `TestHandoverMidRebuildKeepsReplayBound` and
`TestRecreatedTopicIsFatalAndAppliesNothing`. On compose with 1,000 drivers, each driver's Redis
seq was compared with its max in `position.reported`, and a pub/sub watcher counted updates whose
seq did not rise (scratch scripts, not in the repo):

| Fault | Log records | Result |
| --- | --- | --- |
| F1 FLUSHALL, idle | 32,736 | 1,000/1,000 equal; 32,736 replayed, slowest partition 0.368 s |
| F2 restart from an older RDB snapshot, idle | 55,977 | 1,000/1,000 equal |
| F3 SIGKILL under load, RDB only | 100,101 | 1,000/1,000 equal |
| F4 SIGKILL under load, AOF everysec | 139,356 | 1,000/1,000 equal |

Across the suite: 123,228 updates published, 0 that did not rise; 24 rewinds, 24 rebuilds; 0
projector restarts. Kafka recreated under a running projector: exit after 7 s, then 14,541 sent
= 14,541 in the new log and 500/500 equal. Removing the recreate exit, the fetch back-off or the
UNLINK makes a test fail or hang. Not tested: Redis Cluster, rebuild time at target size (R3, R9).
