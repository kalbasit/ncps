# Design

## Context

See proposal.md (Why). Today `SetupOTelSDK` (pkg/otel) always builds a meter provider. After PR #1563 it installs that provider only when OTel is enabled. `SetupPrometheusMetrics` (pkg/prometheus) builds a second provider and installs it too. OTel's global delegate binds instruments obtained before any provider is set to the first provider installed, and never rebinds them. Instruments obtained afterwards come from whatever provider is global at that moment.

Callers of `SetupOTelSDK`: `serve`, `fsck`, `migrate-narinfo`, `migrate-nar-to-chunks`, `migrate-chunks-to-nar`. Only `serve` sets up Prometheus. `pkg/ncps/metrics_prime_test.go` uses `SetupPrometheusMetrics`.

## Goals / Non-Goals

**Goals:**
- One meter provider. Readers are composed from the enabled exporters and installed once.
- Correctness no longer depends on the order of setup calls.
- No meter provider at all when no exporter is enabled.

**Non-Goals:**
- Changing trace or log providers, metric names, or priming.

## Decisions

1. **`prometheus.NewReader(registry?)` returns `(promclient.Gatherer, sdkmetric.Reader, error)`; `SetupPrometheusMetrics` is removed.** The Prometheus exporter is itself an `sdkmetric.Reader`, so pkg/prometheus only needs to build it against a fresh registry. *Alternative:* keep `SetupPrometheusMetrics` and have it re-create a combined provider. Rejected because it keeps two install points and the ordering hazard.

2. **`otel.SetupOTelSDK(ctx, enabled, colURL, res, extraReaders ...sdkmetric.Reader)`.** The meter provider gets the periodic OTLP/stdout reader iff `enabled`, plus all `extraReaders`. It is built and installed via `otel.SetMeterProvider` iff the reader list is non-empty. Its `Shutdown` is registered in the existing shutdown fan-out and shuts down every reader, including Prometheus. Variadic keeps fsck/migrate call sites unchanged. *Alternative:* a separate `SetupMetrics` function called by serve. Rejected because the provider must also respect the OTel `enabled`/`colURL` logic, and splitting would duplicate it.

3. **serve builds the Prometheus reader first and passes it into `SetupOTelSDK`.** The `prometheus` shutdown registration goes away because it is covered by the meter provider's shutdown. The gatherer is still handed to the server.

4. **Tests.**
   - pkg/otel: `Disabled` asserts `otel.GetMeterProvider()` is unchanged (same value before and after). A new case asserts that an extra reader passed while disabled still collects from a meter obtained via the global provider.
   - pkg/ncps `TestPrimedCountersExposedAtZero` switches to `NewReader` + `SetupOTelSDK(ctx, false, "", res, reader)` (the real serve path).
   - The global-delegate init binding test (both-enabled) must run before any provider is set in its process. It keeps the subprocess approach but forwards the parent's `-test.*` flags (timeout, coverprofile via GOCOVERDIR) by passing through `os.Args[1:]` with `-test.run` overridden. Both-enabled is exercised with `enabled=true, colURL=""` (stdout exporter). Its output is discarded by redirecting the child's stdout; assertions use the Prometheus gatherer.

## Risks / Trade-offs

- [Stdout exporter noise in the both-enabled test] → the subprocess output is only checked for the PASS line, and the periodic interval is longer than the test run, so nothing is printed before shutdown flushes.
- [A future caller that sets its own global meter provider re-introduces the hazard] → there is exactly one `otel.SetMeterProvider` call in production code after this change. A code comment documents why.
- [Internal API break for `SetupPrometheusMetrics`] → it is used only inside this module and updated in the same change.

## Migration Plan

No config or data migration. Rolling back means reverting the commit.
