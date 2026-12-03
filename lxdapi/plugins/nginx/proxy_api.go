package nginx

import (
	"context"
	"errors"
	"fmt"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"lxdapi/internal/db"
	"lxdapi/internal/service"
	"lxdapi/models"
	"lxdapi/pkg/auth"
	"lxdapi/pkg/logger"
	"lxdapi/pkg/response"
)

type ProxyRequest struct {
	ContainerName string  `json:"container_name"`
	Protocol      string  `json:"protocol"`
	Domain        string  `json:"domain"`
	TargetIP      string  `json:"target_ip"`
	TargetPort    int     `json:"target_port"`
	SSLCert       *string `json:"ssl_cert"`
	SSLKey        *string `json:"ssl_key"`
	CustomConfig  string  `json:"custom_config"`
	Description   string  `json:"description"`
	Status        string  `json:"status"`
}

type ProxyRequestError struct {
	code    int
	message string
}

func (err *ProxyRequestError) Error() string { return err.message }

func proxy_query(c *gin.Context, source *gorm.DB, containers bool) (*gorm.DB, error) {
	query := source.Session(&gorm.Session{})
	level, _ := c.Get("auth_level")
	switch level {
	case auth.LevelAdmin:
		return query, nil
	case auth.LevelUser:
		if username := c.GetString("username"); username != "" {
			if containers {
				return query.Where("user_id = ?", username), nil
			}
			names := source.Model(&models.Container{}).Select("name").Where("user_id = ?", username)
			return query.Where("container_name IN (?)", names), nil
		}
	case auth.LevelContainer:
		if name := c.GetString("container_name"); name != "" {
			if containers {
				return query.Where("name = ?", name), nil
			}
			return query.Where("container_name = ?", name), nil
		}
	}
	return nil, &ProxyRequestError{401, "未授权"}
}

func (h *APIHandler) get_proxies(c *gin.Context) {
	if db.DB == nil {
		response.Error(c, 500, "数据库不可用")
		return
	}
	query, err := proxy_query(c, db.DB.WithContext(c.Request.Context()), false)
	if err != nil {
		proxy_response_error(c, err)
		return
	}
	name := c.Param("name")
	if name == "" {
		name = c.Query("container_name")
	}
	if name != "" {
		query = query.Where("container_name = ?", name)
	}
	if protocol := c.Query("protocol"); protocol != "" {
		query = query.Where("protocol = ?", protocol)
	}
	var proxies []models.ReverseProxy
	if err := query.Omit("SSLKey").Order("created_at DESC").Find(&proxies).Error; err != nil {
		proxy_response_error(c, err)
		return
	}
	response.Success(c, proxies)
}

func (h *APIHandler) create_proxy(c *gin.Context) {
	var req ProxyRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.Error(c, 400, "参数错误")
		return
	}
	level, _ := c.Get("auth_level")
	if level == auth.LevelContainer {
		req.ContainerName = c.GetString("container_name")
	}
	if req.ContainerName == "" {
		response.Error(c, 400, "容器名称不能为空")
		return
	}

	proxy := models.ReverseProxy{ContainerName: req.ContainerName}
	h.change_proxy(c, &proxy, func(tx *gorm.DB) (bool, error) {
		container, err := find_proxy_container(c, tx, req.ContainerName)
		if err != nil {
			return false, err
		}
		if err := prepare_proxy(c, tx, &proxy, req, container); err != nil {
			return false, err
		}
		if err := check_proxy_quota(tx, container, proxy); err != nil {
			return false, err
		}
		return true, tx.Create(&proxy).Error
	})
}

func (h *APIHandler) update_proxy(c *gin.Context) {
	id, err := parse_proxy_id(c.Param("id"))
	if err != nil {
		response.Error(c, 400, err.Error())
		return
	}
	var req ProxyRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.Error(c, 400, "参数错误")
		return
	}

	var proxy models.ReverseProxy
	h.change_proxy(c, &proxy, func(tx *gorm.DB) (bool, error) {
		query, err := proxy_query(c, tx, false)
		if err != nil {
			return false, err
		}
		query = query.Where("id = ?", id)
		if err := query.Session(&gorm.Session{}).First(&proxy).Error; err != nil {
			return false, proxy_lookup_error(err, "规则不存在或无权访问")
		}
		container, err := find_proxy_container(c, tx, proxy.ContainerName)
		if err != nil {
			return false, err
		}
		if err := prepare_proxy(c, tx, &proxy, req, container); err != nil {
			return false, err
		}
		if err := check_proxy_quota(tx, container, proxy); err != nil {
			return false, err
		}
		result := query.Model(&proxy).Select("Domain", "Protocol", "PublicPort", "TargetIP", "TargetPort", "EnableSSL", "SSLCert", "SSLKey", "CustomConfig", "Description", "Status", "UpdatedAt").Updates(&proxy)
		return true, check_proxy_mutation(result)
	})
}

func (h *APIHandler) delete_proxy(c *gin.Context) {
	id, err := parse_proxy_id(c.Param("id"))
	if err != nil {
		response.Error(c, 400, err.Error())
		return
	}
	h.change_proxy(c, "删除成功", func(tx *gorm.DB) (bool, error) {
		query, err := proxy_query(c, tx, false)
		if err != nil {
			return false, err
		}
		query = query.Where("id = ?", id)
		if level, _ := c.Get("auth_level"); level != auth.LevelAdmin {
			var proxy models.ReverseProxy
			if err := query.Session(&gorm.Session{}).First(&proxy).Error; err != nil {
				return false, proxy_lookup_error(err, "规则不存在或无权访问")
			}
			if _, err := find_proxy_container(c, tx, proxy.ContainerName); err != nil {
				return false, err
			}
		}
		return true, check_proxy_mutation(query.Delete(&models.ReverseProxy{}))
	})
}

func (h *APIHandler) batch_delete_proxies(c *gin.Context) {
	var req struct {
		IDs []int64 `json:"ids"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || len(req.IDs) == 0 || len(req.IDs) > 500 {
		response.Error(c, 400, "请选择 1 至 500 条规则")
		return
	}
	for _, id := range req.IDs {
		if id <= 0 {
			response.Error(c, 400, "规则编号必须为正整数")
			return
		}
	}
	var result_body struct {
		Deleted int64 `json:"deleted"`
	}
	h.change_proxy(c, &result_body, func(tx *gorm.DB) (bool, error) {
		query, err := proxy_query(c, tx, false)
		if err != nil {
			return false, err
		}
		result := query.Where("id IN ?", req.IDs).Delete(&models.ReverseProxy{})
		result_body.Deleted = result.RowsAffected
		return result.RowsAffected > 0, result.Error
	})
}

func find_proxy_container(c *gin.Context, tx *gorm.DB, name string) (models.Container, error) {
	var container models.Container
	query, err := proxy_query(c, tx, true)
	if err != nil {
		return container, err
	}
	err = query.Where("name = ?", name).First(&container).Error
	if err != nil {
		return container, proxy_lookup_error(err, "容器不存在或无权访问")
	}
	if level, _ := c.Get("auth_level"); level != auth.LevelAdmin {
		if code, message := service.CheckContainerOperationWithDB(tx, &container, level == auth.LevelUser, "proxy"); code != 0 {
			return container, &ProxyRequestError{code, message}
		}
	}
	return container, nil
}

func prepare_proxy(c *gin.Context, tx *gorm.DB, proxy *models.ReverseProxy, req ProxyRequest, container models.Container) error {
	level, _ := c.Get("auth_level")
	target_ip, err := proxy_target(req.TargetIP, container.PrivateIP, level == auth.LevelAdmin)
	if err != nil {
		return &ProxyRequestError{400, err.Error()}
	}
	if req.CustomConfig != "" {
		return &ProxyRequestError{400, "不支持自定义反向代理配置"}
	}
	set_proxy_fields(proxy, req, target_ip)
	if err := validate_proxy(proxy); err != nil {
		return &ProxyRequestError{400, err.Error()}
	}
	var config models.NginxConfig
	if err := tx.First(&config).Error; err != nil {
		return fmt.Errorf("读取反向代理访问限制失败: %w", err)
	}
	if err := check_restrictions(config, *proxy); err != nil {
		return &ProxyRequestError{400, err.Error()}
	}
	var count int64
	if err := tx.Model(&models.ReverseProxy{}).Where("LOWER(TRIM(domain)) = ? AND id <> ?", proxy.Domain, proxy.ID).Count(&count).Error; err != nil {
		return err
	}
	if count != 0 {
		return &ProxyRequestError{400, "域名已被使用"}
	}
	return nil
}

func check_proxy_quota(tx *gorm.DB, container models.Container, proxy models.ReverseProxy) error {
	if proxy.ID != 0 && proxy.Status == "disabled" {
		return nil
	}
	if container.ReverseProxyLimit <= 0 {
		return &ProxyRequestError{400, "容器没有反向代理配额"}
	}
	query := tx.Model(&models.ReverseProxy{}).Where("container_name = ?", container.Name)
	if proxy.ID != 0 {
		query = query.Where("id <> ?", proxy.ID)
	}
	var count int64
	if err := query.Count(&count).Error; err != nil {
		return err
	}
	if count >= int64(container.ReverseProxyLimit) {
		return &ProxyRequestError{400, "反向代理配额已用完"}
	}
	return nil
}

func set_proxy_fields(proxy *models.ReverseProxy, req ProxyRequest, target_ip string) {
	proxy.Domain = req.Domain
	proxy.Protocol = req.Protocol
	proxy.TargetIP = target_ip
	proxy.TargetPort = req.TargetPort
	proxy.CustomConfig = ""
	proxy.Description = req.Description
	proxy.Status = req.Status
	if req.SSLCert != nil {
		proxy.SSLCert = *req.SSLCert
	}
	if req.SSLKey != nil {
		proxy.SSLKey = *req.SSLKey
	}
	if req.Protocol == "http" && req.SSLCert == nil && req.SSLKey == nil {
		proxy.SSLCert, proxy.SSLKey = "", ""
	}
}

func proxy_lookup_error(err error, missing string) error {
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return &ProxyRequestError{404, missing}
	}
	return err
}

func check_proxy_mutation(result *gorm.DB) error {
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return &ProxyRequestError{404, "规则不存在或无权访问"}
	}
	return nil
}

func (h *APIHandler) change_proxy(c *gin.Context, data any, change func(*gorm.DB) (bool, error)) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), APPLY_TIMEOUT)
	defer cancel()
	if err := h.plugin.apply_change(ctx, false, true, change); err != nil {
		proxy_response_error(c, err)
		return
	}
	response.Success(c, data)
}

func proxy_response_error(c *gin.Context, err error) {
	var request_error *ProxyRequestError
	if errors.As(err, &request_error) {
		response.Error(c, request_error.code, request_error.message)
		return
	}
	logger.Error("处理反向代理规则失败: %v", err)
	response.Error(c, 500, "处理反向代理规则失败")
}
