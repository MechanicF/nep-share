package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log"
	"net"
	"net/url"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const (
	edgeProbeInterval      = 60 * time.Second
	edgeAlertCheckInterval = 15 * time.Second
)

type edgeSiteLatency struct {
	SiteName  string `json:"site_name"`
	LatencyMs int    `json:"latency_ms"` // -1 = unreachable
}

type agentProbeTarget struct {
	SiteID int64  `json:"site_id"`
	URL    string `json:"url"`
}

func newEdgeUpgradeRequestID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// currentProcessMemoryBytes returns resident memory bytes on Linux via
// /proc/self/statm when available, falling back to Go runtime Sys bytes.
func currentProcessMemoryBytes() uint64 {
	if runtime.GOOS == "linux" {
		if data, err := os.ReadFile("/proc/self/statm"); err == nil {
			fields := strings.Fields(string(data))
			if len(fields) >= 2 {
				if pages, err := strconv.ParseUint(fields[1], 10, 64); err == nil && pages > 0 {
					if pageSize := os.Getpagesize(); pageSize > 0 {
						return pages * uint64(pageSize)
					}
				}
			}
		}
	}
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return ms.Sys
}

// ---------------------------------------------------------------------------
// Agent upstream latency prober

func (a *edgeAgent) setProbeTargets(targets []agentProbeTarget) {
	a.probeMu.Lock()
	changed := len(targets) != len(a.probeTargets)
	if !changed {
		for i := range targets {
			if targets[i] != a.probeTargets[i] {
				changed = true
				break
			}
		}
	}
	if changed {
		a.probeTargets = append([]agentProbeTarget(nil), targets...)
		if len(targets) == 0 {
			a.latencies = nil
		}
	}
	a.probeMu.Unlock()
	if changed && len(targets) > 0 {
		select {
		case a.probeNowCh <- struct{}{}:
		default:
		}
	}
}

func (a *edgeAgent) snapshotLatencies() map[int64]int {
	a.probeMu.RLock()
	defer a.probeMu.RUnlock()
	if len(a.latencies) == 0 {
		return nil
	}
	out := make(map[int64]int, len(a.latencies))
	for id, ms := range a.latencies {
		out[id] = ms
	}
	return out
}

func (a *edgeAgent) probeLoop(ctx context.Context) {
	ticker := time.NewTicker(edgeProbeInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-a.probeNowCh:
			a.runProbeOnce(ctx)
		case <-ticker.C:
			a.runProbeOnce(ctx)
		}
	}
}

func (a *edgeAgent) runProbeOnce(ctx context.Context) {
	a.probeMu.RLock()
	targets := append([]agentProbeTarget(nil), a.probeTargets...)
	a.probeMu.RUnlock()
	if len(targets) == 0 {
		return
	}
	results := make(map[int64]int, len(targets))
	dialer := &net.Dialer{Timeout: 3 * time.Second}
	for _, target := range targets {
		if ctx.Err() != nil {
			return
		}
		ms := probeURLTCPMs(ctx, dialer, target.URL)
		results[target.SiteID] = ms
	}
	a.probeMu.Lock()
	a.latencies = results
	a.probeMu.Unlock()
}

func probeURLTCPMs(ctx context.Context, dialer *net.Dialer, rawURL string) int {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || parsed.Host == "" {
		return -1
	}
	host := parsed.Host
	if _, _, err := net.SplitHostPort(host); err != nil {
		if strings.EqualFold(parsed.Scheme, "https") {
			host = net.JoinHostPort(host, "443")
		} else {
			host = net.JoinHostPort(host, "80")
		}
	}
	start := time.Now()
	conn, err := dialer.DialContext(ctx, "tcp", host)
	if err != nil {
		return -1
	}
	_ = conn.Close()
	ms := int(time.Since(start).Milliseconds())
	if ms < 1 {
		ms = 1
	}
	return ms
}

// ---------------------------------------------------------------------------
// Agent remote self-upgrade: disabled in this fork. The download/swap
// implementation was removed in rc10; maybeTriggerUpgrade only logs
// and ignores any instruction a stale/compromised master might send.

func (a *edgeAgent) getUpgradeState() (string, string) {
	a.upgradeMu.RLock()
	defer a.upgradeMu.RUnlock()
	return a.upgradeReqID, a.upgradeStatus
}

func (a *edgeAgent) maybeTriggerUpgrade(ctx context.Context, version, requestID string) {
	// Self-upgrade is disabled in this fork: published binaries at the
	// release base URL are upstream builds and would replace the fork
	// agent. Ignore any upgrade instruction; upgrade nodes manually.
	if strings.TrimSpace(version) != "" {
		log.Printf("edge agent ignoring remote upgrade instruction to %s (disabled in this fork; upgrade manually)", strings.TrimSpace(version))
	}
}

// ---------------------------------------------------------------------------
// Master Telegram alerting for Edge Nodes (offline/recovery/quota 80% & 100%)

func runEdgeNodeAlertMonitor(ctx context.Context, db *DB, rt *edgeNodeRuntime) {
	if db == nil || rt == nil {
		return
	}
	ticker := time.NewTicker(edgeAlertCheckInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			rt.checkAndSendAlerts(ctx, db)
		}
	}
}

func (rt *edgeNodeRuntime) checkAndSendAlerts(ctx context.Context, db *DB) {
	if rt == nil || db == nil {
		return
	}
	messages := rt.collectAlerts(time.Now())
	if len(messages) == 0 {
		return
	}
	stored, err := db.telegramReportSettings()
	if err != nil || !stored.Configured {
		return
	}
	if !stored.Enabled && (stored.Bot == nil || !stored.Bot.Enabled) {
		return
	}
	botToken, err := decryptTelegramBotToken(stored.BotTokenCiphertext)
	if err != nil || strings.TrimSpace(botToken) == "" || strings.TrimSpace(stored.ChatID) == "" {
		return
	}
	for _, msg := range messages {
		sendCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		if sendErr := sendTelegramReport(sendCtx, botToken, stored.ChatID, msg); sendErr != nil {
			log.Printf("edge node TG alert failed: %v", sendErr)
		}
		cancel()
	}
}

func (rt *edgeNodeRuntime) collectAlerts(now time.Time) []string {
	if rt == nil {
		return nil
	}
	var messages []string

	rt.mu.Lock()
	defer rt.mu.Unlock()
	for _, alert := range rt.pendingISPAlerts {
		messages = append(messages, alert.text)
	}
	rt.pendingISPAlerts = nil
	for _, node := range rt.nodes {
		if !node.enabled {
			continue
		}
		online := node.isOnline(now)
		if !node.lastSeen.IsZero() {
			if online {
				if node.alertKnownOffline {
					node.alertKnownOffline = false
					messages = append(messages, fmt.Sprintf("✅ 云渡从机恢复上线\n节点：%s\n版本：%s\n地址：%s",
						node.name, nonEmptyOrDash(node.agentVersion), nonEmptyOrDash(node.publicURL())))
				}
				node.alertSeenOnline = true
			} else if node.alertSeenOnline && !node.alertKnownOffline {
				node.alertKnownOffline = true
				messages = append(messages, fmt.Sprintf("⚠️ 云渡从机已离线\n节点：%s\n地址：%s\n状态：已自动降级到下一顺位节点",
					node.name, nonEmptyOrDash(node.publicURL())))
			}
		}
		if node.quota > 0 {
			used := node.totalUsed()
			period := node.resetPeriod
			if period == "" {
				period = "total"
			}
			pct := float64(used) * 100 / float64(node.quota)
			if used >= node.quota && node.alertQuota100Period != period {
				node.alertQuota100Period = period
				node.alertQuota80Period = period
				messages = append(messages, fmt.Sprintf("🚨 云渡从机流量已耗尽（100%%）\n节点：%s\n已用：%s / %s\n状态：已自动暂停分流并降级",
					node.name, formatBytesForAlert(used), formatBytesForAlert(node.quota)))
			} else if pct >= 80 && node.alertQuota80Period != period {
				node.alertQuota80Period = period
				messages = append(messages, fmt.Sprintf("📊 云渡从机流量预警（%.0f%%）\n节点：%s\n已用：%s / %s",
					pct, node.name, formatBytesForAlert(used), formatBytesForAlert(node.quota)))
			}
		}
	}
	if rt.master.quota > 0 {
		used := rt.master.totalUsed()
		period := rt.master.resetPeriod
		if period == "" {
			period = "total"
		}
		pct := float64(used) * 100 / float64(rt.master.quota)
		masterName := rt.masterDisplayNameLocked()
		if used >= rt.master.quota && rt.master.alertQuota100Period != period {
			rt.master.alertQuota100Period = period
			rt.master.alertQuota80Period = period
			messages = append(messages, fmt.Sprintf("🚨 云渡主机流量已耗尽（100%%）\n节点：%s\n已用：%s / %s\n状态：控制面保持正常，视频将优先分流至在线从机",
				masterName, formatBytesForAlert(used), formatBytesForAlert(rt.master.quota)))
		} else if pct >= 80 && rt.master.alertQuota80Period != period {
			rt.master.alertQuota80Period = period
			messages = append(messages, fmt.Sprintf("📊 云渡主机流量预警（%.0f%%）\n节点：%s\n已用：%s / %s",
				pct, masterName, formatBytesForAlert(used), formatBytesForAlert(rt.master.quota)))
		}
	}
	return messages
}

func nonEmptyOrDash(v string) string {
	v = strings.TrimSpace(v)
	if v == "" {
		return "—"
	}
	return v
}

func formatBytesForAlert(b int64) string {
	const (
		gb = 1024 * 1024 * 1024
		mb = 1024 * 1024
	)
	if b >= gb {
		return fmt.Sprintf("%.2f GB", float64(b)/float64(gb))
	}
	if b >= mb {
		return fmt.Sprintf("%.1f MB", float64(b)/float64(mb))
	}
	return fmt.Sprintf("%d B", b)
}
