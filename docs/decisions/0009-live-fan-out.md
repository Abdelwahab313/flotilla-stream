# 0009 — Live fan-out

- Status: proposed
- Introduced in: R2

## Context
<!-- Why this decision is needed; what breaks without it. Written in R2. -->

## Options considered
<!-- At least two real alternatives and why they lose. -->

## Decision
The gateway reads the log directly (`position.reported` and every topic it forwards), not a pub/sub channel, and drops a position older than the driver's newest by 0004's rule. Clients subscribe to map cells; the gateway forwards only updates for subscribed cells, coalescing to at most one update per driver per interval, each with its topic, partition and offset.

## Why
Fan-out cost scales with what is watched, not with fleet size. A restarted gateway resumes from an offset instead of losing what was published while it was away, and the offsets let the console resync (0017).

## Consequences / trade-off accepted
Viewers may see a position up to one interval old. Every gateway replica reads the whole position stream.

## How it was tested
<!-- The test or scenario in docs/results/ that exercised this decision. -->
