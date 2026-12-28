package main

import (
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/knadh/koanf/parsers/toml"
	"github.com/knadh/koanf/providers/env"

	"github.com/knadh/koanf/providers/file"
	"github.com/knadh/koanf/v2"
	flag "github.com/spf13/pflag"
	metrics "github.com/zerodha/mii-lama/internal/metrics"
	"github.com/zerodha/mii-lama/internal/nse"
	"golang.org/x/exp/slog"
)

type PromConfig struct {
	ScrapeConfigs []PromScrapeConfig `koanf:"scrape_configs"`
}

type PromScrapeConfig struct {
	JobName       string             `koanf:"job_name"`
	StaticConfigs []PromStaticConfig `koanf:"static_configs"`
}

type PromStaticConfig struct {
	Targets []string `koanf:"targets"`
}

// initConfig loads config to `ko`
// object.
func initConfig(cfgDefault, envPrefix string) (*koanf.Koanf, error) {
	var (
		ko = koanf.New(".")
		f  = flag.NewFlagSet("lama", flag.ContinueOnError)
	)

	// Configure Flags.
	f.Usage = func() {
		fmt.Println(f.FlagUsages())
		os.Exit(0)
	}

	// Register `--config` flag.
	cfgPath := f.String("config", cfgDefault, "Path to a config file to load.")

	// Parse and Load Flags.
	err := f.Parse(os.Args[1:])
	if err != nil {
		return nil, err
	}

	// Load the config files from the path provided.
	err = ko.Load(file.Provider(*cfgPath), toml.Parser())
	if err != nil {
		return nil, err
	}

	// Load environment variables if the key is given
	// and merge into the loaded config.
	if envPrefix != "" {
		err = ko.Load(env.Provider(envPrefix, ".", func(s string) string {
			return strings.Replace(strings.ToLower(
				strings.TrimPrefix(s, envPrefix)), "__", ".", -1)
		}), nil)
		if err != nil {
			return nil, err
		}
	}

	return ko, nil
}

// initLogger initialies a logger.
func initLogger(lvl string) *slog.Logger {
	opts := slog.HandlerOptions{
		AddSource: true,
		Level:     slog.LevelInfo,
	}
	if lvl == "debug" {
		opts.Level = slog.LevelDebug
	}

	return slog.New(slog.NewTextHandler(os.Stdout, &opts).WithAttrs([]slog.Attr{slog.String("component", "mii-lama")}))
}

// initMetricsManager initialises the metrics manager.
func initMetricsManager(ko *koanf.Koanf) (*metrics.Manager, error) {
	opts := metrics.Opts{
		Endpoint:        ko.MustString("prometheus.endpoint"),
		QueryPath:       ko.MustString("prometheus.query_path"),
		Username:        ko.String("prometheus.username"),
		Password:        ko.String("prometheus.password"),
		Timeout:         ko.MustDuration("prometheus.timeout"),
		IdleConnTimeout: ko.MustDuration("prometheus.idle_timeout"),
		MaxIdleConns:    ko.MustInt("prometheus.max_idle_conns"),
	}

	metrics := metrics.NewManager(opts)

	if err := metrics.Ping(); err != nil {
		return nil, err
	}

	return metrics, nil
}

// Load hardware metrics queries and hosts from the configuration
func inithardwareSvc(ko *koanf.Koanf) (*hardwareService, error) {
	var (
		queries = map[string]string{
			"cpu":    ko.MustString("metrics.hardware.cpu"),
			"memory": ko.MustString("metrics.hardware.memory"),
			"disk":   ko.MustString("metrics.hardware.disk"),
			"uptime": ko.MustString("metrics.hardware.uptime"),
		}
		hosts HostConfig
	)

	if err := ko.Unmarshal("metrics.hardware.hosts", &hosts); err != nil {
		return nil, fmt.Errorf("failed to unmarshal hardware hosts: %v", err)
	}

	if len(hosts) == 0 {
		return nil, fmt.Errorf("no hosts found in the config for hardware metrics")
	}

	return &hardwareService{
		hosts:   hosts,
		queries: queries,
	}, nil
}

// Load hardware metrics queries and hosts from the configuration
func initDBSvc(ko *koanf.Koanf) (*dbService, error) {
	var (
		queries = map[string]string{
			"status": ko.MustString("metrics.database.status"),
		}
		hosts HostConfig
	)

	if err := ko.Unmarshal("metrics.database.hosts", &hosts); err != nil {
		return nil, fmt.Errorf("failed to unmarshal database hosts: %v", err)
	}

	if len(hosts) == 0 {
		return nil, fmt.Errorf("no hosts found in the config for database metrics")
	}

	return &dbService{
		hosts:   hosts,
		queries: queries,
	}, nil
}

// Load network metrics queries and hosts from the configuration
func initNetworkSvc(ko *koanf.Koanf) (*networkService, error) {
	var (
		queries = map[string]string{
			"packet_errors": ko.MustString("metrics.network.packet_errors"),
		}
		hosts HostConfig
	)

	if err := ko.Unmarshal("metrics.network.hosts", &hosts); err != nil {
		return nil, fmt.Errorf("failed to unmarshal network hosts: %v", err)
	}

	if len(hosts) == 0 {
		return nil, fmt.Errorf("no hosts found in the config for network metrics")
	}

	return &networkService{
		hosts:   hosts,
		queries: queries,
	}, nil
}

func initApplicationSvc(ko *koanf.Koanf) (*applicationService, error) {
	var (
		queries = map[string]string{
			"failure_count": ko.MustString("metrics.application.failure_count"),
			"failure_auth":  ko.MustString("metrics.application.failure_auth"),
			"latency":       ko.MustString("metrics.application.latency"),
			"throughput":    ko.MustString("metrics.application.throughput"),
		}
		hosts HostConfig
	)

	if err := ko.Unmarshal("metrics.application.hosts", &hosts); err != nil {
		return nil, fmt.Errorf("failed to unmarshal application hosts: %v", err)
	}

	if len(hosts) == 0 {
		return nil, fmt.Errorf("no hosts found in the config for application metrics")
	}

	return &applicationService{
		hosts:   hosts,
		queries: queries,
	}, nil
}

// initCapacitySvc loads the daily capacity metrics config. It returns nil if
// the section is absent, which turns the daily push off.
func initCapacitySvc(ko *koanf.Koanf) (*capacityService, error) {
	if !ko.Exists("metrics.capacity") {
		return nil, nil
	}

	var segments map[int]struct {
		Match     string  `koanf:"match"`
		Benchmark float64 `koanf:"benchmark"`
	}
	if err := ko.Unmarshal("metrics.capacity.segments", &segments); err != nil {
		return nil, fmt.Errorf("failed to unmarshal capacity segments: %v", err)
	}
	if len(segments) == 0 {
		return nil, fmt.Errorf("no segments found in the config for capacity metrics")
	}

	svc := &capacityService{query: ko.MustString("metrics.capacity.orders_count")}
	if !strings.Contains(svc.query, "%s") {
		return nil, fmt.Errorf("metrics.capacity.orders_count must contain %%s for the segment")
	}

	for id, seg := range segments {
		if id < 1 || id > 4 {
			return nil, fmt.Errorf("invalid capacity segment ID %d: must be 1 to 4", id)
		}
		if seg.Match == "" || seg.Benchmark <= 0 {
			return nil, fmt.Errorf("capacity segment %d needs a match and a benchmark above 0", id)
		}
		svc.segments = append(svc.segments, capacitySegment{ID: id, Match: seg.Match, Benchmark: seg.Benchmark})
	}
	sort.Slice(svc.segments, func(i, j int) bool { return svc.segments[i].ID < svc.segments[j].ID })

	var err error
	if svc.sendAt, err = parseTimeOfDay(ko.MustString("metrics.capacity.send_at")); err != nil {
		return nil, fmt.Errorf("invalid metrics.capacity.send_at: %v", err)
	}
	if svc.deadline, err = parseTimeOfDay(ko.MustString("metrics.capacity.deadline")); err != nil {
		return nil, fmt.Errorf("invalid metrics.capacity.deadline: %v", err)
	}
	if svc.deadline <= svc.sendAt {
		return nil, fmt.Errorf("metrics.capacity.deadline must be after send_at")
	}

	return svc, nil
}

// parseTimeOfDay parses HH:MM into an offset from midnight.
func parseTimeOfDay(s string) (time.Duration, error) {
	t, err := time.Parse("15:04", s)
	if err != nil {
		return 0, err
	}
	return time.Duration(t.Hour())*time.Hour + time.Duration(t.Minute())*time.Minute, nil
}

// initNSEManager initialises the NSE manager.
func initNSEManager(ko *koanf.Koanf, lo *slog.Logger) (*nse.Manager, error) {
	applicationID := nse.DEFAULT_APPLICATION_ID
	if ko.Exists("lama.nse.application_id") {
		applicationID = ko.Int("lama.nse.application_id")
	}

	nseMgr, err := nse.New(lo, nse.Opts{
		URL:             ko.MustString("lama.nse.url"),
		LoginID:         ko.MustString("lama.nse.login_id"),
		MemberID:        ko.MustString("lama.nse.member_id"),
		ExchangeID:      ko.MustInt("lama.nse.exchange_id"),
		ApplicationID:   applicationID,
		Password:        ko.MustString("lama.nse.password"),
		Timeout:         ko.MustDuration("lama.nse.timeout"),
		IdleConnTimeout: ko.MustDuration("lama.nse.idle_timeout"),
		UserAgent:       ko.MustString("lama.nse.user_agent"),
	})
	if err != nil {
		return nil, err
	}

	// Attempt a login to NSE API.
	if err := nseMgr.Login(); err != nil {
		return nil, fmt.Errorf("failed to login to NSE API: %v", err)
	}

	return nseMgr, nil
}

func initOpts(ko *koanf.Koanf) Opts {
	return Opts{
		MaxRetries:    ko.MustInt("app.max_retries"),
		RetryInterval: ko.MustDuration("app.retry_interval"),
		SyncInterval:  ko.MustDuration("app.sync_interval"),
	}
}
