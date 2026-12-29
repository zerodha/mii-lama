package models

// HWPromResp is the response from the Prometheus HTTP API for hardware metrics.
type HWPromResp struct {
	CPU    float64 `json:"cpu"`
	Mem    float64 `json:"mem"`
	Disk   float64 `json:"disk"`
	Uptime float64 `json:"uptime"`
}

// DBPromResp is the response from the Prometheus HTTP API for database metrics.
type DBPromResp struct {
	Status float64 `json:"status"`
}

// NetworkPromResp is the response from the Prometheus HTTP API for network metrics.
type NetworkPromResp struct {
	PacketErrors float64 `json:"packet_errors"`
}

// AppPromResp holds the application metrics fetched from Prometheus.
// A nil field means that the value is unknown and must not be sent.
type AppPromResp struct {
	Throughput   *float64 `json:"throughput"`
	Latency      *float64 `json:"latency"`       // Response time in milliseconds
	FailureCount *float64 `json:"failure_count"` // 5xx errors (Trading API failures)
	FailureAuth  *float64 `json:"failure_auth"`  // 4xx errors (Client Authentication failures)
}

// AppMetric represents an individual application metric.
type AppMetric struct {
	Name  string  `json:"name"`
	Value float64 `json:"value"`
}

// CapacityData is one segment's daily peak and benchmark orders per second.
type CapacityData struct {
	Segment    int
	Benchmark  float64
	PeakOrders float64
}
