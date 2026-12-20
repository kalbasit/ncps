package otel_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/sdk/resource"

	gootel "go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"

	"github.com/kalbasit/ncps/pkg/otel"
)

//nolint:paralleltest // subtests read and mutate the global OTel meter provider.
func TestSetupOTelSDK(t *testing.T) {
	ctx := context.Background()
	res, err := resource.New(ctx, resource.WithAttributes(semconv.ServiceNameKey.String("test-service")))
	require.NoError(t, err)

	t.Run("Disabled", func(t *testing.T) {
		before := gootel.GetMeterProvider()

		shutdown, err := otel.SetupOTelSDK(ctx, false, "", res)
		require.NoError(t, err)
		assert.NotNil(t, shutdown)

		// With no metric exporter enabled, no meter provider may be installed:
		// instruments created at package init bind to the first provider ever
		// set, so installing one here would hide them from a later exporter.
		assert.Equal(t, before, gootel.GetMeterProvider())

		assert.NoError(t, shutdown(ctx))
	})

	t.Run("DisabledWithExtraReader", func(t *testing.T) {
		reader := sdkmetric.NewManualReader()

		shutdown, err := otel.SetupOTelSDK(ctx, false, "", res, reader)
		require.NoError(t, err)

		t.Cleanup(func() { assert.NoError(t, shutdown(ctx)) })

		counter, err := gootel.GetMeterProvider().Meter("otel_test").Int64Counter("ncps_test_extra_reader_total")
		require.NoError(t, err)

		counter.Add(ctx, 2)

		var rm metricdata.ResourceMetrics
		require.NoError(t, reader.Collect(ctx, &rm))

		assert.True(t, hasMetric(rm, "ncps_test_extra_reader_total"), "extra reader did not collect the counter")
	})

	t.Run("EnabledStdout", func(t *testing.T) {
		shutdown, err := otel.SetupOTelSDK(ctx, true, "", res)
		require.NoError(t, err)
		assert.NotNil(t, shutdown)
		assert.NoError(t, shutdown(ctx))
	})

	// We refrain from testing the gRPC path as it would require a running collector
}

func hasMetric(rm metricdata.ResourceMetrics, name string) bool {
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name == name {
				return true
			}
		}
	}

	return false
}
