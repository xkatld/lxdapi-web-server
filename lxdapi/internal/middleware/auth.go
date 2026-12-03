package middleware

import (
	"crypto/sha256"
	"crypto/subtle"
	"fmt"
	"github.com/gin-contrib/sessions"
	"github.com/gin-gonic/gin"
	"lxdapi/internal/core"
	"lxdapi/internal/db"
	"lxdapi/internal/service"
	"lxdapi/models"
	"lxdapi/pkg/auth"
	"lxdapi/pkg/response"
	"net/http"
	"sync"
	"time"
)

type authAttempt struct {
	count       int
	lastAttempt time.Time
	lockedUntil time.Time
}

type authRateLimiter struct {
	mu       sync.Mutex
	attempts map[string]*authAttempt
}

func newAuthRateLimiter() *authRateLimiter {
	return &authRateLimiter{
		attempts: make(map[string]*authAttempt),
	}
}

const (
	authMaxAttempts   = 10
	authLockDuration  = 15 * time.Minute
	authResetDuration = 5 * time.Minute
	AUTH_MAX_ENTRIES  = 10000
)

func (l *authRateLimiter) isEntryExpired(attempt *authAttempt, now time.Time) bool {
	if !attempt.lockedUntil.IsZero() && now.Before(attempt.lockedUntil) {
		return false
	}
	return now.Sub(attempt.lastAttempt) > authResetDuration
}

func (l *authRateLimiter) evictIfNeeded(now time.Time) {
	if len(l.attempts) < AUTH_MAX_ENTRIES {
		return
	}
	for k, v := range l.attempts {
		if l.isEntryExpired(v, now) {
			delete(l.attempts, k)
		}
	}
	if len(l.attempts) < AUTH_MAX_ENTRIES {
		return
	}
	oldest_key := ""
	var oldest_time time.Time
	for k, v := range l.attempts {
		if oldest_key == "" || v.lastAttempt.Before(oldest_time) {
			oldest_key = k
			oldest_time = v.lastAttempt
		}
	}
	if oldest_key != "" {
		delete(l.attempts, oldest_key)
	}
}

func (l *authRateLimiter) isLocked(key string) (bool, int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	attempt, exists := l.attempts[key]
	if !exists {
		return false, 0
	}
	now := time.Now()
	if !attempt.lockedUntil.IsZero() && now.Before(attempt.lockedUntil) {
		remaining := int(attempt.lockedUntil.Sub(now).Minutes()) + 1
		return true, remaining
	}
	if !attempt.lockedUntil.IsZero() && !now.Before(attempt.lockedUntil) {
		attempt.count = 0
		attempt.lockedUntil = time.Time{}
	}
	if now.Sub(attempt.lastAttempt) > authResetDuration {
		delete(l.attempts, key)
		return false, 0
	}
	return false, 0
}

func (l *authRateLimiter) recordFailure(key string) (bool, int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	attempt, exists := l.attempts[key]
	if !exists {
		l.evictIfNeeded(now)
		attempt = &authAttempt{}
		l.attempts[key] = attempt
	} else if !attempt.lockedUntil.IsZero() && !now.Before(attempt.lockedUntil) {
		attempt.count = 0
		attempt.lockedUntil = time.Time{}
	}
	if now.Sub(attempt.lastAttempt) > authResetDuration {
		attempt.count = 0
	}
	attempt.count++
	attempt.lastAttempt = now
	if attempt.count >= authMaxAttempts {
		attempt.lockedUntil = now.Add(authLockDuration)
		return true, int(authLockDuration.Minutes())
	}
	return false, authMaxAttempts - attempt.count
}

func (l *authRateLimiter) reset(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.attempts, key)
}

var (
	systemAuthLimiter    = newAuthRateLimiter()
	userBasicAuthLimiter = newAuthRateLimiter()
	containerAuthLimiter = newAuthRateLimiter()
)

func secureSessionOptions(maxAge int) sessions.Options {
	isSecure := false
	if core.GlobalConfig != nil {
		isSecure = core.GlobalConfig.System.Server.TLS.Enabled
	}
	return sessions.Options{
		Path:     "/",
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   isSecure,
		SameSite: http.SameSiteLaxMode,
	}
}

func SystemAuth() gin.HandlerFunc {
	return func(c *gin.Context) {
		clientIP := c.ClientIP()
		if locked, remaining := systemAuthLimiter.isLocked(clientIP); locked {
			response.Error(c, 429, fmt.Sprintf("认证失败次数过多，请在%d分钟后重试", remaining))
			c.Abort()
			return
		}

		cfg := core.GlobalConfig
		provided := c.GetHeader("X-API-Hash")
		valid := false
		if cfg != nil && provided != "" && core.ValidSecret(cfg.System.Security.APIHash) {
			expected_hash := sha256.Sum256([]byte(cfg.System.Security.APIHash))
			provided_hash := sha256.Sum256([]byte(provided))
			valid = subtle.ConstantTimeCompare(expected_hash[:], provided_hash[:]) == 1
		}
		if !valid {
			if locked, lockMins := systemAuthLimiter.recordFailure(clientIP); locked {
				response.Error(c, 429, fmt.Sprintf("认证失败次数过多，已被锁定%d分钟", lockMins))
			} else {
				response.Error(c, 401, "系统级认证失败")
			}
			c.Abort()
			return
		}
		systemAuthLimiter.reset(clientIP)
		c.Set("auth_level", auth.LevelSystem)
		c.Next()
	}
}

func AdminAuth() gin.HandlerFunc {
	return func(c *gin.Context) {
		username := admin_session_username(get_session(c))
		if username == "" {
			deny(c, 401, "未登录或登录已过期，请重新登录")
			return
		}
		c.Set("auth_level", auth.LevelAdmin)
		c.Set("admin_username", username)
		c.Next()
	}
}

func AdminPageAuth() gin.HandlerFunc {
	return func(c *gin.Context) {
		if username := configured_admin_username(); username != "" {
			session := get_session(c)
			if provided := c.Query("token"); provided != "" {
				token := page_token(provided, "admin")
				if token != nil && token.Target == username && session != nil {
					session.Options(secureSessionOptions(86400))
					session.Set("admin_logged_in", true)
					session.Set("admin_username", username)
					if session.Save() == nil {
						destination := *c.Request.URL
						query := destination.Query()
						query.Del("token")
						destination.RawQuery = query.Encode()
						c.Header("Referrer-Policy", "no-referrer")
						redirect_to_login(c, destination.RequestURI())
						return
					}
				}
			} else if admin_session_username(session) != "" {
				c.Next()
				return
			}
		}
		redirect_to_login(c, "/admin/login")
	}
}

func IssueAdminAccessToken(c *gin.Context) {
	username := configured_admin_username()
	if username == "" || db.DB == nil {
		response.Error(c, 500, "管理员令牌不可用")
		return
	}
	token, err := service.CreateAccessToken("admin", username, 30*time.Minute)
	if err != nil {
		response.Error(c, 500, "生成令牌失败")
		return
	}
	response.Success(c, gin.H{
		"token":      token.Token,
		"jump_url":   "/admin/dashboard?token=" + token.Token,
		"expires_at": token.ExpiresAt,
	})
}

func UserAuth() gin.HandlerFunc {
	return func(c *gin.Context) {
		session := get_session(c)
		username := session_username(session, "user_logged_in", "user_username")
		if username == "" {
			deny(c, 401, "未登录或登录已过期，请重新登录")
			return
		}
		user := active_user(username)
		if user == nil {
			clear_session(session)
			deny(c, 403, "账户不可用")
			return
		}
		c.Set("auth_level", auth.LevelUser)
		c.Set("username", user.Username)
		c.Next()
	}
}

func UserBasicAuth() gin.HandlerFunc {
	return func(c *gin.Context) {
		clientIP := c.ClientIP()
		if locked, remaining := userBasicAuthLimiter.isLocked(clientIP); locked {
			response.Error(c, 429, fmt.Sprintf("认证失败次数过多，请在%d分钟后重试", remaining))
			c.Abort()
			return
		}

		username := c.GetHeader("X-User-Username")
		password := c.GetHeader("X-User-Password")
		if username == "" || password == "" || db.DB == nil {
			deny(c, 401, "缺少用户认证信息")
			return
		}
		user, err := service.GetUserByUsernameAndAPIKey(username, password)
		if err != nil || user == nil || user.Status != "active" {
			if locked, lockMins := userBasicAuthLimiter.recordFailure(clientIP); locked {
				response.Error(c, 429, fmt.Sprintf("认证失败次数过多，已被锁定%d分钟", lockMins))
			} else {
				response.Error(c, 401, "用户认证失败")
			}
			c.Abort()
			return
		}

		userBasicAuthLimiter.reset(clientIP)
		c.Set("auth_level", auth.LevelUser)
		c.Set("username", user.Username)
		c.Next()
	}
}

func UserAuthOrBasic() gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.GetHeader("X-User-Username") != "" {
			UserBasicAuth()(c)
		} else {
			UserAuth()(c)
		}
	}
}

func UserPageAuth() gin.HandlerFunc {
	return func(c *gin.Context) {
		if provided := c.Query("token"); provided != "" {
			token := page_token(provided, "user")
			if token != nil {
				if user, session := active_user(token.Target), get_session(c); user != nil && session != nil {
					session.Options(secureSessionOptions(86400))
					session.Set("user_logged_in", true)
					session.Set("user_username", user.Username)
					session.Set("user_id", user.ID)
					if session.Save() == nil {
						c.Header("Referrer-Policy", "no-referrer")
						redirect_to_login(c, "/user/containers")
						return
					}
				}
			}
			redirect_to_login(c, "/user/login")
			return
		}
		session := get_session(c)
		if username := session_username(session, "user_logged_in", "user_username"); username != "" {
			if active_user(username) != nil {
				c.Next()
				return
			}
			clear_session(session)
			redirect_to_login(c, "/user/login?error=disabled")
			return
		}
		redirect_to_login(c, "/user/login")
	}
}

func ContainerAuth() gin.HandlerFunc {
	return func(c *gin.Context) {
		clientIP := c.ClientIP()
		if locked, remaining := containerAuthLimiter.isLocked(clientIP); locked {
			response.Error(c, 429, fmt.Sprintf("认证失败次数过多，请在%d分钟后重试", remaining))
			c.Abort()
			return
		}

		hash := c.GetHeader("X-Container-Hash")
		if hash == "" || db.DB == nil {
			deny(c, 401, "缺少有效的容器凭证")
			return
		}
		cred, err := service.GetContainerByHash(hash)
		if err != nil || cred == nil || cred.ContainerName == "" {
			if locked, lockMins := containerAuthLimiter.recordFailure(clientIP); locked {
				response.Error(c, 429, fmt.Sprintf("认证失败次数过多，已被锁定%d分钟", lockMins))
			} else {
				response.Error(c, 401, "容器级认证失败")
			}
			c.Abort()
			return
		}
		var container models.Container
		if err := db.DB.Where("name = ?", cred.ContainerName).First(&container).Error; err != nil || active_user(container.UserID) == nil {
			deny(c, 403, "容器所属账户不可用")
			return
		}
		containerAuthLimiter.reset(clientIP)
		c.Set("auth_level", auth.LevelContainer)
		c.Set("container_name", cred.ContainerName)
		c.Next()
	}
}

func get_session(c *gin.Context) sessions.Session {
	value, _ := c.Get(sessions.DefaultKey)
	session, _ := value.(sessions.Session)
	return session
}

func session_username(session sessions.Session, login_key, username_key string) string {
	if session == nil || session.Get(login_key) != true {
		return ""
	}
	username, _ := session.Get(username_key).(string)
	return username
}

func configured_admin_username() string {
	if cfg := core.GlobalConfig; cfg != nil && cfg.Admin.Enabled {
		return cfg.Admin.Username
	}
	return ""
}

func admin_session_username(session sessions.Session) string {
	username := session_username(session, "admin_logged_in", "admin_username")
	if username != configured_admin_username() {
		return ""
	}
	return username
}

func active_user(username string) *models.User {
	if username == "" || db.DB == nil {
		return nil
	}
	user, err := service.GetUserByUsername(username)
	if err != nil || user.Status != "active" {
		return nil
	}
	return user
}

func page_token(provided, token_type string) *models.AccessToken {
	if db.DB == nil {
		return nil
	}
	token, err := service.ConsumeAccessToken(provided, token_type)
	if err != nil || token.Type != token_type {
		return nil
	}
	return token
}

func clear_session(session sessions.Session) {
	session.Clear()
	_ = session.Save()
}

func deny(c *gin.Context, code int, message string) {
	response.Error(c, code, message)
	c.Abort()
}

func redirect_to_login(c *gin.Context, destination string) {
	c.Redirect(http.StatusFound, destination)
	c.Abort()
}
