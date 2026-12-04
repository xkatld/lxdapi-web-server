package console

import (
	"crypto/subtle"
	"encoding/json"
	"lxdapi/internal/console"
	"lxdapi/internal/core"
	"lxdapi/internal/service"
	"lxdapi/pkg/auth"
	"lxdapi/pkg/logger"
	"lxdapi/pkg/response"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
)

const (
	MAX_CONSOLE_MESSAGE_BYTES int64 = 64 << 10
	CONSOLE_READ_TIMEOUT            = 90 * time.Second
	CONSOLE_PING_INTERVAL           = 30 * time.Second
	CONSOLE_WRITE_TIMEOUT           = 10 * time.Second
)

var upgrader = websocket.Upgrader{
	ReadBufferSize:  8192,
	WriteBufferSize: 8192,
	CheckOrigin:     same_origin,
}

func same_origin(r *http.Request) bool {
	origins := r.Header.Values("Origin")
	if len(origins) != 1 {
		return false
	}
	origin, err := url.Parse(origins[0])
	if err != nil || origin.Host == "" || origin.User != nil || origin.Path != "" || origin.RawQuery != "" || origin.ForceQuery || strings.Contains(origins[0], "#") {
		return false
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return origin.Scheme == scheme && strings.EqualFold(origin.Host, r.Host)
}

func token_owner(c *gin.Context, level auth.APILevel, username, container_name string) string {
	switch level {
	case auth.LevelUser:
		return "user:" + username
	case auth.LevelContainer:
		return "container:" + container_name
	case auth.LevelAdmin:
		admin_user, _ := c.Get("admin_username")
		if name, ok := admin_user.(string); ok && name != "" {
			return "admin:" + name
		}
		return "admin:default"
	case auth.LevelSystem:
		return "system"
	default:
		return "container:" + container_name
	}
}

func CreateToken(c *gin.Context) {
	var req struct {
		Hostname string `json:"hostname" binding:"required"`
	}

	if err := c.ShouldBindJSON(&req); err != nil {
		response.Error(c, 400, "参数错误")
		return
	}

	value, _ := c.Get("auth_level")
	level, ok := value.(auth.APILevel)
	if !ok {
		response.Error(c, 401, "缺少认证身份")
		return
	}
	if level == auth.LevelSystem {
		if core.GlobalConfig == nil || core.GlobalConfig.System.Security.APIHash == "" ||
			subtle.ConstantTimeCompare([]byte(c.GetHeader("X-API-Hash")), []byte(core.GlobalConfig.System.Security.APIHash)) != 1 {
			response.Error(c, 401, "系统级认证失败")
			return
		}
	}
	username, _ := c.Get("username")
	credential, _ := c.Get("container_name")
	username_str, _ := username.(string)
	credential_container, _ := credential.(string)
	if !service.CanAccessContainerConsole(level, username_str, credential_container, req.Hostname) {
		response.Error(c, 403, "无权访问该容器")
		return
	}

	owner := token_owner(c, level, username_str, credential_container)
	token, err := console.GenerateTokenWithOwner(owner, req.Hostname)
	if err != nil {
		if console.IsTokenQuotaError(err) {
			response.Error(c, http.StatusTooManyRequests, err.Error())
			return
		}
		response.Error(c, 500, "生成令牌失败")
		return
	}

	response.Success(c, gin.H{
		"token": token,
	})
}

func HandleWebSocket(c *gin.Context) {
	if !same_origin(c.Request) {
		c.JSON(http.StatusForbidden, gin.H{"code": 403, "msg": "控制台连接来源不受信任"})
		return
	}

	token := c.Query("token")
	if token == "" {
		c.JSON(http.StatusBadRequest, gin.H{
			"code": 400,
			"msg":  "缺少令牌参数",
		})
		return
	}

	token_info, valid := console.ValidateAndConsumeInfo(token)
	if !valid {
		c.JSON(http.StatusUnauthorized, gin.H{
			"code": 401,
			"msg":  "令牌无效、已使用或已过期",
		})
		return
	}

	logger.Info("WebSocket控制台连接请求: %s", token_info.ContainerName)

	conn, err := upgrader.Upgrade(c.Writer, c.Request, nil)
	if err != nil {
		logger.Error("WebSocket升级失败: %v", err)
		return
	}
	defer conn.Close()

	session, err := console.CreateSessionWithOwner(token_info.Owner, token_info.ContainerName, conn)
	if err != nil {
		logger.Error("创建控制台会话失败: %v", err)
		_ = conn.SetWriteDeadline(time.Now().Add(CONSOLE_WRITE_TIMEOUT))
		_ = conn.WriteMessage(websocket.TextMessage, []byte("错误: "+err.Error()+"\r\n"))
		return
	}
	defer session.Close()

	logger.Info("控制台会话建立成功: %s", session.ID)

	conn.SetReadLimit(MAX_CONSOLE_MESSAGE_BYTES)
	_ = conn.SetReadDeadline(time.Now().Add(CONSOLE_READ_TIMEOUT))
	conn.SetPongHandler(func(string) error {
		return conn.SetReadDeadline(time.Now().Add(CONSOLE_READ_TIMEOUT))
	})

	done := make(chan struct{})
	defer close(done)
	go func() {
		ticker := time.NewTicker(CONSOLE_PING_INTERVAL)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				if err := conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(CONSOLE_WRITE_TIMEOUT)); err != nil {
					return
				}
			}
		}
	}()

	for {
		message_type, message, err := conn.ReadMessage()
		if err != nil {
			if websocket.IsUnexpectedCloseError(err, websocket.CloseGoingAway, websocket.CloseAbnormalClosure) {
				logger.Error("WebSocket连接异常关闭: %v", err)
			} else {
				logger.Info("WebSocket连接正常关闭")
			}
			break
		}
		_ = conn.SetReadDeadline(time.Now().Add(CONSOLE_READ_TIMEOUT))

		if message_type == websocket.TextMessage {
			var msg struct {
				Type string `json:"type"`
				Data string `json:"data"`
			}

			if err := json.Unmarshal(message, &msg); err != nil {
				if err := session.WriteInput(message); err != nil {
					logger.Error("写入控制台输入失败: %v", err)
					_ = session.WriteMessageText("错误: 写入失败\r\n")
					break
				}
			} else if msg.Type == "input" {
				if err := session.WriteInput([]byte(msg.Data)); err != nil {
					logger.Error("写入控制台输入失败: %v", err)
					_ = session.WriteMessageText("错误: 写入失败\r\n")
					break
				}
			}
		}
	}

	logger.Info("控制台会话结束: %s", session.ID)
}
