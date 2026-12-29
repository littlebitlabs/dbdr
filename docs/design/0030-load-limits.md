# 0030: limit the load a run puts on the database

Issue [#30](https://github.com/littlebitlabs/dbdr/issues/30). Scope agreed
on 2026-12-29: threads and memory per ClickHouse query, and a cap on
bytes per second for both engines. Passing arbitrary server settings is
left out: a wrong one could change what a dump holds.

## Flags

On `dbdr`, `dbdr restore` and `dbdr verify`:

| Flag | ClickHouse | PostgreSQL |
|---|---|---|
| `--max-threads=N` | `max_threads` on every query | at most N-1 parallel workers per query (`max_parallel_workers_per_gather`, `max_parallel_maintenance_workers`); never raises the server's value |
| `--max-memory=SIZE` | `max_memory_usage` on every query; a query that needs more is failed by the server | refused: PostgreSQL has no limit on a query's memory, and a flag that did nothing would be worse than none |
| `--max-rate=SIZE` | bytes per second, both ways, over every connection of the run together; and `max_execution_speed_bytes`, for work that sends nothing (range boundaries, checksums) | bytes per second over every connection of the run together |

`SIZE` is a whole number of bytes or a number with a unit: `kB`, `MB`,
`GB` (powers of 1000), `KiB`, `MiB`, `GiB` (powers of 1024). A bare `M`
is refused, since it does not say which. No flag means no limit, as today.

## How the rate is held

`limit.Rate` is shared by the run. It wraps each connection where it is
dialled, below TLS, so it covers every format and both engines, and the
code that moves rows does not change. A read or write of n bytes books
n/rate seconds on a common clock and sleeps until its turn. Reads are cut
into pieces of at most a tenth of a second. When dbdr stops reading, the
socket buffers fill and the server waits.

The minimum is 256 KiB/s. Below that a full socket buffer takes longer to
drain than ClickHouse's 30-second HTTP send timeout.

ClickHouse checks a query's speed only after 10 seconds by default, so
`timeout_before_checking_execution_speed` is set to 0. The login's
`min_execution_speed` limits are set to 0 for the run: a query slowed on
purpose must not then be stopped for being slow. The client's five-minute
read timeout, which covers a whole block, is lifted while a rate is set;
TCP keepalive still finds a dead peer.

## Consequences to document

- A `readonly = 1` ClickHouse login may not change settings, so the
  server refuses its queries. Use `readonly = 2`, or put the limits in
  the login's profile.
- `--max-threads` and `--max-memory` replace the profile's values, up as
  well as down. A constraint on the profile stops that.
- A slower Postgres dump holds its snapshot, and so holds back vacuum,
  for longer.
- On Postgres, `--max-rate` does not cover `--manifest-checksums`, index
  builds, or other work that happens inside the server.

## Tests

- Unit: size parsing; the rate under a fake clock, over two connections;
  settings on the TCP options and in every HTTP URL; TLS still used, once,
  when the connection is wrapped; Postgres's refusal of `--max-memory`.
- Integration, `load-limits`: a dump and a restore by a login of their
  own, then `system.query_log` for that login: every query carries the
  thread and memory limits, none used more memory, and bytes read over
  the time taken is under the cap. The same dump without the cap must be
  faster than the cap allows, so the test proves the cap did it. On
  Postgres, the time taken, and the server's statement log for the
  parallel worker setting.
- By a person: run a dump with `--max-rate=5MB` and watch the network
  graph.
