package metrics

import (
	"fmt"

	"net/http"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	log "github.com/sirupsen/logrus"
)

var (
	DistanceFromFinalizedSlot = promauto.NewGauge(
		prometheus.GaugeOpts{
			Namespace: "oracle",
			Name:      "distance_from_finalized_slot",
			Help:      "Distance from the latest finalized slot in slots",
		},
	)

	// How many slots the oracle has left to process, 0 when it is in sync. From
	// Gloas on a slot is processed about one epoch after it is finalized, so
	// DistanceFromFinalizedSlot above no longer gets back to 0: alert on this
	// one instead. Same number as oracle_sync_distance_slots in the API
	DistanceFromSettledSlot = promauto.NewGauge(
		prometheus.GaugeOpts{
			Namespace: "oracle",
			Name:      "distance_from_settled_slot",
			Help:      "Distance from the latest slot the oracle can process in slots, 0 when in sync",
		},
	)

	LatestProcessedSlot = promauto.NewGauge(
		prometheus.GaugeOpts{
			Namespace: "oracle",
			Name:      "latest_processed_slot",
			Help:      "Latest processed slot by the oracle",
		},
	)

	LatestProcessedBlock = promauto.NewGauge(
		prometheus.GaugeOpts{
			Namespace: "oracle",
			Name:      "latest_processed_block",
			Help:      "Latest processed block by the oracle",
		},
	)

	// Should stay at zero: any increase is worth an alert, see the README
	UnexpectedBuilderWithdrawals = promauto.NewCounter(
		prometheus.CounterOpts{
			Namespace: "oracle",
			Name:      "unexpected_builder_withdrawals_total",
			Help:      "Builder withdrawals to the pool that paid no credited builder payment, shared as donations",
		},
	)

	// Each one deserves a look, see the README
	UnderpaidBids = promauto.NewCounter(
		prometheus.CounterOpts{
			Namespace: "oracle",
			Name:      "underpaid_bids_total",
			Help:      "Good proposals whose bid named the pool and brought it less than the bid promised, or nothing",
		},
	)

	// Should stay at zero: they count as pool assets until they arrive, see
	// the README
	LateBuilderPayments = promauto.NewGauge(
		prometheus.GaugeOpts{
			Namespace: "oracle",
			Name:      "late_builder_payments",
			Help:      "Builder payments to the pool credited more than 4 epochs ago that have not reached it yet",
		},
	)

	LateBuilderPaymentsWei = promauto.NewGauge(
		prometheus.GaugeOpts{
			Namespace: "oracle",
			Name:      "late_builder_payments_wei",
			Help:      "Total amount in wei of the builder payments counted by oracle_late_builder_payments",
		},
	)

	KnownRootAndSlot = promauto.NewGaugeVec(
		prometheus.GaugeOpts{
			Namespace: "oracle",
			Name:      "known_root_and_slot",
			Help:      "Known merkle root and the slot it belongs",
		},
		[]string{
			"slot",
			"merkle_root",
		},
	)

	Version = promauto.NewGaugeVec(
		prometheus.GaugeOpts{
			Namespace: "oracle",
			Name:      "version",
			Help:      "Oracle version",
		},
		[]string{
			"version",
		},
	)

	HttpRequestsTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "oracle",
			Name:      "http_requests_total",
			Help:      "How many HTTP requests processed, partitioned by status code, method and HTTP path.",
		},
		[]string{"code", "method", "path"},
	)

	HttpRequestsLatency = promauto.NewHistogramVec(
		prometheus.HistogramOpts{
			Namespace: "oracle",
			Name:      "http_request_duration_seconds",
			Help:      "How long it took to process the request, partitioned by status code, method and HTTP path.",
			Buckets:   []float64{0.3, 1.0, 2.5, 5.0, 10.0},
		},
		[]string{"code", "method", "path"},
	)
)

func RunMetrics(port int) {
	go func() {
		log.Info("Prometheus server started on port: ", port)
		http.Handle("/metrics", promhttp.Handler())
		http.ListenAndServe(fmt.Sprintf(":%d", port), nil)
	}()
}
