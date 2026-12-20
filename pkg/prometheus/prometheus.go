package prometheus

import (
	promclient "github.com/prometheus/client_golang/prometheus"
	prometheus "go.opentelemetry.io/otel/exporters/prometheus"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
)

// NewReader creates an OpenTelemetry metric reader that exports metrics in
// Prometheus format to a fresh registry, and returns that registry as a
// Gatherer for serving at /metrics.
//
// The reader must be attached to the process's single meter provider (pass it
// to otel.SetupOTelSDK) rather than to a provider of its own: OTel's global
// delegate binds instruments created at package init to the first provider
// ever installed, so a second provider would never see them.
func NewReader() (promclient.Gatherer, sdkmetric.Reader, error) {
	registry := promclient.NewRegistry()

	exporter, err := prometheus.New(prometheus.WithRegisterer(registry))
	if err != nil {
		return nil, nil, err
	}

	return registry, exporter, nil
}
