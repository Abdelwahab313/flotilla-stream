# 0013 — Driver-side exclusivity and owner fencing

- Status: proposed
- Introduced in: R4a

## Context
<!-- Why this decision is needed; what breaks without it. Written in R4a. -->

## Options considered
<!-- At least two real alternatives and why they lose. -->

## Decision
A driver works in one city, and only that city's owner (0006) offers to it, so driver-side exclusivity needs no lock. Owners write through a transactional producer per owned partition, so outputs and offsets commit together and the broker rejects a stale owner's writes; readers use `read_committed`. The consumer-group generation alone does not fence an old owner that can still reach the brokers, and reader-side epoch filtering fails on topics with several producers (`driver.facts`). Command answers are fenced the same way (PLAN Event catalog § Commands).

## Why
A partitioned-but-alive old owner would otherwise keep offering during rebalance (invariants 1 and 2)

## Consequences / trade-off accepted
- Transaction commit latency on the assignment path, measured against the assignment p99.
- A driver cannot work two cities in one shift.
- A rebuilt owner folds its own past outputs and never re-runs the planner; `offer.sent` records the inputs it was planned from (0016).

## How it was tested
<!-- The test or scenario in docs/results/ that exercised this decision. -->
