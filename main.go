// nethealth is a one-shot network diagnostic for the two symptoms people
// actually notice: video calls that freeze and websites that load slowly.
//
// It measures latency, jitter, packet loss, DNS speed, throughput, and
// latency-under-load (bufferbloat), then says in plain words which one is
// your problem and whether it is your wifi/router or your ISP.
package main

import (
	"flag"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"
)

// version is overwritten at build time with -ldflags "-X main.version=..."
var version = "dev"

var (
	quick       = flag.Bool("quick", false, "skip throughput and bufferbloat tests (~5s total)")
	noColor     = flag.Bool("no-color", false, "disable ANSI colour")
	site        = flag.String("site", "https://www.google.com", "website to time a real page load against")
	showVersion = flag.Bool("version", false, "print version and exit")
)

// Report holds everything measured, so the verdict logic reads cleanly.
type Report struct {
	Gateway    *LatencyStats
	GatewayIP  string
	Internet   *LatencyStats
	Probe      string // how the internet latency was measured
	DNS        []DNSResult
	Site       *SiteTiming
	Down       *Throughput
	Up         *Throughput
	LoadedDown time.Duration // RTT while downloading
	LoadedUp   time.Duration // RTT while uploading
}

func main() {
	flag.Parse()
	if *showVersion {
		fmt.Printf("nethealth %s\n", version)
		return
	}
	if *noColor || os.Getenv("NO_COLOR") != "" {
		disableColor()
	}

	fmt.Println(bold("network health check"))
	fmt.Println(dim(time.Now().Format("Mon 15:04:05")))
	fmt.Println()

	r := &Report{}

	// --- local hop -------------------------------------------------------
	// A slow or jittery first hop means the problem is your wifi or router,
	// which is a completely different fix from a bad ISP link.
	if gw, err := defaultGateway(); err == nil {
		r.GatewayIP = gw
		step("wifi / router")
		r.Gateway = probe(gw, 12, 400*time.Millisecond)
		reportLatency(r.Gateway, 10, 5)
	}

	// --- internet path ---------------------------------------------------
	step("internet path")
	r.Internet, r.Probe = probeInternet(20)
	reportLatency(r.Internet, 80, 20)

	// --- dns -------------------------------------------------------------
	step("dns")
	r.DNS = testDNS()
	for _, d := range r.DNS {
		if d.Err != nil {
			line(badG, d.Name, "failed: "+d.Err.Error())
			continue
		}
		line(gradeDur(d.Elapsed, d.WarnAt, d.BadAt), d.Name, ms(d.Elapsed))
	}

	// --- real page load --------------------------------------------------
	step("page load (" + hostOf(*site) + ")")
	r.Site = timeSite(*site)
	if r.Site.Err != nil {
		line(badG, "request", r.Site.Err.Error())
	} else {
		line(gradeDur(r.Site.DNS, 80*time.Millisecond, 250*time.Millisecond), "dns", ms(r.Site.DNS))
		line(gradeDur(r.Site.Connect, 100*time.Millisecond, 300*time.Millisecond), "tcp connect", ms(r.Site.Connect))
		line(gradeDur(r.Site.TLS, 150*time.Millisecond, 400*time.Millisecond), "tls handshake", ms(r.Site.TLS))
		line(gradeDur(r.Site.FirstByte, 300*time.Millisecond, 800*time.Millisecond), "first byte", ms(r.Site.FirstByte))
		line(gradeDur(r.Site.Total, 500*time.Millisecond, 1500*time.Millisecond), "total", ms(r.Site.Total))
	}

	// --- throughput + latency under load --------------------------------
	if !*quick {
		base := r.Internet.Median

		step("download")
		r.Down, r.LoadedDown = measureLoaded(downloadTest)
		reportThroughput(r.Down, 25, 5)
		reportBloat(base, r.LoadedDown)

		step("upload")
		r.Up, r.LoadedUp = measureLoaded(uploadTest)
		reportThroughput(r.Up, 5, 1.5)
		reportBloat(base, r.LoadedUp)
	}

	fmt.Println()
	verdict(r)
}

// ---------------------------------------------------------------------------
// verdict
// ---------------------------------------------------------------------------

// verdict translates numbers into the sentence the user came for.
func verdict(r *Report) {
	var calls, web, notes []string

	in := r.Internet
	if in == nil || in.Received == 0 {
		fmt.Println(bold("verdict: no usable internet connection."))
		return
	}

	loss := in.LossPct()

	// Video call health. Calls tolerate latency far better than they tolerate
	// jitter and loss, so those come first.
	switch {
	case loss >= 5:
		calls = append(calls, fmt.Sprintf("%.0f%% packet loss — calls will freeze and drop audio", loss))
	case loss >= 1:
		calls = append(calls, fmt.Sprintf("%.0f%% packet loss — expect occasional freezes", loss))
	}
	if in.Jitter > 30*time.Millisecond {
		calls = append(calls, fmt.Sprintf("jitter %s — video will stutter", ms(in.Jitter)))
	} else if in.Jitter > 15*time.Millisecond {
		calls = append(calls, fmt.Sprintf("jitter %s — borderline, may show as brief glitches", ms(in.Jitter)))
	}
	if in.Median > 150*time.Millisecond {
		calls = append(calls, fmt.Sprintf("latency %s — noticeable talk-over delay", ms(in.Median)))
	}

	// Bufferbloat: the single most common cause of "calls freeze when
	// someone else in the house is doing something".
	bloat := maxDur(r.LoadedDown-in.Median, r.LoadedUp-in.Median)
	if bloat > 100*time.Millisecond {
		which := "download"
		if r.LoadedUp-in.Median > r.LoadedDown-in.Median {
			which = "upload"
		}
		calls = append(calls, fmt.Sprintf("latency jumps +%s under %s load (bufferbloat) — "+
			"calls freeze whenever anything else uses the line", ms(bloat), which))
		notes = append(notes, "bufferbloat fix: turn on SQM/smart queue (cake or fq_codel) on your router, "+
			"set to ~85% of your measured speeds")
	}
	if r.Up != nil && r.Up.Mbps > 0 && r.Up.Mbps < 1.5 {
		calls = append(calls, fmt.Sprintf("upload only %.1f Mbps — your outgoing video will be poor", r.Up.Mbps))
	}

	// Web browsing health.
	// Compare your resolver against 1.1.1.1 on the same work. Both pay the
	// same authoritative-server cost, so only the gap is your resolver's fault
	// — and only a gap is worth acting on.
	sys, ref := dnsByKey(r.DNS, "uncached"), dnsByKey(r.DNS, "reference")
	switch {
	case sys == nil || sys.Err != nil:
		web = append(web, "dns lookups are failing — sites will not load at all until this is fixed")
	case ref != nil && ref.Err == nil && sys.Elapsed > ref.Elapsed+80*time.Millisecond:
		web = append(web, fmt.Sprintf("your resolver is %s slower than 1.1.1.1 on identical lookups — "+
			"every new site pauses before it starts loading", ms(sys.Elapsed-ref.Elapsed)))
		notes = append(notes, "dns fix: point your router or machine at 1.1.1.1 or 9.9.9.9")
	case sys.Elapsed >= sys.BadAt && ref != nil && ref.Err == nil && ref.Elapsed >= ref.BadAt:
		notes = append(notes, fmt.Sprintf("uncached lookups are slow (%s) on both your resolver and 1.1.1.1, "+
			"so this is distance to the authoritative servers, not your DNS — switching resolvers will not help",
			ms(sys.Elapsed)))
	case sys.Elapsed >= sys.BadAt:
		web = append(web, fmt.Sprintf("uncached lookups take %s — new sites pause before loading", ms(sys.Elapsed)))
		notes = append(notes, "dns fix: point your router or machine at 1.1.1.1 or 9.9.9.9")
	}
	if r.Site != nil && r.Site.Err == nil && r.Site.FirstByte > 800*time.Millisecond {
		web = append(web, fmt.Sprintf("%s took %s to first byte", hostOf(*site), ms(r.Site.FirstByte)))
	}
	if r.Down != nil && r.Down.Mbps > 0 && r.Down.Mbps < 5 {
		web = append(web, fmt.Sprintf("download only %.1f Mbps — heavy pages and video will buffer", r.Down.Mbps))
	}
	if len(calls) > 0 && len(web) == 0 {
		web = append(web, "nothing here explains slow page loads — likely the site itself, not your connection")
	}

	// Where the fault is. A clean local hop with a dirty internet path points
	// at the ISP; the reverse points at wifi.
	blame := ""
	if r.Gateway != nil && r.Gateway.Received > 0 {
		localBad := r.Gateway.LossPct() > 1 || r.Gateway.Jitter > 10*time.Millisecond || r.Gateway.Median > 25*time.Millisecond
		remoteBad := loss > 1 || in.Jitter > 15*time.Millisecond
		switch {
		case localBad:
			blame = "your wifi or router is the weak link (the first hop itself is unstable) — " +
				"try ethernet or move closer to the access point before blaming the ISP"
		case remoteBad:
			blame = "your local wifi is clean but the path beyond your router is not — this is your ISP or the wider internet"
		}
	}

	fmt.Println(bold("what this means"))
	group("video calls", calls, "should be fine", calls != nil)
	group("websites", web, "should load normally", web != nil)
	if blame != "" {
		fmt.Printf("  %s %s\n", cyan("where:"), blame)
	}
	for _, n := range notes {
		fmt.Printf("  %s %s\n", cyan("fix:"), n)
	}
	if in.Method == "tcp" {
		fmt.Println(dim("  note: measured with TCP handshakes, so small amounts of loss can hide.\n" +
			"        for true loss figures: sudo sysctl -w net.ipv4.ping_group_range=\"0 2147483647\""))
	}
}

// dnsByKey finds one probe's result, so the verdict can compare specific ones.
func dnsByKey(rs []DNSResult, key string) *DNSResult {
	for i := range rs {
		if rs[i].Key == key {
			return &rs[i]
		}
	}
	return nil
}

func group(label string, items []string, okMsg string, isBad bool) {
	if !isBad {
		fmt.Printf("  %s %s: %s\n", ok.tag(), label, okMsg)
		return
	}
	fmt.Printf("  %s %s:\n", badG.tag(), label)
	for _, s := range items {
		fmt.Printf("       - %s\n", s)
	}
}

// ---------------------------------------------------------------------------
// latency stats
// ---------------------------------------------------------------------------

type LatencyStats struct {
	Target   string
	Method   string
	Sent     int
	Received int
	Min      time.Duration
	Median   time.Duration
	Max      time.Duration
	Jitter   time.Duration // mean absolute difference between consecutive samples
}

func (l *LatencyStats) LossPct() float64 {
	if l.Sent == 0 {
		return 0
	}
	return float64(l.Sent-l.Received) / float64(l.Sent) * 100
}

func summarize(target, method string, sent int, samples []time.Duration) *LatencyStats {
	s := &LatencyStats{Target: target, Method: method, Sent: sent, Received: len(samples)}
	if len(samples) == 0 {
		return s
	}
	// Jitter must be computed in arrival order, before sorting.
	if len(samples) > 1 {
		var total time.Duration
		for i := 1; i < len(samples); i++ {
			total += absDur(samples[i] - samples[i-1])
		}
		s.Jitter = total / time.Duration(len(samples)-1)
	}
	ordered := make([]time.Duration, len(samples))
	copy(ordered, samples)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i] < ordered[j] })
	s.Min = ordered[0]
	s.Max = ordered[len(ordered)-1]
	s.Median = ordered[len(ordered)/2]
	return s
}

func reportLatency(l *LatencyStats, medWarnMs, jitWarnMs int) {
	if l == nil {
		return
	}
	if l.Received == 0 {
		line(badG, l.Target, "unreachable ("+l.Method+")")
		return
	}
	med := time.Duration(medWarnMs) * time.Millisecond
	jit := time.Duration(jitWarnMs) * time.Millisecond
	line(gradeDur(l.Median, med, med*2), "latency",
		fmt.Sprintf("%s  (min %s, max %s)  via %s %s", ms(l.Median), ms(l.Min), ms(l.Max), l.Method, dim(l.Target)))
	line(gradeDur(l.Jitter, jit, jit*2), "jitter", ms(l.Jitter))
	line(gradeFloat(l.LossPct(), 1, 5), "packet loss",
		fmt.Sprintf("%.0f%%  (%d/%d replies)", l.LossPct(), l.Received, l.Sent))
}

func reportThroughput(t *Throughput, goodMbps, warnMbps float64) {
	if t == nil || t.Err != nil {
		msg := "unavailable"
		if t != nil && t.Err != nil {
			msg = t.Err.Error()
		}
		line(warnG, "speed", msg)
		return
	}
	line(gradeFloatHigher(t.Mbps, goodMbps, warnMbps), "speed",
		fmt.Sprintf("%.1f Mbps  (%s in %s)", t.Mbps, bytesHuman(t.Bytes), ms(t.Elapsed)))
}

func reportBloat(base, loaded time.Duration) {
	if loaded <= 0 {
		return
	}
	delta := loaded - base
	if delta < 0 {
		delta = 0
	}
	line(gradeDur(delta, 30*time.Millisecond, 100*time.Millisecond), "latency under load",
		fmt.Sprintf("%s  (+%s vs idle)", ms(loaded), ms(delta)))
}

// ---------------------------------------------------------------------------
// small helpers
// ---------------------------------------------------------------------------

func absDur(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}

func maxDur(a, b time.Duration) time.Duration {
	if a > b {
		return a
	}
	return b
}

func ms(d time.Duration) string {
	if d <= 0 {
		return "-"
	}
	if d < time.Millisecond {
		return fmt.Sprintf("%.2f ms", float64(d.Microseconds())/1000)
	}
	if d < time.Second {
		return fmt.Sprintf("%.1f ms", float64(d.Microseconds())/1000)
	}
	return fmt.Sprintf("%.2f s", d.Seconds())
}

func bytesHuman(n int64) string {
	f := float64(n)
	for _, u := range []string{"B", "KB", "MB", "GB"} {
		if f < 1024 || u == "GB" {
			return fmt.Sprintf("%.1f %s", f, u)
		}
		f /= 1024
	}
	return ""
}

func hostOf(url string) string {
	s := strings.TrimPrefix(strings.TrimPrefix(url, "https://"), "http://")
	return strings.SplitN(s, "/", 2)[0]
}

func step(name string) {
	fmt.Printf("\n%s\n", bold(name))
}
