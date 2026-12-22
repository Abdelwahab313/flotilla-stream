# 0006 — Dispatch concurrency

- Status: proposed
- Introduced in: R4a

## Context
<!-- Why this decision is needed; what breaks without it. Written in R4a. -->

## Options considered
<!-- At least two real alternatives and why they lose. -->

## Decision
Single writer per city partition: one consumer owns every dispatch decision for a city at a time, for its orders and for its drivers. It matches from its own in-memory index of the city's drivers, built from `position.reported` and `driver.facts` as a broadcast reader; it never reads the hot store.

## Why
One writer sees every order and every driver it may offer, so one order is never matched twice and one driver never gets two open offers (invariants 1 and 2) by construction, with no lock and no coordination between owners. Every decision input is in the log, so a rebuilt owner sees what the old one saw.

## Consequences / trade-off accepted
- A city's throughput is bounded by one consumer. Assumed, not measured: 50,000 drivers at 2 orders per driver-hour is about 28 orders/s. The R8 burst measures it.
- Every dispatch instance reads the whole position stream and keeps only its cities' drivers.
- Ownership moves on rebalance, so state must be rebuildable; fencing a stale owner is 0013.

## How it was tested
<!-- The test or scenario in docs/results/ that exercised this decision. -->
