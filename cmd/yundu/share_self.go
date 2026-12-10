package main

// Self-service for share users: a friend signs in to the panel with the same
// share account they use in Emby and sees only their own account. The share
// session is a separate cookie signed with a key derived from JWT_SECRET; it
// is never accepted by the administrator middleware, so it cannot reach any
// management endpoint.

import (
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"
)

const (
	shareSessionCookie   = "yundu_share_session"
	shareSessionDuration = 30 * 24 * time.Hour
)

func shareSessionKey() []byte {
	sum := sha256.Sum256(append([]byte("yundu-share-session:v1:"), jwtSecret...))
	return sum[:]
}

// shareSessionFingerprint ties a session to the current password hash, so a
// password change signs every self-service session out.
func shareSessionFingerprint(passwordHash string) string {
	sum := sha256.Sum256([]byte(passwordHash))
	return hex.EncodeToString(sum[:8])
}

func signShareSession(userID int64, passwordHash string, issued time.Time) string {
	payload := strconv.FormatInt(userID, 10) + "." + strconv.FormatInt(issued.Unix(), 10) + "." + shareSessionFingerprint(passwordHash)
	mac := hmac.New(sha256.New, shareSessionKey())
	mac.Write([]byte(payload))
	return base64.RawURLEncoding.EncodeToString([]byte(payload)) + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (a *App) shareSessionUser(r *http.Request) (*storedShareUser, error) {
	cookie, err := r.Cookie(shareSessionCookie)
	if err != nil || cookie.Value == "" || len(cookie.Value) > 512 {
		return nil, errors.New("no share session")
	}
	encoded, signature, ok := strings.Cut(cookie.Value, ".")
	if !ok {
		return nil, errors.New("malformed share session")
	}
	payload, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return nil, err
	}
	gotSig, err := base64.RawURLEncoding.DecodeString(signature)
	if err != nil {
		return nil, err
	}
	mac := hmac.New(sha256.New, shareSessionKey())
	mac.Write(payload)
	if !hmac.Equal(gotSig, mac.Sum(nil)) {
		return nil, errors.New("bad share session signature")
	}
	parts := strings.Split(string(payload), ".")
	if len(parts) != 3 {
		return nil, errors.New("malformed share session")
	}
	userID, err1 := strconv.ParseInt(parts[0], 10, 64)
	issued, err2 := strconv.ParseInt(parts[1], 10, 64)
	if err1 != nil || err2 != nil || time.Since(time.Unix(issued, 0)) > shareSessionDuration {
		return nil, errors.New("expired share session")
	}
	var hash string
	if err := a.db.db.QueryRow(`SELECT password_hash FROM share_users WHERE id=?`, userID).Scan(&hash); err != nil {
		return nil, err
	}
	if !hmac.Equal([]byte(parts[2]), []byte(shareSessionFingerprint(hash))) {
		return nil, errors.New("share session revoked")
	}
	return a.db.getShareUser(userID)
}

func (a *App) setShareSessionCookie(w http.ResponseWriter, r *http.Request, value string, maxAge int) {
	// #nosec G124 -- same HTTP compatibility rules as the administrator session cookie.
	http.SetCookie(w, &http.Cookie{
		Name:     shareSessionCookie,
		Value:    value,
		Path:     "/",
		MaxAge:   maxAge,
		Secure:   requestIsHTTPS(r, a.trustedProxies),
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
	})
}

// POST /api/me/login
func (a *App) handleShareSelfLogin(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodPost {
		a.jsonErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"` // #nosec G117 -- request-only credential DTO.
	}
	if err := decodeJSONBody(w, r, &req); err != nil {
		a.jsonErr(w, http.StatusBadRequest, "invalid request")
		return
	}
	username := strings.TrimSpace(req.Username)
	var id int64
	var hash string
	err := a.db.db.QueryRow(`SELECT id, password_hash FROM share_users WHERE username=? COLLATE NOCASE`, username).Scan(&id, &hash)
	if errors.Is(err, sql.ErrNoRows) {
		// Not a share account: the login page then tries the administrator login.
		a.jsonResponse(w, http.StatusNotFound, map[string]any{"error": "not a share account", "share_account": false})
		return
	}
	if err != nil {
		a.jsonErr(w, http.StatusInternalServerError, "登录暂时不可用")
		return
	}
	client := "share|" + requestClientKey(r, a.trustedProxies)
	now := time.Now()
	if allowed, retryAfter := a.limiter().allow(client, now); !allowed {
		a.authRateLimitErr(w, "登录失败次数过多，请稍后再试", retryAfter)
		return
	}
	if bcrypt.CompareHashAndPassword([]byte(hash), []byte(req.Password)) != nil {
		if blocked, retryAfter := a.limiter().recordFailure(client, now); blocked {
			a.authRateLimitErr(w, "登录失败次数过多，请稍后再试", retryAfter)
			return
		}
		a.jsonErr(w, http.StatusUnauthorized, "用户名或密码错误")
		return
	}
	a.limiter().reset(client)
	a.setShareSessionCookie(w, r, signShareSession(id, hash, now), int(shareSessionDuration.Seconds()))
	a.jsonOK(w, map[string]any{"username": username, "share_account": true})
}

// POST /api/me/logout
func (a *App) handleShareSelfLogout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		a.jsonErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	a.setShareSessionCookie(w, r, "", -1)
	a.jsonOK(w, map[string]bool{"logged_out": true})
}

type shareSelfSite struct {
	SiteID       int64    `json:"site_id"`
	Name         string   `json:"name"`
	Enabled      bool     `json:"enabled"`
	Active       bool     `json:"active"`
	DirectStream bool     `json:"direct_stream,omitempty"`
	Addresses    []string `json:"addresses"`
	RouteAddress string   `json:"route_address,omitempty"`
}

type shareSelfNetwork struct {
	ClientIP      string `json:"client_ip"`
	Region        string `json:"region"`
	ISP           string `json:"isp"`
	ISPGroup      string `json:"isp_group"`
	ISPLabel      string `json:"isp_label"`
	NonMainlandCN bool   `json:"non_mainland_cn"`
	NodeName      string `json:"node_name"`
	Blocked       bool   `json:"blocked"`
	BlockReason   string `json:"block_reason,omitempty"`
}

type shareSelfEdgeIPAlert struct {
	NodeName     string `json:"node_name"`
	ExpectedIP   string `json:"expected_ip"`
	ActualIP     string `json:"actual_ip"`
	ActualRegion string `json:"actual_region,omitempty"`
	ActualISP    string `json:"actual_isp,omitempty"`
	DirectRule   string `json:"direct_rule,omitempty"`
	OccurredAt   string `json:"occurred_at"`
}

type shareSelfView struct {
	ShareUser
	Servers     []shareSelfSite       `json:"servers"`
	Network     *shareSelfNetwork     `json:"network,omitempty"`
	EdgeIPAlert *shareSelfEdgeIPAlert `json:"edge_ip_alert,omitempty"`
}

type shareSelfOrderResponse struct {
	shareSelfView
	Revoked  int `json:"revoked"`
	Draining int `json:"draining"`
	Seamless int `json:"seamless"`
}

func (a *App) buildShareSelfNetwork(r *http.Request) *shareSelfNetwork {
	if r == nil {
		return nil
	}
	clientIP := requestClientKey(r, a.trustedProxies)
	if clientIP == "" || clientIP == "unknown" {
		return nil
	}
	if a.pm != nil && a.pm.edges != nil {
		d := a.pm.edges.selectNodeForIP(clientIP)
		return &shareSelfNetwork{
			ClientIP:      clientIP,
			Region:        d.Region,
			ISP:           d.ISP,
			ISPGroup:      d.ISPGroup,
			ISPLabel:      d.ISPLabel,
			NonMainlandCN: d.NonMainlandCN,
			NodeName:      d.NodeName,
			Blocked:       d.Blocked,
			BlockReason:   d.BlockReason,
		}
	}
	return &shareSelfNetwork{
		ClientIP: clientIP,
		ISPGroup: ispGroupOther,
		ISPLabel: ispGroupLabel(ispGroupOther),
		NodeName: "主机",
	}
}

func (a *App) buildShareSelfDirectRule(r *http.Request) string {
	host := strings.TrimSpace(a.routeDomain)
	if host == "" {
		host = strings.TrimSpace(a.panelHost)
	}
	if host == "" && r != nil {
		host = requestPublicHost(r.Host)
	}
	host = strings.TrimPrefix(strings.ToLower(strings.TrimSpace(host)), "*.")
	if host == "" || host == "localhost" || normalizeRawIPString(host) != "" {
		return ""
	}
	return host
}

func (a *App) buildShareSelfView(user *storedShareUser, r *http.Request) shareSelfView {
	origin := a.shareTextOrigin(r)
	view := shareSelfView{
		ShareUser: a.shareUserView(user, false, origin),
		Network:   a.buildShareSelfNetwork(r),
	}
	if a.pm != nil && a.pm.edges != nil {
		if alert := a.pm.edges.latestIPMismatchAlert(user.ID, time.Now()); alert != nil {
			view.EdgeIPAlert = &shareSelfEdgeIPAlert{
				NodeName:     alert.NodeName,
				ExpectedIP:   alert.ExpectedIP,
				ActualIP:     alert.ActualIP,
				ActualRegion: alert.ActualRegion,
				ActualISP:    alert.ActualISP,
				DirectRule:   a.buildShareSelfDirectRule(r),
				OccurredAt:   alert.OccurredAt.Format(time.RFC3339),
			}
		}
	}
	if view.Status == "active" {
		if dm := a.buildShareUserDanmakuSources(user, origin); len(dm) > 0 {
			view.DanmakuSources = dm
		}
	}
	if a.pm != nil && a.pm.shares != nil {
		if sessions, err := a.pm.shares.listSessions(user.ID); err == nil {
			view.Sessions = sessions
		}
	}
	view.Note = ""
	view.Servers = make([]shareSelfSite, 0, len(view.Sites))
	for _, assigned := range view.Sites {
		site, err := a.db.GetSite(assigned.SiteID)
		if err != nil {
			continue
		}
		addresses := []string{}
		if site.Enabled {
			addresses = a.siteProxyLinesFrom(*site, origin)
		}
		// NEP Share per-server route address: the user's fixed route plus
		// /emby/<selector>, reaching this site directly without switching
		// the preferred site. Only for users with a personal route.
		routeAddress := ""
		if site.Enabled && view.RoutePrefix != "" && view.RouteURL != "" {
			if selector := routeSiteSelector(*site); selector != "" {
				routeAddress = strings.TrimRight(view.RouteURL, "/") + "/" + selector
			}
		}
		view.Servers = append(view.Servers, shareSelfSite{
			SiteID:       site.ID,
			Name:         site.Name,
			Enabled:      site.Enabled,
			Active:       assigned.Active,
			DirectStream: site.MainVideoStreamMode == mainVideoStreamModeDirect,
			Addresses:    addresses,
			RouteAddress: routeAddress,
		})
	}
	for i := range view.Sites {
		view.Sites[i].SiteAccountID = 0
		view.Sites[i].AccountName = ""
	}
	return view
}

// GET /api/me, PUT /api/me/sites/order, POST /api/me/kick, POST /api/me/password
func (a *App) handleShareSelf(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	user, err := a.shareSessionUser(r)
	if err != nil {
		a.jsonErr(w, http.StatusUnauthorized, "请先登录")
		return
	}
	if stateChangingMethod(r.Method) && !requestHasSameOrigin(r) {
		a.jsonErr(w, http.StatusForbidden, "same-origin request required")
		return
	}
	action := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/me"), "/")
	switch action {
	case "":
		if r.Method != http.MethodGet {
			a.jsonErr(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		a.jsonOK(w, a.buildShareSelfView(user, r))
	case "sites/order":
		if r.Method != http.MethodPut {
			a.jsonErr(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		var req struct {
			SiteIDs []int64 `json:"site_ids"`
		}
		if err := decodeJSONBody(w, r, &req); err != nil {
			a.jsonErr(w, http.StatusBadRequest, "invalid request")
			return
		}
		if len(req.SiteIDs) != len(user.Sites) || len(req.SiteIDs) == 0 {
			a.jsonErr(w, http.StatusBadRequest, "服务器排序列表不完整")
			return
		}
		allowed := make(map[int64]bool, len(user.Sites))
		for _, site := range user.Sites {
			allowed[site.SiteID] = true
		}
		seen := make(map[int64]bool, len(req.SiteIDs))
		for _, siteID := range req.SiteIDs {
			if !allowed[siteID] || seen[siteID] {
				a.jsonErr(w, http.StatusBadRequest, "服务器排序列表无效")
				return
			}
			seen[siteID] = true
		}
		tx, err := a.db.db.Begin()
		if err != nil {
			a.jsonErr(w, http.StatusInternalServerError, "排序保存失败")
			return
		}
		defer tx.Rollback()
		for index, siteID := range req.SiteIDs {
			if _, err := tx.Exec(`UPDATE share_user_sites SET sort_order=? WHERE share_user_id=? AND site_id=?`, index+1, user.ID, siteID); err != nil {
				a.jsonErr(w, http.StatusInternalServerError, "排序保存失败")
				return
			}
		}
		if err := tx.Commit(); err != nil {
			a.jsonErr(w, http.StatusInternalServerError, "排序保存失败")
			return
		}
		a.reloadShareUsers()
		revoked, draining, seamless := 0, 0, 0
		if a.pm != nil && a.pm.shares != nil {
			revoked, draining, seamless = a.pm.shares.reconcileSiteSwitch(user.ID, false)
		}
		updated, err := a.db.getShareUser(user.ID)
		if err != nil {
			updated = user
		}
		a.jsonOK(w, shareSelfOrderResponse{
			shareSelfView: a.buildShareSelfView(updated, r),
			Revoked:       revoked,
			Draining:      draining,
			Seamless:      seamless,
		})
	case "kick":
		if r.Method != http.MethodPost {
			a.jsonErr(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		count := 0
		if a.pm != nil && a.pm.shares != nil {
			if count, err = a.pm.shares.revokeSessions(user.ID, 0, nil); err != nil {
				a.jsonErr(w, http.StatusInternalServerError, "操作失败")
				return
			}
		}
		a.jsonOK(w, map[string]int{"revoked": count})
	case "password":
		if r.Method != http.MethodPost {
			a.jsonErr(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		var req struct {
			Current string `json:"current_password"` // #nosec G117 -- request-only credential DTO.
			Next    string `json:"new_password"`     // #nosec G117 -- request-only credential DTO.
		}
		if err := decodeJSONBody(w, r, &req); err != nil {
			a.jsonErr(w, http.StatusBadRequest, "invalid request")
			return
		}
		var hash string
		if err := a.db.db.QueryRow(`SELECT password_hash FROM share_users WHERE id=?`, user.ID).Scan(&hash); err != nil || bcrypt.CompareHashAndPassword([]byte(hash), []byte(req.Current)) != nil {
			a.jsonErr(w, http.StatusBadRequest, "当前密码不正确")
			return
		}
		if len([]rune(req.Next)) < 4 || len(req.Next) > 72 {
			a.jsonErr(w, http.StatusBadRequest, "新密码需要 4–72 个字符")
			return
		}
		newHash, err := bcrypt.GenerateFromPassword([]byte(req.Next), bcrypt.DefaultCost)
		if err != nil {
			a.jsonErr(w, http.StatusInternalServerError, "操作失败")
			return
		}
		cipher, err := encryptSiteAccountSecret(req.Next)
		if err != nil {
			a.jsonErr(w, http.StatusInternalServerError, "操作失败")
			return
		}
		if _, err := a.db.db.Exec(`UPDATE share_users SET password_hash=?, password_ciphertext=?, updated_at=CURRENT_TIMESTAMP WHERE id=?`, string(newHash), cipher, user.ID); err != nil {
			a.jsonErr(w, http.StatusInternalServerError, "操作失败")
			return
		}
		a.reloadShareUsers()
		if a.pm != nil && a.pm.shares != nil {
			_, _ = a.pm.shares.revokeSessions(user.ID, 0, nil)
		}
		// Keep this browser signed in with the new password.
		a.setShareSessionCookie(w, r, signShareSession(user.ID, string(newHash), time.Now()), int(shareSessionDuration.Seconds()))
		a.jsonOK(w, map[string]bool{"changed": true})
	case "redeem":
		a.handleShareSelfRedeem(w, r, user)
	default:
		if strings.HasPrefix(action, "sessions/") && strings.HasSuffix(action, "/kick") {
			if r.Method != http.MethodPost {
				a.jsonErr(w, http.StatusMethodNotAllowed, "method not allowed")
				return
			}
			sessionID := strings.TrimSuffix(strings.TrimPrefix(action, "sessions/"), "/kick")
			if strings.Contains(sessionID, "/") || strings.TrimSpace(sessionID) == "" {
				a.jsonErr(w, http.StatusNotFound, "not found")
				return
			}
			revoked := false
			if a.pm != nil && a.pm.shares != nil {
				revoked, err = a.pm.shares.revokeUserSession(user.ID, sessionID)
				if err != nil {
					a.jsonErr(w, http.StatusInternalServerError, "操作失败")
					return
				}
			}
			if !revoked {
				a.jsonErr(w, http.StatusNotFound, "设备会话不存在或已下线")
				return
			}
			a.jsonOK(w, map[string]bool{"revoked": true})
			return
		}
		a.jsonErr(w, http.StatusNotFound, "not found")
	}
}
