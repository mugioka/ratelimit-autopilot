# Design

## Overview

[envoyproxy/ratelimit](https://github.com/envoyproxy/ratelimit) enforces static `requests_per_unit` values. ratelimit-autopilot computes those values from schedules and metrics and serves them to ratelimit over xDS. ratelimit itself is unchanged; it only switches to `CONFIG_TYPE=GRPC_XDS_SOTW`.

```
RateLimitConfig (CR)
        │ watch
ratelimit-autopilot ── Prometheus / Datadog
  ├ leader: evaluates and writes .status
  └ every replica: serves .status over xDS (ADS, SotW)
        │
envoyproxy/ratelimit ×N ── Redis
```

## Resource model

- One `RateLimitConfig` maps to one ratelimit domain. If two CRs claim the same domain, the oldest wins and the other reports `Ready=False` (`DomainConflict`).
- `spec.descriptors` is the same descriptor tree as a ratelimit config file. A descriptor may add a `dynamic` block; descriptors without one are served as static values.
- `.status.effective` records, per dynamic descriptor, the planned and effective values, the active schedule, each signal's value and brake, and the reason.

## Control logic

```
planned   = requestsPerUnit of the active schedule, else the base requests_per_unit
brake_i   = per-signal multiplier in (0, 1]
effective = clamp(planned × min_i(brake_i), min, max)
```

- **Metrics only lower the limit.** The planned value is the upper bound, so a wrong query or an anomalous metric can never raise a limit.
- **Brakes are AIMD.** Every `interval` (minimum 10s): above `target`, `brake *= decreaseFactor` (default 0.8); below `recoverBelow`, `brake += increaseStep` (default 0.05); otherwise unchanged.
- **Overlapping schedules:** the smallest `requestsPerUnit` wins.
- **Stale signals:** a signal with no successful fetch for `staleAfter` (default 3m) is stale. `onStale: Planned` (default) resets its brake to 1; `Hold` keeps it.
- **Dry run:** `dryRun: true` computes and reports brakes without applying them.

## Signal sources

Each query must return exactly one value; anything else is an error for that evaluation.

| Source | API |
|---|---|
| Prometheus and compatible APIs | [Instant query](https://prometheus.io/docs/prometheus/latest/querying/api/#instant-queries) `GET <address>/api/v1/query` |
| Datadog | [`POST /api/v2/query/timeseries`](https://docs.datadoghq.com/api/latest/metrics/query-timeseries-data-across-multiple-products/) over `[now - window, now]`, latest point |

Datadog API [rate limits](https://docs.datadoghq.com/api/latest/rate-limits/) are shared across an organization, so the Datadog client:

- reads `api-key` and `app-key` from the Secret in `credentialsSecretRef`
- shares results of identical queries across CRs for `--datadog-cache-ttl` (default 60s)
- stops calling Datadog until `X-RateLimit-Reset` after HTTP 429 or `X-RateLimit-Remaining: 0`

## High availability

Leader election picks one replica to evaluate signals and write `.status`. Every replica builds an identical snapshot from `.status` and serves it, and the snapshot version is a hash of its content, so ratelimit gets the same configuration from any replica. Evaluating on every replica was rejected because independent metric fetches would make replicas disagree.

## Failure behavior

Behavior of ratelimit is as of commit [`f69b44c`](https://github.com/envoyproxy/ratelimit/tree/f69b44cd18133df11624d453f0020ee1f4b5a3e3).

| Event | Behavior |
|---|---|
| Controller unavailable | ratelimit keeps the last configuration it received ([`xds_grpc_sotw_provider.go`](https://github.com/envoyproxy/ratelimit/blob/f69b44cd18133df11624d453f0020ee1f4b5a3e3/src/provider/xds_grpc_sotw_provider.go)). New ratelimit pods wait for an initial configuration unless `FORCE_START_WITHOUT_INITIAL_CONFIG=true` |
| Metric fetch fails | The previous brake is kept until the signal goes stale, then `onStale` applies |
| CR edited into an invalid state | `Ready=False` (`InvalidSpec`); its last valid configuration keeps being served |
| CR deleted | Its domain is removed from the snapshot, and ratelimit stops limiting that domain |

## Observability

Prometheus metrics, prefixed `ratelimit_autopilot_`:

| Metric | Labels |
|---|---|
| `effective_requests_per_unit`, `planned_requests_per_unit` | `domain`, `descriptor` |
| `brake`, `signal_value`, `signal_stale` | `domain`, `descriptor`, `feedback` |
| `xds_snapshot_version_info` | `version` |
| `xds_nack_total`, `xds_publish_errors_total` | |

Each change of an effective value is also recorded as a `LimitChanged` Kubernetes Event.

## Limitations

- Only `requests_per_unit` is adjusted. Changing `unit` changes ratelimit's counter keys.
- Only SotW xDS is supported, as ratelimit implements no other variant.
