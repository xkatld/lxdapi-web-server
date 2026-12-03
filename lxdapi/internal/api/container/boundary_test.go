package container

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestContainer_DNS_rejects_invalid_address(t *testing.T) {
	writer := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(writer)
	c.Request = httptest.NewRequest(http.MethodPut, "/", strings.NewReader("{\"dns\":[\"192.0.2.53\",\"2001:db8::53!\"]}"))
	c.Set("container_name", "demo")
	SetDNS(c)
	var response struct{ Code int }
	if err := json.Unmarshal(writer.Body.Bytes(), &response); err != nil || response.Code != 400 {
		t.Fatalf("非法地址未被拦截: %d %v", response.Code, err)
	}
}
