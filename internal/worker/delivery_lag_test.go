package worker

import (
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"

	"rssam/internal/metrics"
)

func TestObserveDeliveryLag(t *testing.T) {
	now := time.Now()
	p := now.Add(-5 * time.Minute)
	before := &dto.Metric{}
	if err := metrics.DeliveryLag.WithLabelValues("rss").(interface{ Write(*dto.Metric) error }).Write(before); err != nil {
		t.Fatal(err)
	}
	observeDeliveryLag("rss", &p, now)
	after := &dto.Metric{}
	if err := metrics.DeliveryLag.WithLabelValues("rss").(interface{ Write(*dto.Metric) error }).Write(after); err != nil {
		t.Fatal(err)
	}
	if after.GetHistogram().GetSampleCount() != before.GetHistogram().GetSampleCount()+1 {
		t.Fatal("valid publication timestamp not counted")
	}
	cases := []struct {
		bridge, reason string
		p              *time.Time
	}{{"rss", "missing", nil}, {"page", "synthetic", &p}, {"rss", "future", nil}, {"rss", "invalid", nil}}
	future := now.Add(time.Second)
	cases[2].p = &future
	invalid := time.Date(1900, 1, 1, 0, 0, 0, 0, time.UTC)
	cases[3].p = &invalid
	for _, c := range cases {
		b := &dto.Metric{}
		a := &dto.Metric{}
		counter := metrics.DeliveryLagSkipped.WithLabelValues(c.bridge, c.reason)
		if err := counter.Write(b); err != nil {
			t.Fatal(err)
		}
		observeDeliveryLag(c.bridge, c.p, now)
		if err := counter.Write(a); err != nil {
			t.Fatal(err)
		}
		if a.GetCounter().GetValue() != b.GetCounter().GetValue()+1 {
			t.Fatalf("not skipped: %+v", c)
		}
	}
}
