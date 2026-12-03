package console

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"lxdapi/internal/db"
	"lxdapi/models"
	"lxdapi/pkg/auth"
)

func TestConsole_token_scope(t *testing.T) {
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
	if err := db.DB.AutoMigrate(&models.Container{}); err != nil {
		t.Fatal(err)
	}
	if err := db.DB.Create(&[]models.Container{{Name: "demo-one", UserID: "one"}, {Name: "demo-two", UserID: "two"}}).Error; err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name       string
		level      any
		username   string
		credential string
		hostname   string
		code       int
	}{
		{"用户访问自己的容器", auth.LevelUser, "one", "", "demo-one", 200},
		{"用户访问其他租户容器", auth.LevelUser, "one", "", "demo-two", 403},
		{"同一容器凭据", auth.LevelContainer, "", "demo-one", "demo-one", 200},
		{"其他容器凭据", auth.LevelContainer, "", "demo-one", "demo-two", 403},
		{"凭据对应容器已不存在", auth.LevelContainer, "", "demo-three", "demo-three", 403},
		{"管理员访问存在的容器", auth.LevelAdmin, "", "", "demo-two", 200},
		{"未认证", nil, "one", "demo-one", "demo-one", 401},
	} {
		t.Run(test.name, func(t *testing.T) {
			writer := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(writer)
			c.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader("{\"hostname\":\""+test.hostname+"\"}"))
			if test.level != nil {
				c.Set("auth_level", test.level)
			}
			c.Set("username", test.username)
			c.Set("container_name", test.credential)
			CreateToken(c)
			var got struct {
				Code int
				Data struct{ Token string }
			}
			if err := json.Unmarshal(writer.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if got.Code != test.code || (got.Data.Token != "") != (test.code == 200) {
				t.Fatalf("授权结果不匹配: %d", got.Code)
			}
		})
	}
}

func TestWebSocket_origin_boundaries(t *testing.T) {
	for _, test := range []struct {
		url     string
		origins []string
		allowed bool
	}{
		{"https://example.test/ws", []string{"https://example.test"}, true},
		{"http://example.test:8080/ws", []string{"http://example.test:8080"}, true},
		{"https://example.test/ws", []string{"https://other.test"}, false},
		{"https://example.test/ws", []string{"http://example.test"}, false},
		{"https://example.test/ws", []string{"https://example.test:8443"}, false},
		{"https://example.test/ws", []string{"https://example.test/another"}, false},
		{"https://example.test/ws", []string{"https://example.test", "https://example.test"}, false},
		{"https://example.test/ws", nil, false},
	} {
		req := httptest.NewRequest(http.MethodGet, test.url, nil)
		for _, origin := range test.origins {
			req.Header.Add("Origin", origin)
		}
		if got := upgrader.CheckOrigin(req); got != test.allowed {
			t.Fatalf("来源校验结果不匹配: %v", test.origins)
		}
	}
}
