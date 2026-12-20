package prometheus_test

import (
	"context"
	"os"
	"os/exec"
	"strconv"
	"strings"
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
// pkg/lock, pkg/ncps), before serve sets up metrics. Mirror that here: this
// meter is obtained from the global delegate before any provider is set.
//
//nolint:gochecknoglobals // reproduces the package-level instruments in ncps.
var initMeter = otel.Meter("github.com/kalbasit/ncps/pkg/prometheus_test")

// subprocessEnv carries the OTel-enabled flag to the child process that runs
// one scenario; its presence marks the process as the child.
const subprocessEnv = "NCPS_TEST_PROMETHEUS_SUBPROCESS_OTEL_ENABLED"

// TestInitInstrumentsReachPrometheus follows serve's startup order — build the
// Prometheus reader, then SetupOTelSDK with it — and asserts that an
// instrument created before any meter provider was installed is exported at
// /metrics, both with OTel disabled and with OTel enabled (issue #1337).
//
// initMeter binds to the first meter provider set in the process and cannot be
// reset, so each scenario runs in its own subprocess.
//
//nolint:paralleltest // mutates the global OTel meter provider.
func TestInitInstrumentsReachPrometheus(t *testing.T) {
	if v, ok := os.LookupEnv(subprocessEnv); ok {
		otelEnabled, err := strconv.ParseBool(v)
		require.NoError(t, err)

		runInitInstrumentScenario(t, otelEnabled)

		return
	}

	for _, otelEnabled := range []bool{false, true} {
		t.Run("OTelEnabled="+strconv.FormatBool(otelEnabled), func(t *testing.T) {
			args := []string{"-test.run=^" + strings.Split(t.Name(), "/")[0] + "$", "-test.v"}

			// Forward the parent's timeout so a hung child is bounded the same
			// way. Coverage (GOCOVERDIR) is inherited via the environment.
			for _, a := range os.Args[1:] {
				if strings.HasPrefix(a, "-test.timeout") {
					args = append(args, a)
				}
			}

			//nolint:gosec // re-executes this test binary with controlled arguments.
			cmd := exec.CommandContext(t.Context(), os.Args[0], args...)

			cmd.Env = append(os.Environ(), subprocessEnv+"="+strconv.FormatBool(otelEnabled))

			out, err := cmd.CombinedOutput()
			require.NoError(t, err, "subprocess failed:\n%s", out)
			// A -test.run pattern matching nothing also exits 0.
			require.Contains(t, string(out), "--- PASS: TestInitInstrumentsReachPrometheus")
		})
	}
}

func runInitInstrumentScenario(t *testing.T, otelEnabled bool) {
	t.Helper()

	ctx := context.Background()
	res, err := resource.New(ctx, resource.WithAttributes(semconv.ServiceNameKey.String("test-service")))
	require.NoError(t, err)

	counter, err := initMeter.Int64Counter("ncps_test_init_instrument_total")
	require.NoError(t, err)

	gatherer, reader, err := prometheus.NewReader()
	require.NoError(t, err)

	shutdown, err := ncpsotel.SetupOTelSDK(ctx, otelEnabled, "", res, reader)
	require.NoError(t, err)

	t.Cleanup(func() { assert.NoError(t, shutdown(ctx)) })

	counter.Add(ctx, 1)

	families, err := gatherer.Gather()
	require.NoError(t, err)

	names := make([]string, 0, len(families))
	for _, f := range families {
		names = append(names, f.GetName())
	}

	assert.Contains(t, names, "ncps_test_init_instrument_total")
}
