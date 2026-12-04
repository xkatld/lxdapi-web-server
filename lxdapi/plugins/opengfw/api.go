package opengfw

import (
	"fmt"
	"strconv"

	"github.com/gin-gonic/gin"
	"lxdapi/internal/db"
	"lxdapi/internal/middleware"
	"lxdapi/pkg/response"
)

type APIHandlerV2 struct {
	plugin *OpenGFWPlugin
}

func NewAPIHandlerV2(plugin *OpenGFWPlugin) *APIHandlerV2 {
	return &APIHandlerV2{plugin: plugin}
}

func (h *APIHandlerV2) GetConfig(c *gin.Context) {
	config, err := load_config(false)
	if err != nil {
		response.Error(c, 500, "获取防火墙配置失败")
		return
	}
	response.Success(c, config)
}

func (h *APIHandlerV2) UpdateConfig(c *gin.Context) {
	var req struct {
		Rules *string `json:"rules"`
	}
	if !middleware.ApplyBodyLimit(c, MAX_RULE_BODY_BYTES) {
		return
	}
	if err := c.ShouldBindJSON(&req); err != nil || req.Rules == nil {
		response.Error(c, 400, "参数错误")
		return
	}
	if _, err := validate_rules(*req.Rules); err != nil {
		response.Error(c, 400, err.Error())
		return
	}
	config, err := load_config(false)
	if err != nil {
		response.Error(c, 500, "获取防火墙配置失败")
		return
	}
	result := db.DB.Model(&config).Update("rules", *req.Rules)
	if result.Error != nil {
		response.Error(c, 500, "保存防火墙配置失败")
		return
	}
	response.Success(c, gin.H{"message": "配置已保存，请点击应用配置使其生效"})
}

func (h *APIHandlerV2) ApplyConfig(c *gin.Context) {
	operation_response(c, h.plugin.ApplyConfig(), "应用防火墙配置失败", "配置已应用")
}

func (h *APIHandlerV2) GetStatus(c *gin.Context) {
	stats, err := h.plugin.process_manager.GetStatus()
	if err != nil {
		response.Error(c, 500, "获取防火墙状态失败")
		return
	}
	stats.Version = h.plugin.Version()
	if config, err := load_config(false); err == nil {
		stats.ActiveRules, _ = validate_rules(config.Rules)
	}
	response.Success(c, stats)
}

func (h *APIHandlerV2) StartService(c *gin.Context) {
	operation_response(c, h.plugin.set_enabled(true), "启动防火墙失败", "服务已启动")
}

func (h *APIHandlerV2) StopService(c *gin.Context) {
	operation_response(c, h.plugin.set_enabled(false), "停止防火墙失败", "服务已停止")
}

func (h *APIHandlerV2) RestartService(c *gin.Context) {
	operation_response(c, h.plugin.restart(), "重启防火墙失败", "服务已重启")
}

func (h *APIHandlerV2) GetLogs(c *gin.Context) {
	lines, err := parse_log_lines(c.Query("lines"))
	if err != nil {
		response.Error(c, 400, err.Error())
		return
	}
	logs, err := h.plugin.process_manager.GetLogs(lines)
	if err != nil {
		response.Error(c, 500, "获取防火墙日志失败")
		return
	}
	response.Success(c, gin.H{"logs": logs})
}

func (h *APIHandlerV2) ClearLogs(c *gin.Context) {
	operation_response(c, h.plugin.process_manager.ClearLogs(), "清空防火墙日志失败", "日志已清空")
}

func parse_log_lines(raw string) (int, error) {
	if raw == "" {
		return 100, nil
	}
	lines, err := strconv.ParseUint(raw, 10, 16)
	if err != nil || lines == 0 || lines > MAX_LOG_LINES {
		return 0, fmt.Errorf("日志行数必须在 1 至 %d 之间", MAX_LOG_LINES)
	}
	return int(lines), nil
}

func operation_response(c *gin.Context, err error, failure, success string) {
	if err != nil {
		response.Error(c, 500, failure)
		return
	}
	response.Success(c, gin.H{"message": success})
}
