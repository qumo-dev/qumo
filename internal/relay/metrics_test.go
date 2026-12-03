package relay

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/prometheus/client_golang/prometheus/testutil/promlint"
	"github.com/stretchr/testify/assert"
)

// counterDelta increments c exactly once via inc and returns the observed
// delta. Prometheus collectors are process-global and counters accumulate, so
// absolute counter values are not stable across `go test -count` repetitions
// or increments left behind by other tests in the same binary; only the delta
// around a single increment is a stable assertion target.
func counterDelta(tb testing.TB, inc func(), c prometheus.Collector) float64 {
	tb.Helper()
	before := testutil.ToFloat64(c)
	inc()
	return testutil.ToFloat64(c) - before
}

func TestMetrics_Lint(t *testing.T) {
	// A vector exposes nothing to lint until it holds a series.
	metricSessionRTTMilliseconds.WithLabelValues("192.0.2.1:5000")
	metricSessionEstimatedBitrate.WithLabelValues("192.0.2.1:5000")
	metricPeerDialAttempts.WithLabelValues("peer1", "ok")
	metricRelayIngressBytesTotal.WithLabelValues("track1")
	metricRelayEgressBytesTotal.WithLabelValues("track1")
	metricRouteReplacements.WithLabelValues("alive")
	metricRouteRejections.WithLabelValues("not_better")
	metricConnSmoothedRTT.WithLabelValues("192.0.2.1:5000")
	metricConnPacketLossRate.WithLabelValues("192.0.2.1:5000")
	metricTrackSubscriptionsActive.WithLabelValues("/live/camera", "video")
	metricTrackDistributorReusesTotal.WithLabelValues("/live/camera", "video")
	metricTrackUpstreamRequestsTotal.WithLabelValues("/live/camera", "video")
	metricTrackUpstreamRequestErrorsTotal.WithLabelValues("/live/camera", "video")
	metricTrackUpstreamRequestDuration.WithLabelValues("/live/camera", "video")
	metricBufferDepthGroups.WithLabelValues("track1")
	metricSessionRTTHistogram.WithLabelValues("192.0.2.1:5000")
	metricGroupDeliveryHistogram.WithLabelValues("track1")
	metricSubscribeErrorsTotal.WithLabelValues("not_found")

	metrics := []prometheus.Collector{
		metricSessionsActive,
		metricPeersConnected,
		metricBroadcastsActive,
		metricSessionRTTMilliseconds,
		metricSessionEstimatedBitrate,
		metricPeerDialAttempts,
		metricRelayIngressBytesTotal,
		metricRelayEgressBytesTotal,
		metricRouteReplacements,
		metricRouteRejections,
		metricConnSmoothedRTT,
		metricConnPacketLossRate,
		metricSubscribersActive,
		metricTrackSubscriptionsActive,
		metricTrackDistributorReusesTotal,
		metricTrackUpstreamRequestsTotal,
		metricTrackUpstreamRequestErrorsTotal,
		metricTrackUpstreamRequestDuration,
		metricSubscriberSkipsTotal,
		metricBufferDepthGroups,
		metricGroupFillsInflight,
		metricSessionRTTHistogram,
		metricGroupDeliveryHistogram,
		metricSubscribeErrorsTotal,
		metricSessionRTTP95Seconds,
		metricConnPacketLossRatio,
	}

	for _, m := range metrics {
		problems, err := testutil.CollectAndLint(m)
		assert.NoError(t, err)

		// Filter out known exceptions for existing metrics that use abbreviated units
		var filteredProblems []promlint.Problem
		for _, p := range problems {
			if m == metricSessionRTTMilliseconds && p.Text == "metric names should not contain abbreviated units" {
				continue
			}
			if m == metricConnSmoothedRTT && p.Text == "metric names should not contain abbreviated units" {
				continue
			}
			filteredProblems = append(filteredProblems, p)
		}

		assert.Empty(t, filteredProblems, "Metric should not have linting problems")
	}
}
