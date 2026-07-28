package main

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"sort"
	"time"
)

// testDuration caps each throughput test so the whole run stays interactive.
const testDuration = 6 * time.Second

func resolve4(host string) ([4]byte, error) {
	var out [4]byte
	ips, err := net.LookupIP(host)
	if err != nil {
		return out, err
	}
	for _, ip := range ips {
		if v4 := ip.To4(); v4 != nil {
			copy(out[:], v4)
			return out, nil
		}
	}
	return out, fmt.Errorf("no IPv4 address for %s", host)
}

// ---------------------------------------------------------------------------
// dns
// ---------------------------------------------------------------------------

type DNSResult struct {
	Key     string // "cached", "uncached", "reference"
	Name    string
	Elapsed time.Duration
	Err     error
	// A full recursive lookup is legitimately slower than a cached one, so
	// each probe carries its own thresholds.
	WarnAt time.Duration
	BadAt  time.Duration
}

// uncachedZones are spread across different operators and authoritative DNS
// providers, so one slow nameserver cannot skew the result. We take the median
// across them rather than trusting any single zone.
var uncachedZones = []string{"wikipedia.org", "cloudflare.com", "github.com", "bbc.co.uk", "amazon.com"}

// testDNS times three things: a warm lookup, a genuinely uncached lookup via
// the system resolver, and the same kind of uncached lookup via 1.1.1.1.
//
// The third one is the important one. Both resolvers pay the same cost to reach
// the same authoritative servers, so that cost cancels out and the difference
// between them is attributable to the resolver itself.
func testDNS() []DNSResult {
	var out []DNSResult

	// A cached answer returns in microseconds and tells us nothing about the
	// network, but it does show whether the local cache is working at all.
	start := time.Now()
	_, err := net.DefaultResolver.LookupHost(context.Background(), "www.wikipedia.org")
	out = append(out, DNSResult{Key: "cached", Name: "system resolver, cached", Elapsed: time.Since(start),
		Err: err, WarnAt: 80 * time.Millisecond, BadAt: 250 * time.Millisecond})

	direct := &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{Timeout: 3 * time.Second}).DialContext(ctx, "udp", "1.1.1.1:53")
		},
	}

	// Each resolver gets its own unique labels, so neither benefits from the
	// other's lookups warming a cache along the way.
	sysMed, sysErr := uncachedMedian(net.DefaultResolver, "a")
	refMed, refErr := uncachedMedian(direct, "b")

	out = append(out, DNSResult{
		Key:     "uncached",
		Name:    fmt.Sprintf("system resolver, uncached (median of %d)", len(uncachedZones)),
		Elapsed: sysMed, Err: sysErr,
		WarnAt:  250 * time.Millisecond, BadAt: 600 * time.Millisecond,
	})
	out = append(out, DNSResult{
		Key:     "reference",
		Name:    "1.1.1.1, same test",
		Elapsed: refMed, Err: refErr,
		WarnAt:  250 * time.Millisecond, BadAt: 600 * time.Millisecond,
	})
	return out
}

// uncachedMedian forces a full recursive lookup in each zone and returns the
// median. Lookups run concurrently: they are latency-bound, not bandwidth-bound,
// so they do not meaningfully interfere with each other.
func uncachedMedian(r *net.Resolver, tag string) (time.Duration, error) {
	type result struct {
		d   time.Duration
		err error
	}
	results := make(chan result, len(uncachedZones))
	stamp := time.Now().UnixNano()

	for i, zone := range uncachedZones {
		go func(i int, zone string) {
			name := fmt.Sprintf("nh-%s%d-%d.%s", tag, i, stamp, zone)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			start := time.Now()
			_, err := r.LookupHost(ctx, name)
			// NXDOMAIN is the expected answer: the query still travelled the
			// full path to the authoritative server, so the timing is valid.
			if dnsErr, isDNS := err.(*net.DNSError); isDNS && dnsErr.IsNotFound {
				err = nil
			}
			results <- result{time.Since(start), err}
		}(i, zone)
	}

	var good []time.Duration
	var lastErr error
	for range uncachedZones {
		res := <-results
		if res.err != nil {
			lastErr = res.err
			continue
		}
		good = append(good, res.d)
	}
	if len(good) == 0 {
		return 0, lastErr
	}
	return medianOf(good), nil
}

// ---------------------------------------------------------------------------
// real page load
// ---------------------------------------------------------------------------

type SiteTiming struct {
	DNS       time.Duration
	Connect   time.Duration
	TLS       time.Duration
	FirstByte time.Duration
	Total     time.Duration
	Err       error
}

// timeSite breaks a single real request into phases, which is how you tell
// "the network is slow" from "that server is slow".
func timeSite(url string) *SiteTiming {
	t := &SiteTiming{}
	var start, dnsStart, connStart, tlsStart time.Time

	trace := &httptrace.ClientTrace{
		DNSStart:     func(httptrace.DNSStartInfo) { dnsStart = time.Now() },
		DNSDone:      func(httptrace.DNSDoneInfo) { t.DNS = time.Since(dnsStart) },
		ConnectStart: func(string, string) { connStart = time.Now() },
		ConnectDone: func(string, string, error) {
			if t.Connect == 0 {
				t.Connect = time.Since(connStart)
			}
		},
		TLSHandshakeStart: func() { tlsStart = time.Now() },
		TLSHandshakeDone:  func(tls.ConnectionState, error) { t.TLS = time.Since(tlsStart) },
		GotFirstResponseByte: func() {
			t.FirstByte = time.Since(start)
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(httptrace.WithClientTrace(ctx, trace), "GET", url, nil)
	if err != nil {
		t.Err = err
		return t
	}

	start = time.Now()
	resp, err := freshClient().Do(req)
	if err != nil {
		t.Err = err
		return t
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	t.Total = time.Since(start)
	return t
}

// freshClient avoids connection reuse so every measurement includes the real
// handshake cost, the way a first visit to a site would.
func freshClient() *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			DisableKeepAlives: true,
			Proxy:             http.ProxyFromEnvironment,
			DialContext:       (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
		},
	}
}

// ---------------------------------------------------------------------------
// throughput
// ---------------------------------------------------------------------------

type Throughput struct {
	Bytes   int64
	Elapsed time.Duration
	Mbps    float64
	Err     error
}

func (t *Throughput) finish(n int64, elapsed time.Duration) *Throughput {
	t.Bytes, t.Elapsed = n, elapsed
	if elapsed > 0 {
		t.Mbps = float64(n) * 8 / elapsed.Seconds() / 1e6
	}
	return t
}

// chunkBytes is the largest single download the endpoint will serve; on a fast
// line one chunk finishes too quickly to measure, so we request several.
const chunkBytes = 26214400

// downloadTest pulls from Cloudflare's public speed endpoint for a fixed time
// and reports the rate actually achieved.
func downloadTest() *Throughput {
	t := &Throughput{}
	ctx, cancel := context.WithTimeout(context.Background(), testDuration)
	defer cancel()

	// Keep-alives are on here so repeated chunks do not pay for a new
	// handshake, which would drag the measured rate down.
	client := &http.Client{Transport: &http.Transport{
		Proxy:       http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
	}}
	url := fmt.Sprintf("https://speed.cloudflare.com/__down?bytes=%d", chunkBytes)

	var total int64
	start := time.Now()
	deadline := start.Add(testDuration - 500*time.Millisecond)
	for time.Now().Before(deadline) {
		req, _ := http.NewRequestWithContext(ctx, "GET", url, nil)
		resp, err := client.Do(req)
		if err != nil {
			if total == 0 {
				t.Err = err
				return t
			}
			break
		}
		n, _ := io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		total += n
		if n == 0 {
			break
		}
	}
	elapsed := time.Since(start)
	if total == 0 {
		t.Err = fmt.Errorf("no data received")
		return t
	}
	return t.finish(total, elapsed)
}

// uploadTest matters more than download for video calls: your outgoing video
// is an upload, and a saturated uplink is a classic cause of freezing.
func uploadTest() *Throughput {
	t := &Throughput{}
	ctx, cancel := context.WithTimeout(context.Background(), testDuration)
	defer cancel()

	body := &timedReader{deadline: time.Now().Add(testDuration - time.Second)}
	req, _ := http.NewRequestWithContext(ctx, "POST", "https://speed.cloudflare.com/__up", body)
	req.Header.Set("Content-Type", "application/octet-stream")

	start := time.Now()
	resp, err := freshClient().Do(req)
	elapsed := time.Since(start)
	if err != nil && body.n == 0 {
		t.Err = err
		return t
	}
	if resp != nil {
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}
	if body.n == 0 {
		t.Err = fmt.Errorf("nothing uploaded")
		return t
	}
	return t.finish(body.n, elapsed)
}

// timedReader emits filler bytes until its deadline, then reports EOF.
type timedReader struct {
	deadline time.Time
	n        int64
}

func (r *timedReader) Read(p []byte) (int, error) {
	if time.Now().After(r.deadline) {
		return 0, io.EOF
	}
	for i := range p {
		p[i] = 'x'
	}
	r.n += int64(len(p))
	return len(p), nil
}

// measureLoaded runs a throughput test while continuously sampling latency.
// The gap between idle and loaded latency is bufferbloat, and it is usually
// the real reason a call freezes when someone starts a big transfer.
func measureLoaded(test func() *Throughput) (*Throughput, time.Duration) {
	done := make(chan *Throughput, 1)
	go func() { done <- test() }()

	var samples []time.Duration
	// Let the transfer ramp up before sampling, or we measure an idle line.
	select {
	case t := <-done:
		return t, 0
	case <-time.After(800 * time.Millisecond):
	}
	for {
		select {
		case t := <-done:
			return t, medianOf(samples)
		default:
		}
		if d := probeOnce("1.1.1.1"); d > 0 {
			samples = append(samples, d)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func medianOf(d []time.Duration) time.Duration {
	if len(d) == 0 {
		return 0
	}
	s := append([]time.Duration(nil), d...)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	return s[len(s)/2]
}
