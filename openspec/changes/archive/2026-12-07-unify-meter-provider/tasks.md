# Tasks

## 1. Prometheus reader

- [x] 1.1 Write a failing test in pkg/prometheus for `NewReader` returning a gatherer and reader that exports instruments from a provider built with that reader; then implement `NewReader` and remove `SetupPrometheusMetrics` (verify: `go test ./pkg/prometheus/...` green)

## 2. Single meter provider in SetupOTelSDK

- [x] 2.1 Add failing pkg/otel tests: `Disabled` leaves `otel.GetMeterProvider()` unchanged; disabled + extra reader installs a provider whose instruments the reader collects (verify: tests red before, green after)
- [x] 2.2 Implement variadic `extraReaders` in `SetupOTelSDK`: periodic reader only when enabled, no provider when there are zero readers, remove the `io.Discard` metric branch (verify: `go test ./pkg/otel/...` green)
- [x] 2.3 Replace the pkg/prometheus subprocess test with a both-enabled (`enabled=true`) plus OTel-disabled init-time instrument test that forwards parent `-test.*` flags to the child (verify: fails on main's two-provider setup, passes after)

## 3. Wire serve and callers

- [x] 3.1 Update `pkg/ncps/serve.go` to build the Prometheus reader first and pass it to `SetupOTelSDK`, dropping the separate prometheus shutdown; update `pkg/ncps/metrics_prime_test.go` to the new API (verify: `go test ./pkg/ncps/ -run TestPrimedCountersExposedAtZero` green)
- [x] 3.2 Confirm fsck/migrate callers compile unchanged (verify: `go build ./...`)

## 4. Verification

- [x] 4.1 Run `task fmt`, `task lint`, `task test` and `nix build .#ncps` (vendorHash unchanged); all exit 0

## Workflow follow-up

- Archive the change before merge (openspec-guard).
