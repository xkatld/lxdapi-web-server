package opengfw

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"lxdapi/internal/db"
	"lxdapi/internal/middleware"
	"lxdapi/models"
	"lxdapi/pkg/fileperm"
	"lxdapi/pkg/plugin"
)

var _ plugin.Plugin = (*OpenGFWPlugin)(nil)

type OpenGFWPlugin struct {
	work_dir         string
	process_manager  *ProcessManager
	nftables_manager *NFTablesManager
	mu               sync.Mutex
}

func NewOpenGFWPlugin() *OpenGFWPlugin {
	return &OpenGFWPlugin{work_dir: "plugins/opengfw"}
}

func (p *OpenGFWPlugin) Name() string {
	return "opengfw"
}

func (p *OpenGFWPlugin) Version() string {
	return "0.4.1"
}

func (p *OpenGFWPlugin) Description() string {
	return "OpenGFW 防火墙插件 - 协议拦截和流量过滤"
}

func (p *OpenGFWPlugin) Init() error {
	for _, dir := range []string{p.work_dir, filepath.Join(p.work_dir, "bin")} {
		if err := fileperm.SecureDir(dir); err != nil {
			return fmt.Errorf("初始化防火墙目录失败")
		}
	}
	if info, err := os.Stat(filepath.Join(p.work_dir, "data")); err != nil || !info.IsDir() {
		return fmt.Errorf("找不到防火墙数据目录")
	}
	if err := db.DB.AutoMigrate(&models.FirewallConfig{}); err != nil {
		return fmt.Errorf("防火墙配置迁移失败")
	}
	if _, err := load_config(true); err != nil {
		return err
	}
	p.process_manager = NewProcessManager(p.work_dir)
	p.nftables_manager = NewNFTablesManager(NFT_QUEUE_NUM)
	return p.nftables_manager.CheckNFQueueSupport()
}

func (p *OpenGFWPlugin) Start() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	config, err := load_config(false)
	if err != nil || !config.Enabled {
		return err
	}
	return p.start(config)
}

func (p *OpenGFWPlugin) start(config models.FirewallConfig) error {
	if err := p.generate_files(config); err != nil {
		return err
	}
	return p.process_manager.Start(p.nftables_manager)
}

func (p *OpenGFWPlugin) Stop() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.stop()
}

func (p *OpenGFWPlugin) StopRuntime() error {
	return p.Stop()
}

func (p *OpenGFWPlugin) stop() error {
	return p.process_manager.stop_runtime(p.nftables_manager)
}

func (p *OpenGFWPlugin) set_enabled(enabled bool) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	config, err := load_config(false)
	if err != nil {
		return err
	}
	if enabled {
		err = p.start(config)
	} else {
		err = p.stop()
	}
	if err != nil {
		return err
	}
	if db.DB.Model(&config).Update("enabled", enabled).Error != nil {
		return fmt.Errorf("记录防火墙开关失败")
	}
	return nil
}

func (p *OpenGFWPlugin) restart() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	config, err := load_config(false)
	if err != nil {
		return err
	}
	if err := p.generate_files(config); err != nil {
		return err
	}
	return p.process_manager.Restart(p.nftables_manager)
}

const MAX_RULE_BODY_BYTES int64 = 6*MAX_RULE_BYTES + 1024

func (p *OpenGFWPlugin) RegisterRoutes(r *gin.Engine) {
	api := NewAPIHandlerV2(p)
	admin := r.Group("/api/admin/firewall", middleware.AdminAuth())
	admin.PUT("/config", middleware.BodyLimit(MAX_RULE_BODY_BYTES), api.UpdateConfig)

	standard := admin.Group("", middleware.BodyLimit(middleware.API_MAX_BODY_BYTES))
	standard.GET("/config", api.GetConfig)
	standard.POST("/apply", api.ApplyConfig)
	standard.GET("/status", api.GetStatus)
	standard.POST("/start", api.StartService)
	standard.POST("/stop", api.StopService)
	standard.POST("/restart", api.RestartService)
	standard.GET("/logs", api.GetLogs)
	standard.DELETE("/logs", api.ClearLogs)
}

func (p *OpenGFWPlugin) RegisterHooks(h *plugin.HookManager) {
}

func load_config(create_default bool) (models.FirewallConfig, error) {
	var config models.FirewallConfig
	err := db.DB.First(&config).Error
	if create_default && errors.Is(err, gorm.ErrRecordNotFound) {
		err = db.DB.Create(&config).Error
	}
	if err != nil {
		return config, fmt.Errorf("读取防火墙配置失败")
	}
	return config, nil
}

func (p *OpenGFWPlugin) generate_files(config models.FirewallConfig) error {
	rules := config.Rules
	if _, err := validate_rules(rules); err != nil {
		return err
	}
	if empty_rules(rules) {
		rules = "[]"
	}
	work_dir, err := filepath.Abs(p.work_dir)
	if err != nil {
		return fmt.Errorf("读取防火墙目录失败")
	}
	rules_path := filepath.Join(work_dir, "rules.yaml")
	config_data := fmt.Sprintf(FIREWALL_CONFIG,
		NFT_ENGINE_TABLE, NFT_QUEUE_NUM, NFT_MARK_ACCEPT, NFT_MARK_DROP,
		strconv.Quote(rules_path),
		strconv.Quote(filepath.Join(work_dir, "data", "geoip.dat")),
		strconv.Quote(filepath.Join(work_dir, "data", "geosite.dat")),
	)
	if err := fileperm.WritePrivateFile(rules_path, []byte(rules)); err != nil {
		return fmt.Errorf("写入防火墙规则文件失败")
	}
	if err := fileperm.WritePrivateFile(filepath.Join(work_dir, "config.yaml"), []byte(config_data)); err != nil {
		return fmt.Errorf("写入防火墙配置文件失败")
	}
	return nil
}

func (p *OpenGFWPlugin) ApplyConfig() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	config, err := load_config(false)
	if err != nil {
		return err
	}
	if err := p.generate_files(config); err != nil {
		return err
	}
	if err := p.process_manager.reload_if_running(); err != nil {
		return err
	}
	result := db.DB.Model(&config).Update("last_applied", time.Now())
	if result.Error != nil || result.RowsAffected != 1 {
		return fmt.Errorf("记录防火墙配置应用时间失败")
	}
	return nil
}

const FIREWALL_CONFIG = `log:
  level: info

io:
  queueSize: 1024
  rcvBuf: 4194304
  sndBuf: 4194304
  workers: 4
  local: false
  table: %s
  queueNum: %d
  connMarkAccept: %d
  connMarkDrop: %d

workers:
  count: 4
  queueSize: 1024
  tcpMaxBufferedPagesTotal: 4096
  tcpMaxBufferedPagesPerConn: 64
  tcpTimeout: 10m
  udpTimeout: 30s

ruleset:
  rules:
    path: %s
    format: yaml

geoip:
  geoip:
    path: %s
    format: maxminddb

geosite:
  geosite:
    path: %s
    format: v2ray
`
