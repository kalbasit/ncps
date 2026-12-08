# Proposal

## Why

PR #1563 fixed issue #1337 (`ncps_*` counters missing from `/metrics`) only when OTel is disabled. With `--otel-enabled --prometheus-enabled`, `SetupOTelSDK` and `SetupPrometheusMetrics` each call `otel.SetMeterProvider`. Instruments created at package init bind to whichever provider is set first (OTLP), so `/metrics` still lacks every `ncps_*` series. Instruments created later (otelchi `http_server_*`, otelsql, otelhttp) bind to the second provider (Prometheus). Neither backend sees the full metric set. Correctness also depends on call order, which any new early `SetMeterProvider` call silently breaks.

## What Changes

- Build exactly one OTel `MeterProvider` per process. It carries an OTLP/stdout periodic reader when OTel is enabled and a Prometheus reader when Prometheus is enabled. It is installed as the global provider exactly once.
- `pkg/prometheus` exposes a reader constructor (Gatherer + `sdkmetric.Reader`) instead of building and installing its own provider. **BREAKING** (internal Go API): `SetupPrometheusMetrics` is removed.
- `otel.SetupOTelSDK` accepts additional metric readers. It installs the meter provider only when at least one reader exists.
- When neither exporter is enabled, no meter provider is built at all. This drops the `io.Discard` periodic reader and its now-dead code branch.
- Tests: an OTel-and-Prometheus-enabled case that asserts init-time instruments reach `/metrics`. Also a `pkg/otel` test asserting the global meter provider is untouched when metrics are disabled. The subprocess re-exec test is replaced or made to forward the parent's test flags.

## Capabilities

### New Capabilities

None.

### Modified Capabilities

- `metrics-exposure`: adds a requirement that all metric exporters share one meter provider, so every instrument reaches every enabled exporter regardless of exporter combination or when the instrument was created.

## Non-goals

- No change to which metrics exist, their names, or the priming behavior (#1337 priming stays as-is).
- No change to trace or log provider setup.
- No new configuration flags.

## Impact

- Code: `pkg/otel/otel.go`, `pkg/prometheus/prometheus.go`, `pkg/ncps/serve.go`, plus tests in `pkg/otel`, `pkg/prometheus` and `pkg/ncps`. The `fsck`/`migrate-*` callers of `SetupOTelSDK` stay source-compatible because the new parameter is variadic.
- I/O, latency and memory: slightly lower. Disabled-metrics runs no longer start a periodic collection goroutine. With both exporters on, one provider aggregates once per reader instead of two providers each holding a partial set. No network behavior changes.
