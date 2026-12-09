package panelsec

import (
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"watchman/server/internal/settings"
)

// Guard enforces panel domain restrictions and force-HTTPS policies.
type Guard struct {
	settings  *settings.Store
	log       *slog.Logger
	certState func() CertState

	mu              sync.Mutex
	lastWarn        time.Time
	lastInvalidWarn time.Time
}

// NewGuard builds a panel security guard.
func NewGuard(st *settings.Store, log *slog.Logger) *Guard {
	if log == nil {
		log = slog.Default()
	}
	return &Guard{settings: st, log: log}
}

// SetCertStateCheck registers the formal-certificate classifier (normally
// CertProvider.CertState). Grace mode (literal IP access kept open) applies
// only while panel SSL has never been enabled; an enabled-but-broken
// certificate keeps strict domain checking.
func (g *Guard) SetCertStateCheck(fn func() CertState) {
	g.mu.Lock()
	g.certState = fn
	g.mu.Unlock()
}

// ipGraceAllowed reports whether direct literal-IP access may bypass the
// domain restriction. Without an injected classifier and with SSL enabled the
// guard defaults to strict.
func (g *Guard) ipGraceAllowed(sec settings.PanelSecurityConfig) (allowed bool, state CertState) {
	if !sec.SSLEnabled {
		return true, CertStateNone
	}
	g.mu.Lock()
	fn := g.certState
	g.mu.Unlock()
	if fn == nil {
		return false, CertStateInvalid
	}
	st := fn()
	return st == CertStateNone, st
}

func domainExemptPath(method, p string) bool {
	if exemptPath(p) {
		return true
	}
	// Allow polling an in-flight panel cert issuance job even right after it
	// binds a formal cert and enables strict IP blocking (protected by adminOnly
	// JWT middleware).
	return method == http.MethodGet && strings.HasPrefix(p, "/api/v1/system/panel-cert/issue/")
}

// exemptPath returns true if the path is an essential infrastructure endpoint
// that must never be blocked by strict domain policies (e.g. agent heartbeats,
// agent installs, enrollments, webhooks).
func exemptPath(p string) bool {
	if strings.HasPrefix(p, "/api/v1/secure-entry/") {
		return true
	}
	switch p {
	case "/api/v1/hosts/enroll",
		"/api/v1/host/install_script",
		"/api/v1/install",
		"/api/v1/agent/binary",
		"/install",
		"/install_script",
		"/agent/binary":
		return true
	}
	for _, pre := range []string{
		"/api/v1/apps/webhook/",
		"/api/v1/terminals/share/",
		"/agent/",
	} {
		if strings.HasPrefix(p, pre) {
			return true
		}
	}
	return false
}

// isLoopback reports whether host is a loopback address or localhost.
func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// DomainMiddleware checks the Host header when a panel domain is bound.
// Binding a domain automatically enables strict domain checking: the panel
// can then only be reached through that domain (loopback is always allowed
// for local maintenance; infrastructure paths such as agent enrollments are
// exempt). With no domain bound the panel stays reachable by IP. The panel
// serves only on its primary port, so a request carrying the bound domain on
// that port is the normal entry — there is no portless entry to redirect to.
func (g *Guard) DomainMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		if g.settings == nil {
			c.Next()
			return
		}
		sec := g.settings.PanelSecurity()
		if sec.PanelDomain == "" {
			c.Next()
			return
		}

		path := c.Request.URL.Path
		if domainExemptPath(c.Request.Method, path) {
			c.Next()
			return
		}

		host := c.Request.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		// Bracketed IPv6 literals without a port (e.g. "[::1]") fail
		// SplitHostPort above; strip the brackets so net.ParseIP works.
		host = strings.Trim(strings.TrimSpace(host), "[]")
		host = strings.ToLower(host)

		// Loopback access (127.0.0.1 / localhost) is always allowed for local maintenance.
		if isLoopback(host) {
			c.Next()
			return
		}

		wantDomain := strings.TrimSpace(strings.ToLower(sec.PanelDomain))
		if !strings.EqualFold(host, wantDomain) {
			// Anti-lockout grace mode: when a domain is bound without an active
			// formal HTTPS certificate (e.g. on Cloudflare 8443 before cert
			// issuance/upload completes), keep literal IP access open while
			// still blocking unauthorized domain names.
			isIP := net.ParseIP(host) != nil
			grace, state := g.ipGraceAllowed(sec)
			if isIP && state == CertStateInvalid {
				g.throttle(&g.lastInvalidWarn, "panel certificate configured but invalid (expired/deleted/not covering domain); strict domain restriction kept, direct IP blocked",
					"requested_host", c.Request.Host,
					"bound_domain", wantDomain,
					"client_ip", c.ClientIP(),
				)
			}
			if isIP && grace {
				g.warnThrottled("panel domain bound without active HTTPS certificate; allowing direct IP access in grace mode",
					"requested_host", c.Request.Host,
					"bound_domain", wantDomain,
					"client_ip", c.ClientIP(),
				)
				c.Next()
				return
			}

			g.log.Warn("blocked direct IP or unauthorized domain access to panel",
				"requested_host", c.Request.Host,
				"allowed_domain", wantDomain,
				"client_ip", c.ClientIP(),
				"path", path,
			)

			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{
				"error": "直接 IP 访问或未授权域名已被面板安全策略拦截，请通过绑定的控制台域名访问",
			})
			return
		}

		c.Next()
	}
}

// redirectPort returns the port a forced HTTPS redirect would land on: the
// explicit port in the Host header, or 443 when the browser omitted it.
func redirectPort(r *http.Request) string {
	if _, port, err := net.SplitHostPort(r.Host); err == nil && port != "" {
		return port
	}
	return "443"
}

// httpsReachable reports whether the panel actually terminates TLS on the port
// a forced redirect would target. The panel serves only on its primary port,
// so a redirect to :443 is only reachable when the primary listener is :443;
// a redirect to :80 can never be TLS. An explicit non-standard port is the
// panel's primary listener (its dynamic listener sniffs TLS in place), so
// HTTPS there is available.
func (g *Guard) httpsReachable(r *http.Request) bool {
	switch port := redirectPort(r); port {
	case "80":
		return false
	case "443":
		return g.settings.PrimaryPort() == "443"
	default:
		return true
	}
}

// warnThrottled logs a degraded-access warning at most once a minute so a
// browser stuck in a redirect loop cannot flood the log.
func (g *Guard) warnThrottled(msg string, args ...any) {
	g.throttle(&g.lastWarn, msg, args...)
}

// throttle emits a WARN at most once a minute per timestamp slot.
func (g *Guard) throttle(slot *time.Time, msg string, args ...any) {
	g.mu.Lock()
	now := time.Now()
	emit := now.Sub(*slot) > time.Minute
	if emit {
		*slot = now
	}
	g.mu.Unlock()
	if emit {
		g.log.Warn(msg, args...)
	}
}

// HTTPSMiddleware redirects plaintext HTTP requests to HTTPS when panel SSL
// and force HTTPS are enabled.
func (g *Guard) HTTPSMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		if g.settings == nil {
			c.Next()
			return
		}
		sec := g.settings.PanelSecurity()
		if !sec.SSLEnabled || !sec.ForceHTTPS {
			c.Next()
			return
		}

		path := c.Request.URL.Path
		if exemptPath(path) {
			c.Next()
			return
		}

		// Direct TLS only: the panel is the outermost service, so
		// X-Forwarded-Proto is never trusted. Trusting it would let any
		// direct client forge the header and bypass the forced-HTTPS
		// redirect, receiving panel content over plaintext.
		isTLS := c.Request.TLS != nil
		if !isTLS {
			// Redirecting is only safe when the target really serves TLS. A
			// redirect to :443 is only reachable when the panel's primary
			// listener is :443; otherwise a blind 301 sends every browser
			// to a dead endpoint — the panel then looks unreachable even
			// though the primary port is fine. Keep serving over HTTP in
			// that degraded state and let the settings UI report it.
			if !g.httpsReachable(c.Request) {
				g.warnThrottled("panel force-HTTPS redirect skipped: :443 is not serving (the panel only serves its primary port); panel stays reachable over HTTP",
					"host", c.Request.Host, "path", path)
				c.Next()
				return
			}
			target := "https://" + c.Request.Host + c.Request.RequestURI
			c.Redirect(http.StatusMovedPermanently, target)
			c.Abort()
			return
		}

		c.Next()
	}
}
