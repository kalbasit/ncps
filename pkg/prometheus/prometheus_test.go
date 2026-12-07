package prometheus_test

import (
	"context"
	"os"
	"os/exec"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/sdk/resource"

	ncpsotel "github.com/kalbasit/ncps/pkg/otel"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"

	"github.com/kalbasit/ncps/pkg/prometheus"
)

// Package-level instruments are created in init() across ncps (pkg/cache,
// pkg/lock, pkg/ncps), before serve sets up OTel and Prometheus. Mirror that
// here: this meter is obtained from the global delegate before any provider
// is set.
//
//nolint:gochecknoglobals // reproduces the package-level instruments in ncps.
var initMeter = otel.Meter("github.com/kalbasit/ncps/pkg/prometheus_test")

// subprocessEnv marks the child process that runs the test scenario.
const subprocessEnv = "NCPS_TEST_PROMETHEUS_SUBPROCESS"

// TestSetupPrometheusMetricsExportsInitInstruments follows serve's startup
// order: SetupOTelSDK with OTel disabled, then SetupPrometheusMetrics.
//
// initMeter binds to the first meter provider set in the process and cannot be
// reset, so the scenario runs in a subprocess to survive -count=N.
//
//nolint:paralleltest // mutates the global OTel meter provider.
func TestSetupPrometheusMetricsExportsInitInstruments(t *testing.T) {
	if os.Getenv(subprocessEnv) == "" {
		//nolint:gosec // re-executes this test binary with constant arguments.
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^"+t.Name()+"$", "-test.v")

		cmd.Env = append(os.Environ(), subprocessEnv+"=1")

		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "subprocess failed:\n%s", out)
		// A -test.run pattern matching nothing also exits 0.
		require.Contains(t, string(out), "--- PASS: "+t.Name())

		return
	}

	ctx := context.Background()
	res, err := resource.New(ctx, resource.WithAttributes(semconv.ServiceNameKey.String("test-service")))
	require.NoError(t, err)

	counter, err := initMeter.Int64Counter("ncps_test_init_instrument_total")
	require.NoError(t, err)

	otelShutdown, err := ncpsotel.SetupOTelSDK(ctx, false, "", res)
	require.NoError(t, err)

	t.Cleanup(func() { assert.NoError(t, otelShutdown(ctx)) })

	gatherer, promShutdown, err := prometheus.SetupPrometheusMetrics(res)
	require.NoError(t, err)

	t.Cleanup(func() { assert.NoError(t, promShutdown(ctx)) })

	counter.Add(ctx, 1)

	families, err := gatherer.Gather()
	require.NoError(t, err)

	names := make([]string, 0, len(families))
	for _, f := range families {
		names = append(names, f.GetName())
	}

	assert.Contains(t, names, "ncps_test_init_instrument_total")
}
