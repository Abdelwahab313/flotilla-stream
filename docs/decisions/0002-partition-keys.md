# 0002 — Partition keys

- Status: proposed
- Introduced in: R0, R4a

## Context
<!-- Why this decision is needed; what breaks without it. Written in R0, R4a. -->

## Options considered
<!-- At least two real alternatives and why they lose. -->

## Decision
Positions and driver facts by driver (`fleet:driver`); orders, offers, assignments, alerts and zone events by city (`fleet:city`)

## Why
Per-driver ordering for movement; one place per city where every dispatch decision about its orders and its drivers is made (0006)

## Consequences / trade-off accepted
A busy city is one hot partition and one writer. A city that outgrows one writer needs a new decision (fixed sub-city keys, with drivers handed between them by command).

## How it was tested
<!-- The test or scenario in docs/results/ that exercised this decision. -->
