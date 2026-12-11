# ADR 005: PostgreSQL is the only supported database

Date: 2026-12-10
Status: Accepted

## Context

CrossLink historically shipped four database backends: PostgreSQL,
KingbaseES (a PostgreSQL-compatible domestic database), MySQL, and SQLite.
The MySQL and SQLite chains were marked **experimental** early on — their
migrations lagged the PostgreSQL chain, several features (partitions,
expression conflict targets, DataLens aggregation, commercial-overlay
schema) were PostgreSQL-only or degraded silently, and every cross-dialect
feature paid a portability tax:

- `migrations/mysql` and `migrations/sqlite` had to be hand-ported from the
  PostgreSQL chain for every schema change — a standing source of drift
  (the sequence-gap checker and per-dialect renumbering existed mostly to
  manage this bookkeeping).
- Feature code branched per dialect (partition renewal, upsert conflict
  targets, timestamp handling, `COUNT(*) FILTER` emulation), and the
  dialect tests carried three parallel lifecycles (e2e, lifecycle, schema
  checks) for backends a minority of deployments actually used.
- The commercial overlay's schema lives exclusively in `migrations/postgres`;
  running a commercial license against MySQL/SQLite produced missing-table
  errors at feature time (the U-01 gate refused such tiers, but the
  capability never existed in the first place).

KingbaseES is NOT dropped: it speaks the PostgreSQL protocol and SQL
surface (advisory locks, `IF NOT EXISTS`, filtered aggregates, partition
DDL), and the KingbaseES dialect shares the PostgreSQL migration chain.
The supported list is therefore **PostgreSQL and KingbaseES**.

## Decision

1. CrossLink runs on PostgreSQL (or KingbaseES) only. The MySQL, SQLite,
   and OceanBase dialects, their migration chains, and their lifecycles
   are deleted; `dialect.New` refuses those driver names with a pointer
   to this ADR.
2. In tests, "a database" means either an in-memory SQLite **shaped**
   like the schema for cheap unit scopes (`internal/dialect/dialecttest`),
   or a real PostgreSQL scratch database for anything that exercises the
   migration chain or product SQL (`internal/dialect/pgscratch`, backed
   by `deployments/docker-compose.test.yaml`). No test migrates a
   non-PostgreSQL chain.
3. `ConditionalCount`/`ConditionalSum` express `COUNT(*) FILTER` /
   `SUM(1) FILTER` uniformly; dialects that cannot support the filtered
   aggregate (historically MySQL) are no longer emulated.

## Consequences

- One migration chain per logical change; the cross-dialect sequence-gap
  allowlist and renumbering rituals are retired with the chains.
- CI's migration cycle runs against PostgreSQL alone; the dialect test
  matrix shrinks to (postgres, kingbase) × (fresh, upgrade).
- Deployments on MySQL/SQLite must migrate to PostgreSQL before
  upgrading past the release that carries this ADR. The rollback
  procedure (docs/rollback.md) remains PostgreSQL-based.
- Features stop paying the portability tax: partition renewal, expression
  conflict targets, and DataLens aggregation simplify to their
  PostgreSQL implementations.
