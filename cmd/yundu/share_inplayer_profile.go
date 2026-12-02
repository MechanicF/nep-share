package main

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// 32-char lowercase hex IDs (Emby GUID-compatible) reserved exclusively for
	// the in-player virtual personal profile library and its 5 info cards.
	// Prefix "79756e647570" ("yundup") is disjoint from switch ("79756e647573").
	shareProfileLibraryID     = "79756e647570726f66696c656c696230" // "yunduprofilelib0"
	shareProfileCardExpiryID  = "79756e64757063617264303030303031" // "yundupcard000001"
	shareProfileCardTrafficID = "79756e64757063617264303030303032" // "yundupcard000002"
	shareProfileCardDeviceID  = "79756e64757063617264303030303033" // "yundupcard000003"
	shareProfileCardRouteID   = "79756e64757063617264303030303034" // "yundupcard000004"
	shareProfileCardNoticeID  = "79756e64757063617264303030303035" // "yundupcard000005"
)

var (
	inPlayerProfilePNGCache      sync.Map
	inPlayerProfileSiteServerIDs sync.Map
)

func isShareProfileLibraryID(raw string) bool {
	return strings.EqualFold(strings.TrimSpace(raw), shareProfileLibraryID)
}

func isShareProfileCardID(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case shareProfileCardExpiryID,
		shareProfileCardTrafficID,
		shareProfileCardDeviceID,
		shareProfileCardRouteID,
		shareProfileCardNoticeID:
		return true
	default:
		return false
	}
}

func isShareProfileAnyVirtualID(raw string) bool {
	return isShareProfileLibraryID(raw) || isShareProfileCardID(raw)
}

// isInPlayerProfileRequest returns true when an Emby request targets the
// virtual personal profile library, its info cards, covers, or detail helpers.
func isInPlayerProfileRequest(r *http.Request) bool {
	if r == nil || r.URL == nil {
		return false
	}
	p := normalizeEmbyRelativePath(r.URL.Path)
	segs := strings.Split(strings.TrimPrefix(p, "/"), "/")
	if len(segs) == 0 {
		return false
	}
	if (len(segs) == 1 && segs[0] == "items") ||
		(len(segs) == 3 && segs[0] == "users" && segs[2] == "items") ||
		(len(segs) == 4 && segs[0] == "users" && segs[2] == "items" && segs[3] == "latest") {
		if q, err := url.ParseQuery(r.URL.RawQuery); err == nil {
			for key, vals := range q {
				switch strings.ToLower(key) {
				case "parentid", "ancestorids", "ids":
					for _, raw := range vals {
						for _, part := range strings.Split(raw, ",") {
							if isShareProfileAnyVirtualID(part) {
								return true
							}
						}
					}
				}
			}
		}
	}
	for _, seg := range segs {
		if isShareProfileAnyVirtualID(seg) {
			return true
		}
	}
	return false
}

func (rt *shareUserRuntime) inPlayerProfileEnabled() bool {
	if rt == nil || rt.db == nil {
		return false
	}
	return rt.db.currentSystemSettings().InPlayerProfileEnabled
}

type inPlayerProfileSnapshot struct {
	UserID               int64
	Username             string
	ExpiresAt            time.Time
	Quota                int64
	UsedBytes            int64
	ResetDay             int
	SpeedLimitMbps       int
	MaxDevices           int
	OnlineDevices        int
	MaxConcurrentStreams int
	ActiveStreams        int
	CurrentSiteName       string
	CurrentSiteMode       string
	CurrentSiteStreamMode string
	AssignedSites         []string
	DeviceName           string
	ClientName           string
	NodeName             string
	NodePredicted        bool
	ClientRegion         string
	Notice               string
	SelfServiceHint      string
	Location             *time.Location
	Now                  time.Time
}

func (rt *shareUserRuntime) buildInPlayerProfileSnapshot(
	shareUser *shareUserState,
	sessionHash string,
	site Site,
	requestClientIP string,
	requestHost string,
) inPlayerProfileSnapshot {
	now := time.Now()
	settings := defaultSystemSettings()
	if rt != nil && rt.db != nil {
		settings = rt.db.currentSystemSettings()
	}
	loc := timezoneLocationByName(settings.ScheduleTimezoneName, settings.ScheduleTimezone)
	snap := inPlayerProfileSnapshot{
		CurrentSiteName:       strings.TrimSpace(site.Name),
		CurrentSiteMode:       site.EdgeRoutingMode,
		CurrentSiteStreamMode: site.MainVideoStreamMode,
		Notice:                settings.InPlayerProfileNotice,
		Location:              loc,
		Now:                   now,
	}
	if snap.CurrentSiteName == "" {
		snap.CurrentSiteName = "当前服务器"
	}

	host := strings.TrimSpace(requestHost)
	if host == "" && rt != nil && rt.db != nil {
		if ps, err := rt.db.PanelSettings(); err == nil && strings.TrimSpace(ps.PanelDomain) != "" {
			host = strings.TrimSpace(ps.PanelDomain)
		}
	}
	if host != "" {
		snap.SelfServiceHint = host + "/me"
	} else {
		snap.SelfServiceHint = "/me"
	}

	if rt == nil || shareUser == nil {
		return snap
	}

	masterName := rt.masterNodeName()
	var (
		order             []int64
		sessionIP         string
		sessionEgressNode int64
		sessionLastNode   string
	)
	rt.mu.RLock()
	st := rt.users[shareUser.id]
	if st == nil {
		st = shareUser
	}
	snap.UserID = st.id
	snap.Username = st.username
	snap.ExpiresAt = st.expiresAt
	snap.Quota = st.quota
	snap.UsedBytes = st.persistedUsed + st.pending.Load()
	if snap.UsedBytes < 0 {
		snap.UsedBytes = 0
	}
	snap.ResetDay = st.resetDay
	snap.MaxDevices = st.maxDevices
	snap.MaxConcurrentStreams = st.maxConcurrentStreams
	snap.SpeedLimitMbps = st.speedLimit
	order = append([]int64(nil), st.siteOrder...)

	deviceKeys := make(map[string]struct{})
	for hash, entry := range rt.sessions {
		if entry.userID != st.id {
			continue
		}
		deviceKeys[shareSessionDeviceKey(hash, entry.deviceID)] = struct{}{}
	}
	snap.OnlineDevices = len(deviceKeys)
	if snap.OnlineDevices == 0 && sessionHash != "" {
		snap.OnlineDevices = 1
	}
	snap.ActiveStreams = rt.activeStreamCountForUserLocked(st.id, "", now)

	if sessionHash != "" {
		if entry, ok := rt.sessions[sessionHash]; ok {
			snap.DeviceName = strings.TrimSpace(entry.deviceName)
			snap.ClientName = strings.TrimSpace(entry.clientName)
			sessionIP = strings.TrimSpace(entry.clientIP)
			sessionEgressNode = entry.egressNodeID
		}
		if act := rt.activity[sessionHash]; act != nil {
			sessionLastNode = strings.TrimSpace(act.lastNodeName)
		}
	}
	rt.mu.RUnlock()

	if site.SpeedLimit > 0 && (snap.SpeedLimitMbps == 0 || site.SpeedLimit < snap.SpeedLimitMbps) {
		snap.SpeedLimitMbps = site.SpeedLimit
	}

	if rt.pm != nil && len(order) > 0 {
		rt.pm.mu.RLock()
		for _, sid := range order {
			if inst := rt.pm.proxies[sid]; inst != nil && inst.Site.Enabled {
				snap.AssignedSites = append(snap.AssignedSites, inst.Site.Name)
			}
		}
		rt.pm.mu.RUnlock()
	}

	effectiveIP := strings.TrimSpace(requestClientIP)
	if effectiveIP == "" {
		effectiveIP = sessionIP
	}
	snap.ClientRegion = rt.lookupSessionRegion(effectiveIP)

	switch {
	case sessionLastNode != "":
		if sessionLastNode == defaultMasterNodeName {
			snap.NodeName = masterName
		} else {
			snap.NodeName = sessionLastNode
		}
	case sessionEgressNode > 0 && rt.pm != nil && rt.pm.edges != nil:
		snap.NodeName = rt.pm.edges.nodeNameByID(sessionEgressNode)
	case sessionEgressNode < 0:
		snap.NodeName = masterName
	case site.EdgeRoutingMode == edgeRoutingModeMaster:
		snap.NodeName = masterName
	case site.EdgeRoutingMode == edgeRoutingModeEdgeFull && site.EdgePinnedNodeID > 0 && rt.pm != nil && rt.pm.edges != nil:
		snap.NodeName = rt.pm.edges.nodeNameByID(site.EdgePinnedNodeID)
	case rt.pm != nil && rt.pm.edges != nil:
		decision, _ := rt.pm.edges.selectEgressDecision(effectiveIP, false)
		if decision.NodeID > 0 && strings.TrimSpace(decision.NodeName) != "" {
			snap.NodeName = decision.NodeName
			snap.NodePredicted = true
		} else {
			snap.NodeName = masterName
		}
	default:
		snap.NodeName = masterName
	}
	if strings.TrimSpace(snap.NodeName) == "" {
		snap.NodeName = masterName
	}
	return snap
}

func formatCompactProfileBytes(n int64) string {
	if n < 0 {
		n = 0
	}
	const (
		kb = 1024.0
		mb = 1024.0 * kb
		gb = 1024.0 * mb
		tb = 1024.0 * gb
	)
	v := float64(n)
	switch {
	case v >= tb:
		return fmt.Sprintf("%.2f TB", v/tb)
	case v >= gb:
		return fmt.Sprintf("%.1f GB", v/gb)
	case v >= mb:
		return fmt.Sprintf("%.0f MB", v/mb)
	case v >= kb:
		return fmt.Sprintf("%.0f KB", v/kb)
	default:
		return fmt.Sprintf("%d B", n)
	}
}

func formatTightProfileBytes(n int64) string {
	if n < 0 {
		n = 0
	}
	const (
		mb = 1024.0 * 1024.0
		gb = 1024.0 * mb
		tb = 1024.0 * gb
	)
	v := float64(n)
	switch {
	case v >= tb:
		return fmt.Sprintf("%.1fTB", v/tb)
	case v >= 100*gb:
		return fmt.Sprintf("%.0fGB", v/gb)
	case v >= gb:
		return fmt.Sprintf("%.1fGB", v/gb)
	default:
		return fmt.Sprintf("%.0fMB", v/mb)
	}
}

func shortProfileUsername(name string) string {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return "账号"
	}
	runes := []rune(trimmed)
	if len(runes) <= 8 {
		return trimmed
	}
	return string(runes[:8])
}

func quantizeProfileBucket(pct int) int {
	if pct < 0 {
		return 0
	}
	if pct > 100 {
		return 100
	}
	return ((pct + 2) / 5) * 5
}

func profileSeverityTone(snap inPlayerProfileSnapshot) (expiryTone, trafficTone, overallTone string, daysLeft int, hasExpiry bool, remPct int, hasQuota bool) {
	expiryTone = "ok"
	trafficTone = "ok"
	overallTone = "ok"
	if !snap.ExpiresAt.IsZero() {
		hasExpiry = true
		rem := snap.ExpiresAt.Sub(snap.Now)
		if rem <= 0 {
			daysLeft = 0
			expiryTone = "danger"
		} else if rem < 24*time.Hour {
			daysLeft = 1
			expiryTone = "danger"
		} else {
			daysLeft = int(math.Ceil(rem.Hours() / 24))
			if daysLeft <= 3 {
				expiryTone = "warn"
			}
		}
	}
	if snap.Quota > 0 {
		hasQuota = true
		remBytes := snap.Quota - snap.UsedBytes
		if remBytes < 0 {
			remBytes = 0
		}
		remPct = int(math.Round(float64(remBytes) * 100 / float64(snap.Quota)))
		if remPct < 0 {
			remPct = 0
		} else if remPct > 100 {
			remPct = 100
		}
		if remPct <= 5 {
			trafficTone = "danger"
		} else if remPct <= 10 {
			trafficTone = "warn"
		}
	}
	switch {
	case expiryTone == "danger" || trafficTone == "danger":
		overallTone = "danger"
	case expiryTone == "warn" || trafficTone == "warn":
		overallTone = "warn"
	default:
		overallTone = "ok"
	}
	return
}

func buildInPlayerProfileLibraryTitle(snap inPlayerProfileSnapshot) string {
	expiryTone, trafficTone, _, daysLeft, hasExpiry, remPct, hasQuota := profileSeverityTone(snap)
	if hasExpiry {
		rem := snap.ExpiresAt.Sub(snap.Now)
		if rem <= 0 {
			return "⚠️ 账号 · 已到期"
		}
		if rem < 24*time.Hour {
			return "⚠️ 账号 · 今日到期"
		}
		if expiryTone == "warn" {
			return fmt.Sprintf("⚠️ 账号 · 剩%d天", daysLeft)
		}
	}
	if hasQuota && (trafficTone == "danger" || trafficTone == "warn") {
		return fmt.Sprintf("⚠️ 流量 · 仅剩%d%%", remPct)
	}
	if hasExpiry {
		return fmt.Sprintf("我的 · 剩%d天", daysLeft)
	}
	if hasQuota {
		remBytes := snap.Quota - snap.UsedBytes
		if remBytes < 0 {
			remBytes = 0
		}
		return fmt.Sprintf("我的 · 剩%s", formatTightProfileBytes(remBytes))
	}
	return "我的 · " + shortProfileUsername(snap.Username)
}

func makeProfileVisualTag(kind, tone string, bucket int, hasBar bool) string {
	if !hasBar {
		return fmt.Sprintf("p-%s-%s-na", kind, tone)
	}
	return fmt.Sprintf("p-%s-%s-b%d", kind, tone, quantizeProfileBucket(bucket))
}

func parseProfileVisualTag(rawTag, fallbackKind string) (kind, tone string, bucket int, hasBar bool) {
	kind = fallbackKind
	tone = "ok"
	bucket = 100
	hasBar = false
	parts := strings.Split(strings.ToLower(strings.TrimSpace(rawTag)), "-")
	if len(parts) != 4 || parts[0] != "p" {
		return
	}
	switch parts[1] {
	case "lib", "exp", "trf", "dev", "rte", "ntc":
		kind = parts[1]
	default:
		return
	}
	switch parts[2] {
	case "ok", "warn", "danger", "notice", "self":
		tone = parts[2]
	default:
		tone = "ok"
	}
	if parts[3] == "na" {
		hasBar = false
		return
	}
	if strings.HasPrefix(parts[3], "b") {
		if n, err := strconv.Atoi(parts[3][1:]); err == nil && n >= 0 && n <= 100 {
			bucket = quantizeProfileBucket(n)
			hasBar = true
		}
	}
	return
}

func profileDefaultKindForID(virtualID string) string {
	switch strings.ToLower(strings.TrimSpace(virtualID)) {
	case shareProfileLibraryID:
		return "lib"
	case shareProfileCardExpiryID:
		return "exp"
	case shareProfileCardTrafficID:
		return "trf"
	case shareProfileCardDeviceID:
		return "dev"
	case shareProfileCardRouteID:
		return "rte"
	case shareProfileCardNoticeID:
		return "ntc"
	default:
		return "lib"
	}
}

func buildInPlayerProfileLibraryDTO(snap inPlayerProfileSnapshot, serverID string) map[string]any {
	_, _, overallTone, _, _, remPct, hasQuota := profileSeverityTone(snap)
	name := buildInPlayerProfileLibraryTitle(snap)
	imgTag := makeProfileVisualTag("lib", overallTone, remPct, hasQuota)
	return map[string]any{
		"Name":              name,
		"ServerId":          serverID,
		"Id":                shareProfileLibraryID,
		"Etag":              imgTag,
		"Type":              "CollectionFolder",
		"CollectionType":    "movies",
		"IsFolder":          true,
		"ChildCount":        5,
		"LocationType":      "Virtual",
		"ImageTags":         map[string]string{"Primary": imgTag},
		"BackdropImageTags": []string{},
		"UserData": map[string]any{
			"PlaybackPositionTicks": 0,
			"PlayCount":             0,
			"IsFavorite":            false,
			"Played":                false,
		},
	}
}

func buildInPlayerProfileCardDTOs(snap inPlayerProfileSnapshot, serverID string) []map[string]any {
	expiryTone, trafficTone, _, daysLeft, hasExpiry, remPct, hasQuota := profileSeverityTone(snap)

	// 1. Account & Expiry card.
	expTitle := "有效期 · 永久有效"
	expDetailLine := "有效期：永久有效"
	if hasExpiry {
		rem := snap.ExpiresAt.Sub(snap.Now)
		expFormatted := snap.ExpiresAt.In(snap.Location).Format("2006-01-02 15:04")
		switch {
		case rem <= 0:
			expTitle = "⚠️ 有效期 · 已到期"
			expDetailLine = fmt.Sprintf("有效期：已到期（%s）", expFormatted)
		case rem < 24*time.Hour:
			expTitle = "⚠️ 有效期 · 今日到期"
			expDetailLine = fmt.Sprintf("有效期：不足 24 小时（到期时间 %s）", expFormatted)
		case expiryTone == "warn":
			expTitle = fmt.Sprintf("⚠️ 有效期 · 剩 %d 天", daysLeft)
			expDetailLine = fmt.Sprintf("有效期：剩余 %d 天（到期时间 %s）", daysLeft, expFormatted)
		default:
			expTitle = fmt.Sprintf("有效期 · 剩 %d 天", daysLeft)
			expDetailLine = fmt.Sprintf("有效期：剩余 %d 天（到期时间 %s）", daysLeft, expFormatted)
		}
	}
	siteListText := snap.CurrentSiteName
	if len(snap.AssignedSites) > 0 {
		siteListText = fmt.Sprintf("%s（共 %d 个：%s）", snap.CurrentSiteName, len(snap.AssignedSites), strings.Join(snap.AssignedSites, " / "))
	}
	expTagline := fmt.Sprintf("账号：%s · 当前服：%s", snap.Username, snap.CurrentSiteName)
	expOverview := fmt.Sprintf("分享账号：%s\n%s\n当前源站：%s", snap.Username, expDetailLine, siteListText)
	expTag := makeProfileVisualTag("exp", expiryTone, 100, false)

	// 2. Traffic & Speed Limit card.
	speedText := "不限速"
	if snap.SpeedLimitMbps > 0 {
		speedText = fmt.Sprintf("限速 %d Mbps", snap.SpeedLimitMbps)
	}
	resetText := "按累计统计（不自动重置）"
	if snap.ResetDay > 0 {
		resetText = fmt.Sprintf("每月 %d 号自动重置", snap.ResetDay)
	}
	var trfTitle, trfTagline, trfOverview string
	if hasQuota {
		remBytes := snap.Quota - snap.UsedBytes
		if remBytes < 0 {
			remBytes = 0
		}
		usedPct := 100 - remPct
		prefix := "流量"
		if trafficTone != "ok" {
			prefix = "⚠️ 流量"
		}
		trfTitle = fmt.Sprintf("%s · 剩 %s / %s", prefix, formatCompactProfileBytes(remBytes), formatCompactProfileBytes(snap.Quota))
		trfTagline = fmt.Sprintf("已用 %d%%（%s）· %s", usedPct, formatCompactProfileBytes(snap.UsedBytes), speedText)
		trfOverview = fmt.Sprintf("本周期已用：%s / %s（剩余 %s，余量 %d%%）\n流量重置：%s\n速率限制：%s",
			formatCompactProfileBytes(snap.UsedBytes),
			formatCompactProfileBytes(snap.Quota),
			formatCompactProfileBytes(remBytes),
			remPct,
			resetText,
			speedText,
		)
	} else {
		trfTitle = fmt.Sprintf("已用 %s · 不限额", formatCompactProfileBytes(snap.UsedBytes))
		trfTagline = fmt.Sprintf("流量配额：不限额 · %s", speedText)
		trfOverview = fmt.Sprintf("本周期已用：%s（流量配额不限）\n流量重置：%s\n速率限制：%s",
			formatCompactProfileBytes(snap.UsedBytes),
			resetText,
			speedText,
		)
	}
	if snap.CurrentSiteStreamMode == mainVideoStreamModeDirect {
		trfOverview += "\n直连免流：当前站点为直连模式，视频流不计入流量配额"
	}
	trfTag := makeProfileVisualTag("trf", trafficTone, remPct, hasQuota)

	// 3. Devices & Concurrent Streams card.
	devPart := fmt.Sprintf("在线 %d 台", snap.OnlineDevices)
	devLimitDesc := fmt.Sprintf("%d 台（不限）", snap.OnlineDevices)
	if snap.MaxDevices > 0 {
		devPart = fmt.Sprintf("设备 %d/%d", snap.OnlineDevices, snap.MaxDevices)
		devLimitDesc = fmt.Sprintf("%d / %d 台", snap.OnlineDevices, snap.MaxDevices)
	}
	streamPart := fmt.Sprintf("播放 %d 路", snap.ActiveStreams)
	streamLimitDesc := fmt.Sprintf("%d 路（不限）", snap.ActiveStreams)
	if snap.MaxConcurrentStreams > 0 {
		streamPart = fmt.Sprintf("播放 %d/%d", snap.ActiveStreams, snap.MaxConcurrentStreams)
		streamLimitDesc = fmt.Sprintf("%d / %d 路", snap.ActiveStreams, snap.MaxConcurrentStreams)
	}
	devTone := "ok"
	if (snap.MaxDevices > 0 && snap.OnlineDevices >= snap.MaxDevices) ||
		(snap.MaxConcurrentStreams > 0 && snap.ActiveStreams >= snap.MaxConcurrentStreams) {
		devTone = "warn"
	}
	devTitle := fmt.Sprintf("%s · %s", devPart, streamPart)
	currentClient := strings.TrimSpace(strings.Trim(strings.Join([]string{snap.ClientName, snap.DeviceName}, " · "), " ·"))
	if currentClient == "" {
		currentClient = "当前播放客户端"
	}
	devTagline := "当前设备：" + currentClient
	devOverview := fmt.Sprintf("在线登录设备：%s\n当前同时播放：%s\n当前使用设备：%s", devLimitDesc, streamLimitDesc, currentClient)
	devTag := makeProfileVisualTag("dev", devTone, 100, false)

	// 4. Current Egress Route card.
	regionLabel := snap.ClientRegion
	if regionLabel == "" {
		regionLabel = "自动识别"
	}
	var routeTitle, routeTagline, routeOverview string
	if snap.CurrentSiteStreamMode == mainVideoStreamModeDirect {
		routeTitle = "线路 · 直连源站"
		routeTagline = fmt.Sprintf("模式：直连免流（视频不计配额）· 归属：%s", regionLabel)
		routeOverview = fmt.Sprintf("当前出口方式：客户端直连源站 / 网盘 CDN\n站点路由模式：直连模式（视频流不消耗中转流量配额）\n当前网络归属：%s", regionLabel)
	} else {
		routeTitle = "线路 · " + snap.NodeName
		if snap.NodePredicted {
			routeTitle = "线路 · 自动（" + snap.NodeName + "）"
		}
		modeLabel := "智能分流"
		switch snap.CurrentSiteMode {
		case edgeRoutingModeEdgeFull:
			modeLabel = "同源单 IP 全链路"
		case edgeRoutingModeMaster:
			modeLabel = "主控直出"
		}
		routeTagline = fmt.Sprintf("模式：%s · 归属：%s", modeLabel, regionLabel)
		routeNodeDesc := snap.NodeName
		if snap.NodePredicted {
			routeNodeDesc = fmt.Sprintf("自动调度（当前运营商优先 %s）", snap.NodeName)
		}
		routeOverview = fmt.Sprintf("当前出口节点：%s\n站点路由模式：%s\n当前网络归属：%s", routeNodeDesc, modeLabel, regionLabel)
	}
	routeTag := makeProfileVisualTag("rte", "ok", 100, false)

	// 5. Admin Notice / Self-service portal card (always retained as requested).
	var noticeTitle, noticeTagline, noticeOverview, noticeTone string
	if snap.Notice != "" {
		noticeTitle = "📢 站长公告"
		noticeTagline = "自助管理页：" + snap.SelfServiceHint
		noticeOverview = fmt.Sprintf("%s\n\n自助管理页：%s\n使用当前分享账号密码登录浏览器自助页，可查看用量明细、切换首选服务器及使用兑换码续期。",
			snap.Notice, snap.SelfServiceHint)
		noticeTone = "notice"
	} else {
		noticeTitle = "🔗 自助管理页"
		noticeTagline = "浏览器访问：" + snap.SelfServiceHint
		noticeOverview = fmt.Sprintf("浏览器打开 %s，使用当前 Emby 分享账号和密码登录，即可查看详细流量统计、管理在线设备、自助切换服务器或使用兑换码续期。",
			snap.SelfServiceHint)
		noticeTone = "self"
	}
	noticeTag := makeProfileVisualTag("ntc", noticeTone, 100, false)

	makeCard := func(id, sortOrder, name, tagline, overview, imgTag string) map[string]any {
		return map[string]any{
			"Name":                    name,
			"OriginalTitle":           name,
			"SortName":                sortOrder + "_" + name,
			"ServerId":                serverID,
			"Id":                      id,
			"ParentId":                shareProfileLibraryID,
			"Etag":                    imgTag,
			"Type":                    "Movie",
			"MediaType":               "Video",
			"IsFolder":                false,
			"LocationType":            "Virtual",
			"ProductionYear":          2026,
			"RunTimeTicks":            int64(60 * 10000000),
			"Overview":                overview,
			"Taglines":                []string{tagline},
			"Genres":                  []string{"云渡个人信息"},
			"ImageTags":               map[string]string{"Primary": imgTag},
			"BackdropImageTags":       []string{imgTag},
			"PrimaryImageAspectRatio": 0.6667,
			"MediaSources":            []any{},
			"UserData": map[string]any{
				"PlaybackPositionTicks": 0,
				"PlayCount":             0,
				"IsFavorite":            false,
				"Played":                false,
				"Key":                   id,
			},
		}
	}

	return []map[string]any{
		makeCard(shareProfileCardExpiryID, "01", expTitle, expTagline, expOverview, expTag),
		makeCard(shareProfileCardTrafficID, "02", trfTitle, trfTagline, trfOverview, trfTag),
		makeCard(shareProfileCardDeviceID, "03", devTitle, devTagline, devOverview, devTag),
		makeCard(shareProfileCardRouteID, "04", routeTitle, routeTagline, routeOverview, routeTag),
		makeCard(shareProfileCardNoticeID, "05", noticeTitle, noticeTagline, noticeOverview, noticeTag),
	}
}

func shareProfileFallbackServerID(siteID int64) string {
	if cached, ok := inPlayerProfileSiteServerIDs.Load(siteID); ok {
		if sid, ok := cached.(string); ok && sid != "" {
			return sid
		}
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("yundu-profile-server:%d", siteID)))
	return hex.EncodeToString(sum[:16])
}

func rememberSiteUpstreamServerID(siteID int64, items []any) string {
	for _, elem := range items {
		if obj, ok := elem.(map[string]any); ok {
			if sid, _ := obj["ServerId"].(string); strings.TrimSpace(sid) != "" {
				sid = strings.TrimSpace(sid)
				inPlayerProfileSiteServerIDs.Store(siteID, sid)
				return sid
			}
		}
	}
	return shareProfileFallbackServerID(siteID)
}

// injectInPlayerProfileViewResponse prepends the virtual personal profile card
// as the FIRST item (index 0) in /Users/{uid}/Views for any authenticated share
// user when enabled in system settings. Running after injectInPlayerSwitchViewResponse
// guarantees the order: [我的, 切服 (if enabled), 真实媒体库...].
func (rt *shareUserRuntime) injectInPlayerProfileViewResponse(
	resp *http.Response,
	upstreamBasePath string,
	shareUser *shareUserState,
	sessionHash string,
	site Site,
	clientIP string,
	virtualServerID string,
) error {
	if rt == nil || shareUser == nil || resp == nil || resp.Request == nil || resp.Request.URL == nil || resp.StatusCode != http.StatusOK || resp.Body == nil {
		return nil
	}
	if !rt.inPlayerProfileEnabled() {
		return nil
	}
	relPath := stripUpstreamBasePath(resp.Request.URL.Path, upstreamBasePath)
	if !isEmbyUserViewsPath(relPath) {
		return nil
	}
	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if !strings.Contains(ct, "json") {
		return nil
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, shareLoginResponseLimit))
	_ = resp.Body.Close()
	if err != nil {
		return err
	}
	decoded := raw
	if strings.EqualFold(strings.TrimSpace(resp.Header.Get("Content-Encoding")), "gzip") {
		gr, gerr := gzip.NewReader(bytes.NewReader(raw))
		if gerr != nil {
			resp.Body = io.NopCloser(bytes.NewReader(raw))
			return nil
		}
		unpacked, rerr := io.ReadAll(io.LimitReader(gr, shareLoginResponseLimit))
		_ = gr.Close()
		if rerr != nil {
			resp.Body = io.NopCloser(bytes.NewReader(raw))
			return nil
		}
		decoded = unpacked
	}

	var payload map[string]any
	if err := json.Unmarshal(decoded, &payload); err != nil {
		resp.Body = io.NopCloser(bytes.NewReader(raw))
		return nil
	}
	items, ok := payload["Items"].([]any)
	if !ok {
		resp.Body = io.NopCloser(bytes.NewReader(raw))
		return nil
	}
	for _, elem := range items {
		if obj, isMap := elem.(map[string]any); isMap {
			if idStr, _ := obj["Id"].(string); isShareProfileLibraryID(idStr) {
				resp.Body = io.NopCloser(bytes.NewReader(raw))
				return nil
			}
		}
	}

	serverID := strings.TrimSpace(virtualServerID)
	if serverID == "" {
		serverID = rememberSiteUpstreamServerID(site.ID, items)
	}
	reqHost := resp.Request.Header.Get("X-Forwarded-Host")
	if reqHost == "" {
		reqHost = resp.Request.Host
	}
	snap := rt.buildInPlayerProfileSnapshot(shareUser, sessionHash, site, clientIP, reqHost)
	profileView := buildInPlayerProfileLibraryDTO(snap, serverID)

	newItems := make([]any, 0, len(items)+1)
	newItems = append(newItems, profileView)
	newItems = append(newItems, items...)
	payload["Items"] = newItems
	if total, ok := payload["TotalRecordCount"].(float64); ok {
		payload["TotalRecordCount"] = int(total) + 1
	} else {
		payload["TotalRecordCount"] = len(newItems)
	}

	encoded, err := json.Marshal(payload)
	if err != nil {
		resp.Body = io.NopCloser(bytes.NewReader(raw))
		return nil
	}
	resp.Body = io.NopCloser(bytes.NewReader(encoded))
	resp.ContentLength = int64(len(encoded))
	resp.Header.Del("Content-Encoding")
	resp.Header.Del("Transfer-Encoding")
	resp.Header.Del("ETag")
	resp.Header.Set("Content-Type", "application/json; charset=utf-8")
	resp.Header.Set("Cache-Control", "no-store")
	resp.Header.Set("Content-Length", strconv.Itoa(len(encoded)))
	return nil
}

// handleInPlayerProfileCardRequest locally serves the virtual personal profile
// library, its 5 status cards, pure visual PNG covers, and auxiliary detail
// endpoints without ever touching upstream Emby servers.
func (rt *shareUserRuntime) handleInPlayerProfileCardRequest(
	w http.ResponseWriter,
	r *http.Request,
	site Site,
	shareUser *shareUserState,
	shareSessionHash string,
	clientIP string,
	virtualServerID string,
) bool {
	if rt == nil || r == nil || r.URL == nil {
		return false
	}
	if !rt.inPlayerProfileEnabled() || !isInPlayerProfileRequest(r) {
		return false
	}

	p := normalizeEmbyRelativePath(r.URL.Path)
	segs := strings.Split(strings.TrimPrefix(p, "/"), "/")
	isRead := r.Method == http.MethodGet || r.Method == http.MethodHead

	// 1. Pure visual PNG cover images (/Items/{virtualID}/Images/{type}[/0]).
	// Uses ONLY the non-PII visual bucket from the tag parameter (or generic
	// default), so tokenless client image fetches work without leaking any
	// user identity or cross-user state.
	if isRead && len(segs) >= 4 && segs[0] == "items" && segs[2] == "images" && isShareProfileAnyVirtualID(segs[1]) {
		imgType := strings.ToLower(segs[3])
		landscape := isShareProfileLibraryID(segs[1]) || imgType == "backdrop" || imgType == "thumb"
		kind, tone, bucket, hasBar := parseProfileVisualTag(r.URL.Query().Get("tag"), profileDefaultKindForID(segs[1]))
		if imgBytes := renderInPlayerProfilePNG(kind, tone, bucket, hasBar, landscape); len(imgBytes) > 0 {
			w.Header().Set("Content-Type", "image/png")
			w.Header().Set("X-Content-Type-Options", "nosniff")
			w.Header().Set("Cache-Control", "private, max-age=300")
			w.Header().Set("Content-Length", strconv.Itoa(len(imgBytes)))
			w.WriteHeader(http.StatusOK)
			if r.Method != http.MethodHead {
				_, _ = w.Write(imgBytes) // #nosec G705 -- rendered PNG served with exact Content-Type and nosniff.
			}
			return true
		}
	}

	// All JSON & state endpoints strictly require an authenticated share session.
	if shareUser == nil {
		writeShareJSONError(w, http.StatusUnauthorized, "请先登录后再查看个人信息")
		return true
	}

	serverID := strings.TrimSpace(virtualServerID)
	if serverID == "" {
		serverID = shareProfileFallbackServerID(site.ID)
	}
	snap := rt.buildInPlayerProfileSnapshot(shareUser, shareSessionHash, site, clientIP, r.Host)
	cards := buildInPlayerProfileCardDTOs(snap, serverID)

	// 2. Favorite toggle on profile cards -> harmless no-op so players never error.
	if (r.Method == http.MethodPost || r.Method == http.MethodDelete) &&
		len(segs) == 4 && segs[0] == "users" && segs[2] == "favoriteitems" && isShareProfileAnyVirtualID(segs[3]) {
		writeInPlayerSwitchJSON(w, http.StatusOK, map[string]any{
			"PlaybackPositionTicks": 0,
			"PlayCount":             0,
			"IsFavorite":            false,
			"Played":                false,
			"Key":                   strings.ToLower(strings.TrimSpace(segs[3])),
		})
		return true
	}

	// 3. List endpoints (/Users/{uid}/Items, /Items, /Users/{uid}/Items/Latest).
	if isRead && ((len(segs) == 1 && segs[0] == "items") ||
		(len(segs) == 3 && segs[0] == "users" && segs[2] == "items") ||
		(len(segs) == 4 && segs[0] == "users" && segs[2] == "items" && segs[3] == "latest")) {
		isLatest := len(segs) == 4 && segs[3] == "latest"
		q := r.URL.Query()
		parentID := strings.TrimSpace(q.Get("ParentId"))
		if parentID == "" {
			parentID = strings.TrimSpace(q.Get("parentId"))
		}
		if parentID == "" {
			parentID = strings.TrimSpace(q.Get("AncestorIds"))
		}
		idsParam := strings.TrimSpace(q.Get("Ids"))
		if idsParam == "" {
			idsParam = strings.TrimSpace(q.Get("ids"))
		}

		var allItems []any
		if isShareProfileLibraryID(parentID) {
			allItems = make([]any, 0, len(cards))
			for _, card := range cards {
				allItems = append(allItems, card)
			}
		} else if idsParam != "" {
			for _, part := range strings.Split(idsParam, ",") {
				trimmed := strings.ToLower(strings.TrimSpace(part))
				if isShareProfileLibraryID(trimmed) {
					allItems = append(allItems, buildInPlayerProfileLibraryDTO(snap, serverID))
					continue
				}
				for _, card := range cards {
					if id, _ := card["Id"].(string); id == trimmed {
						allItems = append(allItems, card)
						break
					}
				}
			}
		}
		if allItems != nil {
			total := len(allItems)
			startIndex := 0
			if rawStart := strings.TrimSpace(q.Get("StartIndex")); rawStart != "" {
				if n, err := strconv.Atoi(rawStart); err == nil && n > 0 {
					startIndex = n
				}
			}
			paged := allItems
			if startIndex >= len(paged) {
				paged = []any{}
			} else if startIndex > 0 {
				paged = paged[startIndex:]
			}
			if rawLimit := strings.TrimSpace(q.Get("Limit")); rawLimit != "" {
				if n, err := strconv.Atoi(rawLimit); err == nil && n >= 0 && n < len(paged) {
					paged = paged[:n]
				}
			}
			if isLatest {
				writeInPlayerSwitchJSON(w, http.StatusOK, paged)
			} else {
				writeInPlayerSwitchJSON(w, http.StatusOK, map[string]any{
					"Items":            paged,
					"TotalRecordCount": total,
					"StartIndex":       startIndex,
				})
			}
			return true
		}
	}

	// 4. Single-item detail (/Users/{uid}/Items/{virtualID} or /Items/{virtualID}).
	if isRead && ((len(segs) == 4 && segs[0] == "users" && segs[2] == "items" && isShareProfileAnyVirtualID(segs[3])) ||
		(len(segs) == 2 && segs[0] == "items" && isShareProfileAnyVirtualID(segs[1]))) {
		idSeg := strings.ToLower(strings.TrimSpace(segs[len(segs)-1]))
		if isShareProfileLibraryID(idSeg) {
			writeInPlayerSwitchJSON(w, http.StatusOK, buildInPlayerProfileLibraryDTO(snap, serverID))
			return true
		}
		for _, card := range cards {
			if id, _ := card["Id"].(string); id == idSeg {
				writeInPlayerSwitchJSON(w, http.StatusOK, card)
				return true
			}
		}
	}

	// 5. Auxiliary metadata requests when a player opens a profile card detail page.
	if len(segs) >= 3 && (segs[0] == "items" || segs[0] == "movies" || segs[0] == "shows") && isShareProfileAnyVirtualID(segs[1]) {
		switch segs[2] {
		case "playbackinfo":
			writeInPlayerSwitchJSON(w, http.StatusOK, map[string]any{
				"MediaSources":  []any{},
				"PlaySessionId": "yundu-profile",
			})
			return true
		case "similar", "intros", "additionalparts":
			writeInPlayerSwitchJSON(w, http.StatusOK, map[string]any{"Items": []any{}, "TotalRecordCount": 0, "StartIndex": 0})
			return true
		case "localtrailers", "specialfeatures":
			writeInPlayerSwitchJSON(w, http.StatusOK, []any{})
			return true
		case "thememedia", "themevideos", "themesongs":
			writeInPlayerSwitchJSON(w, http.StatusOK, map[string]any{
				"ThemeVideosResult":     map[string]any{"Items": []any{}, "TotalRecordCount": 0},
				"ThemeSongsResult":      map[string]any{"Items": []any{}, "TotalRecordCount": 0},
				"SoundtrackSongsResult": map[string]any{"Items": []any{}, "TotalRecordCount": 0},
			})
			return true
		}
	}
	if len(segs) == 5 && segs[0] == "users" && segs[2] == "items" && isShareProfileAnyVirtualID(segs[3]) {
		switch segs[4] {
		case "localtrailers", "specialfeatures":
			writeInPlayerSwitchJSON(w, http.StatusOK, []any{})
			return true
		case "intros", "additionalparts", "similar":
			writeInPlayerSwitchJSON(w, http.StatusOK, map[string]any{"Items": []any{}, "TotalRecordCount": 0, "StartIndex": 0})
			return true
		}
	}
	if len(segs) >= 2 && segs[0] == "videos" && isShareProfileAnyVirtualID(segs[1]) {
		writeShareJSONError(w, http.StatusNotFound, "此卡片仅用于展示账号信息，无需播放")
		return true
	}

	return false
}

func renderInPlayerProfilePNG(kind, tone string, bucket int, hasBar, landscape bool) []byte {
	cacheKey := fmt.Sprintf("%s:%s:%d:%t:%t", kind, tone, bucket, hasBar, landscape)
	if cached, ok := inPlayerProfilePNGCache.Load(cacheKey); ok {
		if data, ok := cached.([]byte); ok {
			return data
		}
	}

	w, h := 400, 600
	if landscape {
		w, h = 640, 360
	}
	img := image.NewNRGBA(image.Rect(0, 0, w, h))

	var c0, c1, accent color.NRGBA
	switch {
	case tone == "danger":
		c0 = color.NRGBA{R: 69, G: 18, B: 28, A: 255}
		c1 = color.NRGBA{R: 153, G: 27, B: 48, A: 255}
		accent = color.NRGBA{R: 251, G: 113, B: 133, A: 255}
	case tone == "warn":
		c0 = color.NRGBA{R: 66, G: 40, B: 16, A: 255}
		c1 = color.NRGBA{R: 146, G: 84, B: 22, A: 255}
		accent = color.NRGBA{R: 251, G: 191, B: 36, A: 255}
	case kind == "exp":
		c0 = color.NRGBA{R: 28, G: 34, B: 74, A: 255}
		c1 = color.NRGBA{R: 55, G: 76, B: 148, A: 255}
		accent = color.NRGBA{R: 129, G: 140, B: 248, A: 255}
	case kind == "trf":
		c0 = color.NRGBA{R: 11, G: 58, B: 64, A: 255}
		c1 = color.NRGBA{R: 15, G: 118, B: 110, A: 255}
		accent = color.NRGBA{R: 45, G: 212, B: 191, A: 255}
	case kind == "dev":
		c0 = color.NRGBA{R: 18, G: 44, B: 74, A: 255}
		c1 = color.NRGBA{R: 30, G: 90, B: 146, A: 255}
		accent = color.NRGBA{R: 96, G: 165, B: 250, A: 255}
	case kind == "rte":
		c0 = color.NRGBA{R: 46, G: 24, B: 74, A: 255}
		c1 = color.NRGBA{R: 92, G: 46, B: 148, A: 255}
		accent = color.NRGBA{R: 192, G: 132, B: 252, A: 255}
	case kind == "ntc":
		if tone == "notice" {
			c0 = color.NRGBA{R: 68, G: 44, B: 18, A: 255}
			c1 = color.NRGBA{R: 138, G: 92, B: 24, A: 255}
			accent = color.NRGBA{R: 252, G: 211, B: 77, A: 255}
		} else {
			c0 = color.NRGBA{R: 26, G: 46, B: 66, A: 255}
			c1 = color.NRGBA{R: 46, G: 84, B: 116, A: 255}
			accent = color.NRGBA{R: 125, G: 211, B: 252, A: 255}
		}
	default: // lib healthy
		c0 = color.NRGBA{R: 15, G: 32, B: 62, A: 255}
		c1 = color.NRGBA{R: 20, G: 96, B: 132, A: 255}
		accent = color.NRGBA{R: 56, G: 189, B: 248, A: 255}
	}

	cx := float64(w) / 2
	cy := float64(h) * 0.46
	if !hasBar {
		cy = float64(h) / 2
	}
	minDim := math.Min(float64(w), float64(h))
	ringR := minDim * 0.24
	ringThickness := minDim * 0.028

	for y := 0; y < h; y++ {
		fy := float64(y) / float64(h)
		for x := 0; x < w; x++ {
			fx := float64(x) / float64(w)
			t := 0.55*fx + 0.45*fy
			r := uint8(float64(c0.R)*(1-t) + float64(c1.R)*t)
			g := uint8(float64(c0.G)*(1-t) + float64(c1.G)*t)
			b := uint8(float64(c0.B)*(1-t) + float64(c1.B)*t)

			dist := math.Hypot(float64(x)-cx, float64(y)-cy)
			if dist < ringR*1.85 {
				glow := (1 - dist/(ringR*1.85)) * 0.16
				r = blendByte(r, accent.R, glow)
				g = blendByte(g, accent.G, glow)
				b = blendByte(b, accent.B, glow)
			}
			if math.Abs(dist-ringR) <= ringThickness/2 {
				r = blendByte(r, 255, 0.88)
				g = blendByte(g, 255, 0.88)
				b = blendByte(b, 255, 0.88)
			} else if dist < ringR-ringThickness/2 {
				r = blendByte(r, 255, 0.08)
				g = blendByte(g, 255, 0.08)
				b = blendByte(b, 255, 0.08)
			}
			if y < 6 || y >= h-6 {
				r = blendByte(r, accent.R, 0.85)
				g = blendByte(g, accent.G, 0.85)
				b = blendByte(b, accent.B, 0.85)
			}
			img.SetNRGBA(x, y, color.NRGBA{R: r, G: g, B: b, A: 255})
		}
	}

	white := color.NRGBA{R: 255, G: 255, B: 255, A: 255}
	stroke := ringR * 0.14
	switch kind {
	case "exp":
		// Crisp clock hands inside emblem.
		drawCircleOutline(img, cx, cy, ringR*0.44, stroke*0.85, white)
		drawThickSegment(img, cx, cy, cx, cy-ringR*0.28, stroke*0.95, white)
		drawThickSegment(img, cx, cy, cx+ringR*0.22, cy+ringR*0.10, stroke*0.95, white)
	case "trf":
		// Crisp 3-bar ascending meter.
		drawThickSegment(img, cx-ringR*0.28, cy+ringR*0.32, cx-ringR*0.28, cy+ringR*0.06, stroke*1.35, white)
		drawThickSegment(img, cx, cy+ringR*0.32, cx, cy-ringR*0.14, stroke*1.35, white)
		drawThickSegment(img, cx+ringR*0.28, cy+ringR*0.32, cx+ringR*0.28, cy-ringR*0.32, stroke*1.35, white)
	case "dev":
		// Monitor + stand emblem.
		x1, x2 := cx-ringR*0.42, cx+ringR*0.42
		y1, y2 := cy-ringR*0.30, cy+ringR*0.16
		drawThickSegment(img, x1, y1, x2, y1, stroke*0.9, white)
		drawThickSegment(img, x2, y1, x2, y2, stroke*0.9, white)
		drawThickSegment(img, x2, y2, x1, y2, stroke*0.9, white)
		drawThickSegment(img, x1, y2, x1, y1, stroke*0.9, white)
		drawThickSegment(img, cx, y2, cx, cy+ringR*0.34, stroke*0.9, white)
		drawThickSegment(img, cx-ringR*0.24, cy+ringR*0.34, cx+ringR*0.24, cy+ringR*0.34, stroke*0.9, white)
	case "rte":
		// Connected 3-node relay triangle.
		ax, ay := cx-ringR*0.36, cy+ringR*0.24
		bx, by := cx+ringR*0.36, cy+ringR*0.24
		tx, ty := cx, cy-ringR*0.34
		drawThickSegment(img, ax, ay, tx, ty, stroke*0.75, white)
		drawThickSegment(img, bx, by, tx, ty, stroke*0.75, white)
		drawThickSegment(img, ax, ay, bx, by, stroke*0.75, white)
		drawFilledCircle(img, ax, ay, stroke*0.95, white)
		drawFilledCircle(img, bx, by, stroke*0.95, white)
		drawFilledCircle(img, tx, ty, stroke*1.05, accent)
	case "ntc":
		// Clean info / megaphone exclamation mark.
		drawThickSegment(img, cx, cy-ringR*0.34, cx, cy+ringR*0.10, stroke*1.35, white)
		drawFilledCircle(img, cx, cy+ringR*0.32, stroke*0.85, white)
	default:
		// User silhouette (head + shoulders arc).
		drawFilledCircle(img, cx, cy-ringR*0.20, ringR*0.20, white)
		drawArcOutline(img, cx, cy+ringR*0.44, ringR*0.44, stroke*1.1, math.Pi*1.16, math.Pi*1.84, white)
	}

	if hasBar {
		barW := float64(w) * 0.56
		barH := math.Max(10, minDim*0.036)
		barX := (float64(w) - barW) / 2
		barY := float64(h) * 0.80
		drawRoundedBar(img, barX, barY, barW, barH, color.NRGBA{R: 255, G: 255, B: 255, A: 55})
		fillRatio := float64(bucket) / 100.0
		if fillRatio > 0 {
			fillW := math.Max(barH, barW*fillRatio)
			if fillW > barW {
				fillW = barW
			}
			drawRoundedBar(img, barX, barY, fillW, barH, accent)
		}
	}

	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return nil
	}
	data := buf.Bytes()
	inPlayerProfilePNGCache.Store(cacheKey, data)
	return data
}

func drawFilledCircle(img *image.NRGBA, cx, cy, r float64, c color.NRGBA) {
	b := img.Bounds()
	minX := max(b.Min.X, int(math.Floor(cx-r-1)))
	maxX := min(b.Max.X-1, int(math.Ceil(cx+r+1)))
	minY := max(b.Min.Y, int(math.Floor(cy-r-1)))
	maxY := min(b.Max.Y-1, int(math.Ceil(cy+r+1)))
	for y := minY; y <= maxY; y++ {
		for x := minX; x <= maxX; x++ {
			if math.Hypot(float64(x)-cx, float64(y)-cy) <= r {
				img.SetNRGBA(x, y, c)
			}
		}
	}
}

func drawCircleOutline(img *image.NRGBA, cx, cy, r, thickness float64, c color.NRGBA) {
	b := img.Bounds()
	half := thickness / 2
	minX := max(b.Min.X, int(math.Floor(cx-r-half-1)))
	maxX := min(b.Max.X-1, int(math.Ceil(cx+r+half+1)))
	minY := max(b.Min.Y, int(math.Floor(cy-r-half-1)))
	maxY := min(b.Max.Y-1, int(math.Ceil(cy+r+half+1)))
	for y := minY; y <= maxY; y++ {
		for x := minX; x <= maxX; x++ {
			if math.Abs(math.Hypot(float64(x)-cx, float64(y)-cy)-r) <= half {
				img.SetNRGBA(x, y, c)
			}
		}
	}
}

func drawArcOutline(img *image.NRGBA, cx, cy, r, thickness, startRad, endRad float64, c color.NRGBA) {
	b := img.Bounds()
	half := thickness / 2
	minX := max(b.Min.X, int(math.Floor(cx-r-half-1)))
	maxX := min(b.Max.X-1, int(math.Ceil(cx+r+half+1)))
	minY := max(b.Min.Y, int(math.Floor(cy-r-half-1)))
	maxY := min(b.Max.Y-1, int(math.Ceil(cy+r+half+1)))
	for y := minY; y <= maxY; y++ {
		for x := minX; x <= maxX; x++ {
			dx := float64(x) - cx
			dy := float64(y) - cy
			if math.Abs(math.Hypot(dx, dy)-r) > half {
				continue
			}
			ang := math.Atan2(dy, dx)
			if ang < 0 {
				ang += 2 * math.Pi
			}
			if ang >= startRad && ang <= endRad {
				img.SetNRGBA(x, y, c)
			}
		}
	}
}

func drawRoundedBar(img *image.NRGBA, x, y, w, h float64, c color.NRGBA) {
	if w <= 0 || h <= 0 {
		return
	}
	b := img.Bounds()
	rad := h / 2
	alpha := float64(c.A) / 255.0
	minX := max(b.Min.X, int(math.Floor(x)))
	maxX := min(b.Max.X-1, int(math.Ceil(x+w)))
	minY := max(b.Min.Y, int(math.Floor(y)))
	maxY := min(b.Max.Y-1, int(math.Ceil(y+h)))
	leftCX := x + rad
	rightCX := x + w - rad
	midCY := y + rad
	for py := minY; py <= maxY; py++ {
		for px := minX; px <= maxX; px++ {
			fx, fy := float64(px), float64(py)
			inside := false
			if fx >= leftCX && fx <= rightCX && fy >= y && fy <= y+h {
				inside = true
			} else if math.Hypot(fx-leftCX, fy-midCY) <= rad || math.Hypot(fx-rightCX, fy-midCY) <= rad {
				inside = true
			}
			if !inside {
				continue
			}
			if c.A == 255 {
				img.SetNRGBA(px, py, c)
			} else {
				cur := img.NRGBAAt(px, py)
				img.SetNRGBA(px, py, color.NRGBA{
					R: blendByte(cur.R, c.R, alpha),
					G: blendByte(cur.G, c.G, alpha),
					B: blendByte(cur.B, c.B, alpha),
					A: 255,
				})
			}
		}
	}
}
