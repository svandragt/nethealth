//go:build linux

package main

import (
	"encoding/binary"
	"fmt"
	"syscall"
	"time"
)

// icmpProbe sends ICMP echo requests over an unprivileged datagram socket
// (SOCK_DGRAM + IPPROTO_ICMP). This needs no root, but the kernel must allow
// it via net.ipv4.ping_group_range; if it does not, we return an error and the
// caller falls back to TCP.
//
// ICMP is worth the trouble because it is the only way to measure real packet
// loss — a lost TCP SYN is hidden by retransmission.
func icmpProbe(host string, count int, timeout time.Duration) ([]time.Duration, error) {
	addr, err := resolve4(host)
	if err != nil {
		return nil, err
	}

	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_DGRAM, 1 /* IPPROTO_ICMP */)
	if err != nil {
		return nil, fmt.Errorf("icmp socket: %w", err)
	}
	defer syscall.Close(fd)

	tv := syscall.NsecToTimeval(int64(timeout))
	if err := syscall.SetsockoptTimeval(fd, syscall.SOL_SOCKET, syscall.SO_RCVTIMEO, &tv); err != nil {
		return nil, err
	}

	sa := &syscall.SockaddrInet4{Addr: addr}
	buf := make([]byte, 1500)
	var samples []time.Duration

	for seq := 1; seq <= count; seq++ {
		pkt := echoRequest(uint16(seq))
		start := time.Now()
		if err := syscall.Sendto(fd, pkt, 0, sa); err != nil {
			return nil, err
		}
		// Read until we see our own sequence number or the timeout expires,
		// since the socket can surface replies to other pings in our group.
		deadline := start.Add(timeout)
		for time.Now().Before(deadline) {
			n, _, err := syscall.Recvfrom(fd, buf, 0)
			if err != nil {
				break // timeout: count as loss
			}
			if n >= 8 && buf[0] == 0 /* echo reply */ &&
				binary.BigEndian.Uint16(buf[6:8]) == uint16(seq) {
				samples = append(samples, time.Since(start))
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}

	if len(samples) == 0 {
		return nil, fmt.Errorf("no icmp replies")
	}
	return samples, nil
}

func echoRequest(seq uint16) []byte {
	// 8-byte header + 32-byte payload, matching what ping sends.
	p := make([]byte, 40)
	p[0] = 8 // echo request
	binary.BigEndian.PutUint16(p[4:6], 0)
	binary.BigEndian.PutUint16(p[6:8], seq)
	for i := 8; i < len(p); i++ {
		p[i] = byte(i)
	}
	binary.BigEndian.PutUint16(p[2:4], checksum(p))
	return p
}

func checksum(b []byte) uint16 {
	var sum uint32
	for i := 0; i+1 < len(b); i += 2 {
		sum += uint32(b[i])<<8 | uint32(b[i+1])
	}
	if len(b)%2 == 1 {
		sum += uint32(b[len(b)-1]) << 8
	}
	for sum > 0xffff {
		sum = (sum >> 16) + (sum & 0xffff)
	}
	return ^uint16(sum)
}
