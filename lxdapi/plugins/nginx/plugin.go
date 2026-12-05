package nginx

import (
	"context"
	"errors"
	"fmt"
	"lxdapi/internal/db"
	"lxdapi/internal/middleware"
	"lxdapi/models"
	"lxdapi/pkg/fileperm"
	"lxdapi/pkg/logger"
	"lxdapi/pkg/plugin"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

var _ plugin.Plugin = (*NginxPlugin)(nil)

const APPLY_TIMEOUT = 30 * time.Second

type NginxPlugin struct {
	workDir         string
	confDir         string
	sitesDir        string
	sslDir          string
	manager         *NginxManager
	configGenerator *ConfigGenerator
	apply_mu        sync.Mutex
}

func NewNginxPlugin() *NginxPlugin {
	workDir := "plugins/nginx"
	return &NginxPlugin{
		workDir:  workDir,
		confDir:  filepath.Join(workDir, "conf"),
		sitesDir: filepath.Join(workDir, "conf", "sites"),
		sslDir:   filepath.Join(workDir, "ssl"),
	}
}

func (p *NginxPlugin) Name() string {
	return "nginx"
}

func (p *NginxPlugin) Version() string {
	mgr := NewNginxManager()
	version, err := mgr.GetVersion()
	if err != nil {
		return "未安装"
	}
	return version
}

func (p *NginxPlugin) Description() string {
	return "Nginx反向代理插件 - HTTP/HTTPS反向代理服务"
}

func (p *NginxPlugin) Init() error {
	logger.Info("初始化 Nginx 插件...")

	for _, dir := range []string{p.workDir, p.confDir, p.sitesDir, p.sslDir} {
		if err := fileperm.SecureDir(dir); err != nil {
			return fmt.Errorf("初始化插件目录失败: %w", err)
		}
	}

	if err := db.DB.AutoMigrate(&models.NginxConfig{}, &models.ReverseProxy{}); err != nil {
		return fmt.Errorf("数据库迁移失败: %v", err)
	}

	if _, err := load_nginx_config(db.DB, true); err != nil {
		return err
	}

	p.manager = NewNginxManager()
	p.configGenerator = NewConfigGenerator(p.confDir, p.sitesDir, p.sslDir)
	if p.configGenerator == nil {
		return fmt.Errorf("初始化配置生成器失败")
	}

	if err := p.manager.CheckInstalled(); err != nil {
		logger.Warn("Nginx未安装或不可用: %v", err)
		logger.Info("请使用 'apt install nginx' 安装Nginx")
	} else {
		if err := p.ensureNginxInclude(); err != nil {
			logger.Warn("设置Nginx include失败: %v", err)
		}
	}

	logger.OK("Nginx 插件初始化完成")
	return nil
}

func (p *NginxPlugin) Start() error {
	return p.apply_config(false, false)
}

func (p *NginxPlugin) StopRuntime() error {
	return nil
}

func (p *NginxPlugin) Stop() error {
	p.apply_mu.Lock()
	defer p.apply_mu.Unlock()
	if err := p.configGenerator.cleanup_old_configs(nil); err != nil {
		return err
	}
	if p.manager.IsRunning() {
		return p.manager.Stop()
	}
	return nil
}

func (p *NginxPlugin) RegisterRoutes(r *gin.Engine) {
	api := NewAPIHandler(p)

	adminAPI := r.Group("/api/admin/nginx", middleware.BodyLimit(middleware.API_MAX_BODY_BYTES), middleware.AdminAuth())
	{
		adminAPI.GET("/config", api.GetConfig)
		adminAPI.PUT("/config", api.UpdateConfig)
		adminAPI.POST("/apply", api.ApplyConfig)
		adminAPI.GET("/status", api.GetStatus)
		adminAPI.POST("/start", api.StartNginx)
		adminAPI.POST("/stop", api.StopNginx)
		adminAPI.POST("/restart", api.RestartNginx)
		adminAPI.POST("/reload", api.ReloadNginx)
		adminAPI.GET("/restrictions", api.GetRestrictions)
		adminAPI.PUT("/restrictions", api.UpdateRestrictions)

		adminAPI.GET("/proxies", api.get_proxies)
		adminAPI.POST("/proxies", api.create_proxy)
		adminAPI.PUT("/proxies/:id", api.update_proxy)
		adminAPI.DELETE("/proxies/:id", api.delete_proxy)
		adminAPI.POST("/proxies/batch-delete", api.batch_delete_proxies)
		adminAPI.GET("/proxies/container/:name", api.get_proxies)
	}

	userAPI := r.Group("/api/user/nginx")
	userAPI.Use(middleware.BodyLimit(middleware.API_MAX_BODY_BYTES))
	userAPI.Use(middleware.UserAuthOrBasic())
	{
		userAPI.GET("/proxies", api.get_proxies)
		userAPI.POST("/proxies", api.create_proxy)
		userAPI.PUT("/proxies/:id", api.update_proxy)
		userAPI.DELETE("/proxies/:id", api.delete_proxy)
	}

	containerAPI := r.Group("/api/container/nginx")
	containerAPI.Use(middleware.BodyLimit(middleware.API_MAX_BODY_BYTES))
	containerAPI.Use(middleware.ContainerAuth())
	{
		containerAPI.GET("/proxies", api.get_proxies)
		containerAPI.POST("/proxies", api.create_proxy)
		containerAPI.PUT("/proxies/:id", api.update_proxy)
		containerAPI.DELETE("/proxies/:id", api.delete_proxy)
	}
}

func (p *NginxPlugin) RegisterHooks(h *plugin.HookManager) {
	h.Register(plugin.HookAfterContainerDelete, func(_ context.Context, data map[string]interface{}) error {
		name, ok := data["container_name"].(string)
		if !ok || name == "" {
			return nil
		}
		ctx, cancel := context.WithTimeout(context.Background(), APPLY_TIMEOUT)
		defer cancel()
		p.apply_mu.Lock()
		defer p.apply_mu.Unlock()
		result := db.DB.WithContext(ctx).Where("container_name = ?", name).Delete(&models.ReverseProxy{})
		if result.Error != nil || result.RowsAffected == 0 {
			return result.Error
		}
		return p.apply_change_locked(ctx, false, false, nil)
	})
}

func load_nginx_config(query *gorm.DB, create_default bool) (models.NginxConfig, error) {
	var config models.NginxConfig
	err := query.First(&config).Error
	if create_default && errors.Is(err, gorm.ErrRecordNotFound) {
		config.Enabled = true
		err = query.Create(&config).Error
	}
	if err != nil {
		return config, fmt.Errorf("读取反向代理设置失败: %w", err)
	}
	return config, nil
}

func (p *NginxPlugin) ApplyConfig() error {
	return p.apply_config(true, true)
}

func (p *NginxPlugin) apply_config(include_disabled, start_service bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), APPLY_TIMEOUT)
	defer cancel()
	return p.apply_change(ctx, include_disabled, start_service, nil)
}

func (p *NginxPlugin) apply_change(ctx context.Context, include_disabled, start_service bool, change func(*gorm.DB) (bool, error)) error {
	p.apply_mu.Lock()
	defer p.apply_mu.Unlock()
	return p.apply_change_locked(ctx, include_disabled, start_service, change)
}

func (p *NginxPlugin) apply_change_locked(ctx context.Context, include_disabled, start_service bool, change func(*gorm.DB) (bool, error)) error {
	if db.DB == nil {
		return fmt.Errorf("数据库不可用")
	}
	var restore func() error
	var restore_service func(context.Context) error
	err := db.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if change != nil {
			changed, err := change(tx)
			if err != nil || !changed {
				return err
			}
		}
		config, err := load_nginx_config(tx, false)
		if err != nil || (!include_disabled && !config.Enabled) {
			return err
		}
		if p.configGenerator == nil || p.manager == nil {
			return fmt.Errorf("反向代理插件尚未初始化")
		}
		var proxies []models.ReverseProxy
		if err := tx.Where("status = ?", "active").Find(&proxies).Error; err != nil {
			return fmt.Errorf("查询反向代理规则失败: %w", err)
		}
		restore, err = p.configGenerator.generate(&config, proxies)
		if err != nil {
			return err
		}
		if err := p.manager.test_config(ctx); err != nil {
			return err
		}
		running := p.manager.is_running(ctx)
		if !running && !start_service {
			return ctx.Err()
		}
		result := tx.Model(&config).Update("last_applied", time.Now())
		if result.Error != nil || result.RowsAffected != 1 {
			return fmt.Errorf("记录配置应用时间失败: %v", result.Error)
		}
		if running {
			restore_service = p.manager.reload
			return p.manager.reload(ctx)
		}
		restore_service = p.manager.stop
		return p.manager.start(ctx)
	})
	if err != nil && restore != nil {
		if restore_err := restore(); restore_err != nil {
			return errors.Join(err, restore_err)
		}
		if restore_service != nil {
			rollback_ctx, cancel := context.WithTimeout(context.Background(), APPLY_TIMEOUT)
			defer cancel()
			return errors.Join(err, restore_service(rollback_ctx))
		}
	}
	return err
}

func (p *NginxPlugin) ensureNginxInclude() error {
	includeFile := "/etc/nginx/conf.d/lxdapi.conf"

	sitesDir, err := filepath.Abs(p.sitesDir)
	if err != nil {
		return err
	}

	site_pattern, err := nginx_path(filepath.Join(sitesDir, "*.conf"))
	if err != nil {
		return err
	}
	includeContent := fmt.Sprintf("include %s;\n", site_pattern)

	if info, err := os.Lstat(includeFile); err == nil && info.Mode().IsRegular() && info.Mode().Perm() == 0600 {
		if data, err := os.ReadFile(includeFile); err == nil && string(data) == includeContent {
			return nil
		}
	}

	if err := fileperm.WritePrivateFile(includeFile, []byte(includeContent)); err != nil {
		return fmt.Errorf("写入include配置失败: %v", err)
	}

	logger.Info("已创建Nginx include配置: %s", includeFile)
	return nil
}
