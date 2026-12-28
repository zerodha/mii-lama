package main

import (
	"context"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/zerodha/mii-lama/pkg/models"
)

// How often the capacity worker checks whether the daily push is due. A failed
// push is retried on the next check until the deadline.
const capacityCheckInterval = 30 * time.Second

// The exchange's cut-off is in IST. A fixed zone avoids needing tzdata in the image.
var ist = time.FixedZone("IST", 5*60*60+30*60)

type capacitySegment struct {
	// ID is the exchange's segment ID: 1=Capital Markets, 2=F&O, 3=Currency Derivatives, 4=Commodity.
	ID int
	// Match replaces %s in the peak orders query.
	Match string
	// Benchmark is the installed capacity in orders per second.
	Benchmark float64
}

type capacityService struct {
	query    string
	segments []capacitySegment

	// Daily push window, as offsets from midnight IST.
	sendAt   time.Duration
	deadline time.Duration

	// State of the current day's push. It isn't persisted, so a restart
	// inside the window sends the day's data again.
	day    string
	sent   map[int]bool
	missed bool
}

func (app *App) syncCapacityMetricsWorker(ctx context.Context, wg *sync.WaitGroup) {
	defer wg.Done()

	ticker := time.NewTicker(capacityCheckInterval)
	defer ticker.Stop()

	app.lo.Info("Starting capacity metrics worker", "send_at", app.capacitySvc.sendAt, "deadline", app.capacitySvc.deadline)
	for {
		app.pushDueCapacityMetrics(ctx, time.Now)

		select {
		case <-ticker.C:
		case <-ctx.Done():
			app.lo.Info("Stopping capacity metrics worker")
			return
		}
	}
}

// pushDueCapacityMetrics pushes every segment that hasn't been sent today, if
// the current time is inside the daily window.
func (app *App) pushDueCapacityMetrics(ctx context.Context, now func() time.Time) {
	svc := app.capacitySvc

	day, offset := splitDay(now())
	if offset < svc.sendAt {
		return
	}

	if offset >= svc.deadline {
		if svc.day == day && len(svc.sent) < len(svc.segments) && !svc.missed {
			svc.missed = true
			app.lo.Error("Capacity metrics not sent before the deadline", "day", day, "sent", len(svc.sent), "segments", len(svc.segments))
		}
		return
	}

	if svc.day != day {
		svc.day, svc.sent, svc.missed = day, make(map[int]bool), false
	}

	for _, seg := range svc.segments {
		if svc.sent[seg.ID] {
			continue
		}

		// Earlier segments may have used up the window with retries.
		if d, o := splitDay(now()); ctx.Err() != nil || d != day || o >= svc.deadline {
			return
		}

		peak, err := app.fetchPeakOrders(seg)
		if err != nil {
			// Don't report 0 when the peak is unknown.
			app.lo.Error("Failed to fetch peak orders", "segment", seg.ID, "error", err)
			continue
		}

		data := models.CapacityData{Segment: seg.ID, Benchmark: seg.Benchmark, PeakOrders: peak}
		if err := app.pushCapacityMetrics(data); err != nil {
			app.lo.Error("Failed to push capacity metrics to NSE", "segment", seg.ID, "error", err)
			continue
		}

		svc.sent[seg.ID] = true
		app.lo.Info("Sent daily capacity metrics", "day", day, "segment", seg.ID, "peak_orders", peak, "benchmark", seg.Benchmark)
	}
}

func (app *App) fetchPeakOrders(seg capacitySegment) (float64, error) {
	value, err := app.metricsMgr.Query(strings.ReplaceAll(app.capacitySvc.query, "%s", seg.Match))
	if err != nil {
		return 0, err
	}
	if math.IsNaN(value) || math.IsInf(value, 0) || value < 0 {
		return 0, fmt.Errorf("invalid peak orders value: %v", value)
	}

	// The API rejects fractional values.
	return math.Round(value), nil
}

func (app *App) pushCapacityMetrics(data models.CapacityData) error {
	return app.retryPushWithSequenceSync(
		func() error { return app.nseMgr.PushCapacityMetrics(data) },
		"capacity", fmt.Sprintf("segment-%d", data.Segment), 0)
}

// splitDay returns the IST date of t and the time elapsed since its midnight.
func splitDay(t time.Time) (string, time.Duration) {
	t = t.In(ist)
	midnight := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, ist)
	return t.Format(time.DateOnly), t.Sub(midnight)
}
