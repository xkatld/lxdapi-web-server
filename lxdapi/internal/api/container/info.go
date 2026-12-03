package container

import (
	"context"
	"errors"
	"github.com/gin-gonic/gin"
	"io"
	"lxdapi/internal/db"
	"lxdapi/internal/executor"
	"lxdapi/internal/lxc"
	"lxdapi/internal/service"
	"lxdapi/models"
	"lxdapi/pkg/logger"
	"lxdapi/pkg/response"
)

var containerService *service.ContainerService

func InitContainerService(svc *service.ContainerService) {
	containerService = svc
}

func GetInfo(c *gin.Context) {
	containerName, _ := c.Get("container_name")
	name := containerName.(string)

	container, err := containerService.Get(name)
	if err != nil {
		logger.Error("获取容器信息失败: %v", err)
		response.Error(c, 404, err.Error())
		return
	}

	svc := service.NewContainerService()
	info, err := svc.GetInfo(c.Request.Context(), name)
	if err != nil {
		logger.Warn("获取容器详细信息失败，返回基本信息: %v", err)
		info = map[string]interface{}{
			"name":           name,
			"status":         container.Status,
			"freeze_source":  container.FreezeSource,
			"traffic_locked": service.IsContainerTrafficLocked(container),
		}
	}

	var traffic models.Traffic
	if err := db.DB.Where("container_name = ?", name).First(&traffic).Error; err == nil {
		info["traffic"] = traffic
	}

	response.Success(c, info)
}

func GetTemplateList(c *gin.Context) {
	name, _ := c.Get("container_name")
	container_name, _ := name.(string)
	var container models.Container
	if container_name == "" || db.DB.Where("name = ?", container_name).First(&container).Error != nil || container.Name != container_name {
		response.Error(c, 404, "容器不存在")
		return
	}
	allowed, err := service.ListContainerTemplates(container.UserID)
	if err != nil {
		response.Error(c, 500, "获取模板列表失败")
		return
	}
	response.Success(c, gin.H{"templates": allowed, "count": len(allowed)})
}

func Action(c *gin.Context) {
	containerName, _ := c.Get("container_name")
	name := containerName.(string)

	action := c.Query("action")
	if action == "" {
		response.Error(c, 400, "缺少操作类型")
		return
	}

	var dbContainer models.Container
	if err := db.DB.Where("name = ?", name).First(&dbContainer).Error; err != nil {
		response.Error(c, 404, "容器不存在")
		return
	}

	if deny_code, deny_msg := service.CheckContainerOperationAllowed(&dbContainer, false, action); deny_code != 0 {
		response.Error(c, deny_code, deny_msg)
		return
	}

	userID := dbContainer.UserID

	switch action {
	case "start":
		err := executor.CreateSyncTask(name, "start", userID, func(ctx context.Context) error {
			return containerService.Start(ctx, name)
		})
		if err != nil {
			response.Error(c, 500, err.Error())
			return
		}
		logger.OK("容器启动成功: %s", name)
		response.Success(c, "容器启动成功")

	case "stop":
		err := executor.CreateSyncTask(name, "stop", userID, func(ctx context.Context) error {
			return containerService.Stop(ctx, name)
		})
		if err != nil {
			response.Error(c, 500, err.Error())
			return
		}
		logger.OK("容器停止成功: %s", name)
		response.Success(c, "容器停止成功")

	case "restart":
		err := executor.CreateSyncTask(name, "restart", userID, func(ctx context.Context) error {
			return containerService.Restart(ctx, name)
		})
		if err != nil {
			response.Error(c, 500, err.Error())
			return
		}
		logger.OK("容器重启成功: %s", name)
		response.Success(c, "容器重启成功")

	case "reinstall":
		var req struct {
			Image    string `json:"image"`
			Password string `json:"password"`
		}
		if err := c.ShouldBindJSON(&req); err != nil && !errors.Is(err, io.EOF) {
			response.Error(c, 400, "重装参数错误")
			return
		}

		if req.Image != "" {
			image, err := service.ResolveUserTemplate(userID, req.Image)
			if err != nil {
				if errors.Is(err, service.ErrTemplateForbidden) {
					response.Error(c, 403, err.Error())
				} else {
					response.Error(c, 500, "校验模板权限失败")
				}
				return
			}
			req.Image = image
		}
		caller := service.ContainerCaller{Role: "container", Username: userID, ContainerName: name}

		params := map[string]interface{}{
			"container_name": name,
			"original_image": dbContainer.Image,
			"new_image":      req.Image,
			"password_set":   req.Password != "",
			"user_id":        userID,
			"image":          req.Image,
			"password":       req.Password,
		}

		task, err := service.QueueContainerTask(name, "reinstall", userID, caller, params, func(ctx context.Context) error {
			return containerService.ReinstallAs(ctx, caller, name, req.Image, req.Password)
		})
		if err != nil {
			response.Error(c, 500, "创建任务失败: "+err.Error())
			return
		}
		logger.OK("容器重装任务已创建: %s, 任务ID: %d", name, task.ID)
		response.Success(c, gin.H{
			"task_id": task.ID,
			"message": "重装任务已创建，正在后台执行",
		})

	case "reset-password":
		var req struct {
			Password string `json:"password" binding:"required"`
		}
		if err := c.ShouldBindJSON(&req); err != nil {
			response.Error(c, 400, "参数错误: 缺少password")
			return
		}

		svc := service.NewContainerService()
		if err := svc.ResetPassword(c.Request.Context(), name, req.Password); err != nil {
			response.Error(c, 500, err.Error())
			return
		}
		logger.OK("容器密码重置成功: %s", name)
		response.Success(c, "密码重置成功")

	default:
		response.Error(c, 400, "不支持的操作类型: "+action)
	}
}

func GetIP(c *gin.Context) {
	containerName, _ := c.Get("container_name")
	name := containerName.(string)

	version := c.DefaultQuery("version", "all")
	result := gin.H{"container": name}

	if version == "v4" || version == "all" {
		var bindings []models.IPv4Binding
		if err := db.DB.Where("container_name = ?", name).Find(&bindings).Error; err != nil {
			if version == "v4" {
				response.Error(c, 500, err.Error())
				return
			}
			bindings = []models.IPv4Binding{}
		}
		result["ipv4"] = bindings
		result["ipv4_count"] = len(bindings)
	}

	if version == "v6" || version == "all" {
		var bindings []models.IPv6Binding
		if err := db.DB.Where("container_name = ?", name).Find(&bindings).Error; err != nil {
			if version == "v6" {
				response.Error(c, 500, err.Error())
				return
			}
			bindings = []models.IPv6Binding{}
		}
		result["ipv6"] = bindings
		result["ipv6_count"] = len(bindings)
	}

	response.Success(c, result)
}

func AllocateIP(c *gin.Context) {
	containerName, _ := c.Get("container_name")
	name := containerName.(string)

	version := c.Query("version")
	if version != "v4" && version != "v6" {
		response.Error(c, 400, "version参数必须是v4或v6")
		return
	}

	var req struct {
		Count int `json:"count"`
	}
	c.ShouldBindJSON(&req)
	if req.Count <= 0 {
		req.Count = 1
	}

	var container models.Container
	if err := db.DB.Where("name = ?", name).First(&container).Error; err != nil {
		response.Error(c, 404, "容器不存在")
		return
	}

	if deny_code, deny_msg := service.CheckContainerOperationAllowed(&container, false, "allocate_ip"); deny_code != 0 {
		response.Error(c, deny_code, deny_msg)
		return
	}

	ctx := context.Background()

	if version == "v4" {
		ipv4Svc := service.NewIPv4Service()
		ips, err := ipv4Svc.AllocateIPv4(ctx, name, container.UserID, req.Count)
		if err != nil {
			logger.Error("分配IPv4失败: %v", err)
			response.Error(c, 500, err.Error())
			return
		}
		logger.OK("容器 %s 分配IPv4成功: %v", name, ips)
		response.Success(c, gin.H{
			"container": name,
			"ipv4":      ips,
			"count":     len(ips),
		})
	} else {
		ipv6Svc := service.NewIPv6Service()
		ips, err := ipv6Svc.AllocateIPv6(ctx, name, container.UserID, req.Count)
		if err != nil {
			logger.Error("分配IPv6失败: %v", err)
			response.Error(c, 500, err.Error())
			return
		}
		logger.OK("容器 %s 分配IPv6成功: %v", name, ips)
		response.Success(c, gin.H{
			"container": name,
			"ipv6":      ips,
			"count":     len(ips),
		})
	}
}

func ReleaseIP(c *gin.Context) {
	containerName, _ := c.Get("container_name")
	name := containerName.(string)

	version := c.Query("version")
	if version != "v4" && version != "v6" {
		response.Error(c, 400, "version参数必须是v4或v6")
		return
	}

	var settings models.IPPoolSettings
	db.DB.First(&settings)

	if version == "v4" && !settings.AllowContainerReleaseIPv4 {
		response.Error(c, 403, "管理员未开放容器释放IPv4权限")
		return
	}
	if version == "v6" && !settings.AllowContainerReleaseIPv6 {
		response.Error(c, 403, "管理员未开放容器释放IPv6权限")
		return
	}

	if deny_code, deny_msg := service.CheckContainerOperationByName(name, false, "release_ip"); deny_code != 0 {
		response.Error(c, deny_code, deny_msg)
		return
	}

	var req struct {
		IP string `json:"ip" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		response.Error(c, 400, "缺少ip参数")
		return
	}

	if version == "v4" {
		ipv4Svc := service.NewIPv4Service()
		if err := ipv4Svc.ReleaseIPv4(name, req.IP); err != nil {
			logger.Error("释放IPv4失败: %v", err)
			response.Error(c, 500, err.Error())
			return
		}
		logger.OK("容器 %s 释放IPv4成功: %s", name, req.IP)
		response.Success(c, gin.H{
			"container": name,
			"ip":        req.IP,
			"message":   "IPv4释放成功",
		})
	} else {
		ipv6Svc := service.NewIPv6Service()
		if err := ipv6Svc.ReleaseIPv6(name, req.IP); err != nil {
			logger.Error("释放IPv6失败: %v", err)
			response.Error(c, 500, err.Error())
			return
		}
		logger.OK("容器 %s 释放IPv6成功: %s", name, req.IP)
		response.Success(c, gin.H{
			"container": name,
			"ip":        req.IP,
			"message":   "IPv6释放成功",
		})
	}
}

func GetDNS(c *gin.Context) {
	name, _ := c.Get("container_name")
	containerName := name.(string)

	ctx := context.Background()
	lxcClient := service.NewContainerService().GetLXCClient()
	dnsServers, err := lxcClient.GetContainerDNS(ctx, containerName)
	if err != nil {
		response.Error(c, 500, err.Error())
		return
	}

	response.Success(c, gin.H{
		"container": containerName,
		"dns":       dnsServers,
	})
}

func SetDNS(c *gin.Context) {
	name, _ := c.Get("container_name")
	containerName := name.(string)

	var req struct {
		DNS []string `json:"dns" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		response.Error(c, 400, "参数错误")
		return
	}

	if err := lxc.ValidateDNSServers(req.DNS); err != nil {
		response.Error(c, 400, err.Error())
		return
	}

	if deny_code, deny_msg := service.CheckContainerOperationByName(containerName, false, "set_dns"); deny_code != 0 {
		response.Error(c, deny_code, deny_msg)
		return
	}

	ctx := context.Background()
	lxcClient := service.NewContainerService().GetLXCClient()

	if err := lxcClient.SetContainerDNS(ctx, containerName, req.DNS); err != nil {
		response.Error(c, 500, err.Error())
		return
	}

	logger.OK("容器 %s DNS设置成功: %v", containerName, req.DNS)
	response.Success(c, gin.H{
		"container": containerName,
		"dns":       req.DNS,
		"message":   "DNS设置成功",
	})
}
