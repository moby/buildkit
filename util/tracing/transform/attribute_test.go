package transform

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
)

// TestAttributesMalformedValue ensures OTLP attributes with absent AnyValue or
// ArrayValue fields convert without panicking.
func TestAttributesMalformedValue(t *testing.T) {
	tests := []struct {
		name string
		attr *commonpb.KeyValue
	}{
		{
			name: "nil AnyValue",
			attr: &commonpb.KeyValue{Key: "k"},
		},
		{
			name: "nil AnyValue_Value",
			attr: &commonpb.KeyValue{Key: "k", Value: &commonpb.AnyValue{}},
		},
		{
			name: "nil ArrayValue",
			attr: &commonpb.KeyValue{Key: "k", Value: &commonpb.AnyValue{
				Value: &commonpb.AnyValue_ArrayValue{},
			}},
		},
		{
			name: "nil ArrayValue element",
			attr: &commonpb.KeyValue{Key: "k", Value: &commonpb.AnyValue{
				Value: &commonpb.AnyValue_ArrayValue{ArrayValue: &commonpb.ArrayValue{
					Values: []*commonpb.AnyValue{nil},
				}},
			}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.NotPanics(t, func() {
				Attributes([]*commonpb.KeyValue{tt.attr})
			})
		})
	}
}

// TestSpanStubMalformedAttribute converts a malformed span with Spans and reads
// it back with SpanStubFromReadOnlySpan, the conversion the trace recorder runs
// on received spans.
func TestSpanStubMalformedAttribute(t *testing.T) {
	spans := Spans([]*tracepb.ResourceSpans{{
		ScopeSpans: []*tracepb.ScopeSpans{{
			Spans: []*tracepb.Span{{
				TraceId:    make([]byte, 16),
				SpanId:     make([]byte, 8),
				Name:       "x",
				Attributes: []*commonpb.KeyValue{{Key: "k"}},
			}},
		}},
	}})
	require.Len(t, spans, 1)
	require.NotPanics(t, func() {
		tracetest.SpanStubFromReadOnlySpan(spans[0])
	})
}
