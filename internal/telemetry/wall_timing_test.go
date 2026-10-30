package telemetry

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/covoyage/covo-agent/internal/lifecycle"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

func TestWallTimingMetricsRecordExclusiveCategoriesWithoutSessionLabels(t *testing.T) {
	reader := metric.NewManualReader()
	provider := metric.NewMeterProvider(metric.WithReader(reader))
	defer provider.Shutdown(context.Background())
	recorder := newModelMetricsRecorder(provider.Meter("test"))
	recorder.RecordWallTiming(context.Background(), lifecycle.TimingEvent{
		Scope: "run", Status: "completed", SessionID: "private-session", RunID: "run", AgentID: "agent",
		Total: 10 * time.Second, Model: 4 * time.Second, Auxiliary: time.Second,
		Approval: 2 * time.Second, Tools: 2 * time.Second, Overhead: time.Second,
	})
	var data metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &data); err != nil {
		t.Fatal(err)
	}
	var sum float64
	categories := make(map[string]bool)
	for _, scope := range data.ScopeMetrics {
		for _, instrument := range scope.Metrics {
			if instrument.Name != "covo_agent.wall_time" {
				continue
			}
			histogram, ok := instrument.Data.(metricdata.Histogram[float64])
			if !ok {
				t.Fatalf("unexpected metric shape: %T", instrument.Data)
			}
			for _, point := range histogram.DataPoints {
				if point.Attributes.Len() != 3 {
					t.Fatalf("high-cardinality identity added to metric labels: %v", point.Attributes)
				}
				scope, _ := point.Attributes.Value(attribute.Key("scope"))
				if scope.AsString() != "run" || point.Count != 1 {
					t.Fatalf("wrong scope/count: %+v", point)
				}
				category, _ := point.Attributes.Value(attribute.Key("category"))
				categories[category.AsString()] = true
				sum += point.Sum
			}
		}
	}
	if len(categories) != 5 || math.Abs(sum-10) > 1e-9 {
		t.Fatalf("exclusive metric categories did not sum to measured total: categories=%v sum=%f", categories, sum)
	}
}
