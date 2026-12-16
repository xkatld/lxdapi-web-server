package main

import (
	"context"
	cryptotls "crypto/tls"
	"embed"
	"errors"
	"fmt"
	"github.com/gin-contrib/sessions"
	"github.com/gin-contrib/sessions/cookie"
	"github.com/gin-gonic/gin"
	"html/template"
	"io/fs"
	"log"
	"lxdapi/handlers"
	"lxdapi/internal/api/admin"
	"lxdapi/internal/api/console"
	"lxdapi/internal/api/container"
	"lxdapi/internal/api/public"
	"lxdapi/internal/api/system"
	"lxdapi/internal/api/user"
	"lxdapi/internal/cache"
	"lxdapi/internal/core"
	"lxdapi/internal/db"
	"lxdapi/internal/executor"
	"lxdapi/internal/ipv4"
	"lxdapi/internal/ipv6"
	"lxdapi/internal/middleware"
	"lxdapi/internal/service"
	"lxdapi/internal/task"
	"lxdapi/internal/traffic"
	"lxdapi/models"
	"lxdapi/pkg/logger"
	"lxdapi/pkg/plugin"
	"lxdapi/pkg/response"
	sysinfo "lxdapi/pkg/system"
	tlsManager "lxdapi/pkg/tls"
	"lxdapi/plugins/acme"
	"lxdapi/plugins/nginx"
	"lxdapi/plugins/opengfw"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

//go:embed templates static
var embeddedFiles embed.FS

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	ctx, stop_signals := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop_signals()

	if err := core.LoadConfig("configs/config.yaml"); err != nil {
		return fmt.Errorf("配置加载失败: %w", err)
	}

	cfg := core.GlobalConfig

	validateStartupSecrets(cfg)

	logger.Init(cfg.System.Logger.Level, cfg.System.Logger.Colorful)
	logger.Info("配置加载成功")

	if err := db.Init(); err != nil {
		return fmt.Errorf("数据库初始化失败: %w", err)
	}
	logger.OK("数据库连接成功")

	logger.Info("正在初始化网络组件...")

	if err := ipv4.InitManager(); err != nil {
		logger.Error("IPv4管理器初始化失败: %v", err)
	}

	if err := ipv6.InitManager(); err != nil {
		logger.Error("IPv6管理器初始化失败: %v", err)
	}

	var portMappingV4Count int64
	db.DB.Model(&models.PortMappingV4{}).Count(&portMappingV4Count)
	logger.OK("IPv4端口映射: %d条规则", portMappingV4Count)

	var portMappingV6Count int64
	db.DB.Model(&models.PortMappingV6{}).Count(&portMappingV6Count)
	logger.OK("IPv6端口映射: %d条规则", portMappingV6Count)

	if err := traffic.InitMonitor(); err != nil {
		logger.Error("流量监控器初始化失败: %v", err)
	} else {
		logger.OK("流量监控器初始化成功")
	}

	pluginManager := plugin.InitManager()
	defer pluginManager.StopRuntime()
	logger.OK("插件管理器初始化成功")

	if cfg.Plugins.OpenGFW == nil || cfg.Plugins.OpenGFW.Enabled {
		if err := pluginManager.Register(opengfw.NewOpenGFWPlugin()); err != nil {
			logger.Error("注册 OpenGFW 插件失败: %v", err)
		}
	}

	if cfg.Plugins.Nginx.Enabled {
		nginxPlugin := nginx.NewNginxPlugin()
		if err := pluginManager.Register(nginxPlugin); err != nil {
			logger.Error("注册 Nginx 插件失败: %v", err)
		} else {
			logger.OK("Nginx 插件注册成功")
		}
	} else {
		logger.Info("Nginx 插件已禁用，跳过注册")
	}

	var acmePlugin *acme.AcmePlugin
	if cfg.Plugins.Acme.Enabled {
		acmePlugin = acme.NewAcmePlugin(cfg.Plugins.Acme.CertDir)
		acmePlugin.SetReloadCallback(func(certPath, keyPath string) error {
			brand_svc := service.NewBrandService()
			if brand_svc.HasValidCustomCert() {
				logger.Info("检测到有效自定义证书，跳过 ACME 证书热加载覆盖")
				return nil
			}
			return tlsManager.GlobalCertLoader.LoadFromFile(certPath, keyPath)
		})
		if err := pluginManager.Register(acmePlugin); err != nil {
			logger.Error("注册 ACME 插件失败: %v", err)
		} else {
			logger.OK("ACME 插件注册成功")
		}
	} else {
		logger.Info("ACME 插件已禁用，跳过注册")
	}

	if err := pluginManager.StartAll(); err != nil {
		return err
	}
	logger.OK("所有插件启动成功")

	containerService := service.NewContainerService()
	ipv4Service := service.NewIPv4Service()
	ipv6Service := service.NewIPv6Service()

	system.InitContainerService(containerService)
	system.InitIPv4Service(ipv4Service)
	system.InitIPv6Service(ipv6Service)
	user.InitContainerService(containerService)
	container.InitContainerService(containerService)
	admin.InitBrandService()

	containerService.RegisterTaskExecutors()
	executor.RegisterTaskExecutor("refresh_cache", func(ctx context.Context, _ string, _ string) error {
		_, _, err := cache.RefreshAllContainersCache(ctx)
		return err
	})

	executor.ClearPendingTasks()

	if err := executor.InitQueue(); err != nil {
		logger.Error("任务队列初始化失败: %v", err)
	} else {
		logger.OK("任务队列初始化成功")
	}

	if traffic.GlobalMonitor != nil {
		go traffic.GlobalMonitor.Start(ctx)
		logger.OK("流量监控器已启动")
	}

	task.StartAutoCleanup()
	logger.OK("自动清理任务已启动")

	task.StartCacheAutoRefresh()
	defer task.StopCacheAutoRefresh()
	logger.OK("缓存自动刷新调度器已启动")

	gin.SetMode(cfg.System.Server.Mode)
	r := gin.Default()
	if err := r.SetTrustedProxies(nil); err != nil {
		return fmt.Errorf("配置可信代理失败: %w", err)
	}

	store := cookie.NewStore([]byte(cfg.Admin.SessionSecret))
	store.Options(sessions.Options{
		Path:     "/",
		MaxAge:   3600,
		HttpOnly: true,
		Secure:   cfg.System.Server.TLS.Enabled,
		SameSite: http.SameSiteLaxMode,
	})
	r.Use(sessions.Sessions("lxdapi_session", store))
	r.Use(middleware.BrandMiddleware())
	r.Use(middleware.BodyLimit(middleware.DEFAULT_MAX_BODY_BYTES))

	tmpl := template.New("").Funcs(template.FuncMap{
		"app_version": func() string { return sysinfo.VERSION },
	})

	templatesFS, err := fs.Sub(embeddedFiles, "templates")
	if err != nil {
		logger.Error("加载嵌入式模板失败: %v", err)
		patterns := []string{
			"templates/*.html",
			"templates/admin/*.html",
			"templates/user/*.html",
			"templates/container/*.html",
		}

		for _, pattern := range patterns {
			files, err := filepath.Glob(pattern)
			if err != nil {
				logger.Error("加载模板失败 %s: %v", pattern, err)
				continue
			}
			for _, file := range files {
				name := filepath.ToSlash(file[len("templates/"):])
				content, err := os.ReadFile(file)
				if err != nil {
					logger.Error("读取模板失败 %s: %v", file, err)
					continue
				}
				_, err = tmpl.New(name).Parse(string(content))
				if err != nil {
					logger.Error("解析模板失败 %s: %v", file, err)
				}
			}
		}
	} else {
		fs.WalkDir(templatesFS, ".", func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || filepath.Ext(path) != ".html" {
				return nil
			}

			content, err := fs.ReadFile(templatesFS, path)
			if err != nil {
				logger.Error("读取嵌入式模板失败 %s: %v", path, err)
				return nil
			}

			name := filepath.ToSlash(path)
			_, err = tmpl.New(name).Parse(string(content))
			if err != nil {
				logger.Error("解析嵌入式模板失败 %s: %v", path, err)
			}
			return nil
		})
	}

	r.SetHTMLTemplate(tmpl)
	logger.OK("模板加载完成")

	r.NoRoute(func(c *gin.Context) {
		if strings.HasPrefix(c.Request.URL.Path, "/api/") {
			response.Error(c, http.StatusNotFound, "接口不存在")
			return
		}
		c.Redirect(http.StatusFound, "/")
	})

	pluginManager.RegisterRoutes(r)

	r.GET("/", func(c *gin.Context) {
		sysInfo := sysinfo.GetSystemInfo()
		response.Success(c, gin.H{
			"author":      "xkatld",
			"project":     "https://github.com/xkatld/lxdapi-web-server",
			"description": "主流财务系统对接支持，提供完整的Web管理界面与RESTful API",
			"version":     sysInfo.Version,
			"name":        sysInfo.Name,
			"arch":        sysInfo.Arch,
		})
	})

	staticFS, err := fs.Sub(embeddedFiles, "static")
	if err == nil {
		r.StaticFS("/static", http.FS(staticFS))
	}

	r.GET("/console", handlers.ConsolePage)
	r.GET("/ws/console", console.HandleWebSocket)
	r.GET("/container/dashboard/lite", handlers.ContainerDashboardLite)
	r.GET("/container/dashboard/base", handlers.ContainerDashboardBase)

	r.GET("/admin/login", handlers.AdminLogin)
	if cfg.Admin.Enabled {
		r.GET("/api/admin/captcha", admin.GetCaptcha)
		r.POST("/api/admin/login", middleware.BodyLimit(middleware.AUTH_MAX_BODY_BYTES), admin.Login)
	}

	adminPages := r.Group("/admin")
	adminPages.Use(middleware.AdminPageAuth())
	{
		adminPages.GET("/dashboard", handlers.AdminDashboard)
		adminPages.GET("/containers", handlers.AdminContainers)
		adminPages.GET("/containers/:name", handlers.AdminContainerDetail)
		adminPages.GET("/users", handlers.AdminUsers)
		adminPages.GET("/users/:id", handlers.AdminUserDetail)
		adminPages.GET("/tasks", handlers.AdminTasks)
		adminPages.GET("/ip-pool/v4", handlers.AdminIPPoolV4)
		adminPages.GET("/ip-pool/v6", handlers.AdminIPPoolV6)
		adminPages.GET("/port-mapping/v4", handlers.AdminPortMappingV4)
		adminPages.GET("/port-mapping/v6", handlers.AdminPortMappingV6)
		adminPages.GET("/templates", handlers.AdminTemplates)
		adminPages.GET("/brand-settings", handlers.AdminBrandSettings)
		if _, enabled := pluginManager.GetPlugin("opengfw"); enabled {
			adminPages.GET("/firewall", handlers.AdminFirewall)
		}
		if _, enabled := pluginManager.GetPlugin("nginx"); enabled {
			adminPages.GET("/nginx", handlers.AdminNginx)
		}
		adminPages.GET("/storage-pools", handlers.AdminStoragePools)
	}

	r.POST("/api/admin/logout", middleware.BodyLimit(middleware.AUTH_MAX_BODY_BYTES), admin.Logout)
	r.GET("/admin/logout", handlers.AdminLogout)

	r.GET("/api/user/captcha", user.GetCaptcha)
	r.POST("/api/user/login", middleware.BodyLimit(middleware.AUTH_MAX_BODY_BYTES), user.Login)
	r.POST("/api/user/logout", middleware.BodyLimit(middleware.AUTH_MAX_BODY_BYTES), user.Logout)

	r.GET("/user/login", handlers.UserLogin)

	userPages := r.Group("/user")
	userPages.Use(middleware.UserPageAuth())
	{
		userPages.GET("/dashboard", handlers.UserDashboard)
		userPages.GET("/containers", handlers.UserContainers)
		userPages.GET("/container", handlers.UserContainerDetail)
	}

	r.GET("/container/login", handlers.ContainerLogin)
	r.GET("/container/dashboard", handlers.ContainerDashboard)

	systemAPI := r.Group("/api/system")
	systemAPI.Use(middleware.BodyLimit(middleware.API_MAX_BODY_BYTES))
	systemAPI.Use(middleware.SystemAuth())
	{
		systemAPI.POST("/containers", system.CreateContainer)
		systemAPI.GET("/containers", system.ListContainers)
		systemAPI.GET("/containers/:name", system.GetContainer)
		systemAPI.DELETE("/containers/:name", system.DeleteContainer)
		systemAPI.POST("/containers/:name/action", system.ContainerAction)
		systemAPI.PUT("/containers/:name/config", system.UpdateContainerConfig)
		systemAPI.POST("/port-mapping/allocate", system.AllocatePortMapping)
		systemAPI.POST("/port-mapping/release", system.ReleasePortMapping)
		systemAPI.GET("/port-mapping", system.ListPortMappings)
		systemAPI.GET("/ip", system.GetContainerIP)
		systemAPI.POST("/ip/allocate", system.AllocateIP)
		systemAPI.POST("/ip/release", system.ReleaseIP)
		systemAPI.GET("/traffic", system.GetTraffic)
		systemAPI.POST("/traffic/reset", system.ResetTraffic)
		systemAPI.GET("/tasks", system.ListTasks)
		systemAPI.GET("/tasks/detail", system.GetTask)
		systemAPI.POST("/users", system.CreateUser)
		systemAPI.GET("/users", system.GetUsers)
		systemAPI.PUT("/users/:id", system.UpdateUser)
		systemAPI.DELETE("/users/:id", system.DeleteUser)
		systemAPI.POST("/users/:id/regenerate-key", system.RegenerateUserAPIKey)
		systemAPI.GET("/containers/:name/credential", system.GetContainerCredential)
		systemAPI.POST("/containers/:name/credential/regenerate", system.RegenerateContainerCredential)
		systemAPI.POST("/console/create-token", console.CreateToken)
		if cfg.Admin.Enabled {
			systemAPI.GET("/admin/access-token", middleware.IssueAdminAccessToken)
		}
		systemAPI.GET("/users/:username/access-token", system.GetUserAccessToken)
	}

	adminAPI := r.Group("/api/admin")
	adminAPI.Use(middleware.BodyLimit(middleware.API_MAX_BODY_BYTES))
	adminAPI.Use(middleware.AdminAuth())
	{
		adminAPI.GET("/dashboard", admin.GetDashboard)
		adminAPI.GET("/host/stats", admin.GetHostStats)
		adminAPI.GET("/containers", admin.ListContainers)
		adminAPI.GET("/containers/:name", admin.GetContainer)
		adminAPI.DELETE("/containers/:name", admin.DeleteContainer)
		adminAPI.POST("/containers/:name/action", admin.ContainerAction)
		adminAPI.GET("/containers/:name/config", admin.GetContainerConfig)
		adminAPI.PUT("/containers/:name/config", admin.UpdateContainerConfig)
		adminAPI.GET("/containers/:name/dns", admin.GetContainerDNS)
		adminAPI.PUT("/containers/:name/dns", admin.SetContainerDNS)
		adminAPI.PUT("/containers/:name/remark", admin.UpdateContainerRemark)
		adminAPI.POST("/containers/create", system.CreateContainer)
		adminAPI.GET("/containers/:name/credential", admin.GetContainerCredential)
		adminAPI.POST("/containers/:name/credential", admin.RegenerateContainerCredential)
		adminAPI.GET("/containers/:name/ip", admin.GetContainerIP)
		adminAPI.POST("/containers/:name/ip/allocate", admin.AllocateContainerIP)
		adminAPI.GET("/cache/containers", admin.GetContainersCache)
		adminAPI.POST("/cache/refresh", admin.RefreshCache)
		adminAPI.GET("/cache/auto-refresh/settings", admin.GetAutoRefreshSettings)
		adminAPI.PUT("/cache/auto-refresh/settings", admin.UpdateAutoRefreshSettings)
		adminAPI.GET("/tasks", admin.GetTaskList)
		adminAPI.GET("/tasks/:id", admin.GetTask)
		adminAPI.DELETE("/tasks/:id", admin.DeleteTask)
		adminAPI.POST("/tasks/batch-delete", admin.BatchDeleteTasks)
		adminAPI.GET("/port-mapping", admin.ListPortMappings)
		adminAPI.POST("/port-mapping/allocate", admin.AllocatePortMapping)
		adminAPI.POST("/port-mapping/release", admin.ReleasePortMapping)
		adminAPI.GET("/nat-config", admin.GetNATConfig)
		adminAPI.POST("/nat-config", admin.SaveNATConfig)
		adminAPI.GET("/ip", admin.GetIPList)
		adminAPI.POST("/ip/allocate", admin.AllocateIP)
		adminAPI.POST("/ip/release", admin.ReleaseIP)
		adminAPI.GET("/ip/pool", admin.GetIPPool)
		adminAPI.POST("/ip/pool", admin.AddIPToPool)
		adminAPI.PUT("/ip/pool", admin.UpdateIPPool)
		adminAPI.DELETE("/ip/pool", admin.DeleteIPFromPool)
		adminAPI.POST("/ip/pool/batch", admin.BatchAddIPToPool)
		adminAPI.POST("/ip/pool/batch-delete", admin.BatchDeleteIPFromPool)
		adminAPI.GET("/users", admin.GetUsers)
		adminAPI.POST("/users", admin.CreateUser)
		adminAPI.PUT("/users/:id", admin.UpdateUser)
		adminAPI.DELETE("/users/:id", admin.DeleteUser)
		adminAPI.POST("/users/batch-delete", admin.BatchDeleteUsers)
		adminAPI.POST("/users/:id/regenerate-key", admin.RegenerateAPIKey)
		adminAPI.GET("/templates", admin.GetTemplateList)
		adminAPI.POST("/templates/sync", admin.SyncTemplates)
		adminAPI.DELETE("/templates/:fingerprint", admin.DeleteTemplate)
		adminAPI.POST("/templates/batch-delete", admin.BatchDeleteTemplates)
		adminAPI.GET("/templates/:fingerprint/permission", admin.GetTemplatePermission)
		adminAPI.PUT("/templates/:fingerprint/permission", admin.SetTemplatePermission)
		adminAPI.GET("/brand-settings", admin.GetBrandSettings)
		adminAPI.POST("/brand-settings", admin.UpdateBrandSettings)
		adminAPI.GET("/port-range/config", admin.GetPortRangeConfig)
		adminAPI.POST("/port-range/config", admin.SavePortRangeConfig)
		adminAPI.GET("/ip-pool/settings", admin.GetIPPoolSettings)
		adminAPI.PUT("/ip-pool/settings", admin.UpdateIPPoolSettings)
		adminAPI.POST("/console/create-token", console.CreateToken)
		adminAPI.GET("/storage-pools", admin.GetStoragePools)
		adminAPI.POST("/storage-pools/sync", admin.SyncStoragePools)
		adminAPI.PUT("/storage-pools/:name/priority", admin.SetStoragePoolPriority)
		adminAPI.GET("/network/nat", admin.GetNetworkNATStatus)
		adminAPI.POST("/network/nat", admin.SetNetworkNATStatus)
	}

	userAPI := r.Group("/api/user")
	userAPI.Use(middleware.BodyLimit(middleware.API_MAX_BODY_BYTES))
	userAPI.Use(middleware.UserAuthOrBasic())
	{
		userAPI.GET("/info", user.GetUserInfo)
		userAPI.GET("/port-range/config", admin.GetPortRangeLimits)
		userAPI.POST("/containers", user.CreateContainer)
		userAPI.GET("/containers", user.ListContainers)
		userAPI.GET("/containers/:name", user.GetContainer)
		userAPI.DELETE("/containers/:name", user.DeleteContainer)
		userAPI.POST("/containers/:name/action", user.ContainerAction)
		userAPI.GET("/containers/:name/config", user.GetContainerConfig)
		userAPI.PUT("/containers/:name/config", user.UpdateContainerConfig)
		userAPI.GET("/containers/:name/dns", user.GetContainerDNS)
		userAPI.PUT("/containers/:name/dns", user.SetContainerDNS)
		userAPI.PUT("/containers/:name/remark", user.UpdateContainerRemark)
		userAPI.POST("/cache/refresh", user.RefreshCache)
		userAPI.GET("/containers/:name/credential", user.GetContainerCredential)
		userAPI.POST("/containers/:name/credential/regenerate", user.RegenerateContainerCredential)
		userAPI.POST("/port-mapping/allocate", user.AllocatePortMapping)
		userAPI.POST("/port-mapping/release", user.ReleasePortMapping)
		userAPI.GET("/port-mapping", user.ListPortMappings)
		userAPI.GET("/containers/:name/ip", user.GetContainerIP)
		userAPI.POST("/containers/:name/ip/allocate", user.AllocateContainerIP)
		userAPI.POST("/containers/:name/ip/release", user.ReleaseContainerIP)
		userAPI.GET("/templates", user.GetTemplateList)
		userAPI.GET("/tasks/:id", user.GetTask)
		userAPI.POST("/console/create-token", console.CreateToken)
	}

	r.GET("/api/public/brand-settings", public.GetBrandSettings)
	r.GET("/api/public/ip-pool-settings", admin.GetIPPoolSettingsPublic)

	r.GET("/api/container/captcha", container.GetCaptcha)
	r.POST("/api/container/verify", middleware.BodyLimit(middleware.AUTH_MAX_BODY_BYTES), container.VerifyAccess)

	containerAPI := r.Group("/api/container")
	containerAPI.Use(middleware.BodyLimit(middleware.API_MAX_BODY_BYTES))
	containerAPI.Use(middleware.ContainerAuth())
	{
		containerAPI.GET("/info", container.GetInfo)
		containerAPI.GET("/port-range/config", admin.GetPortRangeLimits)
		containerAPI.GET("/templates", container.GetTemplateList)
		containerAPI.POST("/action", container.Action)
		containerAPI.GET("/dns", container.GetDNS)
		containerAPI.PUT("/dns", container.SetDNS)
		containerAPI.POST("/port-mapping/allocate", container.AllocatePortMapping)
		containerAPI.POST("/port-mapping/release", container.ReleasePortMapping)
		containerAPI.GET("/port-mapping", container.ListPortMappings)
		containerAPI.GET("/ip", container.GetIP)
		containerAPI.POST("/ip/allocate", container.AllocateIP)
		containerAPI.POST("/ip/release", container.ReleaseIP)
		containerAPI.POST("/console/create-token", console.CreateToken)
	}

	addr := fmt.Sprintf("%s:%d", cfg.System.Server.Host, cfg.System.Server.Port)
	srv := new_http_server(addr, r)

	serve := srv.ListenAndServe
	if cfg.System.Server.TLS.Enabled {
		if ctx.Err() != nil {
			return nil
		}
		stop_reload, err := prepare_tls(ctx, srv, cfg, acmePlugin)
		if err != nil {
			return err
		}
		defer stop_reload()
		serve = func() error { return srv.ListenAndServeTLS("", "") }
	} else {
		logger.Info("服务启动 HTTP，监听: %s", addr)
	}
	return serve_until_shutdown(ctx, srv, serve)
}

func serve_until_shutdown(ctx context.Context, srv *http.Server, serve func() error) error {
	if ctx.Err() != nil {
		return nil
	}
	done := make(chan error, 1)
	go func() { done <- serve() }()

	var serve_err error
	select {
	case serve_err = <-done:
		if errors.Is(serve_err, http.ErrServerClosed) {
			serve_err = nil
		}
	case <-ctx.Done():
	}

	shutdown_ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdown_ctx); err != nil {
		return errors.Join(serve_err, fmt.Errorf("服务关闭失败: %w", err), srv.Close())
	}
	if serve_err != nil {
		return fmt.Errorf("服务监听失败: %w", serve_err)
	}
	return nil
}

func new_http_server(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      120 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}
}

func load_tls_certificate(cfg *core.Config, acme_plugin *acme.AcmePlugin, brand_service *service.BrandService) (string, string, string, error) {
	tls_cfg := cfg.System.Server.TLS
	cert_mgr := tlsManager.NewCertificateManager(tls_cfg.CertFile, tls_cfg.KeyFile)

	cert_content, key_content, err := brand_service.LoadTLSCertificates()
	if err == nil && strings.TrimSpace(cert_content) != "" && strings.TrimSpace(key_content) != "" {
		logger.Info("检测到Web后台配置的证书，优先使用...")
		if save_err := brand_service.SaveTLSCertificates(cert_content, key_content); save_err != nil {
			logger.Error("写入Web配置的证书失败: %v", save_err)
		} else {
			logger.OK("已加载自定义证书")
			return "自定义", tls_cfg.CertFile, tls_cfg.KeyFile, nil
		}
	}

	if cfg.Plugins.Acme.Enabled && acme_plugin != nil {
		logger.Info("尝试通过 ACME 插件自动签发/加载证书...")
		if acme_err := acme_plugin.AutoIssueOnStartup(); acme_err != nil {
			logger.Warn("ACME 证书自动签发/加载失败: %v", acme_err)
		} else {
			acme_cert, acme_key := acme_plugin.GetCertPaths()
			if acme_cert == "" {
				acme_cert = tls_cfg.CertFile
			}
			if acme_key == "" {
				acme_key = tls_cfg.KeyFile
			}
			logger.OK("已加载 ACME 证书")
			return "ACME", acme_cert, acme_key, nil
		}
	}

	if tls_cfg.AutoGenerate {
		if !cert_mgr.ValidateCertificate() {
			if err := generate_self_signed_cert(cert_mgr); err != nil {
				return "", "", "", err
			}
		}
		if load_err := tlsManager.GlobalCertLoader.LoadFromFile(tls_cfg.CertFile, tls_cfg.KeyFile); load_err != nil {
			logger.Error("加载自签名证书失败: %v", load_err)
		} else {
			return "自签名", tls_cfg.CertFile, tls_cfg.KeyFile, nil
		}
	}

	if cert_mgr.CertificateExists() {
		if load_err := tlsManager.GlobalCertLoader.LoadFromFile(tls_cfg.CertFile, tls_cfg.KeyFile); load_err == nil {
			return "本地文件", tls_cfg.CertFile, tls_cfg.KeyFile, nil
		}
	}

	return "", "", "", fmt.Errorf("无可用证书")
}

func prepare_tls(ctx context.Context, srv *http.Server, cfg *core.Config, acme_plugin *acme.AcmePlugin) (func(), error) {
	brand_service := service.NewBrandService()
	cert_source, cert_file, key_file, err := load_tls_certificate(cfg, acme_plugin, brand_service)
	if err != nil {
		return nil, fmt.Errorf("无可用证书，无法启动 HTTPS 服务: %w", err)
	}

	service.SetTLSFallbackReload(func() error {
		source, c_file, k_file, reload_err := load_tls_certificate(cfg, acme_plugin, brand_service)
		if reload_err != nil {
			return reload_err
		}
		logger.OK("TLS 证书回退重载完成，来源: %s, 证书: %s, 私钥: %s", source, c_file, k_file)
		return nil
	})

	sig_ch := make(chan os.Signal, 1)
	signal.Notify(sig_ch, syscall.SIGHUP)
	reload_ctx, cancel_reload := context.WithCancel(ctx)
	reload_done := make(chan struct{})
	go func() {
		defer close(reload_done)
		for {
			select {
			case <-reload_ctx.Done():
				return
			case <-sig_ch:
			}
			logger.Info("收到 SIGHUP 信号，开始热重载 TLS 证书...")
			source, c_file, k_file, reload_err := load_tls_certificate(cfg, acme_plugin, brand_service)
			if reload_err != nil {
				logger.Error("SIGHUP 热重载 TLS 证书失败: %v", reload_err)
			} else {
				logger.OK("SIGHUP 热重载 TLS 证书成功，来源: %s, 证书: %s, 私钥: %s", source, c_file, k_file)
			}
		}
	}()

	logger.Info("证书来源: %s", cert_source)
	logger.Info("服务启动 (HTTPS)，监听: %s", srv.Addr)
	logger.Info("TLS证书: %s", cert_file)
	logger.Info("TLS私钥: %s", key_file)

	srv.TLSConfig = &cryptotls.Config{GetCertificate: tlsManager.GlobalCertLoader.GetCertificate}
	return func() {
		signal.Stop(sig_ch)
		cancel_reload()
		<-reload_done
		service.SetTLSFallbackReload(nil)
	}, nil
}

func generate_self_signed_cert(cert_manager *tlsManager.CertificateManager) error {
	opts := tlsManager.GenerateOptions{
		Organization:  "lxdapi",
		Country:       "US",
		Province:      "California",
		Locality:      "San Francisco",
		ServerIPs:     []string{"127.0.0.1"},
		ServerDomains: []string{"localhost"},
		ValidityDays:  3650,
	}
	if err := cert_manager.GenerateSelfSignedCert(opts); err != nil {
		return fmt.Errorf("生成自签名证书失败: %w", err)
	}
	logger.OK("自签名证书生成成功")
	return nil
}

func isPlaceholderOrWeakSecret(val string) bool {
	trimmed := strings.TrimSpace(val)
	if trimmed == "" {
		return true
	}
	if strings.HasPrefix(trimmed, "__") && strings.HasSuffix(trimmed, "__") {
		return true
	}
	lower := strings.ToLower(trimmed)
	weakValues := []string{
		"changeme",
		"secret",
		"password",
		"admin",
		"123456",
		"12345678",
		"your-secret-key",
		"replace-me",
	}
	for _, weak := range weakValues {
		if lower == weak {
			return true
		}
	}
	return false
}

func validateStartupSecrets(cfg *core.Config) {
	if isPlaceholderOrWeakSecret(cfg.System.Security.APIHash) || len(strings.TrimSpace(cfg.System.Security.APIHash)) < 16 {
		log.Fatalf("系统安全配置校验失败: system.security.api_hash 不能为空、占位符且长度不能少于16位")
	}
	if isPlaceholderOrWeakSecret(cfg.Admin.Password) || len(strings.TrimSpace(cfg.Admin.Password)) < 8 {
		log.Fatalf("管理员安全配置校验失败: admin.password 不能为空、占位符且长度不能少于8位")
	}
	if isPlaceholderOrWeakSecret(cfg.Admin.SessionSecret) || len(strings.TrimSpace(cfg.Admin.SessionSecret)) < 16 {
		log.Fatalf("会话安全配置校验失败: admin.session_secret 不能为空、占位符且长度不能少于16位")
	}
}
