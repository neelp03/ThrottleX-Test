// Command server is an HTTP server with a rate limit that it shares with the
// other instances through Redis. It uses the production setup of ThrottleX:
// a Redis client with short timeouts, a circuit breaker, a deny cache, fail
// open, client addresses from X-Forwarded-For, and OpenTelemetry metrics.
//
// Environment variables:
//
//	STORE       redis (the default) or memory. With memory, each instance has
//	            its own limits. Use it to see the failure that the load test finds.
//	REDIS_ADDR  The address of Redis. The default is localhost:6379.
//	POLICY      The limiter: FixedWindow, SlidingWindow, SlidingWindowCounter,
//	            TokenBucket, LeakyBucket or GCRA. The default is SlidingWindow.
//	LIMIT       The limit of a window, or the capacity of a bucket. The default is 20.
//	WINDOW      The length of a window. The default is 1h.
//	RATE        The rate of a bucket, in units each second. The default is 1.
//	ADDR        The address of the server. The default is :8080.
package main

import (
	"context"
	"fmt"
	"log"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/neelp03/throttlex/otelmetrics/v2"
	"github.com/neelp03/throttlex/v2/clientip"
	"github.com/neelp03/throttlex/v2/httplimit"
	"github.com/neelp03/throttlex/v2/ratelimiter"
	"github.com/neelp03/throttlex/v2/store"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/redis/go-redis/v9"
	"go.opentelemetry.io/otel/exporters/prometheus"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	instance, _ := os.Hostname()

	// Metrics: OpenTelemetry, exported to Prometheus at /metrics
	exporter, err := prometheus.New()
	if err != nil {
		return err
	}
	observer, err := otelmetrics.NewObserver(sdkmetric.NewMeterProvider(sdkmetric.WithReader(exporter)).Meter("throttlex-test"))
	if err != nil {
		return err
	}
	logStoreErrors := func(_ context.Context, e ratelimiter.Event) {
		if e.Err != nil {
			slog.Warn("rate limiter store error", "error", e.Err, "failed_open", e.FailedOpen)
		}
	}

	// Redis: short timeouts, a circuit breaker and a deny cache
	redisClient := redis.NewClient(&redis.Options{
		Addr:                  env("REDIS_ADDR", "localhost:6379"),
		DialTimeout:           200 * time.Millisecond,
		ReadTimeout:           100 * time.Millisecond,
		WriteTimeout:          100 * time.Millisecond,
		PoolTimeout:           100 * time.Millisecond,
		MaxRetries:            1,
		ContextTimeoutEnabled: true,
	})
	var limitStore store.Store = store.NewDenyCache(store.NewCircuitBreaker(store.NewRedisStore(redisClient), store.BreakerConfig{}))
	if env("STORE", "redis") == "memory" {
		limitStore = store.NewMemoryStore()
	}

	config, err := configFromEnv()
	if err != nil {
		return err
	}
	limiter, err := ratelimiter.New(limitStore, config,
		ratelimiter.WithPrefix("test"),
		ratelimiter.WithFailOpen(),
		ratelimiter.WithObserver(observer),
		ratelimiter.WithObserver(logStoreErrors),
	)
	if err != nil {
		return err
	}

	// The load balancer and the load test are in the private network, so the
	// client address comes from X-Forwarded-For
	limited := httplimit.New(limiter, httplimit.WithKeyFunc(httplimit.KeyByForwardedFor(clientip.PrivateNetworks())))

	mux := http.NewServeMux()
	mux.Handle("/api", limited.Handler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Instance", instance)
		_, _ = fmt.Fprintf(w, "Hello from %s\n", instance)
	})))
	mux.Handle("/metrics", promhttp.Handler())
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok\n"))
	})

	addr := env("ADDR", ":8080")
	slog.Info("server started", "instance", instance, "addr", addr, "policy", config.Policy, "store", env("STORE", "redis"))
	server := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	return server.ListenAndServe()
}

// configFromEnv makes the limiter configuration from the environment variables.
func configFromEnv() (ratelimiter.Config, error) {
	policy := ratelimiter.Policy(env("POLICY", string(ratelimiter.SlidingWindowPolicy)))
	limit, err := strconv.Atoi(env("LIMIT", "20"))
	if err != nil {
		return ratelimiter.Config{}, fmt.Errorf("LIMIT: %w", err)
	}
	switch policy {
	case ratelimiter.TokenBucketPolicy, ratelimiter.LeakyBucketPolicy, ratelimiter.GCRAPolicy:
		rate, err := strconv.ParseFloat(env("RATE", "1"), 64)
		if err != nil {
			return ratelimiter.Config{}, fmt.Errorf("RATE: %w", err)
		}
		return ratelimiter.Config{Policy: policy, Capacity: limit, Rate: rate}, nil
	default:
		window, err := time.ParseDuration(env("WINDOW", "1h"))
		if err != nil {
			return ratelimiter.Config{}, fmt.Errorf("WINDOW: %w", err)
		}
		return ratelimiter.Config{Policy: policy, Limit: limit, Window: window}, nil
	}
}

func env(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}
