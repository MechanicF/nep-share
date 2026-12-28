package main

import (
	"bufio"
	"log"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// TCP Brutal (apernet/tcp-brutal, nep-kernel) per-socket support for the
// edge agent. The kernel default stays BBR(v3); only accepted client
// connections get TCP_CONGESTION=brutal + TCP_BRUTAL_PARAMS, and only
// when a rate is configured. Any failure silently falls back to BBR.
//
// Rate source, in order:
//  1. MERIDIAN_BRUTAL_UP_MBPS env (Mbps)
//  2. BRUTAL_UP_MBPS from $MERIDIAN_BRUTAL_ENV (default
//     /etc/nep-kernel/brutal.env, written by nep-kernel install.sh)
// MERIDIAN_BRUTAL_DISABLE=1 turns it off entirely.
// MERIDIAN_BRUTAL_GAIN overrides the gain (default 15, i.e. 1.5x in
// tcp-brutal's x10 units, matching nep-kernel's socket verification).
//
// Note: the rate is per-connection. With many concurrent streams the
// aggregate can exceed the link; this matches sing-box mux semantics
// and is intended for nodes where a single stream should be able to
// saturate the measured uplink despite loss.

const defaultBrutalEnvPath = "/etc/nep-kernel/brutal.env"
const defaultBrutalGain = 15

type brutalConfig struct {
	upMbps int
	gain   int
	source string
}

func loadBrutalConfig() *brutalConfig {
	if v := strings.TrimSpace(os.Getenv("MERIDIAN_BRUTAL_DISABLE")); v == "1" || strings.EqualFold(v, "true") {
		return nil
	}
	gain := defaultBrutalGain
	if v := strings.TrimSpace(os.Getenv("MERIDIAN_BRUTAL_GAIN")); v != "" {
		if g, err := strconv.Atoi(v); err == nil && g > 0 && g <= 100 {
			gain = g
		}
	}
	if v := strings.TrimSpace(os.Getenv("MERIDIAN_BRUTAL_UP_MBPS")); v != "" {
		if mbps, err := strconv.Atoi(v); err == nil && mbps > 0 {
			return &brutalConfig{upMbps: mbps, gain: gain, source: "env MERIDIAN_BRUTAL_UP_MBPS"}
		}
		log.Printf("edge agent brutal: ignoring invalid MERIDIAN_BRUTAL_UP_MBPS=%q", v)
		return nil
	}
	path := strings.TrimSpace(os.Getenv("MERIDIAN_BRUTAL_ENV"))
	if path == "" {
		path = defaultBrutalEnvPath
	}
	mbps, err := readBrutalUpMbps(path)
	if err != nil || mbps <= 0 {
		return nil
	}
	return &brutalConfig{upMbps: mbps, gain: gain, source: path}
}

func readBrutalUpMbps(path string) (int, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, val, ok := strings.Cut(line, "=")
		if !ok || strings.TrimSpace(key) != "BRUTAL_UP_MBPS" {
			continue
		}
		val = strings.Trim(strings.TrimSpace(val), `"'`)
		return strconv.Atoi(val)
	}
	return 0, sc.Err()
}

// brutalListener applies Brutal to every accepted connection before any
// wrapping (limit/TLS peek) hides the raw socket.
type brutalListener struct {
	net.Listener
	cfg       *brutalConfig
	logOnce   sync.Once
	appliedOK bool
}

func wrapBrutalListener(listener net.Listener) net.Listener {
	cfg := loadBrutalConfig()
	if cfg == nil {
		return listener
	}
	log.Printf("edge agent brutal: enabled, per-connection rate %d Mbps gain %d (source %s); failures fall back to BBR", cfg.upMbps, cfg.gain, cfg.source)
	return &brutalListener{Listener: listener, cfg: cfg}
}

func (l *brutalListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	applyErr := applyBrutalToConn(conn, l.cfg)
	l.logOnce.Do(func() {
		if applyErr != nil {
			log.Printf("edge agent brutal: first apply failed (%v); connections stay on default congestion control", applyErr)
		} else {
			l.appliedOK = true
			log.Printf("edge agent brutal: applied to client connection (rate %d Mbps)", l.cfg.upMbps)
		}
	})
	return conn, nil
}

// newOutboundDialer returns a dialer for agent-originated connections
// (origin fetch, master heartbeat, egress). It explicitly pins BBR so
// Brutal stays client-side only even if a node's sysctl default is ever
// changed to brutal (parameter-less brutal would cap ~1Mbps and waste
// retransmits on the origin leg). Best-effort: on kernels without BBR
// the connection keeps the system default.
func newOutboundDialer(timeout, keepAlive time.Duration) *net.Dialer {
	return &net.Dialer{
		Timeout:   timeout,
		KeepAlive: keepAlive,
		Control:   outboundDialControl,
	}
}
