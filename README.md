# ThrottleX-Test

This repository tests [ThrottleX](https://github.com/neelp03/ThrottleX) in a distributed setup. Three server instances share one rate limit through Redis, behind a load balancer. A load test sends requests from many clients and checks that the instances together keep the limit exactly.

The same setup is a demonstration, with Prometheus and Grafana.

[![Distributed Test](https://github.com/neelp03/ThrottleX-Test/actions/workflows/test.yml/badge.svg)](https://github.com/neelp03/ThrottleX-Test/actions/workflows/test.yml)

## What Is in the Setup

```mermaid
flowchart LR
    LoadTest[Load test] -->|X-Forwarded-For| Nginx[nginx]
    Nginx --> S1[server 1]
    Nginx --> S2[server 2]
    Nginx --> S3[server 3]
    S1 --> Redis[(Redis)]
    S2 --> Redis
    S3 --> Redis
    Prometheus --> S1
    Prometheus --> S2
    Prometheus --> S3
    Grafana --> Prometheus
```

| Part | Description |
|---|---|
| `cmd/server` | An HTTP server with the production setup of ThrottleX: a Redis client with short timeouts, a circuit breaker, a deny cache, fail open, client addresses from `X-Forwarded-For`, and OpenTelemetry metrics. |
| `cmd/loadtest` | Sends requests from many clients through nginx, and checks the results. |
| `docker-compose.yml` | Redis, three server instances, nginx, Prometheus and Grafana. |
| `scripts/outage-test.sh` | Stops Redis during a load test. |

## Prerequisites

- Docker with Docker Compose.
- Go 1.26 or later.

## Run the Tests

1. Start the setup:

   ```bash
   docker compose up -d --build --wait
   ```

   If port 8080 is in use, set another port: `PORT=8081 docker compose up -d --build --wait`. Then add `-url http://localhost:8081/api` to each load test command.

2. Test the shared limits:

   ```bash
   go run ./cmd/loadtest
   ```

3. Test a Redis outage:

   ```bash
   ./scripts/outage-test.sh
   ```

4. Stop the setup, and remove the data of Prometheus and Grafana:

   ```bash
   docker compose down -v
   ```

   Without `-v`, Prometheus keeps the metrics of the old server instances. After a change of ThrottleX, the old and the new metrics can then give wrong results.

### What the Load Test Checks

The default limit is 20 requests for each client in each hour. Each client sends 40 requests. Each client has its own IPv6 address in `X-Forwarded-For`, in its own /64 network.

| Mode | The test passes if |
|---|---|
| `limits` (the default) | Each client gets exactly 20 permitted requests, not more and not less, although nginx sends its requests to the three instances in turn. Each response `429` has a `Retry-After` header. All three instances answer. |
| `outage` | Redis is stopped. The instances permit all requests (fail open), without errors, and the 99th percentile latency is less than one second. |

The load test exits with the status 1 if a check fails.

### See a Failure

To see what the load test finds, give each instance its own limits in memory, instead of shared limits in Redis:

```bash
STORE=memory docker compose up -d --build --wait server
go run ./cmd/loadtest
```

Each client then gets up to three times its limit, and the test fails. To use Redis again, run `docker compose up -d --build --wait server`.

## Change the Limiter

Set these variables when you start the setup:

| Variable | Default | Values |
|---|---|---|
| `POLICY` | `SlidingWindow` | `FixedWindow`, `SlidingWindow`, `SlidingWindowCounter`, `TokenBucket`, `LeakyBucket`, `GCRA` |
| `LIMIT` | `20` | The limit of a window, or the capacity of a bucket. |
| `WINDOW` | `1h` | The length of a window. |
| `RATE` | `1` | The rate of a bucket, in units each second. |

For example:

```bash
POLICY=GCRA LIMIT=20 RATE=0.001 docker compose up -d --build --wait
go run ./cmd/loadtest
```

> **NOTE:** The limits test expects exactly `LIMIT` permitted requests for each client. Thus, use a window that is longer than the test, or a rate that adds almost no units during the test.

## See the Metrics

| Service | Address |
|---|---|
| Grafana | http://localhost:3000. Open the dashboard "ThrottleX". |
| Prometheus | http://localhost:9090 |

The dashboard shows the requests by outcome, the rejected requests, the requests of each instance, the latency of Redis, and the errors and fail-open requests.

## Results

These results are from one run on an Apple M1 Pro with Docker Desktop. All parts ran on the same computer. They show that the setup works, not the speed of ThrottleX on production hardware.

| Test | Result |
|---|---|
| Shared limits, 50 clients × 40 requests | PASS: each client got exactly 20 permitted requests across 3 instances. p99 latency 31 ms. |
| Shared limits, 200 clients × 100 requests | PASS: each client got exactly 20. 9,169 requests each second. p99 latency 95 ms. |
| Limits in memory, 20 clients × 40 requests | FAIL, as expected: clients got 38 to 40 permitted requests instead of 20. |
| Redis outage, 20 clients × 20 requests | PASS: all 400 requests permitted. p99 latency 164 ms: the first requests of each instance waited for the timeout of the circuit breaker. |
| Latency of Redis operations, from the dashboard, during 10,000 requests | p50 0.09 ms, p99 5.2 ms |

These tests found one problem in ThrottleX: in v2.1.0, the latency histogram of `otelmetrics` showed about 5 seconds for all operations. ThrottleX v2.1.1 fixes it.
