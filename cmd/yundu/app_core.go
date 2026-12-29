package main

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type App struct {
	telegramConfigMu sync.RWMutex
	telegramStatusMu sync.RWMutex
	telegramStatus   telegramBotStatus
	db               *DB
	dbPath           string
	pm               *ProxyManager
	backupMu         sync.Mutex
	siteLifecycleMu  sync.Mutex
	setupTokenMu     sync.Mutex
	setupToken       string
	loginLimiter     *loginRateLimiter
	loginLimiterOnce sync.Once
	// heartbeatLimiter throttles failed agent-heartbeat authentication
	// (keyed by client IP + node ID) so token guessing / credential
	// spray against /api/agent/heartbeat is not unlimited.
	heartbeatLimiter     *loginRateLimiter
	heartbeatLimiterOnce sync.Once
	trustedProxies       []*net.IPNet
	clientIPRegions      *clientIPRegionResolver
	ip2region            *ip2regionManager
	speedtest            *speedtestManager
	panelHost            string
	routeDomain          string
	routeDirect          bool
	panelTLSEnabled      bool
	panelCertificates    *panelCertificateManager
	edgeAutoHTTPS        *edgeAutoHTTPSManager
	panelBindLoopback    bool
	panelBindHost        string
	panelListenPort      int
	panelDNSResolver     panelEndpointResolver
	dynamicRouteKey      []byte
	restartCh            chan struct{}
	restartOnce          sync.Once
	restartPending       atomic.Bool
}

func (a *App) agentHeartbeatLimiter() *loginRateLimiter {
	a.heartbeatLimiterOnce.Do(func() {
		if a.heartbeatLimiter == nil {
			a.heartbeatLimiter = newLoginRateLimiter()
		}
	})
	return a.heartbeatLimiter
}

func (a *App) requestRestart() {
	if a == nil || a.restartCh == nil {
		return
	}
	a.restartOnce.Do(func() {
		a.restartPending.Store(true)
		time.AfterFunc(500*time.Millisecond, func() { close(a.restartCh) })
	})
}

func (pm *ProxyManager) snapshotDynamicSelfTargetPolicy(panelHost string, panelPort int, interfaceAddrs dynamicInterfaceAddrsFunc) (*dynamicSelfTargetPolicy, error) {
	if pm == nil || pm.database == nil {
		return nil, fmt.Errorf("dynamic self-target policy requires proxy manager database state")
	}
	sites, err := pm.database.ListSites()
	if err != nil {
		return nil, fmt.Errorf("snapshot configured sites for dynamic self-target policy: %w", err)
	}
	return newDynamicSelfTargetPolicy(panelHost, panelPort, sites, interfaceAddrs)
}

func (a *App) snapshotDynamicSelfTargetPolicy(interfaceAddrs dynamicInterfaceAddrsFunc) (*dynamicSelfTargetPolicy, error) {
	if a == nil || a.pm == nil {
		return nil, fmt.Errorf("dynamic self-target policy requires application proxy state")
	}
	a.siteLifecycleMu.Lock()
	defer a.siteLifecycleMu.Unlock()
	return a.pm.snapshotDynamicSelfTargetPolicy(a.panelHost, a.panelListenPort, interfaceAddrs)
}

func isLoopbackHealthProbe(r *http.Request) bool {
	if r == nil || r.Method != http.MethodGet || r.URL.Path != "/api/auth/check" {
		return false
	}
	for name := range r.Header {
		// A real local health probe arrives directly. If an edge proxy supplied
		// client-forwarding identity, a loopback transport peer alone must not
		// bypass strict PANEL_DOMAIN routing.
		if isManagedForwardingHeaderName(name) {
			return false
		}
	}
	peerIP := remoteAddressIP(r.RemoteAddr)
	if peerIP == nil || !peerIP.IsLoopback() {
		return false
	}
	host := strings.TrimSpace(r.Host)
	if parsedHost, _, err := net.SplitHostPort(host); err == nil {
		host = parsedHost
	} else if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
	} else if strings.Count(host, ":") > 1 {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	hostIP := net.ParseIP(host)
	return hostIP != nil && hostIP.IsLoopback()
}

func (a *App) publicHostRouter(panel http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := requestPublicHost(r.Host)
		directTLSHost := ""
		if a.panelTLSEnabled && r.TLS != nil && !isLoopbackHealthProbe(r) {
			directTLSHost = requestPublicHost(r.TLS.ServerName)
			if directTLSHost == "" || host == "" || directTLSHost != host {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusMisdirectedRequest)
				_, _ = w.Write([]byte(`{"error":"TLS server name does not match Host"}`))
				return
			}
		}
		if host != "" {
			handler, configured, mode := a.pm.PublicHostRoute(host)
			if configured {
				directTLS := a.panelTLSEnabled && directTLSHost == host
				if mode == ingressModeHost && !directTLS && !a.panelBindLoopback && !isTrustedProxy(remoteAddressIP(r.RemoteAddr), a.trustedProxies) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusForbidden)
					_, _ = w.Write([]byte(`{"error":"host-only ingress requires a configured proxy source"}`))
					return
				}
				if handler == nil {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusServiceUnavailable)
					_, _ = w.Write([]byte(`{"error":"site unavailable"}`))
					return
				}
				r = r.WithContext(context.WithValue(r.Context(), publicHostIngressContextKey{}, true))
				handler.ServeHTTP(w, r)
				return
			}
		}
		if a.panelHost == "" || host == a.panelHost || isLoopbackHealthProbe(r) {
			if handler, prefix, configured := a.pm.PathRoute(r.URL.Path); configured {
				if handler == nil {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusServiceUnavailable)
					_, _ = w.Write([]byte(`{"error":"site unavailable"}`))
					return
				}
				if r.URL.Path == prefix && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
					target := prefix + "/"
					if r.URL.RawQuery != "" {
						target += "?" + r.URL.RawQuery
					}
					http.Redirect(w, r, target, http.StatusPermanentRedirect) // #nosec G710 -- target is constructed solely from the matched local ingress prefix and original query.
					return
				}
				r = r.Clone(context.WithValue(r.Context(), pathIngressContextKey{}, prefix))
				normalizeEmbeddedIngressRequestPath(r.URL, prefix)
				stripIngressPathPrefix(r.URL, prefix)
				normalizeStrippedIngressRequestPath(r.URL, prefix)
				// The site is already determined here, so an embedded copy of
				// any registered prefix (personal or site) can be stripped.
				normalizeEmbeddedRegisteredRequestPath(r.URL, a.pm.isRegisteredIngressPrefix, nil)
				handler.ServeHTTP(w, r)
				return
			}
			if shareUserID, prefix, matched := a.pm.SharePathRoute(r.URL.Path); matched {
				if r.URL.Path == prefix && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
					target := prefix + "/"
					if r.URL.RawQuery != "" {
						target += "?" + r.URL.RawQuery
					}
					http.Redirect(w, r, target, http.StatusPermanentRedirect) // #nosec G710 -- target is constructed solely from the matched local ingress prefix and original query.
					return
				}
				ctx := context.WithValue(r.Context(), pathIngressContextKey{}, prefix)
				ctx = context.WithValue(ctx, shareRouteUserContextKey{}, shareUserID)
				r = r.Clone(ctx)
				normalizeEmbeddedIngressRequestPath(r.URL, prefix)
				stripIngressPathPrefix(r.URL, prefix)
				normalizeStrippedIngressRequestPath(r.URL, prefix)
				// Strip an embedded personal prefix ("/emby/<personal>/videos/...")
				// before selector resolution, but keep a site selector segment
				// ("/emby/<selector>/videos/...") for resolveShareRouteTarget.
				normalizeEmbeddedRegisteredRequestPath(r.URL, a.pm.isRegisteredShareRoutePrefix, a.pm.isRegisteredIngressPrefix)
				siteID, errStatus, errMsg := a.pm.shares.resolveShareRouteTarget(shareUserID, r, requestClientKey(r, a.trustedProxies))
				if errStatus != 0 {
					writeShareJSONError(w, errStatus, errMsg)
					return
				}
				handler, ok := a.pm.SiteHandler(siteID)
				if !ok || handler == nil {
					writeShareJSONError(w, http.StatusServiceUnavailable, "暂无可用服务器")
					return
				}
				handler.ServeHTTP(w, r)
				return
			}
			panel.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusMisdirectedRequest)
		_, _ = w.Write([]byte(`{"error":"unrecognized host"}`))
	})
}
