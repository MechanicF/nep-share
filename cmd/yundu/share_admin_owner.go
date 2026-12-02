package main

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"

	"golang.org/x/crypto/bcrypt"
)

const (
	adminShareDefaultNote   = "管理员自用观影账号"
	adminSharePasswordLen   = 12
)

// syncAllSitesShareUserTx appends every site in `sites` not yet assigned to
// userID into `share_user_sites`, preserving existing sort_order and any
// per-site upstream account selection.
func syncAllSitesShareUserTx(tx *sql.Tx, userID int64) error {
	if tx == nil || userID <= 0 {
		return nil
	}
	var maxOrder int
	_ = tx.QueryRow(`SELECT COALESCE(MAX(sort_order), 0) FROM share_user_sites WHERE share_user_id=?`, userID).Scan(&maxOrder)
	rows, err := tx.Query(`
		SELECT s.id
		FROM sites s
		LEFT JOIN share_user_sites a ON a.site_id = s.id AND a.share_user_id = ?
		WHERE a.site_id IS NULL
		ORDER BY s.sort_order ASC, s.id ASC
	`, userID)
	if err != nil {
		return err
	}
	var missing []int64
	for rows.Next() {
		var siteID int64
		if err := rows.Scan(&siteID); err != nil {
			rows.Close()
			return err
		}
		missing = append(missing, siteID)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, siteID := range missing {
		maxOrder++
		if _, err := tx.Exec(
			`INSERT OR IGNORE INTO share_user_sites(share_user_id, site_id, site_account_id, sort_order) VALUES(?,?,0,?)`,
			userID, siteID, maxOrder,
		); err != nil {
			return err
		}
	}
	return nil
}

// syncSiteToAllSitesShareUsersTx attaches a newly created site to every share
// user that has all_sites=1.
func syncSiteToAllSitesShareUsersTx(tx *sql.Tx, siteID int64) error {
	if tx == nil || siteID <= 0 {
		return nil
	}
	rows, err := tx.Query(`SELECT id FROM share_users WHERE all_sites=1`)
	if err != nil {
		return err
	}
	var userIDs []int64
	for rows.Next() {
		var uid int64
		if err := rows.Scan(&uid); err != nil {
			rows.Close()
			return err
		}
		userIDs = append(userIDs, uid)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, uid := range userIDs {
		var maxOrder int
		_ = tx.QueryRow(`SELECT COALESCE(MAX(sort_order), 0) FROM share_user_sites WHERE share_user_id=?`, uid).Scan(&maxOrder)
		if _, err := tx.Exec(
			`INSERT OR IGNORE INTO share_user_sites(share_user_id, site_id, site_account_id, sort_order) VALUES(?,?,0,?)`,
			uid, siteID, maxOrder+1,
		); err != nil {
			return err
		}
	}
	return nil
}

// syncAllSitesShareUsers ensures all share users with all_sites=1 have every
// existing site attached in share_user_sites.
func (d *DB) syncAllSitesShareUsers() error {
	if d == nil || d.db == nil {
		return nil
	}
	rows, err := d.db.Query(`SELECT id FROM share_users WHERE all_sites=1`)
	if err != nil {
		return err
	}
	var userIDs []int64
	for rows.Next() {
		var uid int64
		if err := rows.Scan(&uid); err != nil {
			rows.Close()
			return err
		}
		userIDs = append(userIDs, uid)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	if len(userIDs) == 0 {
		return nil
	}
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, uid := range userIDs {
		if err := syncAllSitesShareUserTx(tx, uid); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (d *DB) getAdminShareUser() (*storedShareUser, error) {
	if d == nil || d.db == nil {
		return nil, sql.ErrNoRows
	}
	return d.getShareUserWhere(`is_admin=? ORDER BY id ASC LIMIT 1`, 1)
}

func (d *DB) primaryAdminUsername() string {
	if d == nil || d.db == nil {
		return ""
	}
	var username string
	_ = d.db.QueryRow(`SELECT username FROM users ORDER BY id ASC LIMIT 1`).Scan(&username)
	return strings.TrimSpace(username)
}

func (a *App) generateAdminWatchUsername(adminUsername string) string {
	base := strings.TrimSpace(adminUsername)
	var clean strings.Builder
	for _, r := range base {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			clean.WriteRune(r)
		}
	}
	prefix := clean.String()
	if prefix == "" || len(prefix) > 48 {
		prefix = "owner"
	}
	baseCandidate := prefix + "_emby"
	for attempt := 0; attempt < 100; attempt++ {
		candidate := baseCandidate
		if attempt > 0 {
			candidate = fmt.Sprintf("%s_%d", baseCandidate, attempt+1)
		}
		var adminNamed int
		_ = a.db.db.QueryRow(`SELECT COUNT(*) FROM users WHERE username=? COLLATE NOCASE`, candidate).Scan(&adminNamed)
		if adminNamed > 0 {
			continue
		}
		var shareNamed int
		_ = a.db.db.QueryRow(`SELECT COUNT(*) FROM share_users WHERE username=? COLLATE NOCASE`, candidate).Scan(&shareNamed)
		if shareNamed > 0 {
			continue
		}
		return candidate
	}
	return "owner_emby_" + strconv.FormatInt(int64(len(baseCandidate)), 10)
}

func (a *App) generateAdminWatchRoutePrefix(watchUsername string) string {
	candidate := strings.ToLower(strings.TrimSpace(watchUsername))
	normalized, err := normalizePathPrefix(candidate)
	if err != nil || normalized == "/app" || normalized == "/legacy" {
		return ""
	}
	var siteConflict int
	if err := a.db.db.QueryRow(`SELECT COUNT(*) FROM sites WHERE path_prefix=?`, normalized).Scan(&siteConflict); err == nil && siteConflict > 0 {
		return ""
	}
	if a.pm != nil {
		if _, exists := a.pm.PathPrefixSiteID(normalized); exists {
			return ""
		}
	}
	var userConflict int
	if err := a.db.db.QueryRow(`SELECT COUNT(*) FROM share_users WHERE route_prefix=?`, normalized).Scan(&userConflict); err == nil && userConflict > 0 {
		return ""
	}
	return normalized
}

type adminShareCreateRequest struct {
	Username    string `json:"username"`
	Password    string `json:"password"` // #nosec G117 -- request-only independent watch password DTO.
	RoutePrefix string `json:"route_prefix"`
}

func (a *App) ensureAdminShareUser(adminUsername string, req *adminShareCreateRequest) (*storedShareUser, bool, error) {
	if existing, err := a.db.getAdminShareUser(); err == nil && existing != nil {
		return existing, false, nil
	} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, false, err
	}

	if strings.TrimSpace(adminUsername) == "" {
		adminUsername = a.db.primaryAdminUsername()
	}

	username := ""
	password := ""
	routePrefix := ""
	if req != nil {
		username = strings.TrimSpace(req.Username)
		password = req.Password
		routePrefix = strings.TrimSpace(req.RoutePrefix)
	}
	if username == "" {
		username = a.generateAdminWatchUsername(adminUsername)
	} else {
		if !validShareUsername(username) {
			return nil, false, errors.New("用户名需要 1–64 个字符，且不能包含空格")
		}
		var adminNamed int
		if err := a.db.db.QueryRow(`SELECT COUNT(*) FROM users WHERE username=? COLLATE NOCASE`, username).Scan(&adminNamed); err == nil && adminNamed > 0 {
			return nil, false, errors.New("观影用户名不能和后台管理员用户名相同")
		}
	}
	if password == "" {
		generated, err := generateSharePassword(adminSharePasswordLen)
		if err != nil {
			return nil, false, err
		}
		password = generated
	} else if len([]rune(password)) < 4 || len(password) > 72 {
		return nil, false, errors.New("独立观影密码需要 4–72 个字符")
	}

	if routePrefix != "" {
		normalized, err := normalizePathPrefix(routePrefix)
		if err != nil || normalized == "/app" || normalized == "/legacy" {
			return nil, false, errors.New("专属后缀无效或与系统保留路径冲突")
		}
		var siteConflict int
		if err := a.db.db.QueryRow(`SELECT COUNT(*) FROM sites WHERE path_prefix=?`, normalized).Scan(&siteConflict); err == nil && siteConflict > 0 {
			return nil, false, errors.New("专属后缀与已有站点路径冲突")
		}
		if a.pm != nil {
			if _, exists := a.pm.PathPrefixSiteID(normalized); exists {
				return nil, false, errors.New("专属后缀与已有站点路径冲突")
			}
		}
		var userConflict int
		if err := a.db.db.QueryRow(`SELECT COUNT(*) FROM share_users WHERE route_prefix=?`, normalized).Scan(&userConflict); err == nil && userConflict > 0 {
			return nil, false, errors.New("专属后缀已被其他分享账号使用")
		}
		routePrefix = normalized
	} else {
		routePrefix = a.generateAdminWatchRoutePrefix(username)
	}

	portalToken, err := newSharePortalToken()
	if err != nil {
		return nil, false, err
	}
	danmakuToken, err := newShareDanmakuToken()
	if err != nil {
		return nil, false, err
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return nil, false, err
	}
	cipher, err := encryptSiteAccountSecret(password)
	if err != nil {
		return nil, false, err
	}

	tx, err := a.db.db.Begin()
	if err != nil {
		return nil, false, err
	}
	defer tx.Rollback()

	result, err := tx.Exec(`
		INSERT INTO share_users(
			username, password_hash, password_ciphertext, route_prefix, note,
			enabled, is_admin, all_sites, expires_at, traffic_quota,
			max_devices, max_concurrent_streams, speed_limit,
			traffic_reset_day, traffic_reset_period, portal_token, danmaku_token, sort_order
		) VALUES(?,?,?,?,?,1,1,1,'',0,0,0,0,0,'',?,?,0)
	`, username, string(hash), cipher, routePrefix, adminShareDefaultNote, portalToken, danmakuToken)
	if err != nil {
		if isSQLiteUniqueConstraintError(err) {
			if strings.Contains(err.Error(), "route_prefix") {
				return nil, false, errors.New("专属后缀已被其他分享账号使用")
			}
			return nil, false, errors.New("用户名已存在")
		}
		return nil, false, err
	}
	id, err := result.LastInsertId()
	if err != nil {
		return nil, false, err
	}
	if err := syncAllSitesShareUserTx(tx, id); err != nil {
		return nil, false, err
	}
	if err := tx.Commit(); err != nil {
		return nil, false, err
	}
	a.reloadShareUsers()
	created, err := a.db.getShareUser(id)
	if err != nil {
		return nil, false, err
	}
	return created, true, nil
}

func (a *App) setShareUserAdminOwner(id int64, isAdmin bool, enableAllSites *bool) (*storedShareUser, error) {
	tx, err := a.db.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	var currentAllSites int
	if err := tx.QueryRow(`SELECT all_sites FROM share_users WHERE id=?`, id).Scan(&currentAllSites); err != nil {
		return nil, err
	}
	allSites := currentAllSites != 0
	if enableAllSites != nil {
		allSites = *enableAllSites
	} else if isAdmin {
		allSites = true
	}

	if isAdmin {
		if _, err := tx.Exec(`UPDATE share_users SET is_admin=0 WHERE is_admin=1 AND id<>?`, id); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(
			`UPDATE share_users SET is_admin=1, all_sites=?, enabled=1, expires_at='', traffic_quota=0, max_devices=0, max_concurrent_streams=0, speed_limit=0, updated_at=CURRENT_TIMESTAMP WHERE id=?`,
			sqliteBool(allSites), id,
		); err != nil {
			return nil, err
		}
		if allSites {
			if err := syncAllSitesShareUserTx(tx, id); err != nil {
				return nil, err
			}
		}
	} else {
		if _, err := tx.Exec(
			`UPDATE share_users SET is_admin=0, all_sites=?, updated_at=CURRENT_TIMESTAMP WHERE id=?`,
			sqliteBool(allSites), id,
		); err != nil {
			return nil, err
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}
	a.reloadShareUsers()
	return a.db.getShareUser(id)
}

// GET/POST /api/share-users/admin-owner
func (a *App) handleAdminShareOwner(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	switch r.Method {
	case http.MethodGet:
		item, err := a.db.getAdminShareUser()
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				a.jsonOK(w, map[string]any{"configured": false, "user": nil})
				return
			}
			a.jsonErr(w, http.StatusInternalServerError, "管理员观影账号读取失败")
			return
		}
		view := a.shareUserView(item, true, a.shareTextOrigin(r))
		a.jsonOK(w, map[string]any{"configured": true, "user": view})
	case http.MethodPost:
		var req adminShareCreateRequest
		if r.Body != nil && r.ContentLength != 0 {
			if err := decodeJSONBody(w, r, &req); err != nil {
				a.jsonErr(w, http.StatusBadRequest, "invalid request")
				return
			}
		}
		item, created, err := a.ensureAdminShareUser(a.db.primaryAdminUsername(), &req)
		if err != nil {
			a.jsonErr(w, http.StatusBadRequest, err.Error())
			return
		}
		status := http.StatusOK
		if created {
			status = http.StatusCreated
		}
		a.jsonResponse(w, status, map[string]any{
			"configured": true,
			"created":    created,
			"user":       a.shareUserView(item, true, a.shareTextOrigin(r)),
		})
	default:
		a.jsonErr(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (a *App) autoProvisionAdminShareUser(adminUsername string) {
	if _, _, err := a.ensureAdminShareUser(adminUsername, nil); err != nil {
		log.Printf("admin share user auto-provision skipped: %v", err)
	}
}
