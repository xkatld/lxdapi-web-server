package nginx

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"text/template"

	"github.com/gin-gonic/gin"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	gorm_logger "gorm.io/gorm/logger"
	"lxdapi/internal/core"
	"lxdapi/internal/db"
	"lxdapi/models"
	"lxdapi/pkg/auth"
	"lxdapi/pkg/logger"
	"lxdapi/pkg/response"
)

func TestAdmin_routes_deny_anonymous_requests(t *testing.T) {
	previous := core.GlobalConfig
	core.GlobalConfig = &core.Config{Admin: core.AdminConfig{Enabled: true}}
	t.Cleanup(func() { core.GlobalConfig = previous })
	router := gin.New()
	NewNginxPlugin().RegisterRoutes(router)
	for _, route := range router.Routes() {
		if strings.HasPrefix(route.Path, "/api/admin/nginx/") {
			path := strings.NewReplacer(":id", "1", ":name", "demo").Replace(route.Path)
			check_proxy_response(t, router, route.Method, path, "", 401)
		}
	}
}

func TestProxy_id_boundaries(t *testing.T) {
	for _, value := range []string{"", "0", "-1", "+1", " 1", "1 ", "1.5", "abc", "999999999999999999999"} {
		if _, err := parse_proxy_id(value); err == nil {
			t.Errorf("错误接受编号 %q", value)
		}
	}
	if id, err := parse_proxy_id("28"); err != nil || id != 28 {
		t.Fatalf("有效编号解析失败: %d %v", id, err)
	}
}

func TestProxy_input_and_restrictions(t *testing.T) {
	valid := models.ReverseProxy{Domain: " EXAMPLE.COM ", Protocol: "https", TargetIP: "::ffff:10.1.2.3", TargetPort: 65535}
	proxy := valid
	if err := validate_proxy(&proxy); err != nil || proxy.Domain != "example.com" || proxy.TargetIP != "10.1.2.3" || proxy.PublicPort != 443 || !proxy.EnableSSL {
		t.Fatalf("合法规则规范化失败: %v", err)
	}
	if err := check_restrictions(models.NginxConfig{AllowedDomains: " Example.COM ", AllowedIPs: "10.1.0.0/16"}, proxy); err != nil {
		t.Fatalf("合法规则未通过允许名单: %v", err)
	}
	for _, config := range []models.NginxConfig{
		{RestrictedDomains: " Example.COM "}, {RestrictedIPs: "::ffff:10.1.0.0/112"},
		{AllowedDomains: "other.example.com"}, {AllowedIPs: "10.2.0.0/16"},
	} {
		if err := check_restrictions(config, proxy); err == nil {
			t.Error("规则未被名单拦截")
		}
	}
	for _, change := range []func(*models.ReverseProxy){
		func(p *models.ReverseProxy) { p.Domain = "bad..example.com" },
		func(p *models.ReverseProxy) { p.TargetIP = "ff02::1" },
		func(p *models.ReverseProxy) { p.TargetIP = "0.0.0.0" },
		func(p *models.ReverseProxy) { p.TargetIP = "fe80::1%eth0" },
		func(p *models.ReverseProxy) { p.TargetPort = 0 },
		func(p *models.ReverseProxy) { p.TargetPort = 65536 },
		func(p *models.ReverseProxy) { p.Protocol = "ftp" },
		func(p *models.ReverseProxy) { p.SSLKey = "无效私钥" },
	} {
		invalid := valid
		change(&invalid)
		if err := validate_proxy(&invalid); err == nil {
			t.Error("规则输入校验漏拦")
		}
	}
}

func TestProxy_edit_scope_redaction_and_apply_errors(t *testing.T) {
	connection := proxy_test_db(t)
	cert, key, err := self_signed_pair("proxy.example.com")
	if err != nil {
		t.Fatal(err)
	}
	db_create := func(value any) {
		t.Helper()
		if err := connection.Create(value).Error; err != nil {
			t.Fatal(err)
		}
	}
	config := models.NginxConfig{Model: gorm.Model{ID: 7}}
	db_create(&config)
	db_create(&models.Container{Name: "demo", UserID: "alice", PrivateIP: "10.1.2.3", ReverseProxyLimit: 1})
	db_create(&models.Container{Name: "other", UserID: "bob", PrivateIP: "10.1.2.4"})
	proxy := models.ReverseProxy{ContainerName: "demo", Domain: "proxy.example.com", Protocol: "https", PublicPort: 443, TargetIP: "10.1.2.3", TargetPort: 9000, EnableSSL: true, SSLCert: string(cert), SSLKey: string(key), Status: "active"}
	db_create(&proxy)
	db_create(&models.ReverseProxy{ContainerName: "other", Domain: "other.example.com", Protocol: "http", PublicPort: 80, TargetIP: "10.1.2.4", TargetPort: 9000, Status: "active"})
	handler := NewAPIHandler(NewNginxPlugin())
	router := gin.New()
	for _, identity := range []struct {
		prefix string
		level  auth.APILevel
		name   string
	}{
		{"/admin", auth.LevelAdmin, ""}, {"/user", auth.LevelUser, "alice"}, {"/another", auth.LevelUser, "bob"},
		{"/container", auth.LevelContainer, "demo"}, {"/other_container", auth.LevelContainer, "other"},
	} {
		group := router.Group(identity.prefix, func(c *gin.Context) {
			c.Set("auth_level", identity.level)
			if identity.level == auth.LevelUser {
				c.Set("username", identity.name)
			}
			if identity.level == auth.LevelContainer {
				c.Set("container_name", identity.name)
			}
		})
		group.GET("/proxies", handler.get_proxies)
		group.POST("/proxies", handler.create_proxy)
		group.PUT("/proxies/:id", handler.update_proxy)
		group.DELETE("/proxies/:id", handler.delete_proxy)
	}
	router.POST("/batch-delete", func(c *gin.Context) { c.Set("auth_level", auth.LevelAdmin) }, handler.batch_delete_proxies)
	router.POST("/apply", handler.ApplyConfig)
	for _, prefix := range []string{"/admin", "/user", "/container"} {
		for _, method := range []string{http.MethodPut, http.MethodDelete} {
			check_proxy_response(t, router, method, prefix+"/proxies/abc", "", 400)
			check_proxy_response(t, router, method, prefix+"/proxies/0", "", 400)
		}
		body := check_proxy_response(t, router, http.MethodGet, prefix+"/proxies", "", 200)
		if strings.Contains(body, "ssl_key") || strings.Contains(body, "PRIVATE KEY") {
			t.Error("规则响应包含私钥")
		}
	}
	path := fmt.Sprintf("/proxies/%d", proxy.ID)
	edit := `{"domain":" PROXY.EXAMPLE.COM ","protocol":"https","target_port":8443}`
	for _, prefix := range []string{"/another", "/other_container"} {
		check_proxy_response(t, router, http.MethodPut, prefix+path, edit, 404)
		check_proxy_response(t, router, http.MethodDelete, prefix+path, "", 404)
	}
	if err := connection.Model(&models.Container{}).Where("name = ?", "demo").Update("status", "frozen").Error; err != nil {
		t.Fatal(err)
	}
	check_proxy_response(t, router, http.MethodPut, "/user"+path, edit, 403)
	check_proxy_response(t, router, http.MethodDelete, "/container"+path, "", 403)
	if err := connection.Model(&models.Container{}).Where("name = ?", "demo").Update("status", "running").Error; err != nil {
		t.Fatal(err)
	}
	traffic := models.Traffic{ContainerName: "demo", Locked: true}
	db_create(&traffic)
	check_proxy_response(t, router, http.MethodPut, "/container"+path, edit, 403)
	if err := connection.Delete(&traffic).Error; err != nil {
		t.Fatal(err)
	}
	check_proxy_response(t, router, http.MethodPut, "/user"+path, strings.Replace(edit, " PROXY.EXAMPLE.COM ", "Other.EXAMPLE.COM", 1), 400)
	if err := connection.Model(&config).Update("restricted_domains", "proxy.example.com").Error; err != nil {
		t.Fatal(err)
	}
	check_proxy_response(t, router, http.MethodPut, "/container"+path, edit, 400)
	if err := connection.Model(&config).Update("restricted_domains", "").Error; err != nil {
		t.Fatal(err)
	}
	check_proxy_response(t, router, http.MethodPut, "/user"+path, edit, 200)
	if err := connection.Where("id = ?", proxy.ID).First(&proxy).Error; err != nil {
		t.Fatal(err)
	}
	if proxy.SSLKey != string(key) || proxy.TargetPort != 8443 || proxy.Domain != "proxy.example.com" || proxy.TargetIP != "10.1.2.3" {
		t.Error("编辑未保留现有私钥或未正确更新目标")
	}
	check_proxy_response(t, router, http.MethodPost, "/batch-delete", `{"ids":[0]}`, 400)
	check_proxy_response(t, router, http.MethodPost, "/user/proxies", `{"domain":"new.example.com","protocol":"http","container_name":"other","target_port":8080}`, 404)
	check_proxy_response(t, router, http.MethodPost, "/apply", "", 500)
	if err := connection.Model(&config).Update("enabled", true).Error; err != nil {
		t.Fatal(err)
	}
	failed_edit := strings.Replace(edit, "8443", "9443", 1)
	body := check_proxy_response(t, router, http.MethodPut, "/user"+path, failed_edit, 500)
	if !strings.Contains(body, "处理反向代理规则失败") || strings.Contains(body, "尚未初始化") {
		t.Fatal("配置应用失败时响应异常或泄漏内部错误")
	}
	var persisted models.ReverseProxy
	if err := connection.First(&persisted, proxy.ID).Error; err != nil {
		t.Fatal(err)
	}
	if persisted.TargetPort != 8443 {
		t.Fatalf("配置应用失败后目标端口未回滚: %d", persisted.TargetPort)
	}
	if err := connection.Delete(&config).Error; err != nil {
		t.Fatal(err)
	}
	check_proxy_response(t, router, http.MethodPost, "/user/proxies", `{"domain":"new.example.com","protocol":"http","container_name":"demo","target_port":8080}`, 500)
	var count int64
	if err := connection.Model(&models.ReverseProxy{}).Where("domain = ?", "new.example.com").Count(&count).Error; err != nil || count != 0 {
		t.Fatal("访问限制读取失败后规则仍被创建")
	}
}

func TestProxy_quota_boundaries(t *testing.T) {
	connection := proxy_test_db(t)
	container := models.Container{Name: "demo", UserID: "alice", PrivateIP: "10.1.2.3"}
	if err := connection.Create(&container).Error; err != nil {
		t.Fatal(err)
	}
	if err := connection.Create(&models.NginxConfig{}).Error; err != nil {
		t.Fatal(err)
	}
	handler := NewAPIHandler(NewNginxPlugin())
	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set("auth_level", auth.LevelUser)
		c.Set("username", container.UserID)
	})
	router.POST("/proxies", handler.create_proxy)
	router.PUT("/proxies/:id", handler.update_proxy)
	check_quota_error := func(method, path, body, message string) {
		t.Helper()
		if result := check_proxy_response(t, router, method, path, body, 400); !strings.Contains(result, message) {
			t.Fatalf("期望配额提示 %q，实际响应 %s", message, result)
		}
	}
	create := func(domain, status string) string {
		return fmt.Sprintf(`{"container_name":"demo","domain":%q,"protocol":"http","target_port":8080,"status":%q}`, domain, status)
	}
	for _, status := range []string{"active", "disabled"} {
		check_quota_error(http.MethodPost, "/proxies", create("first.example.com", status), "容器没有反向代理配额")
	}
	if err := connection.Model(&container).Update("reverse_proxy_limit", 1).Error; err != nil {
		t.Fatal(err)
	}
	check_proxy_response(t, router, http.MethodPost, "/proxies", create("first.example.com", "disabled"), 200)
	var rule models.ReverseProxy
	if err := connection.Where("domain = ?", "first.example.com").First(&rule).Error; err != nil || rule.Status != "disabled" {
		t.Fatalf("禁用规则保存结果异常，状态 %q，错误 %v", rule.Status, err)
	}
	for _, status := range []string{"active", "disabled"} {
		check_quota_error(http.MethodPost, "/proxies", create("second.example.com", status), "反向代理配额已用完")
	}
	path := fmt.Sprintf("/proxies/%d", rule.ID)
	edit := `{"domain":"first.example.com","protocol":"http","target_port":8443}`
	check_proxy_response(t, router, http.MethodPut, path, edit, 200)
	if err := connection.First(&rule, rule.ID).Error; err != nil || rule.Status != "active" || rule.TargetPort != 8443 {
		t.Fatalf("满额编辑结果异常，状态 %q，目标端口 %d，错误 %v", rule.Status, rule.TargetPort, err)
	}
	if err := connection.Model(&container).Update("reverse_proxy_limit", 0).Error; err != nil {
		t.Fatal(err)
	}
	check_quota_error(http.MethodPut, path, edit, "容器没有反向代理配额")
	disable := `{"domain":"first.example.com","protocol":"http","target_port":8443,"status":"disabled"}`
	check_proxy_response(t, router, http.MethodPut, path, disable, 200)
	check_quota_error(http.MethodPut, path, edit, "容器没有反向代理配额")
	if err := connection.First(&rule, rule.ID).Error; err != nil || rule.Status != "disabled" {
		t.Fatalf("零配额停用结果异常，状态 %q，错误 %v", rule.Status, err)
	}
}

func TestGenerator_defends_render_boundary(t *testing.T) {
	sites_dir := t.TempDir()
	tmpl := template.Must(template.New("site").Parse("{{.Domain}} {{.ContainerIP}}:{{.ContainerPort}}"))
	generator := ConfigGenerator{sites_dir: sites_dir, template: tmpl}
	config := &models.NginxConfig{}
	request := models.ReverseProxy{Domain: "example.com", Protocol: "http", TargetIP: "fd00::1", TargetPort: 80}
	if err := generator.Generate(config, []models.ReverseProxy{request}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(sites_dir, "example.com.conf")
	if data, err := os.ReadFile(path); err != nil || string(data) != "example.com [fd00::1]:80" {
		t.Fatalf("IPv6 代理目标渲染失败: %s %v", data, err)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("配置文件权限无效: %v %v", info, err)
	}
	request.TargetPort = 65536
	if err := generator.Generate(config, []models.ReverseProxy{request}); err == nil {
		t.Fatal("生成器接受了无效目标端口")
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal("校验失败前删除了已有配置")
	}
}

func proxy_test_db(t *testing.T) *gorm.DB {
	t.Helper()
	conn, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	conn.SetMaxOpenConns(1)
	t.Cleanup(func() { conn.Close() })
	connection, err := gorm.Open(sqlite.Dialector{Conn: conn}, &gorm.Config{Logger: gorm_logger.Default.LogMode(gorm_logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	if err := connection.AutoMigrate(&models.Container{}, &models.User{}, &models.Traffic{}, &models.NginxConfig{}, &models.ReverseProxy{}); err != nil {
		t.Fatal(err)
	}
	previous_db, previous_logger := db.DB, logger.Global
	db.DB = connection
	logger.Init("release", false)
	t.Cleanup(func() { db.DB, logger.Global = previous_db, previous_logger })
	return connection
}

func check_proxy_response(t *testing.T, router http.Handler, method, path, body string, expected int) string {
	t.Helper()
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	writer := httptest.NewRecorder()
	router.ServeHTTP(writer, request)
	var result response.Response
	if err := json.Unmarshal(writer.Body.Bytes(), &result); err != nil || result.Code != expected {
		t.Fatalf("%s %s 期望状态 %d，响应 %s", method, path, expected, writer.Body.String())
	}
	return writer.Body.String()
}
