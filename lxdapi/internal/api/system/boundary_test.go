package system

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
	"lxdapi/internal/core"
	"lxdapi/internal/db"
	"lxdapi/internal/executor"
	"lxdapi/internal/service"
	"lxdapi/models"
	"lxdapi/pkg/auth"
	"lxdapi/pkg/logger"
)

func init_system_boundary_db(t *testing.T, tables ...interface{}) {
	t.Helper()
	logger.Init("release", false)
	conn, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	conn.SetMaxOpenConns(1)
	previous := db.DB
	t.Cleanup(func() {
		db.DB = previous
		conn.Close()
	})
	db.DB, err = gorm.Open(sqlite.Dialector{Conn: conn}, &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.DB.AutoMigrate(tables...); err != nil {
		t.Fatal(err)
	}
}

func TestSystem_user_nesting_requires_opt_in(t *testing.T) {
	init_system_boundary_db(t, &models.User{})
	for _, test := range []struct {
		username string
		body     string
		nesting  bool
	}{
		{"default", "{\"username\":\"default\"}", false},
		{"explicit", "{\"username\":\"explicit\",\"allow_nesting\":true}", true},
	} {
		writer := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(writer)
		c.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(test.body))
		CreateUser(c)
		var response struct{ Code int }
		if err := json.Unmarshal(writer.Body.Bytes(), &response); err != nil || response.Code != 200 {
			t.Fatalf("创建用户失败: %d %v", response.Code, err)
		}
		user, err := service.GetUserByUsername(test.username)
		if err != nil || user.AllowNesting != test.nesting {
			t.Fatalf("用户嵌套权限不符合请求: %v", err)
		}
	}
}

func TestSystem_container_nesting_and_privilege(t *testing.T) {
	init_system_boundary_db(t, &models.Container{}, &models.Task{})
	previous_config, previous_queue, previous_service := core.GlobalConfig, executor.GlobalQueue, containerService
	core.GlobalConfig = &core.Config{Task: core.TaskConfig{Enabled: true, QueueSize: 8}}
	if err := executor.InitQueue(); err != nil {
		core.GlobalConfig = previous_config
		t.Fatal(err)
	}
	queue := executor.GlobalQueue
	containerService = &service.ContainerService{}
	t.Cleanup(func() {
		queue.Stop()
		core.GlobalConfig, executor.GlobalQueue, containerService = previous_config, previous_queue, previous_service
	})

	for _, test := range []struct {
		name    string
		action  string
		body    string
		code    int
		nesting bool
	}{
		{"create-nesting", "create", `{"name":"create-nesting","image":"sample","allow_nesting":true}`, 200, true},
		{"create-privileged", "create", `{"name":"create-privileged","image":"sample","privileged":true}`, 403, false},
		{"update-nesting", "update_config", `{"allow_nesting":true}`, 200, true},
		{"update-disable", "update_config", `{"allow_nesting":false,"privileged":false}`, 200, false},
		{"update-privileged", "update_config", `{"privileged":true}`, 403, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			writer := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(writer)
			c.Set("auth_level", auth.LevelSystem)
			if test.action == "create" {
				c.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(test.body))
				CreateContainer(c)
			} else {
				if err := db.DB.Create(&models.Container{Name: test.name, UserID: "owner", Privileged: true, AllowNesting: true}).Error; err != nil {
					t.Fatal(err)
				}
				c.Request = httptest.NewRequest(http.MethodPut, "/"+test.name, strings.NewReader(test.body))
				c.Params = gin.Params{{Key: "name", Value: test.name}}
				UpdateContainerConfig(c)
			}
			var result struct{ Code int }
			if err := json.Unmarshal(writer.Body.Bytes(), &result); err != nil || result.Code != test.code {
				t.Fatalf("响应不符合预期: 期望 %d，实际 %d，解析错误 %v", test.code, result.Code, err)
			}
			if test.code == 403 {
				var count int64
				if err := db.DB.Model(&models.Task{}).Where("container_name = ?", test.name).Count(&count).Error; err != nil || count != 0 {
					t.Fatalf("被拒绝的请求不应创建任务: %d %v", count, err)
				}
				return
			}
			var task models.Task
			if err := db.DB.Where("container_name = ? AND action = ?", test.name, test.action).First(&task).Error; err != nil {
				t.Fatal(err)
			}
			var params struct {
				models.UpdateContainerConfigRequest
				Config *models.UpdateContainerConfigRequest `json:"config"`
			}
			if err := json.Unmarshal([]byte(task.Params), &params); err != nil {
				t.Fatal(err)
			}
			config := &params.UpdateContainerConfigRequest
			if test.action == "update_config" {
				config = params.Config
			}
			if config == nil || config.AllowNesting == nil || *config.AllowNesting != test.nesting {
				t.Fatal("任务未保留请求中的嵌套配置")
			}
			if test.name == "update-disable" && (config.Privileged == nil || *config.Privileged) {
				t.Fatal("任务未保留特权关闭标志")
			}
		})
	}
}

func TestSystem_update_user_nesting(t *testing.T) {
	init_system_boundary_db(t, &models.User{})
	user := models.User{Username: "demo"}
	if err := db.DB.Create(&user).Error; err != nil {
		t.Fatal(err)
	}
	user_id := strconv.FormatUint(uint64(user.ID), 10)
	for _, nesting := range []bool{true, false} {
		writer := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(writer)
		c.Set("auth_level", auth.LevelSystem)
		c.Params = gin.Params{{Key: "id", Value: user_id}}
		c.Request = httptest.NewRequest(http.MethodPut, "/"+user_id, strings.NewReader(`{"allow_nesting":`+strconv.FormatBool(nesting)+`}`))
		UpdateUser(c)
		var result struct{ Code int }
		if err := json.Unmarshal(writer.Body.Bytes(), &result); err != nil || result.Code != 200 {
			t.Fatalf("更新用户嵌套权限失败: %d %v", result.Code, err)
		}
		saved, err := service.GetUser(user_id)
		if err != nil || saved.AllowNesting != nesting {
			t.Fatalf("用户嵌套权限不符合请求: %v", err)
		}
	}
}
