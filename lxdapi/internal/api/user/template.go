package user

import (
	"github.com/gin-gonic/gin"
	"lxdapi/internal/db"
	"lxdapi/internal/service"
	"lxdapi/models"
	"lxdapi/pkg/logger"
	"lxdapi/pkg/response"
)

func GetTemplateList(c *gin.Context) {
	identity, _ := c.Get("username")
	username, _ := identity.(string)

	var templates []models.Template
	if err := db.DB.Find(&templates).Error; err != nil {
		logger.Error("获取模板列表失败: %v", err)
		response.Error(c, 500, "获取模板列表失败: "+err.Error())
		return
	}

	var result []map[string]interface{}
	for _, t := range templates {
		if !service.TemplateAllowed(t, username) {
			continue
		}

		result = append(result, map[string]interface{}{
			"fingerprint":  t.Fingerprint,
			"alias":        t.Alias,
			"architecture": t.Architecture,
			"description":  t.Description,
			"os":           t.OS,
			"release":      t.Release,
			"size":         t.Size,
			"public":       t.Public,
			"auto_update":  t.AutoUpdate,
			"uploaded_at":  t.UploadedAt,
		})
	}

	response.Success(c, result)
}
