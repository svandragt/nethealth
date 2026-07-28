//go:build !linux

package main

import (
	"fmt"
	"time"
)

// icmpProbe is unavailable off Linux; callers fall back to TCP handshake RTT.
func icmpProbe(host string, count int, timeout time.Duration) ([]time.Duration, error) {
	return nil, fmt.Errorf("icmp not supported on this platform")
}
