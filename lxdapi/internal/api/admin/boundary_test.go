package admin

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
	"lxdapi/pkg/logger"
)

func TestAdmin_DNS_rejects_invalid_address(t *testing.T) {
	writer := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(writer)
	c.Request = httptest.NewRequest(http.MethodPut, "/demo", strings.NewReader("{\"dns\":[\"192.0.2.53!\"]}"))
	c.Params = gin.Params{{Key: "name", Value: "demo"}}
	SetContainerDNS(c)
	var response struct{ Code int }
	if err := json.Unmarshal(writer.Body.Bytes(), &response); err != nil || response.Code != 400 {
		t.Fatalf("非法地址未被拦截: %d %v", response.Code, err)
	}
}

func TestAdmin_save_nat_display_address(t *testing.T) {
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
	if err := db.DB.AutoMigrate(&models.NATConfigV4{}, &models.NATConfigV6{}); err != nil {
		t.Fatal(err)
	}

	for _, test := range []struct {
		name    string
		version string
		ip      string
		display string
		code    int
	}{
		{"ipv4-domain", "v4", "192.0.2.10", "nat.example.com", 200},
		{"ipv6-domain", "v6", "2001:db8::10", "nat.example.com", 200},
		{"literal-address", "v6", "2001:db8::10", "2001:db8::20", 200},
		{"empty-display", "v4", "192.0.2.10", "", 200},
		{"whitespace", "v4", "192.0.2.10", "nat\u00a0.example.com", 400},
		{"control", "v4", "192.0.2.10", "nat\u0000.example.com", 400},
		{"max-length", "v4", "192.0.2.10", strings.Repeat("a.", 94) + "example.com.", 200},
		{"too-long", "v4", "192.0.2.10", strings.Repeat("a", 201), 400},
	} {
		t.Run(test.name, func(t *testing.T) {
			body, err := json.Marshal([]map[string]string{{"ip": test.ip, "display_ip": test.display, "interface": "eth0", "protocol": "tcp"}})
			if err != nil {
				t.Fatal(err)
			}
			writer := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(writer)
			c.Request = httptest.NewRequest(http.MethodPut, "/?version="+test.version, strings.NewReader(string(body)))
			SaveNATConfig(c)
			var result struct{ Code int }
			if err := json.Unmarshal(writer.Body.Bytes(), &result); err != nil || result.Code != test.code {
				t.Fatalf("响应不符合预期: 期望 %d，实际 %d，解析错误 %v", test.code, result.Code, err)
			}
			if test.code != 200 {
				return
			}
			want_display := test.display
			if want_display == "" {
				want_display = test.ip
			}
			var saved struct{ DisplayIP string }
			if err := db.DB.Table("nat_config_" + test.version).Select("display_ip").Take(&saved).Error; err != nil || saved.DisplayIP != want_display {
				t.Fatalf("展示地址未正确保存: %q %v", saved.DisplayIP, err)
			}
		})
	}
}
