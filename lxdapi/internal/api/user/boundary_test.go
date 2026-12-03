package user

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"lxdapi/internal/db"
	"lxdapi/internal/service"
	"lxdapi/models"
	"lxdapi/pkg/response"
)

func TestContainer_config_request_rejects_forbidden_fields(t *testing.T) {
	for _, test := range []struct {
		body      string
		nesting   bool
		forbidden bool
	}{
		{"{\"privileged\":true}", false, true},
		{"{\"PRIVILEGED\":null}", true, true},
		{"{\"allow_nesting\":true}", false, true},
		{"{\"allow_nesting\":false}", false, true},
		{"{\"cpu\":2}", false, false},
		{"{\"cpu\":2,\"allow_nesting\":true}", true, false},
	} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPut, "/", strings.NewReader(test.body))
		req, err := bind_user_config(c, test.nesting)
		if test.forbidden {
			if err != err_forbidden_config {
				t.Fatalf("敏感字段未拦截: %v", err)
			}
		} else if err != nil || req.CPU == nil || *req.CPU != 2 || (req.AllowNesting != nil) != test.nesting {
			t.Fatalf("合法更新未正确解析: %v", err)
		}
	}
}

func TestUser_container_resource_quota_boundaries(t *testing.T) {
	conn, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	conn.SetMaxOpenConns(1)
	previous_db, previous_service := db.DB, containerService
	t.Cleanup(func() {
		db.DB, containerService = previous_db, previous_service
		conn.Close()
	})
	connection, err := gorm.Open(sqlite.Dialector{Conn: conn}, &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := connection.AutoMigrate(&models.User{}, &models.Container{}, &models.Traffic{}); err != nil {
		t.Fatal(err)
	}
	db.DB, containerService = connection, &service.ContainerService{}
	owner := models.User{Username: "owner", Status: "active"}
	if err := connection.Create(&owner).Error; err != nil {
		t.Fatal(err)
	}
	container := models.Container{Name: "demo", UserID: owner.Username}
	if err := connection.Create(&container).Error; err != nil {
		t.Fatal(err)
	}
	check := func(t *testing.T, method, body, message string, handler gin.HandlerFunc) {
		t.Helper()
		writer := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(writer)
		c.Request = httptest.NewRequest(method, "/demo", strings.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")
		c.Params = gin.Params{{Key: "name", Value: container.Name}}
		c.Set("username", owner.Username)
		handler(c)
		var result response.Response
		if err := json.Unmarshal(writer.Body.Bytes(), &result); err != nil || result.Code != 400 || result.Msg != message {
			t.Fatalf("期望业务码 400 和提示 %q，实际响应 %s", message, writer.Body.String())
		}
	}
	create_fields := []string{
		"cpu", "memory", "disk", "traffic_limit", "ipv4_pool_limit", "ipv4_mapping_limit",
		"ipv6_pool_limit", "ipv6_mapping_limit", "reverse_proxy_limit",
	}
	for _, field := range create_fields {
		t.Run("创建_"+field, func(t *testing.T) {
			body := `{"name":"new-demo","image":"demo","` + field + `":-1}`
			check(t, http.MethodPost, body, "资源与限制参数不能为负数", CreateContainer)
		})
	}
	for _, field := range append(create_fields, "ingress", "egress", "cpu_allowance", "io_read", "io_write", "processes_limit") {
		t.Run("更新_"+field, func(t *testing.T) {
			check(t, http.MethodPut, `{"`+field+`":-1}`, "资源与限制参数不能为负数", UpdateContainerConfig)
		})
	}
	t.Run("反向代理用户上限非正数", func(t *testing.T) {
		create := `{"name":"new-demo","image":"demo","reverse_proxy_limit":1}`
		check(t, http.MethodPost, create, "反向代理限制超过配额", CreateContainer)
		check(t, http.MethodPut, `{"reverse_proxy_limit":1}`, "反向代理配额不足", UpdateContainerConfig)
		if err := connection.Model(&container).Update("reverse_proxy_limit", 1).Error; err != nil {
			t.Fatal(err)
		}
		increase := `{"reverse_proxy_limit":2}`
		check(t, http.MethodPut, increase, "反向代理配额不足", UpdateContainerConfig)
		if err := connection.Model(&owner).Update("reverse_proxy_limit", -1).Error; err != nil {
			t.Fatal(err)
		}
		check(t, http.MethodPost, create, "反向代理限制超过配额", CreateContainer)
		check(t, http.MethodPut, increase, "反向代理配额不足", UpdateContainerConfig)
	})
}

func TestUser_task_hides_other_tenants(t *testing.T) {
	conn, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	previous := db.DB
	t.Cleanup(func() { db.DB = previous; conn.Close() })
	db.DB, err = gorm.Open(sqlite.Dialector{Conn: conn}, &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.DB.AutoMigrate(&models.Task{}, &models.Container{}, &models.User{}); err != nil {
		t.Fatal(err)
	}
	rows := []models.Task{{UserID: "owner", Action: "create"}, {UserID: "other", Action: "create"}}
	if err := db.DB.Create(&rows).Error; err != nil {
		t.Fatal(err)
	}
	request := func(id uint) response.Response {
		writer := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(writer)
		c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
		c.Params = gin.Params{{Key: "id", Value: strconv.FormatUint(uint64(id), 10)}}
		c.Set("username", "owner")
		GetTask(c)
		var got response.Response
		if err := json.Unmarshal(writer.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	if denied, missing := request(rows[1].ID), request(rows[1].ID+1); denied.Code != 404 || denied != missing {
		t.Fatal("任务响应泄露了归属或存在性")
	}
	if request(rows[0].ID).Code != 200 {
		t.Fatal("无法读取本用户的任务")
	}
	previous_svc := containerService
	containerService = &service.ContainerService{}
	t.Cleanup(func() { containerService = previous_svc })
	if err := db.DB.Create(&models.User{Username: "owner", Status: "active"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.DB.Create(&models.Container{Name: "demo", UserID: "owner"}).Error; err != nil {
		t.Fatal(err)
	}
	writer := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(writer)
	c.Request = httptest.NewRequest(http.MethodPut, "/demo", strings.NewReader("{\"privileged\":true}"))
	c.Params = gin.Params{{Key: "name", Value: "demo"}}
	c.Set("username", "owner")
	UpdateContainerConfig(c)
	var result response.Response
	if err := json.Unmarshal(writer.Body.Bytes(), &result); err != nil || result.Code != 403 {
		t.Fatalf("用户配置接口未拦截特权字段: %v", err)
	}
}
