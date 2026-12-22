# 0016 — Planner placement and batching scope

- Status: proposed
- Introduced in: R4a

## Context
Drivers carry several orders at once (courier and prepared-food delivery): one offer may group several orders and place their pickup and dropoff stops into the driver's route. Each city has a single writer that owns its orders and its drivers (0006). The planner has to sit somewhere that keeps every offer one decision by one writer.

## Options considered
- **Zone-level owners, grouping only within one pickup zone.** More parallelism, but a driver near a border can be read as available by two owners, which needs a per-driver lock outside the log, per-zone route segments and a fold of every zone's commitments into one activity. Batches are weaker near borders.
- **Zone-level owners with a two-owner protocol for cross-zone offers.** Best batches at that granularity; reintroduces the distributed coordination the single-writer design exists to avoid.
- **City-level owners; the planner runs inside the city owner.** One owner sees every order and every driver of the city, so any of the city's orders can be grouped and no coordination is needed.

## Decision
The planner is a pure, pluggable function inside each city owner: `Plan(city queue, candidate drivers with their current routes) → offers` (or proposals in review mode). One offer contains orders of one city. A driver has at most one open offer at a time; once it is accepted, the owner may offer more orders, inserted into the same route. v1 planner: nearest driver, ties broken by fewest active assignments, greedy stop insertion, straight-line ETA at average speed.

## Why
Every offer stays one decision by one writer, so "one order, one driver" and "one open offer per driver" hold by construction plus fencing (0013). The planner can be replaced by a real optimizer without touching the concurrency model.

## Consequences / trade-off accepted
- Planner cost grows with the city's queue and fleet; the R8 burst measures it.
- The owner emits each driver's whole route (`route.updated`) and its activity (`driver.activity_changed`), since it holds all of the driver's orders.
- The planner must be deterministic given its recorded inputs, so a test can re-run it from what `offer.sent` recorded; a rebuilt owner folds its own past outputs instead of re-running it (invariant 6).

## How it was tested
<!-- Burst into one city: no driver ever has two open offers, no order in two offers; replay of the dispatch log reproduces the same offers. -->
