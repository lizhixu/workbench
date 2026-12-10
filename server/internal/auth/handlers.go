package auth

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

// Handlers bundles the user-management REST endpoints.
type Handlers struct {
	store *Store
	// onUserDeleted lets other stores drop data keyed by username when an
	// account is removed, so a recreated account does not inherit it.
	onUserDeleted func(username string)

	failMu        sync.Mutex
	loginFails    map[string]*loginFailEntry
	lastFailSweep time.Time
	onBruteForce  func(username, clientIP string, attempts int)
}

// loginFailEntry tracks one username+IP bucket: the timestamps of recent
// failures inside the sliding window and when the brute-force callback last
// fired, so sustained attacks alert at most once per cooldown window.
type loginFailEntry struct {
	stamps       []time.Time
	lastNotified time.Time
}

// NewHandlers creates an auth Handlers backed by the given store.
func NewHandlers(store *Store) *Handlers {
	return &Handlers{
		store:      store,
		loginFails: make(map[string]*loginFailEntry),
	}
}

// OnLoginBruteForce registers a callback fired when the same username+IP fails
// authentication at least 5 times within a 10-minute sliding window.
func (h *Handlers) OnLoginBruteForce(fn func(username, clientIP string, attempts int)) *Handlers {
	h.onBruteForce = fn
	return h
}

// OnUserDeleted registers a callback invoked after an account is deleted.
func (h *Handlers) OnUserDeleted(fn func(username string)) *Handlers {
	h.onUserDeleted = fn
	return h
}

// Register mounts user-management routes on the given router group.
// The group is expected to already require authentication (Middleware applied).
func (h *Handlers) Register(rg *gin.RouterGroup) {
	// Any authenticated user may read their own profile and end their session.
	rg.GET("/auth/me", h.me)
	rg.POST("/auth/logout", h.logout)

	// User management is admin-only. Operators/viewers can still read their
	// own profile via /auth/me, but the admin user list is gated.
	rg.GET("/users", RequireRole(RoleAdmin), h.listUsers)
	rg.POST("/users", RequireRole(RoleAdmin), h.createUser)
	rg.PUT("/users/:username/password", h.updatePassword)
	rg.PUT("/users/:username/role", RequireRole(RoleAdmin), h.updateRole)
	rg.POST("/users/:username/reset-password", RequireRole(RoleAdmin), h.resetPassword)
	rg.DELETE("/users/:username", RequireRole(RoleAdmin), h.deleteUser)
}

// me returns the caller's own account, so a client holding a token can confirm
// it is still valid and learn its role without guessing from local storage.
func (h *Handlers) me(c *gin.Context) {
	u, ok := h.store.Get(Username(c))
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "account no longer exists"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": u})
}

// logout exists so clients have one endpoint to call when signing out. Tokens
// are stateless JWTs that stay valid until they expire, so the server cannot
// revoke them here; the client must discard its copy. The response says so
// explicitly rather than implying the token was invalidated.
func (h *Handlers) logout(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{
		"ok":   true,
		"note": "令牌为无状态 JWT，服务端不吊销；客户端需自行丢弃令牌，令牌到期前仍然有效",
	})
}

// Login handles POST /auth/login. This is registered as a PUBLIC route (before
// the auth middleware) by the router.
func (h *Handlers) Login(c *gin.Context) {
	var body struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	tok, u, err := h.store.Authenticate(body.Username, body.Password)
	if err != nil {
		h.recordLoginFailure(body.Username, c.ClientIP())
		c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
		return
	}
	h.clearLoginFailures(body.Username, c.ClientIP())
	c.JSON(http.StatusOK, gin.H{
		"token":      tok,
		"user":       gin.H{"username": u.Username, "role": u.Role},
		"expires_in": 86400,
	})
}

const (
	loginFailWindow    = 10 * time.Minute
	loginFailThreshold = 5
	// loginFailCooldown bounds how often a sustained attack re-notifies: once
	// the threshold is crossed, further failures in the same window must not
	// page again until this much time has elapsed.
	loginFailCooldown = loginFailWindow
	// maxLoginFailKeys caps the map so an attacker rotating usernames/IPs
	// cannot grow it without bound.
	maxLoginFailKeys = 10000
	// maxLoginFailStamps caps the per-key timestamp slice.
	maxLoginFailStamps = 64
)

// maxLoginNameLen caps how much of an attacker-supplied username is kept in
// memory or forwarded to alerts.
const maxLoginNameLen = 64

// TruncateLoginName trims and caps a username to maxLoginNameLen runes.
func TruncateLoginName(username string) string {
	u := strings.TrimSpace(username)
	if r := []rune(u); len(r) > maxLoginNameLen {
		u = string(r[:maxLoginNameLen])
	}
	return u
}

// LoginNameHash returns a short stable hash of the normalised username, used
// as map / dedup key so arbitrary-length input never becomes a key verbatim.
func LoginNameHash(username string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(strings.TrimSpace(username))))
	return hex.EncodeToString(sum[:8])
}

func loginFailKey(username, clientIP string) string {
	return LoginNameHash(username) + "|" + clientIP
}

func (h *Handlers) recordLoginFailure(username, clientIP string) {
	if h.onBruteForce == nil {
		return
	}
	key := loginFailKey(username, clientIP)
	now := time.Now()
	cutoff := now.Add(-loginFailWindow)

	h.failMu.Lock()
	if h.loginFails == nil {
		h.loginFails = make(map[string]*loginFailEntry)
	}
	// A failed login is the only writer, and an attacker can vary the source
	// IP freely, so drop keys whose whole window has expired at most once per
	// window instead of letting the map grow without bound.
	if now.Sub(h.lastFailSweep) >= loginFailWindow {
		h.lastFailSweep = now
		for k, ent := range h.loginFails {
			if ent == nil || len(ent.stamps) == 0 || !ent.stamps[len(ent.stamps)-1].After(cutoff) {
				delete(h.loginFails, k)
			}
		}
	}
	ent := h.loginFails[key]
	if ent == nil {
		// Still enforce a hard cap between sweeps: evict expired buckets first,
		// then drop arbitrary buckets if the map is still full.
		if len(h.loginFails) >= maxLoginFailKeys {
			for k, e := range h.loginFails {
				if e == nil || len(e.stamps) == 0 || !e.stamps[len(e.stamps)-1].After(cutoff) {
					delete(h.loginFails, k)
				}
			}
			for k := range h.loginFails {
				if len(h.loginFails) < maxLoginFailKeys {
					break
				}
				delete(h.loginFails, k)
			}
		}
		ent = &loginFailEntry{}
		h.loginFails[key] = ent
	}
	kept := make([]time.Time, 0, len(ent.stamps)+1)
	for _, ts := range ent.stamps {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	kept = append(kept, now)
	if len(kept) > maxLoginFailStamps {
		kept = kept[len(kept)-maxLoginFailStamps:]
	}
	ent.stamps = kept
	count := len(kept)
	fire := false
	if count >= loginFailThreshold && now.Sub(ent.lastNotified) >= loginFailCooldown {
		ent.lastNotified = now
		fire = true
	}
	h.failMu.Unlock()

	// Fire at most once per cooldown window even during a sustained attack.
	if fire {
		go h.onBruteForce(TruncateLoginName(username), clientIP, count)
	}
}

func (h *Handlers) clearLoginFailures(username, clientIP string) {
	key := loginFailKey(username, clientIP)
	h.failMu.Lock()
	delete(h.loginFails, key)
	h.failMu.Unlock()
}

func (h *Handlers) listUsers(c *gin.Context) {
	users := h.store.List()
	c.JSON(http.StatusOK, gin.H{"data": users, "total": len(users)})
}

func (h *Handlers) createUser(c *gin.Context) {
	var body struct {
		Username string `json:"username"`
		Password string `json:"password"`
		Role     Role   `json:"role"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	u, err := h.store.Create(body.Username, body.Password, body.Role)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusCreated, gin.H{"data": u})
}

func (h *Handlers) updatePassword(c *gin.Context) {
	target := c.Param("username")
	caller := Username(c)
	// Non-admins may only change their own password.
	if target != caller && RoleOf(c) != RoleAdmin {
		c.JSON(http.StatusForbidden, gin.H{"error": "can only change your own password"})
		return
	}
	var body struct {
		OldPassword string `json:"old_password"`
		NewPassword string `json:"new_password"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	// Admins changing other users' passwords don't supply old_password.
	if target == caller {
		if err := h.store.UpdatePassword(target, body.OldPassword, body.NewPassword); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
	} else {
		if err := h.store.ResetPassword(target, body.NewPassword); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

func (h *Handlers) updateRole(c *gin.Context) {
	var body struct {
		Role Role `json:"role"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if err := h.store.UpdateRole(c.Param("username"), body.Role); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

func (h *Handlers) resetPassword(c *gin.Context) {
	var body struct {
		NewPassword string `json:"new_password"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if err := h.store.ResetPassword(c.Param("username"), body.NewPassword); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

func (h *Handlers) deleteUser(c *gin.Context) {
	username := c.Param("username")
	if err := h.store.Delete(username); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if h.onUserDeleted != nil {
		h.onUserDeleted(username)
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}
