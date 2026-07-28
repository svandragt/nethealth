package main

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"time"
)

// probeTargets are anycast DNS resolvers: close to everyone, always up, and
// they answer on port 443 so a TCP handshake is a fair latency sample.
var probeTargets = []string{"1.1.1.1:443", "8.8.8.8:443", "9.9.9.9:443"}

// probe measures round-trip time to a host, preferring ICMP echo (which
// measures true packet loss) and falling back to TCP handshakes.
func probe(host string, count int, timeout time.Duration) *LatencyStats {
	target := host
	if !strings.Contains(host, ":") {
		target = host + ":443"
	}
	if samples, err := icmpProbe(host, count, timeout); err == nil {
		return summarize(host, "icmp", count, samples)
	}
	return tcpProbe(target, count, timeout)
}

// tcpProbe times TCP handshakes. A refused connection is still a valid RTT
// sample — the RST came back over the same path — so we count it.
func tcpProbe(addr string, count int, timeout time.Duration) *LatencyStats {
	var samples []time.Duration
	for i := 0; i < count; i++ {
		start := time.Now()
		conn, err := net.DialTimeout("tcp", addr, timeout)
		elapsed := time.Since(start)
		if conn != nil {
			conn.Close()
		}
		if err == nil || isRefused(err) {
			samples = append(samples, elapsed)
		}
		time.Sleep(60 * time.Millisecond)
	}
	return summarize(addr, "tcp", count, samples)
}

func isRefused(err error) bool {
	return strings.Contains(err.Error(), "refused") || strings.Contains(err.Error(), "reset")
}

// probeInternet picks whichever well-known host answers, so a single blocked
// or overloaded resolver does not look like a broken connection.
func probeInternet(count int) (*LatencyStats, string) {
	for _, t := range probeTargets {
		host := strings.SplitN(t, ":", 2)[0]
		s := probe(host, count, time.Second)
		if s.Received > 0 {
			return s, s.Method
		}
	}
	return summarize(probeTargets[0], "tcp", count, nil), "tcp"
}

// probeOnce is a single quick RTT sample, used while the line is loaded.
func probeOnce(host string) time.Duration {
	s := probe(host, 1, 2*time.Second)
	if s.Received == 0 {
		return 0
	}
	return s.Median
}

// ---------------------------------------------------------------------------
// default gateway
// ---------------------------------------------------------------------------

// defaultGateway reads the kernel routing table to find the first hop.
// Testing it separately is what separates "bad wifi" from "bad ISP".
func defaultGateway() (string, error) {
	f, err := os.Open("/proc/net/route")
	if err != nil {
		return "", err
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	sc.Scan() // header
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 3 || fields[1] != "00000000" {
			continue
		}
		// Gateway is little-endian hex in /proc/net/route.
		v, err := strconv.ParseUint(fields[2], 16, 32)
		if err != nil {
			continue
		}
		b := make([]byte, 4)
		binary.LittleEndian.PutUint32(b, uint32(v))
		ip := net.IPv4(b[0], b[1], b[2], b[3])
		if !ip.IsUnspecified() {
			return ip.String(), nil
		}
	}
	return "", fmt.Errorf("no default gateway found")
}
