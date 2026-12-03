package nginx

import (
	"fmt"
	"lxdapi/internal/db"
	"lxdapi/models"
	"lxdapi/pkg/logger"
	"lxdapi/pkg/response"
	"time"

	"github.com/gin-gonic/gin"
)

type APIHandler struct {
	plugin *NginxPlugin
}

func NewAPIHandler(plugin *NginxPlugin) *APIHandler {
	return &APIHandler{
		plugin: plugin,
	}
}

func (h *APIHandler) GetConfig(c *gin.Context) {
	var config models.NginxConfig
	if err := db.DB.First(&config).Error; err != nil {
		response.Error(c, 500, "获取配置失败")
		return
	}
	response.Success(c, config)
}

func (h *APIHandler) UpdateConfig(c *gin.Context) {
	var req struct {
		Enabled bool `json:"enabled"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		response.Error(c, 400, "参数错误")
		return
	}

	var config models.NginxConfig
	if err := db.DB.First(&config).Error; err != nil {
		response.Error(c, 500, "获取配置失败")
		return
	}

	config.Enabled = req.Enabled

	if err := db.DB.Model(&config).Update("enabled", req.Enabled).Error; err != nil {
		response.Error(c, 500, "保存配置失败")
		return
	}

	response.Success(c, config)
}

func (h *APIHandler) GetRestrictions(c *gin.Context) {
	var config models.NginxConfig
	if err := db.DB.First(&config).Error; err != nil {
		response.Error(c, 500, "获取配置失败")
		return
	}
	response.Success(c, gin.H{
		"restricted_domains": config.RestrictedDomains,
		"restricted_ips":     config.RestrictedIPs,
		"allowed_domains":    config.AllowedDomains,
		"allowed_ips":        config.AllowedIPs,
	})
}

func (h *APIHandler) UpdateRestrictions(c *gin.Context) {
	var req struct {
		RestrictedDomains string  `json:"restricted_domains"`
		RestrictedIPs     string  `json:"restricted_ips"`
		AllowedDomains    *string `json:"allowed_domains"`
		AllowedIPs        *string `json:"allowed_ips"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		response.Error(c, 400, "参数错误")
		return
	}

	var config models.NginxConfig
	if err := db.DB.First(&config).Error; err != nil {
		response.Error(c, 500, "获取配置失败")
		return
	}

	updates := map[string]any{"restricted_domains": req.RestrictedDomains, "restricted_ips": req.RestrictedIPs}
	if req.AllowedDomains != nil {
		updates["allowed_domains"] = *req.AllowedDomains
	}
	if req.AllowedIPs != nil {
		updates["allowed_ips"] = *req.AllowedIPs
	}
	if err := db.DB.Model(&config).Updates(updates).Error; err != nil {
		response.Error(c, 500, "保存配置失败")
		return
	}

	response.Success(c, "保存成功")
}

func (h *APIHandler) ApplyConfig(c *gin.Context) {
	if err := h.plugin.ApplyConfig(); err != nil {
		logger.Error("应用反向代理配置失败: %v", err)
		response.Error(c, 500, "应用配置失败")
		return
	}
	response.Success(c, "配置已应用")
}

func (h *APIHandler) GetStatus(c *gin.Context) {
	status, err := h.plugin.manager.GetStatus()
	if err != nil {
		response.Error(c, 500, "获取状态失败")
		return
	}

	var totalProxies int64
	var activeProxies int64
	if err := db.DB.Model(&models.ReverseProxy{}).Count(&totalProxies).Error; err != nil {
		response.Error(c, 500, "统计规则失败")
		return
	}
	if err := db.DB.Model(&models.ReverseProxy{}).Where("status = ?", "active").Count(&activeProxies).Error; err != nil {
		response.Error(c, 500, "统计规则失败")
		return
	}

	status["total_proxies"] = totalProxies
	status["active_proxies"] = activeProxies

	if startedAt, ok := status["started_at"].(string); ok && startedAt != "" {
		if t, err := time.Parse("Mon 2006-01-02 15:04:05 MST", startedAt); err == nil {
			duration := time.Since(t)
			status["uptime"] = formatDuration(duration)
		}
	}

	response.Success(c, status)
}

func (h *APIHandler) StartNginx(c *gin.Context) {
	if err := h.plugin.manager.Start(); err != nil {
		response.Error(c, 500, "启动失败")
		return
	}
	response.Success(c, map[string]string{"message": "Nginx服务已启动"})
}

func (h *APIHandler) StopNginx(c *gin.Context) {
	if err := h.plugin.manager.Stop(); err != nil {
		response.Error(c, 500, "停止失败")
		return
	}
	response.Success(c, map[string]string{"message": "Nginx服务已停止"})
}

func (h *APIHandler) RestartNginx(c *gin.Context) {
	if err := h.plugin.manager.Restart(); err != nil {
		response.Error(c, 500, "重启失败")
		return
	}
	response.Success(c, map[string]string{"message": "Nginx服务已重启"})
}
func (h *APIHandler) ReloadNginx(c *gin.Context) {
	if err := h.plugin.manager.Reload(); err != nil {
		response.Error(c, 500, "重载失败")
		return
	}
	response.Success(c, "Nginx已重载")
}

func formatDuration(d time.Duration) string {
	days := int(d.Hours() / 24)
	hours := int(d.Hours()) % 24
	minutes := int(d.Minutes()) % 60
	seconds := int(d.Seconds()) % 60

	if days > 0 {
		return fmt.Sprintf("%dd%dh", days, hours)
	}
	if hours > 0 {
		return fmt.Sprintf("%dh%dm", hours, minutes)
	}
	if minutes > 0 {
		return fmt.Sprintf("%dm%ds", minutes, seconds)
	}
	return fmt.Sprintf("%ds", seconds)
}
