package pkg_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/gin-gonic/gin"
	"lxdapi/internal/core"
	"lxdapi/internal/db"
	"lxdapi/internal/middleware"
	"lxdapi/pkg/auth"
	"lxdapi/pkg/response"
)

func TestConfig_rejects_missing_and_placeholder_secrets(t *testing.T) {
	valid := core.Config{
		System: core.SystemConfig{Security: core.SecurityConfig{APIHash: "system-test-value"}},
		Admin:  core.AdminConfig{Enabled: true, Username: "operator", Password: "admin-test-value", SessionSecret: "session-test-value"},
	}
	if err := valid.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(*core.Config){
		func(c *core.Config) { c.System.Security.APIHash = " " },
		func(c *core.Config) { c.Admin.SessionSecret = "__SESSION_SECRET__" },
		func(c *core.Config) { c.Admin.Password = "ChangeMe" },
		func(c *core.Config) { c.System.Database.Type = "postgres" },
	} {
		invalid := valid
		change(&invalid)
		if err := invalid.Validate(); err == nil {
			t.Error("无效启动配置未拦截")
		}
	}
}

func TestAuth_credential_and_page_token_boundaries(t *testing.T) {
	old_config, old_db := core.GlobalConfig, db.DB
	cfg := &core.Config{Admin: core.AdminConfig{Enabled: true}}
	core.GlobalConfig, db.DB = cfg, nil
	t.Cleanup(func() { core.GlobalConfig, db.DB = old_config, old_db })
	router := gin.New()
	router.GET("/system", middleware.SystemAuth(), func(c *gin.Context) {
		level, _ := c.Get("auth_level")
		if level != auth.LevelSystem {
			t.Error("系统认证上下文不正确")
		}
		response.Success(c, "ok")
	})
	router.GET("/admin", middleware.AdminPageAuth(), func(c *gin.Context) { t.Error("无效管理员令牌通过认证") })
	router.GET("/user", middleware.UserPageAuth(), func(c *gin.Context) { t.Error("无效用户令牌通过认证") })
	for _, trial := range []struct {
		secret   string
		provided string
		code     int
	}{
		{"", "", 401}, {" changeme ", " changeme ", 401}, {"test-api-value", "", 401},
		{"test-api-value", "invalid-value", 401}, {"test-api-value", "test-api-value", 200},
	} {
		cfg.System.Security.APIHash = trial.secret
		request := httptest.NewRequest(http.MethodGet, "/system", nil)
		request.Header.Set("X-API-Hash", trial.provided)
		writer := httptest.NewRecorder()
		router.ServeHTTP(writer, request)
		var result response.Response
		if err := json.Unmarshal(writer.Body.Bytes(), &result); err != nil || result.Code != trial.code {
			t.Errorf("系统认证状态错误: %s", writer.Body.String())
		}
	}
	for _, page := range []string{"admin", "user"} {
		writer := httptest.NewRecorder()
		router.ServeHTTP(writer, httptest.NewRequest(http.MethodGet, "/"+page+"?token=invalid-value", nil))
		if writer.Code != http.StatusFound || writer.Header().Get("Location") != "/"+page+"/login" {
			t.Errorf("无效页面令牌未跳回登录: %s", page)
		}
	}
}

func TestDatabase_initialization_uses_local_path_and_pool(t *testing.T) {
	old_config, old_db := core.GlobalConfig, db.DB
	cfg := &core.Config{
		System: core.SystemConfig{Security: core.SecurityConfig{APIHash: "system-test-value"}},
		Admin:  core.AdminConfig{SessionSecret: "session-test-value"},
	}
	core.GlobalConfig, db.DB = cfg, nil
	t.Cleanup(func() {
		if db.DB != nil {
			if conn, err := db.DB.DB(); err == nil {
				_ = conn.Close()
			}
		}
		core.GlobalConfig, db.DB = old_config, old_db
	})
	path := filepath.Join(t.TempDir(), "test #?.db")
	cfg.System.Database = core.DatabaseConfig{Type: "sqlite", SQLite: core.SQLiteConfig{Path: path}, MaxOpenConns: 300}
	if err := db.Init(); err == nil || db.DB != nil {
		t.Fatal("越界连接数未拦截")
	}
	cfg.System.Database.MaxOpenConns = 1
	if err := db.Init(); err != nil {
		t.Fatal(err)
	}
	conn, err := db.DB.DB()
	if err != nil || conn.Stats().MaxOpenConnections != 1 {
		t.Fatal("数据库连接池限制未生效")
	}
	var seq int
	var name, actual_path string
	if err := conn.QueryRow("PRAGMA database_list").Scan(&seq, &name, &actual_path); err != nil || actual_path != path {
		t.Fatal("数据库文件名未被正确保留")
	}
}
