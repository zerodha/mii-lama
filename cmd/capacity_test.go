package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/knadh/koanf/parsers/toml"
	"github.com/knadh/koanf/providers/file"
	"github.com/knadh/koanf/v2"
	"github.com/zerodha/mii-lama/internal/metrics"
	"github.com/zerodha/mii-lama/internal/nse"
	"golang.org/x/exp/slog"
)

type capReq struct {
	ExchangeID int   `json:"exchangeId"`
	SequenceID int   `json:"sequenceId"`
	Segment    int   `json:"segment"`
	Timestamp  int64 `json:"timestamp"`
	Payload    struct {
		MetricData []struct {
			Key   string  `json:"key"`
			Value float64 `json:"value"`
		} `json:"metricData"`
	} `json:"payload"`
}

// fakes runs a Prometheus server that returns values by query, and an exchange
// server that records capacity requests and expects sequence IDs from seq.
type fakes struct {
	values   map[string]string
	accepted []capReq
	appBody  string
	seq      int
	down     bool
}

func newTestApp(t *testing.T, f *fakes) *App {
	t.Helper()

	prom := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		v, ok := f.values[r.URL.Query().Get("query")]
		if !ok {
			fmt.Fprint(w, `{"status":"success","data":{"result":[]}}`)
			return
		}
		fmt.Fprintf(w, `{"status":"success","data":{"result":[{"metric":{},"value":[0,%q]}]}}`, v)
	}))
	t.Cleanup(prom.Close)

	exchange := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		switch r.URL.Path {
		case "/api/V1/metrics/application":
			f.appBody = string(body)
			fmt.Fprint(w, `{"responseCode":601}`)
		case "/api/V1/metrics/cap-utilization":
			var req capReq
			if err := json.Unmarshal(body, &req); err != nil {
				t.Errorf("invalid capacity request: %v", err)
			}
			if f.down {
				w.WriteHeader(http.StatusInternalServerError)
				fmt.Fprint(w, `{"responseCode":605}`)
				return
			}
			if req.SequenceID != f.seq {
				w.WriteHeader(http.StatusInternalServerError)
				fmt.Fprintf(w, `{"responseCode":704,"responseDesc":"SequenceId should be %d"}`, f.seq)
				return
			}
			f.seq++
			f.accepted = append(f.accepted, req)
			fmt.Fprint(w, `{"responseCode":200}`)
		}
	}))
	t.Cleanup(exchange.Close)

	lo := slog.New(slog.NewTextHandler(io.Discard, nil))
	nseMgr, err := nse.New(lo, nse.Opts{URL: exchange.URL, ExchangeID: 1, ApplicationID: 4, Timeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}

	return &App{
		lo:         lo,
		opts:       Opts{MaxRetries: 3, RetryInterval: time.Millisecond},
		metricsMgr: metrics.NewManager(metrics.Opts{Endpoint: prom.URL, Timeout: time.Second}),
		nseMgr:     nseMgr,
		capacitySvc: &capacityService{
			query:    "peak{%s}",
			sendAt:   23*time.Hour + 45*time.Minute,
			deadline: 23*time.Hour + 54*time.Minute,
			segments: []capacitySegment{{ID: 1, Match: "A", Benchmark: 500}, {ID: 4, Match: "B-.*", Benchmark: 50}},
		},
	}
}

func at(day, clock string) func() time.Time {
	t, err := time.ParseInLocation("2006-01-02 15:04", day+" "+clock, ist)
	if err != nil {
		panic(err)
	}
	// Production runs in UTC.
	return func() time.Time { return t.UTC() }
}

func TestCapacitySentOncePerDay(t *testing.T) {
	// The exchange expects sequence 7, so the first push must resync.
	f := &fakes{seq: 7, values: map[string]string{"peak{A}": "120.6", "peak{B-.*}": "0"}}
	app, ctx := newTestApp(t, f), context.Background()

	for _, clock := range []string{"00:10", "09:15", "23:44", "23:54", "23:59"} {
		app.pushDueCapacityMetrics(ctx, at("2025-01-01", clock))
	}
	if len(f.accepted) != 0 {
		t.Fatalf("sent %d requests outside the window", len(f.accepted))
	}

	for _, clock := range []string{"23:45", "23:46", "23:53"} {
		app.pushDueCapacityMetrics(ctx, at("2025-01-02", clock))
	}
	if len(f.accepted) != 2 {
		t.Fatalf("got %d requests, want one per segment", len(f.accepted))
	}

	want := []struct {
		segment int
		values  map[string]float64
	}{
		{1, map[string]float64{"benchmark": 500, "peakorder": 121}},
		{4, map[string]float64{"benchmark": 50, "peakorder": 0}},
	}
	for i, w := range want {
		got := map[string]float64{}
		for _, m := range f.accepted[i].Payload.MetricData {
			got[m.Key] = m.Value
		}
		if f.accepted[i].Segment != w.segment || f.accepted[i].ExchangeID != 1 || !reflect.DeepEqual(got, w.values) {
			t.Errorf("request %d = %+v, want %+v", i, f.accepted[i], w)
		}
	}

	app.pushDueCapacityMetrics(ctx, at("2025-01-03", "23:45"))
	if len(f.accepted) != 4 {
		t.Errorf("got %d requests after the next day's push, want 4", len(f.accepted))
	}
}

func TestCapacityRetriesOnlyFailedSegments(t *testing.T) {
	// Segment 4 has no data at first. It must be retried, not sent as 0.
	f := &fakes{seq: 1, values: map[string]string{"peak{A}": "10"}}
	app, ctx := newTestApp(t, f), context.Background()

	app.pushDueCapacityMetrics(ctx, at("2025-01-02", "23:45"))
	if len(f.accepted) != 1 || f.accepted[0].Segment != 1 {
		t.Fatalf("got %+v, want only segment 1", f.accepted)
	}

	f.values["peak{B-.*}"] = "3"
	f.down = true
	app.pushDueCapacityMetrics(ctx, at("2025-01-02", "23:46"))
	f.down = false
	app.pushDueCapacityMetrics(ctx, at("2025-01-02", "23:47"))
	if len(f.accepted) != 2 || f.accepted[1].Segment != 4 {
		t.Fatalf("got %+v, want segment 4 to be retried", f.accepted)
	}
}

func TestCapacityMissedDeadline(t *testing.T) {
	f := &fakes{seq: 1, values: map[string]string{}}
	app := newTestApp(t, f)

	app.pushDueCapacityMetrics(context.Background(), at("2025-01-02", "23:53"))
	app.pushDueCapacityMetrics(context.Background(), at("2025-01-02", "23:54"))
	if len(f.accepted) != 0 || !app.capacitySvc.missed {
		t.Errorf("accepted = %d, missed = %v", len(f.accepted), app.capacitySvc.missed)
	}
}

func TestApplicationMetricsOmitUnknownValues(t *testing.T) {
	f := &fakes{values: map[string]string{"tp": "42", "lat": "0.009", "auth": "0"}}
	app := newTestApp(t, f)
	app.applicationSvc = &applicationService{
		hosts:   HostConfig{1: "app-1"},
		queries: map[string]string{"throughput": "tp", "latency": "lat", "failure_auth": "auth", "failure_count": "missing"},
	}

	data, err := app.fetchApplicationMetrics()
	if err != nil {
		t.Fatal(err)
	}
	if err := app.pushApplicationMetrics(1, "app-1", data[1]); err != nil {
		t.Fatal(err)
	}

	for _, want := range []string{
		`"applicationId":4`,
		`"sequenceId":1`,
		`{"key":"throughput","value":{"min":42,"max":42,"avg":42,"med":42}}`,
		`{"key":"latency","value":{"min":9,"max":9,"avg":9,"med":9}}`,
		`{"key":"failureAuthentication","value":0}`,
	} {
		if !strings.Contains(f.appBody, want) {
			t.Errorf("payload %s\nis missing %s", f.appBody, want)
		}
	}
	if strings.Contains(f.appBody, "failureTradeApi") {
		t.Errorf("payload has a value for a failed query: %s", f.appBody)
	}

	f.values = nil
	if data, _ = app.fetchApplicationMetrics(); len(data) != 0 {
		t.Errorf("got %v with every query failing, want nothing to send", data)
	}
}

func loadConfig(t *testing.T, body string) *koanf.Koanf {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	ko := koanf.New(".")
	if err := ko.Load(file.Provider(path), toml.Parser()); err != nil {
		t.Fatal(err)
	}
	return ko
}

func TestInitCapacitySvc(t *testing.T) {
	sample, err := os.ReadFile(filepath.Join("..", "config.sample.toml"))
	if err != nil {
		t.Fatal(err)
	}
	svc, err := initCapacitySvc(loadConfig(t, string(sample)))
	if err != nil {
		t.Fatal(err)
	}
	if len(svc.segments) != 4 || svc.segments[1] != (capacitySegment{ID: 2, Match: "NFO-.*", Benchmark: 1000}) {
		t.Errorf("segments = %+v", svc.segments)
	}
	if svc.sendAt != 23*time.Hour+45*time.Minute || svc.deadline != 23*time.Hour+54*time.Minute {
		t.Errorf("window = %v to %v", svc.sendAt, svc.deadline)
	}

	if svc, err := initCapacitySvc(loadConfig(t, "[app]\nmax_retries = 1")); svc != nil || err != nil {
		t.Errorf("without the section: got %v, %v", svc, err)
	}

	base := "[metrics.capacity]\norders_count = \"q{%s}\"\nsend_at = \"23:45\"\ndeadline = \"23:54\"\n[metrics.capacity.segments.1]\nmatch = \"A\"\nbenchmark = 10\n"
	for _, r := range [][2]string{
		{"%s", "x"},
		{`"23:54"`, `"23:40"`},
		{"segments.1", "segments.5"},
		{"benchmark = 10", "benchmark = 0"},
	} {
		if _, err := initCapacitySvc(loadConfig(t, strings.Replace(base, r[0], r[1], 1))); err == nil {
			t.Errorf("no error with %s replaced by %s", r[0], r[1])
		}
	}
}
