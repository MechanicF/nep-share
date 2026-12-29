package main

import "net/http"

// Panel self-update is disabled in this fork: the published releases
// it would fetch are upstream binaries, and installing one would
// silently replace the fork (Brutal agent, audit columns, routing
// fixes) with the upstream build. The update-agent daemon, the
// release fetcher and the UI upgrade flow were removed in rc10; the
// two endpoints below stay as an explicit, authenticated refusal so
// stale clients and direct API calls get a clear answer instead of
// a 404 they might retry around. Deploy new fork builds manually
// (backup, swap image tag, verify heartbeat/sessions).

func (a *App) handleSystemUpdate(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		a.jsonOK(w, map[string]any{
			"state":   "unavailable",
			"message": "面板自更新已禁用：请手动部署新版 fork 镜像，避免被刷回上游原版",
		})
		return
	}
	if r.Method != http.MethodPost {
		a.jsonErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	a.jsonErr(w, http.StatusForbidden, "面板自更新已禁用：请手动部署新版 fork 镜像，避免被刷回上游原版")
}

func (a *App) handleSystemUpdateCheck(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		a.jsonErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	a.jsonErr(w, http.StatusServiceUnavailable, "面板自更新已禁用：本 fork 不跟随上游发布，请手动部署新版镜像")
}
