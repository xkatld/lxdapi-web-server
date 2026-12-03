package core

import (
	"fmt"
	"os"
	"strings"

	"gopkg.in/yaml.v3"
)

type Config struct {
	System  SystemConfig  `yaml:"system"`
	LXC     LXCConfig     `yaml:"lxc"`
	Traffic TrafficConfig `yaml:"traffic"`
	Task    TaskConfig    `yaml:"task"`
	Admin   AdminConfig   `yaml:"admin"`
	Plugins PluginsConfig `yaml:"plugins"`
}

type SystemConfig struct {
	Server   ServerConfig   `yaml:"server"`
	Security SecurityConfig `yaml:"security"`
	Logger   LoggerConfig   `yaml:"logger"`
	Database DatabaseConfig `yaml:"database"`
}

type ServerConfig struct {
	Host string    `yaml:"host"`
	Port int       `yaml:"port"`
	Mode string    `yaml:"mode"`
	TLS  TLSConfig `yaml:"tls"`
}

type TLSConfig struct {
	Enabled      bool   `yaml:"enabled"`
	CertFile     string `yaml:"cert_file"`
	KeyFile      string `yaml:"key_file"`
	AutoGenerate bool   `yaml:"auto_generate"`
}

type SecurityConfig struct {
	APIHash string `yaml:"api_hash"`
}

type LoggerConfig struct {
	Level    string `yaml:"level"`
	Colorful bool   `yaml:"colorful"`
}

type LXCConfig struct {
	Socket         string `yaml:"socket"`
	Timeout        int    `yaml:"timeout"`
	DefaultStorage string `yaml:"default_storage"`
}

type TrafficConfig struct {
	Enabled   bool `yaml:"enabled"`
	Interval  int  `yaml:"interval"`
	BatchSize int  `yaml:"batch_size"`
}

type TaskConfig struct {
	Enabled         bool        `yaml:"enabled"`
	Backend         string      `yaml:"backend"`
	Workers         int         `yaml:"workers"`
	QueueSize       int         `yaml:"queue_size"`
	Timeout         int         `yaml:"timeout"`
	AutoCleanupDays int         `yaml:"auto_cleanup_days"`
	Redis           RedisConfig `yaml:"redis"`
}

type RedisConfig struct {
	Host     string `yaml:"host"`
	Port     int    `yaml:"port"`
	Password string `yaml:"password"`
	DB       int    `yaml:"db"`
}

type DatabaseConfig struct {
	Type         string         `yaml:"type"`
	MaxOpenConns int            `yaml:"max_open_conns"`
	MaxIdleConns int            `yaml:"max_idle_conns"`
	SQLite       SQLiteConfig   `yaml:"sqlite"`
	MySQL        MySQLConfig    `yaml:"mysql"`
	Postgres     PostgresConfig `yaml:"postgres"`
}

type SQLiteConfig struct {
	Path string `yaml:"path"`
}

type MySQLConfig struct {
	Host     string `yaml:"host"`
	Port     int    `yaml:"port"`
	User     string `yaml:"user"`
	Password string `yaml:"password"`
	Database string `yaml:"database"`
}

type PostgresConfig struct {
	Host     string `yaml:"host"`
	Port     int    `yaml:"port"`
	User     string `yaml:"user"`
	Password string `yaml:"password"`
	Database string `yaml:"database"`
	SSLMode  string `yaml:"sslmode"`
}

type PluginsConfig struct {
	Nginx   PluginConfig     `yaml:"nginx"`
	Acme    AcmePluginConfig `yaml:"acme"`
	OpenGFW *PluginConfig    `yaml:"opengfw"`
}

type PluginConfig struct {
	Enabled bool `yaml:"enabled"`
}

type AcmePluginConfig struct {
	Enabled bool   `yaml:"enabled"`
	CertDir string `yaml:"cert_dir"`
}

type AdminConfig struct {
	Enabled       bool   `yaml:"enabled"`
	Username      string `yaml:"username"`
	Password      string `yaml:"password"`
	SessionSecret string `yaml:"session_secret"`
}

var GlobalConfig *Config

func LoadConfig(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return fmt.Errorf("配置文件格式错误")
	}
	if err := cfg.Validate(); err != nil {
		return err
	}
	GlobalConfig = &cfg
	return nil
}

func ValidSecret(value string) bool {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" || (strings.HasPrefix(trimmed, "__") && strings.HasSuffix(trimmed, "__")) {
		return false
	}
	switch strings.ToLower(trimmed) {
	case "changeme", "change_me", "change-me", "replace_me", "replace-me", "your_api_hash", "your_session_secret":
		return false
	}
	return true
}

func (c *Config) Validate() error {
	if c == nil {
		return fmt.Errorf("配置未加载")
	}
	if !ValidSecret(c.System.Security.APIHash) {
		return fmt.Errorf("系统接口密钥为空或仍为占位值")
	}
	if !ValidSecret(c.Admin.SessionSecret) {
		return fmt.Errorf("会话密钥为空或仍为占位值")
	}
	if c.Admin.Enabled && (!ValidSecret(c.Admin.Username) || !ValidSecret(c.Admin.Password)) {
		return fmt.Errorf("管理员凭证为空或仍为占位值")
	}
	cfg := c.System.Database
	switch cfg.Type {
	case "", "sqlite":
	case "mysql":
		if !ValidSecret(cfg.MySQL.Password) {
			return fmt.Errorf("数据库密码为空或仍为占位值")
		}
	case "postgres":
		if !ValidSecret(cfg.Postgres.Password) {
			return fmt.Errorf("数据库密码为空或仍为占位值")
		}
	default:
		return fmt.Errorf("不支持的数据库类型")
	}
	return nil
}
