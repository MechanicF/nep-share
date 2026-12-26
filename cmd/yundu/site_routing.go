package main

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"
)

func normalizeTargetURL(addr string) (*url.URL, error) {
	addr = strings.TrimSpace(addr)
	addr = strings.ReplaceAll(addr, "：", ":")
	if addr == "" {
		return nil, fmt.Errorf("target URL is required")
	}
	if len(addr) > 2048 {
		return nil, fmt.Errorf("target URL is too long")
	}
	explicitScheme := strings.Contains(addr, "://")
	if !explicitScheme {
		addr = "http://" + addr
	}
	parsed, err := url.Parse(addr)
	if err != nil {
		return nil, err
	}
	parsed.Scheme = strings.ToLower(parsed.Scheme)
	if !explicitScheme && parsed.Port() == "443" {
		parsed.Scheme = "https"
	}
	if (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" || parsed.Hostname() == "" || parsed.Opaque != "" {
		return nil, fmt.Errorf("invalid target URL")
	}
	if parsed.User != nil {
		return nil, fmt.Errorf("target URL must not contain credentials")
	}
	if parsed.Fragment != "" {
		return nil, fmt.Errorf("target URL must not contain a fragment")
	}
	if port := parsed.Port(); port != "" {
		value, err := strconv.Atoi(port)
		if err != nil || value < 1 || value > 65535 {
			return nil, fmt.Errorf("target URL contains an invalid port")
		}
	}
	return parsed, nil
}

// redactUpstreamURL keeps operator logs useful without retaining credentials,
// paths, or signed query parameters from configured upstreams.
func redactUpstreamURL(target *url.URL) string {
	if target == nil || target.Scheme == "" || target.Host == "" {
		return "configured upstream"
	}
	return strings.ToLower(target.Scheme) + "://" + target.Host
}

func redirectHostKey(target *url.URL) string {
	host := strings.ToLower(strings.TrimSuffix(target.Hostname(), "."))
	if host == "" {
		return ""
	}
	port := target.Port()
	scheme := strings.ToLower(target.Scheme)
	if scheme != "http" && scheme != "https" {
		return ""
	}
	authority := host
	if strings.Contains(host, ":") {
		authority = "[" + host + "]"
	}
	if port != "" && !((scheme == "http" && port == "80") || (scheme == "https" && port == "443")) {
		authority = net.JoinHostPort(host, port)
	}
	return scheme + "://" + authority
}

// sameRedirectAuthority reports whether two URLs share scheme, host, and
// effective port. Redirects that stay within the same authority may keep the
// client's headers; anything else is a cross-origin hop.
func sameRedirectAuthority(from, to *url.URL) bool {
	return redirectHostKey(from) == redirectHostKey(to)
}

func singleJoiningSlash(a, b string) string {
	aSlash := strings.HasSuffix(a, "/")
	bSlash := strings.HasPrefix(b, "/")
	switch {
	case aSlash && bSlash:
		return a + b[1:]
	case !aSlash && !bSlash:
		return a + "/" + b
	default:
		return a + b
	}
}

func joinURLPath(base, request *url.URL) (joinedPath, joinedRawPath string) {
	if base.RawPath == "" && request.RawPath == "" {
		return singleJoiningSlash(base.Path, request.Path), ""
	}
	basePath := base.EscapedPath()
	requestPath := request.EscapedPath()
	baseSlash := strings.HasSuffix(basePath, "/")
	requestSlash := strings.HasPrefix(requestPath, "/")
	switch {
	case baseSlash && requestSlash:
		return base.Path + request.Path[1:], basePath + requestPath[1:]
	case !baseSlash && !requestSlash:
		return base.Path + "/" + request.Path, basePath + "/" + requestPath
	default:
		return base.Path + request.Path, basePath + requestPath
	}
}

func mergeUpstreamRawQuery(baseQuery, clientQuery string) string {
	if baseQuery == "" {
		return clientQuery
	}
	if clientQuery == "" {
		return baseQuery
	}
	baseKeys := make(map[string]struct{})
	for _, segment := range strings.Split(baseQuery, "&") {
		if segment == "" {
			continue
		}
		key := segment
		if idx := strings.IndexByte(segment, '='); idx >= 0 {
			key = segment[:idx]
		}
		if unescaped, err := url.QueryUnescape(key); err == nil {
			key = unescaped
		}
		baseKeys[key] = struct{}{}
	}
	kept := make([]string, 0, strings.Count(clientQuery, "&")+1)
	for _, segment := range strings.Split(clientQuery, "&") {
		if segment == "" {
			continue
		}
		key := segment
		if idx := strings.IndexByte(segment, '='); idx >= 0 {
			key = segment[:idx]
		}
		if unescaped, err := url.QueryUnescape(key); err == nil {
			key = unescaped
		}
		if _, exists := baseKeys[key]; exists {
			continue
		}
		kept = append(kept, segment)
	}
	if len(kept) == 0 {
		return baseQuery
	}
	return baseQuery + "&" + strings.Join(kept, "&")
}

func applyUpstreamURL(requestURL, upstream *url.URL) {
	requestURL.Scheme = upstream.Scheme
	requestURL.Host = upstream.Host
	requestURL.Path, requestURL.RawPath = joinURLPath(upstream, requestURL)
	requestURL.RawQuery = mergeUpstreamRawQuery(upstream.RawQuery, requestURL.RawQuery)
}

func normalizePublicHost(value string) (string, error) {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "" {
		return "", nil
	}
	value = strings.TrimSuffix(value, ".")
	if value == "" || len(value) > 253 || !strings.Contains(value, ".") {
		return "", fmt.Errorf("public_host must be a fully-qualified DNS name")
	}
	if strings.ContainsAny(value, "/:*[]") || net.ParseIP(value) != nil {
		return "", fmt.Errorf("public_host must not contain a scheme, path, port, wildcard, or IP address")
	}
	for _, label := range strings.Split(value, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return "", fmt.Errorf("public_host contains an invalid DNS label")
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
				return "", fmt.Errorf("public_host must use ASCII DNS labels; encode international names as punycode")
			}
		}
	}
	return value, nil
}

// normalizeRoutePrefix validates the single DNS label used by the optional
// domain-prefix ingress. The full public_host remains the persisted routing
// key so existing databases and Host routing stay compatible.
func normalizeRoutePrefix(value string) (string, error) {
	value = strings.ToLower(strings.TrimSpace(value))
	value = strings.TrimSuffix(value, ".")
	if value == "" || len(value) > 63 || value[0] == '-' || value[len(value)-1] == '-' {
		return "", fmt.Errorf("route_prefix must be a valid DNS label")
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
			return "", fmt.Errorf("route_prefix must use only ASCII letters, digits, and hyphens")
		}
	}
	return value, nil
}

var reservedPathIngressPrefixes = map[string]struct{}{
	"api": {}, "css": {}, "js": {}, "fonts": {}, "index.html": {}, "favicon.svg": {}, "_meridian": {}, "dm": {},
}

// normalizePathPrefix validates the single URL path segment used by shared
// path ingress. A single segment keeps routing deterministic and prevents a
// site from shadowing panel APIs or embedded assets.
func normalizePathPrefix(value string) (string, error) {
	value = strings.TrimSpace(value)
	value = strings.Trim(value, "/")
	value = strings.ToLower(value)
	if value == "" {
		return "", nil
	}
	if len(value) > 64 {
		return "", fmt.Errorf("path_prefix must not exceed 64 characters")
	}
	if _, reserved := reservedPathIngressPrefixes[value]; reserved {
		return "", fmt.Errorf("path_prefix conflicts with a reserved panel path")
	}
	for _, r := range value {
		if r > unicode.MaxASCII || !((r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_') {
			return "", fmt.Errorf("path_prefix must use only ASCII letters, digits, hyphens, and underscores")
		}
	}
	return "/" + value, nil
}

// routeSiteSelector returns the per-server route selector used in a share
// user's personal-route address (/<prefix>/emby/<selector>).
// A site with a path prefix uses it without the leading slash
// (e.g. /69 -> "69"); a site without one (host ingress, e.g. EMOS) uses
// its lowercased name (e.g. EMOS -> "emos").
// Selectors must be unique across sites: when matching, path-prefix
// selectors win over name selectors, so a host-ingress site whose name
// collides with another site's path prefix can never shadow it.
// NOTE: keep site names away from Emby API path names (System, Users,
// Items, ...) — a host-ingress site named e.g. "System" would make
// /emby/System/Info ambiguous for its users.
func routeSiteSelector(site Site) string {
	if prefix := strings.Trim(strings.TrimSpace(site.PathPrefix), "/"); prefix != "" {
		return strings.ToLower(prefix)
	}
	name := strings.ToLower(strings.TrimSpace(site.Name))
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '~' || r == '-' {
			continue
		}
		return ""
	}
	if strings.Contains(name, "..") {
		return ""
	}
	return name
}

func ingressPathMatches(requestPath, prefix string) bool {
	return prefix != "" && (requestPath == prefix || strings.HasPrefix(requestPath, prefix+"/"))
}

// normalizeEmbeddedIngressRequestPath accepts clients that request the
// historical /emby/<entry>/... form. Emby may construct this form when its
// Base URL is /emby and the external path entry is forwarded separately.
func normalizeEmbeddedIngressRequestPath(requestURL *url.URL, prefix string) bool {
	if requestURL == nil || prefix == "" || requestURL.Path == "" {
		return false
	}
	pathValue := requestURL.Path
	for _, appBase := range []string{"/emby", "/jellyfin"} {
		embedded := appBase + prefix
		if len(pathValue) < len(embedded) || !strings.EqualFold(pathValue[:len(embedded)], embedded) {
			continue
		}
		if len(pathValue) != len(embedded) && pathValue[len(embedded)] != '/' {
			continue
		}
		requestURL.Path = prefix + appBase + pathValue[len(embedded):]
		requestURL.RawPath = ""
		return true
	}
	return false
}

func normalizeStrippedIngressRequestPath(requestURL *url.URL, prefix string) bool {
	if requestURL == nil || prefix == "" || requestURL.Path == "" {
		return false
	}
	normalized := normalizeEmbeddedIngressPathPrefix(requestURL.Path, prefix)
	if normalized == requestURL.Path {
		return false
	}
	requestURL.Path = normalized
	requestURL.RawPath = ""
	return true
}

// normalizeDuplicatedEmbyPrefix collapses a doubled Emby application base
// ("/emby/emby/...") back to a single "/emby/...". Some clients (Hills,
// CapyPlayer, Yamby, SenPlayer) append "/emby" to the server address without
// checking whether it is already there; NEP Share's fixed client address
// already ends in "/emby", so those clients request "/emby/emby/..." and the
// upstream 404s (including login). WWPlayer does not append, so it still
// needs the "/emby" in the address. Collapsing exactly one duplicate here
// keeps both kinds of clients working. Start-of-path only; anything else is
// left untouched.
func normalizeDuplicatedEmbyPrefix(path string) string {
	if len(path) < len("/emby/emby") {
		return path
	}
	if strings.EqualFold(path, "/emby/emby") {
		return path[:len("/emby")]
	}
	if len(path) >= len("/emby/emby/") && strings.EqualFold(path[:len("/emby/emby/")], "/emby/emby/") {
		return path[:len("/emby/")] + path[len("/emby/emby/"):]
	}
	return path
}

// normalizeEmbeddedIngressPathPrefix fixes Emby/Jellyfin responses that place
// X-Forwarded-Prefix after their own application base. For an external entry
// /sntp, Emby can return /emby/sntp/videos/... even though the public route is
// /sntp/emby/videos/.... Only known application-base boundaries are adjusted;
// arbitrary path segments are left untouched.
func normalizeEmbeddedIngressPathPrefix(route, prefix string) string {
	if route == "" || prefix == "" || route[0] != '/' {
		return route
	}
	pathEnd := len(route)
	if index := strings.IndexAny(route, "?#"); index >= 0 {
		pathEnd = index
	}
	pathValue := route[:pathEnd]
	suffix := route[pathEnd:]
	for _, appBase := range []string{"/emby", "/jellyfin"} {
		embedded := appBase + prefix
		if len(pathValue) < len(embedded) || !strings.EqualFold(pathValue[:len(embedded)], embedded) {
			continue
		}
		if len(pathValue) != len(embedded) && pathValue[len(embedded)] != '/' {
			continue
		}
		remainder := pathValue[len(embedded):]
		// Keep an intentionally named /videos-style entry intact when it is
		// indistinguishable from a real Emby media route. Other paths, including
		// vendor-specific playback routes such as /emya/video, are unambiguous.
		if isKnownMediaApplicationRoute(prefix) {
			continue
		}
		return pathValue[:len(appBase)] + remainder + suffix
	}
	return route
}

// stripEmbeddedRegisteredPrefix removes an ingress prefix that Emby embedded
// after its application base ("/emby/<prefix>/videos/...") when that prefix is
// a registered personal-route or site path prefix and what follows is a known
// media/application route. This covers the personal-route + site-selector
// form: the entry prefix stripped at the router is the personal prefix (or the
// site prefix), while the prefix Emby embedded from X-Forwarded-Prefix may be
// the other one, so normalizeEmbeddedIngressPathPrefix alone misses it and
// the malformed path is forwarded to the origin, which 404s. Only registered
// prefixes are stripped, a segment that is itself a known application route
// (e.g. the "videos" in /emby/videos/<id>) is never treated as a prefix, and
// normal paths are left untouched. At most three embedded layers are removed.
// isNextRegistered, when non-nil, additionally recognizes a following
// segment as a registered prefix/selector ("/emby/<personal>/<selector>/
// videos/..."); it defaults to isRegistered.
func stripEmbeddedRegisteredPrefix(pathValue string, isRegistered, isNextRegistered func(string) bool) string {
	if pathValue == "" || isRegistered == nil {
		return pathValue
	}
	if isNextRegistered == nil {
		isNextRegistered = isRegistered
	}
	for range 3 {
		stripped, ok := stripOneEmbeddedRegisteredPrefix(pathValue, isRegistered, isNextRegistered)
		if !ok {
			return pathValue
		}
		pathValue = stripped
	}
	return pathValue
}

func stripOneEmbeddedRegisteredPrefix(pathValue string, isRegistered, isNextRegistered func(string) bool) (string, bool) {
	for _, appBase := range []string{"/emby", "/jellyfin"} {
		head := appBase + "/"
		if len(pathValue) <= len(head) || !strings.EqualFold(pathValue[:len(head)], head) {
			continue
		}
		rest := pathValue[len(head):]
		segment := rest
		remainder := ""
		if index := strings.IndexByte(rest, '/'); index >= 0 {
			segment = rest[:index]
			remainder = rest[index:]
		}
		if segment == "" || remainder == "" {
			return pathValue, false
		}
		if isKnownMediaApplicationRoute("/" + segment) {
			return pathValue, false
		}
		next := remainder[1:]
		if index := strings.IndexByte(next, '/'); index >= 0 {
			next = next[:index]
		}
		switch strings.ToLower(next) {
		case "audio", "livetv", "emya", "play":
		default:
			if !isKnownMediaApplicationRoute(remainder) {
				// "/emby/<prefix>/<selector>/videos/...": accept when the next
				// segment is itself a registered prefix/selector and a known
				// media route follows it; the loop strips that layer next
				// (or selector resolution does, on the personal route).
				afterNext := remainder[len(next)+1:]
				if !isNextRegistered("/"+strings.ToLower(next)) || !isKnownMediaApplicationRoute(afterNext) {
					return pathValue, false
				}
			}
		}
		if !isRegistered("/" + strings.ToLower(segment)) {
			return pathValue, false
		}
		return pathValue[:len(appBase)] + remainder, true
	}
	return pathValue, false
}

// stripWhitespaceEncodedPathPrefix removes a leading or app-base-embedded
// path segment that consists solely of whitespace/control characters
// (decoded form of e.g. "/%0D%0A/emby/videos/..."). Some origins return
// PlaybackInfo URLs with a leading CRLF; clients percent-encode it into
// the request path, and forwarding it verbatim makes the origin 404 a
// route that exists. Only whitespace-only segments are stripped, and
// only when a known application/media route follows, so normal paths
// are untouched.
func stripWhitespaceEncodedPathPrefix(pathValue string) string {
	for range 3 {
		stripped, ok := stripOneWhitespaceEncodedPathPrefix(pathValue)
		if !ok {
			return pathValue
		}
		pathValue = stripped
	}
	return pathValue
}

func stripOneWhitespaceEncodedPathPrefix(pathValue string) (string, bool) {
	if pathValue == "" || pathValue[0] != '/' {
		return pathValue, false
	}
	// Leading form: "/<ws>/emby/..." or "/<ws>/videos/...".
	rest := pathValue[1:]
	if index := strings.IndexByte(rest, '/'); index > 0 {
		segment, remainder := rest[:index], rest[index:]
		if strings.TrimSpace(segment) == "" &&
			(strings.HasPrefix(strings.ToLower(remainder), "/emby/") ||
				strings.HasPrefix(strings.ToLower(remainder), "/jellyfin/") ||
				isKnownMediaApplicationRoute(remainder)) {
			return remainder, true
		}
	}
	// Embedded form: "/emby/<ws>/videos/...".
	for _, appBase := range []string{"/emby", "/jellyfin"} {
		head := appBase + "/"
		if len(pathValue) <= len(head) || !strings.EqualFold(pathValue[:len(head)], head) {
			continue
		}
		rest := pathValue[len(head):]
		index := strings.IndexByte(rest, '/')
		if index <= 0 {
			continue
		}
		segment, remainder := rest[:index], rest[index:]
		if strings.TrimSpace(segment) != "" {
			continue
		}
		next := strings.ToLower(remainder[1:])
		if i := strings.IndexByte(next, '/'); i >= 0 {
			next = next[:i]
		}
		switch next {
		case "audio", "livetv", "emya", "play":
			return pathValue[:len(appBase)] + remainder, true
		default:
			if isKnownMediaApplicationRoute(remainder) {
				return pathValue[:len(appBase)] + remainder, true
			}
		}
	}
	return pathValue, false
}

func normalizeEmbeddedRegisteredRequestPath(requestURL *url.URL, isRegistered, isNextRegistered func(string) bool) bool {
	if requestURL == nil || requestURL.Path == "" {
		return false
	}
	normalized := stripEmbeddedRegisteredPrefix(stripWhitespaceEncodedPathPrefix(requestURL.Path), isRegistered, isNextRegistered)
	if normalized == requestURL.Path {
		return false
	}
	requestURL.Path = normalized
	requestURL.RawPath = ""
	return true
}

// addPersonalRouteSelector prefixes a relative PlaybackInfo URL with the
// share user's personal route prefix and inserts the site selector after the
// application base ("/<personal>/emby/<selector>/videos/..."), so the stream
// request deterministically routes to the site that issued it instead of
// relying on session draining or the preferred site. Embedded copies of the
// personal prefix are normalized first; an already-present selector is kept.
func addPersonalRouteSelector(route, personalPrefix, selector string) string {
	if selector == "" || personalPrefix == "" || route == "" || route[0] != '/' {
		return addIngressPathPrefix(route, personalPrefix)
	}
	pathEnd := len(route)
	if index := strings.IndexAny(route, "?#"); index >= 0 {
		pathEnd = index
	}
	pathValue := route[:pathEnd]
	suffix := route[pathEnd:]
	pathValue = normalizeEmbeddedIngressPathPrefix(pathValue, personalPrefix)
	for ingressPathMatches(pathValue, personalPrefix) {
		pathValue = strings.TrimPrefix(pathValue, personalPrefix)
		if pathValue == "" {
			pathValue = "/"
			break
		}
	}
	for _, appBase := range []string{"/emby", "/jellyfin"} {
		if len(pathValue) < len(appBase) || !strings.EqualFold(pathValue[:len(appBase)], appBase) {
			continue
		}
		rest := pathValue[len(appBase):]
		if rest != "" && rest[0] != '/' {
			continue
		}
		if rest == "/"+selector || strings.HasPrefix(rest, "/"+selector+"/") {
			return personalPrefix + pathValue + suffix
		}
		return personalPrefix + pathValue[:len(appBase)] + "/" + selector + rest + suffix
	}
	if isKnownMediaApplicationRoute(pathValue) {
		return personalPrefix + "/emby/" + selector + pathValue + suffix
	}
	return addIngressPathPrefix(route, personalPrefix)
}

func isKnownMediaApplicationRoute(pathValue string) bool {
	if pathValue == "" || pathValue[0] != '/' {
		return false
	}
	segment := pathValue[1:]
	if index := strings.IndexByte(segment, '/'); index >= 0 {
		segment = segment[:index]
	}
	if index := strings.IndexAny(segment, "?#"); index >= 0 {
		segment = segment[:index]
	}
	switch strings.ToLower(segment) {
	case "videos", "items", "users", "sessions", "library", "playback", "socket", "system", "web", "api":
		return true
	default:
		return false
	}
}

func stripIngressPathPrefix(requestURL *url.URL, prefix string) {
	if requestURL == nil || prefix == "" || !ingressPathMatches(requestURL.Path, prefix) {
		return
	}
	rawPrefix := (&url.URL{Path: prefix}).EscapedPath()
	for ingressPathMatches(requestURL.Path, prefix) {
		path := strings.TrimPrefix(requestURL.Path, prefix)
		if path == "" {
			path = "/"
		}
		requestURL.Path = path
		if requestURL.RawPath != "" {
			rawPath := strings.TrimPrefix(requestURL.RawPath, rawPrefix)
			if rawPath == "" {
				rawPath = "/"
			}
			requestURL.RawPath = rawPath
		}
		if path == "/" {
			break
		}
	}
	// Clients may append / to an entry URL that already ends in /. Collapse
	// literal slashes at that boundary without changing escaped media paths.
	escapedPath := requestURL.EscapedPath()
	extraSlashes := len(escapedPath) - len(strings.TrimLeft(escapedPath, "/")) - 1
	if extraSlashes > 0 {
		requestURL.Path = requestURL.Path[extraSlashes:]
		if requestURL.RawPath != "" {
			requestURL.RawPath = escapedPath[extraSlashes:]
		}
	}
}

func addIngressPathPrefix(route, prefix string) string {
	route = normalizeEmbeddedIngressPathPrefix(route, prefix)
	if prefix == "" || route == "" || route[0] != '/' || ingressPathMatches(route, prefix) {
		return route
	}
	return prefix + route
}

func stripUpstreamBasePath(route, basePath string) string {
	basePath = strings.TrimSuffix(basePath, "/")
	if basePath == "" || basePath == "/" {
		return route
	}
	if route == basePath {
		return "/"
	}
	if strings.HasPrefix(route, basePath+"/") {
		return strings.TrimPrefix(route, basePath)
	}
	return route
}

func pathIngressCookiePath(cookiePath, upstreamBasePath, prefix string) string {
	if cookiePath == "" || cookiePath[0] != '/' || prefix == "" {
		return cookiePath
	}
	mapped := stripUpstreamBasePath(cookiePath, upstreamBasePath)
	mapped = addIngressPathPrefix(mapped, prefix)
	if cookiePath == "/" || strings.HasSuffix(cookiePath, "/") {
		mapped = strings.TrimSuffix(mapped, "/") + "/"
	}
	return mapped
}

func safeIngressRedirectPath(pathValue string) bool {
	return pathValue != "" && strings.HasPrefix(pathValue, "/") && !strings.HasPrefix(pathValue, "//") && !strings.HasPrefix(pathValue, "/\\") && !strings.Contains(pathValue, "\\")
}

func prefixPathIngressSetCookies(header http.Header, prefix, upstreamBasePath string) {
	if header == nil || prefix == "" {
		return
	}
	values := header.Values("Set-Cookie")
	if len(values) == 0 {
		return
	}
	header.Del("Set-Cookie")
	for _, value := range values {
		cookie, err := http.ParseSetCookie(value)
		if err != nil {
			continue
		}
		cookie.Path = pathIngressCookiePath(cookie.Path, upstreamBasePath, prefix)
		header.Add("Set-Cookie", cookie.String())
	}
}

func prefixPathIngressResponse(resp *http.Response, prefix, upstreamBasePath string) {
	if resp == nil || prefix == "" {
		return
	}
	prefixPathIngressSetCookies(resp.Header, prefix, upstreamBasePath)
	location := resp.Header.Get("Location")
	if location == "" {
		return
	}
	parsed, err := url.Parse(location)
	if err != nil || parsed.Path == "" {
		return
	}
	if parsed.IsAbs() || parsed.Host != "" {
		if resp.Request == nil || resp.Request.URL == nil || !sameRedirectAuthority(parsed, resp.Request.URL) {
			return
		}
		parsed.Scheme = ""
		parsed.Host = ""
		parsed.User = nil
	}
	if !safeIngressRedirectPath(parsed.Path) {
		return
	}
	parsed.Path = addIngressPathPrefix(stripUpstreamBasePath(parsed.Path, upstreamBasePath), prefix)
	if !safeIngressRedirectPath(parsed.Path) {
		return
	}
	parsed.RawPath = ""
	resp.Header.Set("Location", parsed.String())
}

func normalizeRouteDomain(value string) (string, error) {
	return normalizePublicHost(value)
}

func routeHostForPrefix(prefix, domain string) (string, error) {
	prefix, err := normalizeRoutePrefix(prefix)
	if err != nil {
		return "", err
	}
	domain, err = normalizeRouteDomain(domain)
	if err != nil {
		return "", fmt.Errorf("invalid route domain: %w", err)
	}
	if domain == "" {
		return "", fmt.Errorf("PANEL_ROUTE_DOMAIN is required for domain-prefix ingress")
	}
	host := prefix + "." + domain
	if len(host) > 253 {
		return "", fmt.Errorf("route host is too long")
	}
	return host, nil
}

func routePrefixFromHost(host, domain string) string {
	host, err := normalizePublicHost(host)
	if err != nil {
		return ""
	}
	domain, err = normalizeRouteDomain(domain)
	if err != nil || domain == "" {
		return ""
	}
	suffix := "." + domain
	if !strings.HasSuffix(host, suffix) {
		return ""
	}
	prefix := strings.TrimSuffix(host, suffix)
	if strings.Contains(prefix, ".") {
		return ""
	}
	prefix, err = normalizeRoutePrefix(prefix)
	if err != nil {
		return ""
	}
	return prefix
}

func normalizeIngressMode(value, publicHost string) (string, error) {
	mode := strings.ToLower(strings.TrimSpace(value))
	if mode == "" {
		if publicHost != "" {
			mode = ingressModeHost
		} else {
			mode = ingressModePort
		}
	}
	switch mode {
	case ingressModeUnset:
		if publicHost != "" {
			return "", fmt.Errorf("public_host must be empty when ingress_mode is unset")
		}
	case ingressModePort, ingressModePath:
		if publicHost != "" {
			return "", fmt.Errorf("public_host must be empty when ingress_mode is %s", mode)
		}
	case ingressModeHost, ingressModeBoth:
		if publicHost == "" {
			return "", fmt.Errorf("public_host is required when ingress_mode is %s", mode)
		}
	default:
		return "", fmt.Errorf("ingress_mode must be unset, port, path, host, or both")
	}
	return mode, nil
}

func ingressUsesPort(mode string) bool {
	return mode == ingressModePort || mode == ingressModeBoth
}

func ingressUsesHost(mode string) bool {
	return mode == ingressModeHost || mode == ingressModeBoth
}

func ingressUsesPath(mode string) bool { return mode == ingressModePath }

func ingressUsesPanel(mode string) bool { return ingressUsesHost(mode) || ingressUsesPath(mode) }

const internalHostOnlyPortStart = 8001

func nextAvailableInternalSitePort(sites []Site, panelPort int) (int, error) {
	used := make(map[int]struct{}, len(sites)+1)
	if panelPort >= 1 && panelPort <= 65535 {
		used[panelPort] = struct{}{}
	}
	for _, site := range sites {
		if site.ListenPort >= 1 && site.ListenPort <= 65535 {
			used[site.ListenPort] = struct{}{}
		}
	}
	for port := internalHostOnlyPortStart; port <= 65535; port++ {
		if _, exists := used[port]; !exists {
			return port, nil
		}
	}
	return 0, fmt.Errorf("no internal site port is available")
}

func normalizeDynamicCapabilityPath(requestPath string) string {
	if requestPath == strings.TrimSuffix(dynamicRoutePrefix, "/") || strings.HasPrefix(requestPath, dynamicRoutePrefix) {
		return requestPath
	}
	embyDynamicPrefix := "/emby" + dynamicRoutePrefix
	if requestPath == strings.TrimSuffix(embyDynamicPrefix, "/") {
		return strings.TrimSuffix(dynamicRoutePrefix, "/")
	}
	if strings.HasPrefix(requestPath, embyDynamicPrefix) {
		return dynamicRoutePrefix + strings.TrimPrefix(requestPath, embyDynamicPrefix)
	}
	return ""
}

func isReservedDynamicRoute(requestPath string) bool {
	return normalizeDynamicCapabilityPath(requestPath) != ""
}

// normalizeEmbeddedDynamicCapabilityRequestPath accepts the reserved dynamic
// route when an Emby/Jellyfin client prepends the server's application Base
// URL. Some servers advertise /emby or /jellyfin even though Meridian's
// capability route is rooted at /_meridian/d/. Only the reserved namespace is
// normalized; ordinary application requests keep their original paths.
func normalizeEmbeddedDynamicCapabilityRequestPath(requestURL *url.URL) bool {
	if requestURL == nil || requestURL.Path == "" {
		return false
	}
	for _, appBase := range []string{"/emby", "/jellyfin"} {
		embeddedRoot := appBase + strings.TrimSuffix(dynamicRoutePrefix, "/")
		embeddedPrefix := appBase + dynamicRoutePrefix
		if !strings.EqualFold(requestURL.Path, embeddedRoot) &&
			(len(requestURL.Path) < len(embeddedPrefix) || !strings.EqualFold(requestURL.Path[:len(embeddedPrefix)], embeddedPrefix)) {
			continue
		}
		requestURL.Path = requestURL.Path[len(appBase):]
		requestURL.RawPath = ""
		return true
	}
	return false
}

func requestPublicHost(hostport string) string {
	hostport = strings.TrimSpace(hostport)
	if hostport == "" || strings.HasPrefix(hostport, "[") {
		return ""
	}
	host := hostport
	if parsedHost, _, err := net.SplitHostPort(hostport); err == nil {
		host = parsedHost
	} else if strings.Contains(hostport, ":") {
		return ""
	}
	normalized, err := normalizePublicHost(host)
	if err != nil {
		return ""
	}
	return normalized
}

func validateSiteSettings(name string, listenPort int, targetURL, playbackTargetURL, playbackMode string, streamHosts []string, uaMode, customUserAgent, customClient, customVersion string, quota int64, speedLimit int) error {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 100 {
		return fmt.Errorf("name must be 1-100 characters")
	}
	for _, r := range name {
		if r == '/' || r == '\\' || r == ':' || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return fmt.Errorf("name contains forbidden characters")
		}
	}
	if listenPort < 1 || listenPort > 65535 {
		return fmt.Errorf("listen_port must be between 1 and 65535")
	}
	if len(targetURL) > maxTargetURLLength {
		return fmt.Errorf("target_url must not exceed %d bytes", maxTargetURLLength)
	}
	if _, err := normalizeTargetURL(targetURL); err != nil {
		return fmt.Errorf("invalid target_url: %w", err)
	}
	if strings.TrimSpace(playbackTargetURL) != "" {
		if len(playbackTargetURL) > maxTargetURLLength {
			return fmt.Errorf("playback_target_url must not exceed %d bytes", maxTargetURLLength)
		}
		if _, err := normalizeTargetURL(playbackTargetURL); err != nil {
			return fmt.Errorf("invalid playback_target_url: %w", err)
		}
	}
	if playbackMode != "direct" && playbackMode != "redirect" {
		return fmt.Errorf("playback_mode must be direct or redirect")
	}
	if _, _, _, _, err := normalizeUAConfig(uaMode, customUserAgent, customClient, customVersion); err != nil {
		return err
	}
	if quota < 0 || speedLimit < 0 {
		return fmt.Errorf("traffic_quota and speed_limit must not be negative")
	}
	if speedLimit > maxSpeedLimitMbps {
		return fmt.Errorf("speed_limit must not exceed %d Mbps", maxSpeedLimitMbps)
	}
	playbackAddressCount := len(streamHosts)
	if strings.TrimSpace(playbackTargetURL) != "" {
		playbackAddressCount++
	}
	if playbackAddressCount > maxPlaybackAddresses {
		return fmt.Errorf("playback addresses must contain at most %d entries", maxPlaybackAddresses)
	}
	for _, host := range streamHosts {
		if len(host) > maxTargetURLLength {
			return fmt.Errorf("stream host must not exceed %d bytes", maxTargetURLLength)
		}
		if _, err := normalizeTargetURL(host); err != nil {
			return fmt.Errorf("invalid stream host %q: %w", host, err)
		}
	}
	return nil
}

func normalizeMainVideoStreamMode(value string) (string, error) {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "" {
		return mainVideoStreamModeProxy, nil
	}
	if value != mainVideoStreamModeProxy && value != mainVideoStreamModeDirect {
		return "", fmt.Errorf("main_video_stream_mode must be proxy or direct")
	}
	return value, nil
}

func isMainVideoStreamURL(target *url.URL) bool {
	if target == nil {
		return false
	}
	pathValue := strings.ToLower(target.Path)
	for _, suffix := range []string{
		".srt", ".ass", ".vtt", ".sub",
		".jpg", ".jpeg", ".gif", ".png", ".svg", ".ico", ".webp",
		".js", ".css", ".woff", ".woff2", ".ttf", ".otf", ".map", ".webmanifest",
	} {
		if strings.HasSuffix(pathValue, suffix) {
			return false
		}
	}
	if strings.Contains(pathValue, "/images/") || strings.Contains(pathValue, "/subtitles/") {
		return false
	}
	for _, suffix := range []string{".mp4", ".m4v", ".ogv", ".webm", ".mkv", ".mov", ".avi", ".wmv", ".flv", ".m3u8", ".m3u", ".mpd", ".ts", ".m4s", ".aac", ".m4a"} {
		if strings.HasSuffix(pathValue, suffix) {
			return true
		}
	}
	parts := strings.Split(strings.Trim(pathValue, "/"), "/")
	if len(parts) > 0 && parts[0] == "emby" {
		parts = parts[1:]
	}
	if len(parts) >= 3 && parts[0] == "videos" && parts[1] != "" {
		name := parts[2]
		if dot := strings.IndexByte(name, '.'); dot >= 0 {
			name = name[:dot]
		}
		switch name {
		case "stream", "original", "download", "file":
			return true
		}
	}
	if len(parts) >= 3 && parts[0] == "items" && parts[1] != "" && parts[2] == "download" {
		return true
	}
	// Static is meaningful only on media endpoints; API and artwork query
	// parameters must never turn those requests into direct playback.
	if len(parts) == 2 && (parts[0] == "videos" || parts[0] == "audio") {
		for key, values := range target.Query() {
			if !strings.EqualFold(key, "Static") {
				continue
			}
			for _, value := range values {
				if strings.EqualFold(value, "true") {
					return true
				}
			}
		}
	}
	return false
}

func isMainVideoStreamRequest(r *http.Request) bool {
	return r != nil && r.URL != nil && (r.Method == http.MethodGet || r.Method == http.MethodHead) && !hasUpgradeIntent(r) && !isReservedDynamicRoute(r.URL.Path) && !isPlaybackInfoRequest(r.URL.Path) && isMainVideoStreamURL(r.URL)
}

func mainVideoDirectTarget(r *http.Request, upstream *url.URL) *url.URL {
	if r == nil || r.URL == nil || upstream == nil {
		return nil
	}
	target := *r.URL
	base := *upstream
	// Configured base queries can contain origin-only credentials. Direct mode
	// exposes only authentication that was already present in the client URL.
	base.RawQuery = ""
	base.ForceQuery = false
	applyUpstreamURL(&target, &base)
	target.User = nil
	target.Fragment = ""
	target.RawFragment = ""
	return &target
}

func writeMainVideoDirectRedirect(w http.ResponseWriter, target *url.URL) {
	if w == nil || target == nil {
		return
	}
	w.Header().Set("Location", target.String())
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Length", "0")
	w.WriteHeader(http.StatusTemporaryRedirect)
}

func isPlaybackRequest(path string) bool {
	path = strings.ToLower(path)
	switch {
	case strings.HasPrefix(path, "/videos/"),
		strings.HasPrefix(path, "/emby/videos/"),
		strings.HasPrefix(path, "/audio/"),
		strings.HasPrefix(path, "/emby/audio/"),
		strings.HasPrefix(path, "/livetv/"),
		strings.HasPrefix(path, "/emby/livetv/"):
		return true
	case strings.HasPrefix(path, "/items/"),
		strings.HasPrefix(path, "/emby/items/"):
		return strings.Contains(path, "/download") || strings.Contains(path, "/file")
	default:
		return false
	}
}

func isPlaybackRedirectEndpoint(pathValue string) bool {
	pathValue = strings.ToLower(pathValue)
	switch pathValue {
	case "/emya/video", "/emby/emya/video", "/emya/subtitle", "/emby/emya/subtitle":
		return true
	}
	parts := strings.Split(pathValue, "/")
	switch {
	case len(parts) == 4 && parts[0] == "" && parts[1] == "play" && parts[2] == "video" && parts[3] != "":
		return true
	case len(parts) == 5 && parts[0] == "" && parts[1] == "emby" && parts[2] == "play" && parts[3] == "video" && parts[4] != "":
		return true
	default:
		return false
	}
}

func isPlaybackInfoRequest(path string) bool {
	parts := strings.Split(strings.ToLower(path), "/")
	if len(parts) == 4 {
		return parts[0] == "" && parts[1] == "items" && parts[2] != "" && parts[3] == "playbackinfo"
	}
	return len(parts) == 5 && parts[0] == "" && parts[1] == "emby" && parts[2] == "items" && parts[3] != "" && parts[4] == "playbackinfo"
}

// isEmbyImageRequest reports whether path is an Emby image endpoint
// (/Items/{id}/Images/{type}[/{index}] or /Users/{id}/Images/{type}[/{index}],
// with or without the /emby prefix). Upstream usually answers these with a
// redirect to a poster/backdrop host (TMDB, TheOtherDB, ...); following that
// redirect inside the proxy keeps cover art loading for clients that cannot
// reach the image host directly.
func isEmbyImageRequest(path string) bool {
	parts := strings.Split(strings.ToLower(path), "/")
	if len(parts) > 1 && parts[1] == "emby" {
		parts = append([]string{""}, parts[2:]...)
	}
	if len(parts) != 5 && len(parts) != 6 {
		return false
	}
	if parts[0] != "" || parts[2] == "" || parts[3] != "images" || parts[4] == "" {
		return false
	}
	if parts[1] != "items" && parts[1] != "users" {
		return false
	}
	if len(parts) == 5 {
		return true
	}
	for _, c := range parts[5] {
		if c < '0' || c > '9' {
			return false
		}
	}
	return parts[5] != ""
}

func dynamicStructuredRequestSource(requestPath string) string {
	requestPath = strings.ToLower(requestPath)
	switch {
	case isPlaybackInfoRequest(requestPath):
		return dynamicDiscoverySourcePlaybackInfo
	case strings.HasSuffix(requestPath, ".m3u8"), strings.HasSuffix(requestPath, ".m3u"):
		return dynamicDiscoverySourceHLS
	case strings.HasSuffix(requestPath, ".mpd"):
		return dynamicDiscoverySourceDASH
	default:
		return ""
	}
}

func dynamicStructuredRequestIdentity(r *http.Request) string {
	if r == nil || r.URL == nil {
		return ""
	}
	source := dynamicStructuredRequestSource(r.URL.Path)
	if !dynamicStructuredMethodAllowed(source, r.Method) {
		return ""
	}
	return source
}

func isDynamicRedirectEligibleRequest(r *http.Request) bool {
	if r == nil || r.URL == nil || r.Method != http.MethodGet && r.Method != http.MethodHead || hasUpgradeIntent(r) {
		return false
	}
	return isPlaybackRequest(r.URL.Path) || isPlaybackRedirectEndpoint(r.URL.Path) || isPlaybackInfoRequest(r.URL.Path) || isEmbyImageRequest(r.URL.Path) || dynamicStructuredRequestSource(r.URL.Path) != ""
}

func isDynamicRedirectEligibleRequestForState(r *http.Request, state *dynamicSiteState) bool {
	if isDynamicRedirectEligibleRequest(r) {
		return true
	}
	return r != nil && r.URL != nil && (r.Method == http.MethodGet || r.Method == http.MethodHead) && !hasUpgradeIntent(r) && state != nil && state.hasLearnedPlaybackPath(r.URL.Path, time.Now())
}

func isExtremeDynamicRedirectEligibleRequest(r *http.Request) bool {
	return r != nil && r.URL != nil && r.Method != http.MethodConnect && !hasUpgradeIntent(r) && !isReservedDynamicRoute(r.URL.Path)
}

func upstreamTargetForRequest(r *http.Request, apiTarget, playbackTarget *url.URL) *url.URL {
	if playbackTarget != nil && isPlaybackRequest(r.URL.Path) {
		return playbackTarget
	}
	return apiTarget
}

// resolvePlaybackConfiguration is the single interpretation of the persisted
// playback fields used by both runtime routing and diagnostics. The first
// stream_hosts entry becomes the effective playback target only when the
// dedicated playback_target_url is empty; every configured authority remains
// an allowed redirect destination.
func resolvePlaybackConfiguration(playbackTargetURL, streamHostsRaw string) (*url.URL, map[string]bool, error) {
	var playbackTarget *url.URL
	var err error
	if strings.TrimSpace(playbackTargetURL) != "" {
		playbackTarget, err = normalizeTargetURL(playbackTargetURL)
		if err != nil {
			return nil, nil, fmt.Errorf("invalid playback target URL: %w", err)
		}
	}
	var extraHosts []string
	if strings.TrimSpace(streamHostsRaw) != "" {
		if err := json.Unmarshal([]byte(streamHostsRaw), &extraHosts); err != nil {
			return nil, nil, fmt.Errorf("invalid stream_hosts: %w", err)
		}
	}
	playbackHosts := make(map[string]bool, len(extraHosts)+1)
	if playbackTarget != nil {
		playbackHosts[redirectHostKey(playbackTarget)] = true
	}
	for _, raw := range extraHosts {
		parsed, err := normalizeTargetURL(raw)
		if err != nil {
			return nil, nil, fmt.Errorf("invalid stream host %q: %w", raw, err)
		}
		playbackHosts[redirectHostKey(parsed)] = true
		if playbackTarget == nil {
			playbackTarget = parsed
		}
	}
	return playbackTarget, playbackHosts, nil
}

// writeWebSocketGatewayError answers a hijacked client directly, since the
// http.ResponseWriter is no longer usable once the connection is taken over.
