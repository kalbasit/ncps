package prometheus_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/sdk/resource"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"

	"github.com/kalbasit/ncps/pkg/prometheus"
)

func TestNewReaderExportsProviderInstruments(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	gatherer, reader, err := prometheus.NewReader()
	require.NoError(t, err)

	mp := sdkmetric.NewMeterProvider(
		sdkmetric.WithResource(resource.Default()),
		sdkmetric.WithReader(reader),
	)

	t.Cleanup(func() { assert.NoError(t, mp.Shutdown(ctx)) })

	counter, err := mp.Meter("reader_test").Int64Counter("ncps_test_reader_total")
	require.NoError(t, err)

	counter.Add(ctx, 3)

	families, err := gatherer.Gather()
	require.NoError(t, err)

	var got float64

	for _, f := range families {
		if f.GetName() == "ncps_test_reader_total" {
			for _, m := range f.GetMetric() {
				got += m.GetCounter().GetValue()
			}
		}
	}

	assert.InDelta(t, 3.0, got, 0)
}
