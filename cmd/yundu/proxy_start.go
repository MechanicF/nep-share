package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"time"
)

func (pm *ProxyManager) StartSite(site Site) error {
	pm.lifecycleMu.Lock()
	defer pm.lifecycleMu.Unlock()
	if pm.shutdownStarted.Load() {
		return errProxyManagerShuttingDown
	}
	publicHost, err := normalizePublicHost(site.PublicHost)
	if err != nil {
		return fmt.Errorf("invalid public host: %w", err)
	}
	site.PublicHost = publicHost
	site.PathPrefix, err = normalizePathPrefix(site.PathPrefix)
	if err != nil {
		return fmt.Errorf("invalid path prefix: %w", err)
	}
	site.IngressMode, err = normalizeIngressMode(site.IngressMode, site.PublicHost)
	if err != nil {
		return fmt.Errorf("invalid ingress configuration: %w", err)
	}
	if site.IngressMode == ingressModeUnset {
		return errUnsetIngress
	}
	if site.IngressMode == ingressModePath && site.PathPrefix == "" {
		return fmt.Errorf("invalid ingress configuration: path_prefix is required when ingress_mode is path")
	}
	if err := pm.validateIngressSafety(site.IngressMode); err != nil {
		return err
	}
	target, err := normalizeTargetURL(site.TargetURL)
	if err != nil {
		return fmt.Errorf("invalid target URL: %w", err)
	}
	failoverTargets, err := parseFailoverTargets(site.TargetURL, site.FailoverTargetList)
	if err != nil {
		return fmt.Errorf("invalid failover targets: %w", err)
	}
	playbackTarget, playbackHostsSet, err := resolvePlaybackConfiguration(site.PlaybackTargetURL, site.StreamHosts)
	if err != nil {
		return err
	}

	policy, err := resolveUAHeaderPolicy(site)
	if err != nil {
		return fmt.Errorf("invalid UA profile: %w", err)
	}
	configuredHeaders, err := resolveUpstreamHeaderPolicy(site.StoredUpstreamHeaders, pm.upstreamHeaderKey, target)
	if err != nil {
		return fmt.Errorf("invalid upstream headers: %w", err)
	}
	redirectPolicy, err := newDynamicRedirectPolicy(site, pm.DynamicDiscoveryAvailable())
	if err != nil {
		return err
	}
	configuredAuthorities := make(map[string]bool, len(playbackHostsSet)+1)
	configuredAuthorities[redirectHostKey(target)] = true
	for _, failoverTarget := range failoverTargets[1:] {
		configuredAuthorities[redirectHostKey(failoverTarget)] = true
	}
	for authority := range playbackHostsSet {
		configuredAuthorities[authority] = true
	}
	var dynamicState *dynamicSiteState
	if redirectPolicy.configured {
		dynamicState = newDynamicSiteState(pm.dynamicRuntime, redirectPolicy.limits)
	}
	var dynamicIssuer *dynamicCapabilityIssuer
	if redirectPolicy.configured {
		dynamicIssuer = &dynamicCapabilityIssuer{
			key:                   append([]byte(nil), pm.dynamicRouteKey...),
			siteID:                site.ID,
			policyRevision:        site.DynamicPolicyRevision,
			policy:                redirectPolicy,
			state:                 dynamicState,
			database:              pm.database,
			transportFactory:      pm.dynamicTransportFactory,
			configuredAuthorities: configuredAuthorities,
			primaryAuthority:      redirectHostKey(target),
			site:                  site,
			trustedProxies:        append([]*net.IPNet(nil), pm.trustedProxies...),
			uaPolicy:              policy,
			upstreamHeaderPolicy:  configuredHeaders,
			pathPrefix:            site.PathPrefix,
			pm:                    pm,
		}
	}
	var pingCacheState *pingCache
	if site.PingCacheEnabled {
		pingCacheState, err = newPingCache(site.ID, target, nil)
		if err != nil {
			return err
		}
	}
	var imageCacheState *imageCacheSite
	if site.ImageCacheEnabled && pm.imageCacheRuntime != nil {
		imageCacheState = pm.imageCacheRuntime.newSite(site.ID)
	}
	var directCache *directRedirectCache
	if site.MainVideoStreamMode == mainVideoStreamModeDirect && site.DirectRedirectCacheSec > 0 {
		directCache = newDirectRedirectCache(site.DirectRedirectCacheSec)
	}
	instanceCtx, instanceCancel := context.WithCancel(context.Background())
	inst := &ProxyInstance{
		Site:                site,
		quota:               &trafficQuotaState{pm: pm},
		startedAt:           time.Now(),
		ctx:                 instanceCtx,
		cancel:              instanceCancel,
		hijackedConns:       make(map[net.Conn]struct{}),
		trustedProxies:      append([]*net.IPNet(nil), pm.trustedProxies...),
		dynamicState:        dynamicState,
		failoverState:       newUpstreamFailoverState(),
		progress:            nil,
		pingCache:           pingCacheState,
		imageCache:          imageCacheState,
		directRedirectCache: directCache,
	}
	inst.quota.inst = inst
	installed := false
	defer func() {
		if !installed {
			if imageCacheState != nil {
				imageCacheState.close()
			}
			instanceCancel()
			if dynamicState != nil {
				dynamicState.close()
			}
		}
	}()
	inst.persistedTraffic.Store(site.TrafficUsed)
	inst.persistedBytesIn.Store(site.TrafficUsedIn)
	inst.persistedBytesOut.Store(site.TrafficUsedOut)
	if inst.persistedBytesIn.Load() == 0 && inst.persistedBytesOut.Load() == 0 && site.TrafficUsed > 0 {
		legacyIn, legacyOut := legacyTrafficDirections(site.TrafficUsed)
		inst.persistedBytesIn.Store(legacyIn)
		inst.persistedBytesOut.Store(legacyOut)
	}

	isRedirectMode := playbackTarget != nil && site.PlaybackMode == "redirect"
	proxyTransport := http.DefaultTransport.(*http.Transport).Clone()
	proxyTransport.TLSClientConfig = secureTLSConfig("")
	// Force HTTP/1.1 on upstream proxy transport so concurrent media streams
	// each use an isolated TCP connection instead of sharing one HTTP/2 window.
	proxyTransport.ForceAttemptHTTP2 = false
	proxyTransport.TLSNextProto = make(map[string]func(authority string, c *tls.Conn) http.RoundTripper)
	proxyTransport.ResponseHeaderTimeout = 30 * time.Second
	proxyTransport.MaxIdleConnsPerHost = 64
	proxyTransport.ReadBufferSize = 128 << 10
	proxyTransport.WriteBufferSize = 128 << 10
	inst.transport = proxyTransport
	egressTransport := http.RoundTripper(&edgeEgressTransport{base: proxyTransport})
	inst.shareLogout = newShareLogoutFunc(egressTransport, target, policy, configuredHeaders)
	inst.shareLogin = newShareLoginFunc(egressTransport, target, policy, configuredHeaders)
	inst.fetchSiteIcon = newSiteIconFetchFunc(egressTransport, target, policy, configuredHeaders)
	inst.fetchPlaybackTitle = newPlaybackTitleFetchFunc(egressTransport, target, policy, configuredHeaders)
	baseTransport := egressTransport
	if pingCacheState != nil {
		baseTransport = &pingCacheTransport{base: baseTransport, cache: pingCacheState}
	}
	if dynamicIssuer != nil {
		dynamicIssuer.configuredTransport = egressTransport
	}

	proxy := &httputil.ReverseProxy{
		Transport: baseTransport,
		Rewrite: func(proxyReq *httputil.ProxyRequest) {
			ingressPrefix, _ := proxyReq.In.Context().Value(pathIngressContextKey{}).(string)
			if redirectPolicy.configured {
				eligible := isDynamicRedirectEligibleRequestForState(proxyReq.In, dynamicState)
				if redirectPolicy.profile == dynamicProfileExtreme {
					eligible = isExtremeDynamicRedirectEligibleRequest(proxyReq.In)
				}
				if eligible {
					ctx := context.WithValue(proxyReq.Out.Context(), dynamicRequestEligibleContextKey{}, true)
					proxyReq.Out = proxyReq.Out.WithContext(ctx)
				}
			}
			var upstream *url.URL
			if isRedirectMode {
				upstream = target
			} else {
				upstream = upstreamTargetForRequest(proxyReq.In, target, playbackTarget)
			}
			if tracker := backendAddressTrackerFromContext(proxyReq.Out.Context()); tracker != nil {
				tracker.SetURL(upstream)
			}
			originalURL := *proxyReq.Out.URL
			applyUpstreamURL(proxyReq.Out.URL, upstream)
			proxyReq.Out.Host = upstream.Host
			prepareUpstreamHeadersWithClientIPMode(proxyReq.Out.Header, proxyReq.In, policy, site.ClientIPMode, inst.trustedProxies)
			if !sameRedirectAuthority(target, upstream) {
				// Direct playback can target a separate CDN. Treat that authority like
				// a cross-origin redirect and rebuild from a narrow allowlist so client
				// cookies, bearer tokens, and arbitrary secret headers cannot follow it.
				proxyReq.Out.Header = crossAuthorityRedirectHeadersWithClientIPMode(proxyReq.Out.Header, site.ClientIPMode)
			}
			applySiteForwardedHost(proxyReq.Out.Header, proxyReq.In, site)
			configuredHeaders.apply(proxyReq.Out.Header, upstream)
			// Backup lines apply to the configured main upstream, including proxied
			// playback reads and replayable PlaybackInfo requests. Separate playback
			// targets, direct video, redirects and WebSockets keep their own routes.
			if len(failoverTargets) > 1 && upstreamTargetKey(upstream) == upstreamTargetKey(target) &&
				!isRedirectMode && site.MainVideoStreamMode != mainVideoStreamModeDirect && len(configuredHeaders.values) == 0 {
				proxyReq.Out = withFailoverRequestPlan(proxyReq.Out, &originalURL, failoverTargets, target, redirectPolicy.limits.MaxBodyBytes)
			}
			if source := dynamicStructuredRequestIdentity(proxyReq.In); source != "" {
				ctx := context.WithValue(proxyReq.Out.Context(), dynamicExpectedStructuredSourceContextKey{}, source)
				if source == dynamicDiscoverySourcePlaybackInfo && proxyReq.In != nil && proxyReq.In.URL != nil {
					clientBase := *proxyReq.In.URL
					if ingressPrefix != "" {
						clientBase.Path = addIngressPathPrefix(clientBase.Path, ingressPrefix)
						clientBase.RawPath = ""
					}
					clientBase.Scheme = ""
					clientBase.Host = ""
					clientBase.User = nil
					clientBase.RawQuery = ""
					clientBase.ForceQuery = false
					clientBase.Fragment = ""
					clientBase.RawFragment = ""
					ctx = context.WithValue(ctx, dynamicPlaybackInfoBaseContextKey{}, &clientBase)
				}
				proxyReq.Out = proxyReq.Out.WithContext(ctx)
				if redirectPolicy.sourceEnabled(source) || (site.MainVideoStreamMode == mainVideoStreamModeDirect && source == dynamicDiscoverySourcePlaybackInfo) {
					proxyReq.Out.Header.Set("Accept-Encoding", "identity")
					for _, name := range []string{"Range", "If-Range", "If-Modified-Since", "If-None-Match"} {
						proxyReq.Out.Header.Del(name)
					}
				}
			}
			if proxyReq.In.URL != nil {
				if _, isPersonalRoute := shareRouteUserFromContext(proxyReq.In.Context()); isPersonalRoute {
					if isEmbySystemInfoPath(proxyReq.In.URL.Path) || isEmbyUserIdentityPath(proxyReq.In.URL.Path) || isEmbyUserViewsPath(proxyReq.In.URL.Path) {
						proxyReq.Out.Header.Set("Accept-Encoding", "identity")
					}
				} else if isEmbyUserViewsPath(proxyReq.In.URL.Path) && edgeRequestContextFrom(proxyReq.In.Context()).shareUser != nil {
					proxyReq.Out.Header.Set("Accept-Encoding", "identity")
				}
			}
		},
		ModifyResponse: func(resp *http.Response) error {
			// A direct playback redirect must retain its external URL. Applying
			// the shared path prefix here would send the client back to itself.
			if site.MainVideoStreamMode == mainVideoStreamModeDirect && resp.Request != nil && mainVideoDirectFallbackTarget(resp.Request.Context()) != nil {
				stripPanelSessionSetCookies(resp.Header)
				if inst.directRedirectCache != nil && isEdgeRedirectStatus(resp.StatusCode) && mainVideoDirectResponseResolved(resp) {
					if key, _ := resp.Request.Context().Value(directRedirectCacheKeyContextKey{}).(string); key != "" {
						inst.directRedirectCache.put(key, resp.StatusCode, resp.Header.Get("Location"), time.Now())
						resp.Header.Set("X-Yundu-Direct-Cache", "MISS")
					}
				}
				if !isEdgeRedirectStatus(resp.StatusCode) {
					disableUpstreamProxyBufferingIfStreaming(resp)
				}
				return nil
			}
			if resp.Request != nil && pm.shares != nil {
				edgeCtx := edgeRequestContextFrom(resp.Request.Context())
				var virtualServerID string
				if routeUserID, isPersonalRoute := shareRouteUserFromContext(resp.Request.Context()); isPersonalRoute {
					virtualServerID = pm.shares.personalVirtualServerID(routeUserID)
					clientUID, upstreamUID := pm.shares.sessionUIDPair(edgeCtx.shareTokenHash)
					if err := rewritePersonalShareMetadataResponse(resp, target.Path, virtualServerID, clientUID, upstreamUID); err != nil {
						return err
					}
					if pm.shares.isRecentSiteSwitchSession(edgeCtx.shareTokenHash, time.Now()) {
						sanitizePostSiteSwitchStaleIDError(resp, target.Path)
					}
					if err := pm.shares.injectInPlayerSwitchViewResponse(resp, target.Path, routeUserID, site.ID, virtualServerID); err != nil {
						return err
					}
				}
				if edgeCtx.shareUser != nil {
					if err := pm.shares.injectInPlayerProfileViewResponse(resp, target.Path, edgeCtx.shareUser, edgeCtx.shareTokenHash, site, edgeCtx.clientIP, virtualServerID); err != nil {
						return err
					}
				}
			}
			captureSiteAvatarFromResponse(resp, target.Path, site.ID, pm.database)
			dynamicResponse := responseIsDynamic(resp)
			expectedSource := dynamicResponseExpectedStructuredSource(resp)
			effectivePrefix := site.PathPrefix
			if resp.Request != nil {
				effectivePrefix = requestPathIngressPrefix(resp.Request.Context(), site.PathPrefix)
			}
			rewriteRelative := (effectivePrefix != "" || ingressUsesPath(site.IngressMode)) && dynamicIssuer != nil
			if err := rewriteSiteStructuredResponse(resp, site.MainVideoStreamMode == mainVideoStreamModeDirect, dynamicIssuer, dynamicResponse || rewriteRelative, expectedSource); err != nil {
				rollbackDynamicResponseAuthorities(resp)
				return err
			}
			if dynamicResponse && resp.StatusCode >= http.StatusBadRequest {
				sanitizeDynamicResourceErrorResponse(resp)
			}
			if resp.StatusCode < http.StatusBadRequest {
				commitDynamicResponseAuthorities(resp)
			} else {
				rollbackDynamicResponseAuthorities(resp)
			}
			if dynamicResponse {
				rebuildDynamicResponseHeaders(resp)
				stripPanelSessionSetCookies(resp.Header)
				prefixPathIngressResponse(resp, effectivePrefix, target.Path)
				disableUpstreamProxyBufferingIfStreaming(resp)
				return nil
			}
			stripPanelSessionSetCookies(resp.Header)
			prefixPathIngressResponse(resp, effectivePrefix, target.Path)
			if resp.Request != nil {
				if capture, _ := resp.Request.Context().Value(shareLoginCaptureKey{}).(*shareLoginCapture); capture != nil && resp.StatusCode == http.StatusOK && resp.Body != nil {
					resp.Body = &shareLoginLimitedBody{
						rc:      resp.Body,
						capture: capture,
						limit:   shareLoginResponseLimit,
					}
				}
			}
			if err := prepareAssetCacheResponse(resp, pm.assetCache, site); err != nil {
				return err
			}
			disableUpstreamProxyBufferingIfStreaming(resp)
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			var discoveryErr *dynamicProxyError
			if errors.As(err, &discoveryErr) {
				log.Printf("[%s] dynamic discovery denied: %s", site.Name, discoveryErr.reasonCode)
				discoveryErr.writeResponse(w)
				return
			}
			if isClientRequestCancellation(originalRequestContext(r.Context()), err) {
				return
			}
			if errors.Is(err, context.DeadlineExceeded) && r.Context().Value(shareLoginCaptureKey{}) != nil {
				log.Printf("[%s] share login upstream timed out: %v", site.Name, err)
				writeShareJSONError(w, http.StatusGatewayTimeout, "源站登录响应超时，请稍后重试")
				return
			}
			if errors.Is(err, errEdgeAgentEgressUnsupported) {
				log.Printf("[%s] proxy edge egress unsupported: %v", site.Name, err)
				writeShareJSONError(w, http.StatusBadGateway, "从机版本过低，请先在「从机」页面升级从机到 v1.4.8+ 后再使用同源单 IP 全链路模式")
				return
			}
			log.Printf("[%s] proxy error: %v", site.Name, err)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"error":"upstream unavailable"}`))
		},
	}
	if isRedirectMode || redirectPolicy.configured || len(playbackHostsSet) > 0 || site.MainVideoStreamMode == mainVideoStreamModeDirect {
		proxy.Transport = &redirectFollowTransport{
			base:                    proxy.Transport,
			playbackHosts:           playbackHostsSet,
			configuredAuthorities:   configuredAuthorities,
			disableLegacyRedirects:  !isRedirectMode && len(playbackHostsSet) == 0,
			followUnknownRedirects:  redirectPolicy.configured,
			policy:                  policy,
			clientIPMode:            site.ClientIPMode,
			upstreamHeaderPolicy:    configuredHeaders,
			dynamicPolicy:           redirectPolicy,
			dynamicTransportFactory: pm.dynamicTransportFactory,
			dynamicState:            dynamicState,
			capabilityIssuer:        dynamicIssuer,
			mainVideoDirect:         site.MainVideoStreamMode == mainVideoStreamModeDirect,
			database:                pm.database,
			siteID:                  site.ID,
		}
	}
	if len(failoverTargets) > 1 {
		proxy.Transport = &failoverTransport{base: proxy.Transport, state: inst.failoverState}
	}
	if site.ProgressCoalescingEnabled {
		inst.progress = newProgressCoalescer(pm.progressRuntime, defaultProgressCoalescerConfig(), func(request *http.Request) (progressResponse, error) {
			capture := newProgressCaptureWriter()
			dispatchErrors := &progressDispatchErrorState{}
			request = request.WithContext(context.WithValue(request.Context(), progressDispatchErrorContextKey{}, dispatchErrors))
			proxy.ServeHTTP(capture, request)
			response, captureErr := capture.response()
			return response, errors.Join(captureErr, dispatchErrors.load())
		})
	}

	// Speed limit in bytes/sec (field is in Mbps, 0 = unlimited)
	speedLimitBytes := int64(site.SpeedLimit) * 125000 // Mbps -> bytes/sec

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestController, accepted := inst.beginHTTPRequest(w)
		if !accepted {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"site is stopping"}`))
			return
		}
		defer inst.endHTTPRequest(requestController)
		// NEP Share: collapse a doubled "/emby/emby/..." prefix (some clients
		// append "/emby" to an address that already ends in "/emby") before
		// anything else looks at the path, so login and images work for both
		// kinds of clients. Runs before the capability-path normalization so
		// a doubled capability route is fixed too.
		if normalized := normalizeDuplicatedEmbyPrefix(r.URL.Path); normalized != r.URL.Path {
			r.URL.Path = normalized
			r.URL.RawPath = ""
		}
		normalizeEmbeddedDynamicCapabilityRequestPath(r.URL)
		if site.PathPrefix != "" && !isReservedDynamicRoute(r.URL.Path) {
			stripIngressPathPrefix(r.URL, site.PathPrefix)
		}
		// Strip an embedded registered prefix ("/emby/<personal>/videos/...")
		// that survived entry routing, e.g. personal-route + site-selector
		// playback where Emby embedded the personal prefix from
		// X-Forwarded-Prefix. The site is already determined here.
		if pm != nil && !isReservedDynamicRoute(r.URL.Path) {
			normalizeEmbeddedRegisteredRequestPath(r.URL, pm.isRegisteredIngressPrefix, nil)
		}
		clientRequestContext := r.Context()
		requestStartedAt := time.Now()
		requestLogWriter := &requestLogResponseWriter{ResponseWriter: w}
		requestLogEntry := newRequestLogEvent(site, r, inst.trustedProxies, policy)
		auditTracker := &requestLogAuditTracker{}
		defer func() {
			requestLogEntry.StatusCode = requestLogWriter.StatusCode()
			if errors.Is(clientRequestContext.Err(), context.Canceled) {
				requestLogEntry.StatusCode = clientClosedRequestStatus
			}
			requestLogEntry.OutboundColo = requestLogColo(requestLogWriter.Header().Get("CF-Ray"))
			if tracker := backendAddressTrackerFromContext(r.Context()); tracker != nil {
				requestLogEntry.BackendAddress = tracker.Get()
			}
			requestLogEntry.ShareUserID, requestLogEntry.NodeID = auditTracker.Get()
			requestLogEntry.Diagnostic, requestLogEntry.Fingerprint = auditTracker.GetDiagnostic()
			requestLogEntry.BytesOut = requestLogWriter.BytesOut()
			requestLogEntry.DurationMS = time.Since(requestStartedAt).Milliseconds()
			pm.database.EnqueueRequestLog(requestLogEntry)
		}()
		w = requestLogWriter
		requestCtx, requestCancel := context.WithCancel(r.Context())
		requestCtx = context.WithValue(requestCtx, originalRequestContextKey{}, clientRequestContext)
		backendTracker := &backendAddressTracker{}
		initialBackend := target
		if !isRedirectMode {
			initialBackend = upstreamTargetForRequest(r, target, playbackTarget)
		}
		backendTracker.SetURL(initialBackend)
		requestCtx = context.WithValue(requestCtx, backendAddressContextKey{}, backendTracker)
		requestCtx = context.WithValue(requestCtx, requestLogAuditContextKey{}, auditTracker)
		stopInstanceCancel := context.AfterFunc(inst.ctx, requestCancel)
		defer func() {
			stopInstanceCancel()
			requestCancel()
		}()
		r = r.WithContext(requestCtx)
		if pm.edges != nil {
			if blocked, reason := pm.edges.isClientBlocked(requestLogEntry.ClientIP); blocked {
				msg := "当前运营商线路已禁止连接"
				if reason == "non_mainland" {
					if site.MainVideoStreamMode == mainVideoStreamModeDirect {
						msg = "当前地区（非中国大陆）已禁止连接；直连站点请关闭全局代理，并将本域名与网盘域名加入直连规则后重试"
					} else {
						msg = "当前地区（非中国大陆）已禁止连接，请关闭代理后重试"
					}
				}
				writeShareJSONError(w, http.StatusForbidden, msg)
				return
			}
		}
		if pm.clientFilter != nil {
			if blocked, _ := pm.clientFilter.isBlocked(r); blocked {
				writeShareJSONError(w, http.StatusForbidden, "当前客户端已被禁止连接")
				return
			}
		}
		if site.BlockDownload && isEmbyDownloadRequest(r) {
			writeShareJSONError(w, http.StatusForbidden, "当前站点已禁止离线下载，请直接在线播放")
			return
		}
		trafficMeter := newRequestTrafficMeter(inst)
		defer trafficMeter.finish(time.Now())
		r = r.WithContext(context.WithValue(r.Context(), requestTrafficMeterContextKey{}, trafficMeter))

		// Share users: sign-in swap, token checks and per-user metering.
		var shareLogin *shareLoginPending
		var shareUser *shareUserState
		var shareSessionHash string
		var finishShareActivity func()
		finishEdgeFullRequest := func() {}
		if pm.shares != nil {
			if pm.shares.handleShareClientLogout(w, r, site.ID) {
				return
			}
			var handled bool
			r, shareLogin, shareUser, shareSessionHash, finishShareActivity, handled = pm.shares.intercept(w, r, site, requestLogEntry.ClientIP)
			if handled {
				return
			}
			defer func() {
				finishShareActivity()
				if site.EdgeRoutingMode == edgeRoutingModeEdgeFull && site.EdgePinnedNodeID == 0 && shareSessionHash != "" && isSharePlaybackStoppedRequest(r) {
					pm.shares.recordEdgeFullStopResult(shareSessionHash, requestLogWriter.statusCode)
				}
				finishEdgeFullRequest()
			}()
			trafficMeter.setShareUser(shareUser)
			if shareUser != nil {
				auditTracker.SetShareUserID(shareUser.id)
			} else if shareLogin != nil && shareLogin.user != nil {
				auditTracker.SetShareUserID(shareLogin.user.id)
			} else if routeUserID, isPersonalRoute := shareRouteUserFromContext(r.Context()); isPersonalRoute {
				auditTracker.SetShareUserID(routeUserID)
			}
			if shareUser == nil {
				// NEP Share: attribute personal-route traffic to the
				// route owner for metering only. A request through a
				// share user's fixed address (api.1e.lol/<prefix>/...)
				// carries the owner's identity in the route, even
				// though login is pure passthrough and no share
				// session exists. Counting only: this never
				// authenticates, enforces quotas, or changes any
				// other request handling. The route user is passed
				// to the traffic meter alone, not to the general
				// shareUser variable.
				if routeUserID, isPersonalRoute := shareRouteUserFromContext(r.Context()); isPersonalRoute {
					if routeUser := pm.shares.userStateByID(routeUserID); routeUser != nil {
						trafficMeter.setShareUser(routeUser)
					}
				}
			}
			var profileVirtualServerID string
			if routeUserID, isPersonalRoute := shareRouteUserFromContext(r.Context()); isPersonalRoute {
				profileVirtualServerID = pm.shares.personalVirtualServerID(routeUserID)
				if pm.shares.handleInPlayerSiteSwitchRequest(w, r, routeUserID, shareUser, shareSessionHash, profileVirtualServerID) {
					return
				}
			}
			if pm.shares.handleInPlayerProfileCardRequest(w, r, site, shareUser, shareSessionHash, requestLogEntry.ClientIP, profileVirtualServerID) {
				return
			}
		}

		if site.TrafficQuota > 0 {
			currentUsed, usageErr := pm.currentTrafficCycleUsage(inst, time.Now())
			if usageErr != nil {
				log.Printf("[%s] failed to calculate current traffic cycle usage: %v", site.Name, usageErr)
			} else if currentUsed >= site.TrafficQuota {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusForbidden)
				w.Write([]byte(`{"error":"traffic quota exceeded"}`))
				return
			}
		}
		var edgeFullResolved bool
		var edgeFullDecision edgeRouteDecision
		var edgeFullSession shareSessionEntry
		if site.EdgeRoutingMode == edgeRoutingModeEdgeFull {
			if shareSessionHash != "" && pm.shares != nil {
				lock := pm.shares.sessionHandoffLock(shareSessionHash)
				lock.Lock()
				handoffStatus, handoffMsg := pm.shares.maybeHandoffEdgeFull(r.Context(), inst, r, shareSessionHash, requestLogEntry.ClientIP)
				var sessionExists bool
				if handoffStatus == 0 {
					r, edgeFullSession, sessionExists, finishEdgeFullRequest = pm.shares.admitEdgeFullRequest(r, shareSessionHash, site.ID)
					if sessionExists && site.EdgePinnedNodeID <= 0 {
						var blocked bool
						var limit int
						var scope string
						finishShareActivity, blocked, limit, scope = pm.shares.acquireRequestActivityForSite(edgeFullSession.userID, shareSessionHash, site, r, time.Now(), true)
						if blocked {
							handoffStatus = http.StatusTooManyRequests
							if scope == "site" {
								handoffMsg = shareSiteConcurrentStreamLimitMessage(site.Name, limit)
							} else {
								handoffMsg = shareConcurrentStreamLimitMessage(limit)
							}
						}
					}
				}
				lock.Unlock()
				if handoffStatus != 0 {
					writeShareJSONError(w, handoffStatus, handoffMsg)
					return
				}
				if !sessionExists {
					writeShareJSONError(w, http.StatusServiceUnavailable, "会话状态已变更，请重试")
					return
				}
			}
			var lockedNodeID int64
			var edgeErr error
			edgeFullDecision, lockedNodeID, edgeErr = resolveEdgeFullDecision(pm, site, requestLogEntry.ClientIP, edgeFullSession.egressNodeID, shareLogin != nil)
			if edgeErr != nil {
				// The bound node (pinned, or the session's node) is down.
				// Instead of 503ing the playback, serve from master this
				// once (temporary fallback) and keep the session bound to
				// the failed node, so the next request's handoff can
				// rebind it when it recovers (async rebind).
				failedNodeID := edgeFullSession.egressNodeID
				if site.EdgePinnedNodeID > 0 {
					failedNodeID = site.EdgePinnedNodeID
				}
				failedNodeName := ""
				if pm != nil && pm.edges != nil {
					failedNodeName = pm.edges.nodeNameByID(failedNodeID)
				}
				if failedNodeName == "" {
					failedNodeName = fmt.Sprintf("node #%d", failedNodeID)
				}
				if errors.Is(edgeErr, errEdgeFullNodeUnavailable) {
					log.Printf("[edge-full] bound node %s (id=%d) unavailable (%v); temporarily serving from master, session stays bound for async rebind", failedNodeName, failedNodeID, edgeErr)
					masterName := defaultMasterNodeName
					if pm != nil && pm.edges != nil {
						masterName = pm.edges.masterDisplayName()
					}
					edgeFullDecision = edgeRouteDecision{NodeID: 0, NodeName: masterName}
					lockedNodeID = failedNodeID
					edgeErr = nil
				} else {
					writeShareJSONError(w, http.StatusServiceUnavailable, "当前绑定的从机 "+failedNodeName+" 离线或不可用（"+edgeErr.Error()+"），为保护源站账号安全已拦截本次请求")
					return
				}
			}
			auditTracker.SetNodeID(edgeFullDecision.NodeID)
			edgeFullResolved = true
			if shareLogin != nil {
				shareLogin.egressNodeID = lockedNodeID
				shareLogin.balanceOrderRevision = edgeFullDecision.balanceOrderRevision
			}
			if edgeFullDecision.NodeID > 0 {
				r = r.WithContext(withEdgeEgressTarget(r.Context(), edgeEgressTarget{
					NodeID:    edgeFullDecision.NodeID,
					NodeName:  edgeFullDecision.NodeName,
					PublicURL: edgeFullDecision.PublicURL,
					Token:     edgeFullDecision.Token,
				}))
			}
		}
		if shareSessionHash != "" && pm.shares != nil {
			if edgeFullResolved {
				edgeFullSession.rewriteUpstreamToken(r)
				edgeFullSession.rewriteUpstreamUserID(r)
				if edgeFullSession.hasDivergedUpstreamToken() {
					r = r.WithContext(withShareDivergedTokenPair(r.Context(), edgeFullSession.clientToken, edgeFullSession.upstreamToken))
				}
			} else {
				pm.shares.applyUpstreamToken(r, shareSessionHash)
				pm.shares.applyUpstreamUserID(r, shareSessionHash)
				if cTok, uTok, diverged := pm.shares.sessionDivergedTokenPair(shareSessionHash); diverged {
					r = r.WithContext(withShareDivergedTokenPair(r.Context(), cTok, uTok))
				}
			}
			if observe := pm.shares.preparePlaybackTitleReport(inst, shareSessionHash, r); observe != nil {
				defer func() {
					if status := requestLogWriter.statusCode; status >= 200 && status < 300 {
						observe()
					}
				}()
			}
		}
		r = r.WithContext(withEdgeRequestContext(r.Context(), requestLogEntry.ClientIP, shareUser, shareSessionHash, edgeFullResolved, edgeFullDecision))
		if isReservedDynamicRoute(r.URL.Path) {
			var rw http.ResponseWriter
			if speedLimitBytes > 0 {
				rw = &rateLimitedWriter{
					ResponseWriter: w,
					bytesPerSec:    speedLimitBytes,
					written:        &inst.bytesOut,
					cumulative:     &inst.cumulativeBytesOut,
					start:          time.Now(),
					ctx:            r.Context(),
					meter:          trafficMeter,
					quota:          inst.quota,
				}
			} else {
				rw = &meteredWriter{ResponseWriter: w, written: &inst.bytesOut, cumulative: &inst.cumulativeBytesOut, meter: trafficMeter, quota: inst.quota}
			}
			rw = pm.shares.wrapWriter(rw, r, shareUser, site.ID, shareSessionHash)
			if dynamicIssuer == nil {
				writeDynamicCapabilityUnavailable(rw)
			} else {
				dynamicIssuer.serve(rw, r)
			}
			return
		}

		if tryRedirectToEdgeNode(w, r, pm, site, target, playbackTarget, isRedirectMode, policy, configuredHeaders, inst.trustedProxies, requestLogEntry.ClientIP, shareUser, shareSessionHash) {
			return
		}

		if site.MainVideoStreamMode == mainVideoStreamModeDirect && isMainVideoStreamRequest(r) {
			if inst.directRedirectCache != nil {
				cacheKey := directRedirectCacheKey(site.ID, shareSessionHash, requestLogEntry.ClientIP, r)
				if statusCode, location, hit := inst.directRedirectCache.get(cacheKey, time.Now()); hit {
					w.Header().Set("Location", location)
					w.Header().Set("Cache-Control", "private, no-store")
					w.Header().Set("X-Yundu-Direct-Cache", "HIT")
					w.WriteHeader(statusCode)
					return
				}
				if cacheKey != "" {
					r = r.WithContext(context.WithValue(r.Context(), directRedirectCacheKeyContextKey{}, cacheKey))
				}
			}
			directUpstream := target
			if !isRedirectMode {
				directUpstream = upstreamTargetForRequest(r, target, playbackTarget)
			}
			directTarget := mainVideoDirectTarget(r, directUpstream)
			if tracker := backendAddressTrackerFromContext(r.Context()); tracker != nil {
				tracker.SetURL(directTarget)
			}
			r = r.WithContext(context.WithValue(r.Context(), mainVideoDirectFallbackContextKey{}, directTarget))
		}

		if hasUpgradeIntent(r) {
			if !isWebSocketUpgrade(r) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"invalid websocket upgrade"}`))
				return
			}
			wsTarget := upstreamTargetForRequest(r, target, playbackTarget)
			if isRedirectMode {
				wsTarget = target
			}
			handleWebSocket(w, r, wsTarget, target, policy, inst, speedLimitBytes, trafficMeter, configuredHeaders)
			return
		}

		if route, eligible := pingCacheRouteForRequest(r); eligible && inst.pingCache != nil {
			r = r.WithContext(context.WithValue(r.Context(), pingCacheRequestContextKey{}, route))
		}
		cacheTarget := upstreamTargetForRequest(r, target, playbackTarget)
		if isRedirectMode {
			cacheTarget = target
		}

		if isRedirectMode {
			cacheTarget = target
		}
		if cacheReq := pm.assetCache.request(site, r, assetCacheTargetURL(r, cacheTarget)); cacheReq != nil {
			if hit, err := pm.assetCache.read(cacheReq, time.Now()); err == nil && hit != nil {
				var cacheWriter http.ResponseWriter
				if speedLimitBytes > 0 {
					cacheWriter = &rateLimitedWriter{ResponseWriter: w, bytesPerSec: speedLimitBytes, written: &inst.bytesOut, cumulative: &inst.cumulativeBytesOut, start: time.Now(), ctx: r.Context(), meter: trafficMeter, quota: inst.quota}
				} else {
					cacheWriter = &meteredWriter{ResponseWriter: w, written: &inst.bytesOut, cumulative: &inst.cumulativeBytesOut, meter: trafficMeter, quota: inst.quota}
				}
				cacheWriter = pm.shares.wrapWriter(cacheWriter, r, shareUser, site.ID, shareSessionHash)
				serveAssetCacheHit(cacheWriter, r, hit)
				return
			}
			r = r.WithContext(context.WithValue(r.Context(), assetCacheContextKey{}, cacheReq))
		}

		if r.Body != nil {
			r.Body = &meteredReader{ReadCloser: r.Body, read: &inst.bytesIn, cumulative: &inst.cumulativeBytesIn, meter: trafficMeter, quota: inst.quota}
		}
		if len(failoverTargets) > 1 {
			if err := prepareFailoverPlaybackInfoBody(r, redirectPolicy.limits.MaxBodyBytes); err != nil {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"invalid request body"}`))
				return
			}
		}
		if redirectPolicy.profile == dynamicProfileExtreme && isExtremeDynamicRedirectEligibleRequest(r) {
			releaseReplayBody, err := prepareExtremeRedirectReplayBody(r, dynamicState, redirectPolicy.limits.MaxBodyBytes)
			if err != nil {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"invalid request body"}`))
				return
			}
			if releaseReplayBody != nil {
				defer releaseReplayBody()
			}
		}

		var rw http.ResponseWriter
		if speedLimitBytes > 0 {
			rw = &rateLimitedWriter{
				ResponseWriter: w,
				bytesPerSec:    speedLimitBytes,
				written:        &inst.bytesOut,
				cumulative:     &inst.cumulativeBytesOut,
				start:          time.Now(),
				ctx:            r.Context(),
				meter:          trafficMeter,
				quota:          inst.quota,
			}
		} else {
			rw = &meteredWriter{ResponseWriter: w, written: &inst.bytesOut, cumulative: &inst.cumulativeBytesOut, meter: trafficMeter, quota: inst.quota}
		}
		rw = pm.shares.wrapWriter(rw, r, shareUser, site.ID, shareSessionHash)
		finalProxy := http.HandlerFunc(func(responseWriter http.ResponseWriter, request *http.Request) {
			proxy.ServeHTTP(responseWriter, request)
		})
		if inst.imageCache != nil {
			finalProxy = http.HandlerFunc(func(responseWriter http.ResponseWriter, request *http.Request) {
				inst.imageCache.serve(responseWriter, request, cacheTarget, http.HandlerFunc(func(nextWriter http.ResponseWriter, nextRequest *http.Request) {
					proxy.ServeHTTP(nextWriter, nextRequest)
				}))
			})
		}
		if shareLogin != nil {
			for {
				attemptCtx, attemptCancel := context.WithTimeout(r.Context(), shareLoginTotalTimeout)
				shareCapture := newShareLoginCapture(rw)
				attemptReq := r.WithContext(context.WithValue(attemptCtx, shareLoginCaptureKey{}, shareCapture))
				if inst.progress != nil && inst.progress.ServeHTTP(shareCapture, attemptReq, finalProxy) {
					attemptCancel()
					shareCapture.finish(shareLogin)
					return
				}
				finalProxy.ServeHTTP(shareCapture, attemptReq)
				attemptCancel()
				if shareCapture.shouldFailover() {
					prevID := shareLogin.currentAccountID()
					if shareLogin.advanceCandidate(r) {
						log.Printf("[%s] share login account #%d returned HTTP %d; failing over to account #%d",
							site.Name, prevID, shareCapture.status, shareLogin.currentAccountID())
						continue
					}
				}
				shareCapture.finish(shareLogin)
				return
			}
		}
		if inst.progress != nil && inst.progress.ServeHTTP(rw, r, finalProxy) {
			return
		}
		finalProxy.ServeHTTP(rw, r)
	})

	inst.handler = handler
	var listener net.Listener
	var server *http.Server
	if ingressUsesPort(site.IngressMode) {
		listenAddr := fmt.Sprintf(":%d", site.ListenPort)
		listener, err = net.Listen("tcp", listenAddr)
		if err != nil {
			return fmt.Errorf("listen %s: %w", listenAddr, err)
		}
		if siteTLSConfig := pm.siteTLSConfigSnapshot(); siteTLSConfig != nil {
			listener = tls.NewListener(listener, siteTLSConfig)
		}
		listener = limitListener(listener, 2048)
		server = &http.Server{
			Handler:           panelBodyReadDeadline(handler),
			ReadHeaderTimeout: 10 * time.Second,
			ReadTimeout:       0,
			WriteTimeout:      0,
			IdleTimeout:       120 * time.Second,
			MaxHeaderBytes:    64 << 10,
		}
		inst.server = server
		inst.listener = listener
	}
	closeNewListener := func() {
		if listener != nil {
			_ = listener.Close()
		}
	}

	pm.mu.Lock()
	if ingressUsesHost(site.IngressMode) {
		if assignedID, ok := pm.publicHosts[site.PublicHost]; ok && assignedID != site.ID {
			pm.mu.Unlock()
			closeNewListener()
			return fmt.Errorf("public_host %s is already assigned to another site", site.PublicHost)
		}
	}
	if ingressUsesPath(site.IngressMode) {
		if assignedID, ok := pm.pathPrefixes[site.PathPrefix]; ok && assignedID != site.ID {
			pm.mu.Unlock()
			closeNewListener()
			return fmt.Errorf("path_prefix %s is already assigned to another site", site.PathPrefix)
		}
	}
	existing := pm.proxies[site.ID]
	pm.mu.Unlock()
	if existing != nil {
		// Verify persistence before stopping the old instance. lifecycleMu pins the
		// selected instance while trafficMu serializes this flush, so the global
		// routing lock need not be held across a potentially slow SQLite write.
		if err := pm.flushProxyTraffic(existing); err != nil {
			closeNewListener()
			return fmt.Errorf("flush traffic of the instance being replaced: %w", err)
		}
	}

	if existing != nil {
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 15*time.Second)
		shutdownErr := existing.shutdown(shutdownCtx)
		shutdownCancel()
		if shutdownErr != nil {
			closeNewListener()
			return fmt.Errorf("drain the instance being replaced: %w", shutdownErr)
		}
		// Account for bytes produced after the pre-stop flush. If this fails, keep
		// the closed instance in the map with its counters so a retry can persist
		// them rather than silently orphaning traffic.
		if err := pm.flushProxyTraffic(existing); err != nil {
			closeNewListener()
			return fmt.Errorf("final traffic flush of the instance being replaced: %w", err)
		}
		if flushed := existing.Site.TrafficUsed; flushed > inst.persistedTraffic.Load() {
			inst.persistedTraffic.Store(flushed)
			inst.persistedBytesIn.Store(existing.Site.TrafficUsedIn)
			inst.persistedBytesOut.Store(existing.Site.TrafficUsedOut)
			inst.Site.TrafficUsed = flushed
		}
	}

	nextSelfTargets, snapshotErr := pm.buildDynamicSelfTargetPolicy()
	pm.mu.Lock()
	if err := pm.registerSiteHostLocked(site); err != nil {
		pm.mu.Unlock()
		closeNewListener()
		return err
	}
	if snapshotErr != nil {
		pm.dynamicRuntime.selfTargets.Store(nil)
	} else {
		pm.dynamicRuntime.selfTargets.Store(nextSelfTargets)
	}
	pm.proxies[site.ID] = inst
	pm.mu.Unlock()
	if snapshotErr != nil {
		log.Printf("dynamic discovery disabled until the next lifecycle refresh: %v", snapshotErr)
	}
	installed = true

	upstreamLogTarget := redactUpstreamURL(target)
	if server == nil {
		if ingressUsesPath(site.IngressMode) {
			log.Printf("[%s] shared-path proxy %s -> %s (UA: %s)", site.Name, site.PathPrefix, upstreamLogTarget, site.UAMode)
		} else {
			log.Printf("[%s] shared-host proxy %s -> %s (UA: %s)", site.Name, site.PublicHost, upstreamLogTarget, site.UAMode)
		}
		return nil
	}
	inst.portServing.Store(true)
	go func() {
		defer inst.portServing.Store(false)
		if len(playbackHostsSet) > 0 {
			hosts := make([]string, 0, len(playbackHostsSet))
			for h := range playbackHostsSet {
				hosts = append(hosts, h)
			}
			log.Printf("[%s] proxy :%d -> %s (playback hosts: %s, mode: %s, UA: %s)", site.Name, site.ListenPort, upstreamLogTarget, strings.Join(hosts, ", "), site.PlaybackMode, site.UAMode)
		} else {
			protocol := "http"
			if pm.siteTLSConfigSnapshot() != nil {
				protocol = "https"
			}
			log.Printf("[%s] %s :%d -> %s (UA: %s)", site.Name, protocol, site.ListenPort, upstreamLogTarget, site.UAMode)
		}
		err := server.Serve(listener)
		if inst.isAccepting() {
			// A Serve loop that disappears while the lifecycle gate is still open
			// makes a port-only site unavailable even though its instance remains in
			// the map. Record that state for API/runtime diagnostics.
			inst.portServeFailed.Store(true)
			if err != nil && err != http.ErrServerClosed {
				log.Printf("[%s] server error: %v", site.Name, err)
			} else {
				log.Printf("[%s] server stopped unexpectedly", site.Name)
			}
		}
	}()

	return nil
}
