package metrics

import (
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

var (
	initOnce sync.Once

	PollAttempts = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "rssam_poll_attempts_total",
		Help: "Number of feed poll attempts by result: success, error, deferred (held back by a local rate limiter, nothing fetched).",
	}, []string{"result"})

	PollErrors = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "rssam_poll_errors_total",
		Help: "Number of feed poll errors.",
	})

	PollDuration = prometheus.NewHistogram(prometheus.HistogramOpts{
		Name:    "rssam_poll_duration_seconds",
		Help:    "Feed poll duration in seconds.",
		Buckets: prometheus.DefBuckets,
	})

	PollDeferred = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "rssam_poll_deferred_total",
		Help: "Polls postponed without fetching, by bridge and reason: rate_limit, slots, host, poll_hours, proxy, layout, soft_error.",
	}, []string{"bridge", "reason"})

	// PollSoftFailures counts the transient answers a healthy feed shrugged
	// off (service.IsSoftFailure) by bridge and reason: unavailable (the
	// source's stub page), timeout, reset, refused, status_429, status_5xx,
	// dns, other.
	PollSoftFailures = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "rssam_poll_soft_failures_total",
		Help: "Transient poll failures absorbed without an error counter, by bridge and reason.",
	}, []string{"bridge", "reason"})

	// TelegramProxyRequests counts t.me requests per proxy-service endpoint
	// (proxy = the service's endpoint id, a few dozen values) by result:
	// ok, error, stub (t.me's "channel unavailable" page — a subset of ok),
	// stub_retry_ok (the channel was visible through this endpoint after
	// another one served the stub), no_proxy (proxy=""). The denominator
	// the soft-failure log lacked: 64 of 165 stubs on one endpoint said
	// nothing without its share of requests.
	TelegramProxyRequests = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "rssam_telegram_proxy_requests_total",
		Help: "t.me requests per proxy-service endpoint and result (ok, error, stub, stub_retry_ok, no_proxy).",
	}, []string{"proxy", "result"})

	ClaimedJobs = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "rssam_jobs_claimed_total",
		Help: "Number of due feeds handed to the poll workers.",
	})

	JobLag = prometheus.NewHistogram(prometheus.HistogramOpts{
		Name:    "rssam_job_lag_seconds",
		Help:    "Lag between a feed becoming due and the dispatcher picking it up.",
		Buckets: prometheus.DefBuckets,
	})

	WebhookDeliveriesTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "rssam_webhook_deliveries_total",
		Help: "Number of webhook deliveries by final status.",
	}, []string{"status"})

	WebhookDeliveryDuration = prometheus.NewHistogram(prometheus.HistogramOpts{
		Name:    "rssam_webhook_delivery_duration_seconds",
		Help:    "Webhook delivery HTTP duration in seconds.",
		Buckets: prometheus.DefBuckets,
	})

	DeliveryLag = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "rssam_delivery_lag_seconds",
		Help:    "Time from the source-provided publication timestamp to a successful webhook delivery (one observation per entry, including digests); page timestamps are synthetic and excluded.",
		Buckets: []float64{1, 5, 15, 30, 60, 120, 300, 600, 900, 1800, 3600, 7200, 21600, 86400, 604800},
	}, []string{"bridge"})
	DeliveryLagSkipped = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "rssam_delivery_lag_skipped_total",
		Help: "Successful deliveries excluded from publication lag by reason, counted per entry.",
	}, []string{"bridge", "reason"})

	WebhookRetriesTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "rssam_webhook_retries_total",
		Help: "Number of webhook delivery retries scheduled.",
	})

	WebhookFloodWaitsTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "rssam_webhook_flood_waits_total",
		Help: "Number of times a webhook was paused by a 429 (Retry-After).",
	})

	PanicsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "rssam_panics_total",
		Help: "Panics recovered in workers, by place.",
	}, []string{"where"})

	CleanupDeletedRows = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "rssam_cleanup_deleted_rows_total",
		Help: "Number of rows deleted by the retention cleanup job.",
	}, []string{"table"})

	FilterMatchesTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "rssam_filter_matches_total",
		Help: "Number of new filter match rows recorded.",
	})

	FilterProcessingDuration = prometheus.NewHistogram(prometheus.HistogramOpts{
		Name:    "rssam_filter_processing_seconds",
		Help:    "Time to run filters for one entry.",
		Buckets: []float64{.00001, .0001, .001, .005, .01, .05, .1},
	})
)

func Init() {
	initOnce.Do(func() {
		prometheus.MustRegister(
			PollAttempts,
			PollErrors,
			PollDuration,
			PollDeferred,
			PollSoftFailures,
			TelegramProxyRequests,
			ClaimedJobs,
			JobLag,
			WebhookDeliveriesTotal,
			WebhookDeliveryDuration,
			DeliveryLag,
			DeliveryLagSkipped,
			WebhookRetriesTotal,
			WebhookFloodWaitsTotal,
			PanicsTotal,
			CleanupDeletedRows,
			FilterMatchesTotal,
			FilterProcessingDuration,
		)
	})
}

func ObserveJobLag(runAt time.Time, now time.Time) {
	lag := now.Sub(runAt).Seconds()
	if lag < 0 {
		lag = 0
	}
	JobLag.Observe(lag)
}
