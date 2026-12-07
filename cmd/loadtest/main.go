// Command loadtest sends requests from many clients to the servers through
// the load balancer, and checks the results.
//
// In the mode "limits", it checks that the servers together permit exactly
// the limit for each client: not more and not less. The servers share the
// limit through Redis. The window of the servers must be longer than the test.
//
// In the mode "outage", Redis must be stopped. It checks that the servers
// fail open: they permit all requests, without errors and without delay.
//
// loadtest exits with the status 1 if a check fails.
package main

import (
	"flag"
	"fmt"
	"math/rand/v2"
	"net/http"
	"os"
	"slices"
	"sort"
	"sync"
	"time"
)

// client is a simulated client with its own IP address.
type client struct {
	ip        string
	allowed   int
	rejected  int
	other     map[int]int
	instances map[string]int
	noRetry   int // 429 responses without Retry-After
}

func main() {
	url := flag.String("url", "http://localhost:8080/api", "the URL of the load balancer")
	mode := flag.String("mode", "limits", "the check: limits or outage")
	clients := flag.Int("clients", 50, "the number of clients")
	requests := flag.Int("requests", 40, "the number of requests of each client")
	limit := flag.Int("limit", 20, "the limit of each client on the servers")
	instances := flag.Int("instances", 3, "the number of server instances")
	concurrency := flag.Int("concurrency", 64, "the number of requests at the same time")
	maxP99 := flag.Duration("max-p99", time.Second, "in the mode outage, the maximum 99th percentile latency")
	flag.Parse()

	// Each run uses new addresses, so that it does not see the limits of an
	// earlier run. The addresses are in 2001:db8::/32, the documentation
	// network, and each client has its own /64 network.
	run := rand.IntN(0xffff)
	all := make([]*client, *clients)
	for i := range all {
		all[i] = &client{
			ip:        fmt.Sprintf("2001:db8:%x:%x::1", run, i),
			other:     map[int]int{},
			instances: map[string]int{},
		}
	}

	// Send the requests of all clients in a random order
	type job struct{ c *client }
	jobs := make([]job, 0, *clients**requests)
	for _, c := range all {
		for range *requests {
			jobs = append(jobs, job{c})
		}
	}
	rand.Shuffle(len(jobs), func(i, j int) { jobs[i], jobs[j] = jobs[j], jobs[i] })

	var mu sync.Mutex
	var latencies []time.Duration
	queue := make(chan job)
	var wg sync.WaitGroup
	httpClient := &http.Client{Timeout: 10 * time.Second}
	start := time.Now()
	for range *concurrency {
		wg.Go(func() {
			for j := range queue {
				status, instance, retryAfter, latency := send(httpClient, *url, j.c.ip)
				mu.Lock()
				latencies = append(latencies, latency)
				switch status {
				case http.StatusOK:
					j.c.allowed++
					j.c.instances[instance]++
				case http.StatusTooManyRequests:
					j.c.rejected++
					if retryAfter == "" {
						j.c.noRetry++
					}
				default:
					j.c.other[status]++
				}
				mu.Unlock()
			}
		})
	}
	for _, j := range jobs {
		queue <- j
	}
	close(queue)
	wg.Wait()
	elapsed := time.Since(start)

	slices.Sort(latencies)
	p := func(q float64) time.Duration { return latencies[int(q*float64(len(latencies)-1))] }
	fmt.Printf("%d requests from %d clients in %v (%.0f requests/s)\n", len(jobs), *clients, elapsed.Round(time.Millisecond), float64(len(jobs))/elapsed.Seconds())
	fmt.Printf("latency: p50 %v, p95 %v, p99 %v, max %v\n", p(0.50), p(0.95), p(0.99), latencies[len(latencies)-1])

	perInstance := map[string]int{}
	for _, c := range all {
		for instance, n := range c.instances {
			perInstance[instance] += n
		}
	}
	names := make([]string, 0, len(perInstance))
	for name := range perInstance {
		names = append(names, name)
	}
	sort.Strings(names)
	fmt.Print("permitted requests for each instance:")
	for _, name := range names {
		fmt.Printf(" %s=%d", name, perInstance[name])
	}
	fmt.Println()

	var failures []string
	fail := func(format string, args ...any) { failures = append(failures, fmt.Sprintf(format, args...)) }
	if len(perInstance) < *instances {
		fail("only %d of %d instances answered: the test does not prove that the instances share the limits", len(perInstance), *instances)
	}
	for _, c := range all {
		for status, n := range c.other {
			fail("client %s: %d responses with the status %d", c.ip, n, status)
		}
		switch *mode {
		case "limits":
			if want := min(*requests, *limit); c.allowed != want {
				fail("client %s: %d requests permitted, want exactly %d", c.ip, c.allowed, want)
			}
			if c.noRetry > 0 {
				fail("client %s: %d responses 429 without Retry-After", c.ip, c.noRetry)
			}
		case "outage":
			if c.allowed != *requests {
				fail("client %s: %d of %d requests permitted, want all (fail open)", c.ip, c.allowed, *requests)
			}
		default:
			fmt.Fprintf(os.Stderr, "unknown mode %q\n", *mode)
			os.Exit(2)
		}
	}
	if *mode == "outage" && p(0.99) > *maxP99 {
		fail("the 99th percentile latency is %v, want at most %v", p(0.99), *maxP99)
	}

	if len(failures) > 0 {
		for i, f := range failures {
			if i == 20 {
				fmt.Printf("... and %d more failures\n", len(failures)-20)
				break
			}
			fmt.Println("FAIL:", f)
		}
		os.Exit(1)
	}
	switch *mode {
	case "limits":
		fmt.Printf("PASS: each of the %d clients got exactly %d permitted requests across %d instances\n", *clients, min(*requests, *limit), len(perInstance))
	case "outage":
		fmt.Printf("PASS: without Redis, all %d requests were permitted, p99 latency %v\n", len(jobs), p(0.99))
	}
}

// send sends one request with the client address in X-Forwarded-For.
func send(c *http.Client, url, ip string) (status int, instance, retryAfter string, latency time.Duration) {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return 0, "", "", 0
	}
	req.Header.Set("X-Forwarded-For", ip)
	start := time.Now()
	resp, err := c.Do(req)
	latency = time.Since(start)
	if err != nil {
		return -1, "", "", latency
	}
	defer resp.Body.Close()
	return resp.StatusCode, resp.Header.Get("X-Instance"), resp.Header.Get("Retry-After"), latency
}
