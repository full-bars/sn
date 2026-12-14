package miner

import (
	"strconv"
	"sync"
	"time"
)

// metrics_cache.go reuses one rendered miner metrics block for a few seconds.
// Scrapes that arrive within the cache time share one render, and concurrent
// scrapes wait for it instead of each rendering their own. The setting is the
// control key metrics_cache_seconds (urnet-tools set metrics-cache-seconds), 0
// turns the cache off.

// DefaultMetricsCacheSeconds is the cache time when the operator has not set one.
var metricsCacheDefaultSeconds = 15

func metricsCacheTTL() time.Duration {
	def := time.Duration(metricsCacheDefaultSeconds) * time.Second
	v, ok := controlLiveValue("metrics_cache_seconds")
	if !ok || v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 || n > 3600 {
		return def
	}
	return time.Duration(n) * time.Second
}

var metricsCache struct {
	mu   sync.Mutex
	at   time.Time
	body string
}

// cachedMinerMetrics returns the body from render, reusing the last one while it
// is younger than the cache time.
func cachedMinerMetrics(now time.Time, ttl time.Duration, render func() string) string {
	if ttl <= 0 {
		metricsCache.mu.Lock()
		metricsCache.at, metricsCache.body = time.Time{}, ""
		metricsCache.mu.Unlock()
		return render()
	}
	metricsCache.mu.Lock()
	defer metricsCache.mu.Unlock()
	if metricsCache.body != "" && now.Sub(metricsCache.at) < ttl && !now.Before(metricsCache.at) {
		return metricsCache.body
	}
	body := render()
	metricsCache.at, metricsCache.body = now, body
	return body
}
