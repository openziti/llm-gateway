package gateway

import (
	"context"
	"net/http"

	"github.com/openziti/llm-gateway/providers"

	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/prometheus"
	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
)

const meterName = "llm-gateway"

// meters holds all OTel metric instruments for the gateway.
type meters struct {
	requests         metric.Int64Counter
	requestDuration  metric.Float64Histogram
	ttft             metric.Float64Histogram
	tokensPerSecond  metric.Float64Histogram
	tokensPrompt     metric.Int64Counter
	tokensCompletion metric.Int64Counter
	routingDecisions metric.Int64Counter
	providerErrors   metric.Int64Counter
	inflight         metric.Int64UpDownCounter
	endpointHealthy  metric.Int64ObservableGauge
}

// initMetrics sets up the OTel meter provider with Prometheus exporter
// and creates all metric instruments. health is read by the endpoint health
// gauge at each collection.
func initMetrics(health func() []providers.EndpointHealth) (*meters, http.Handler, error) {
	exporter, err := prometheus.New()
	if err != nil {
		return nil, nil, err
	}

	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(exporter))
	otel.SetMeterProvider(provider)

	m, err := newMeters(provider.Meter(meterName), health)
	if err != nil {
		return nil, nil, err
	}
	return m, promhttp.Handler(), nil
}

func newMeters(meter metric.Meter, health func() []providers.EndpointHealth) (*meters, error) {
	m := &meters{}
	var err error

	m.requests, err = meter.Int64Counter("llm_gateway.requests",
		metric.WithDescription("total chat completion requests"),
	)
	if err != nil {
		return nil, err
	}

	m.requestDuration, err = meter.Float64Histogram("llm_gateway.request.duration",
		metric.WithDescription("request duration in seconds"),
		metric.WithUnit("s"),
	)
	if err != nil {
		return nil, err
	}

	m.ttft, err = meter.Float64Histogram("llm_gateway.request.ttft",
		metric.WithDescription("time to first token of a streamed request in seconds"),
		metric.WithUnit("s"),
	)
	if err != nil {
		return nil, err
	}

	m.tokensPerSecond, err = meter.Float64Histogram("llm_gateway.request.tokens_per_second",
		metric.WithDescription("decode rate of a streamed request: completion tokens per second after the first output"),
	)
	if err != nil {
		return nil, err
	}

	m.tokensPrompt, err = meter.Int64Counter("llm_gateway.tokens.prompt",
		metric.WithDescription("total prompt tokens"),
	)
	if err != nil {
		return nil, err
	}

	m.tokensCompletion, err = meter.Int64Counter("llm_gateway.tokens.completion",
		metric.WithDescription("total completion tokens"),
	)
	if err != nil {
		return nil, err
	}

	m.routingDecisions, err = meter.Int64Counter("llm_gateway.routing.decisions",
		metric.WithDescription("semantic routing decisions"),
	)
	if err != nil {
		return nil, err
	}

	m.providerErrors, err = meter.Int64Counter("llm_gateway.provider.errors",
		metric.WithDescription("provider errors"),
	)
	if err != nil {
		return nil, err
	}

	m.inflight, err = meter.Int64UpDownCounter("llm_gateway.requests.inflight",
		metric.WithDescription("currently in-flight requests"),
	)
	if err != nil {
		return nil, err
	}

	m.endpointHealthy, err = meter.Int64ObservableGauge("llm_gateway.endpoint.healthy",
		metric.WithDescription("endpoint health status (1=healthy, 0=unhealthy)"),
		metric.WithInt64Callback(func(_ context.Context, o metric.Int64Observer) error {
			for _, ep := range health() {
				value := int64(0)
				if ep.Healthy {
					value = 1
				}
				o.Observe(value, metric.WithAttributes(attribute.String("endpoint", ep.Name)))
			}
			return nil
		}),
	)
	if err != nil {
		return nil, err
	}

	return m, nil
}
