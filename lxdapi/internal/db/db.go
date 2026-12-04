package db

import (
	"database/sql"
	"fmt"
	"net"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	mysql_driver "github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	gorm_logger "gorm.io/gorm/logger"
	"lxdapi/internal/core"
	"lxdapi/models"
	_ "modernc.org/sqlite"
)

var DB *gorm.DB

func Init() error {
	if err := core.GlobalConfig.Validate(); err != nil {
		return err
	}
	cfg := core.GlobalConfig.System.Database
	conn, dialector, err := open_database(cfg)
	if err != nil {
		return fmt.Errorf("数据库连接配置无效")
	}
	if err := set_pool_limits(conn, cfg); err != nil {
		conn.Close()
		return err
	}
	gorm_db, err := gorm.Open(dialector, &gorm.Config{
		Logger: gorm_logger.Default.LogMode(gorm_logger.Silent),
	})
	if err != nil {
		conn.Close()
		return fmt.Errorf("数据库连接失败")
	}
	if err := gorm_db.AutoMigrate(
		&models.Container{},
		&models.User{},
		&models.Traffic{},
		&models.PortMappingV4{},
		&models.PortMappingV6{},
		&models.NATConfigV4{},
		&models.NATConfigV6{},
		&models.IPv4Binding{},
		&models.IPv4Pool{},
		&models.IPv6Binding{},
		&models.IPv6Pool{},
		&models.Task{},
		&models.ContainerCredential{},
		&models.Template{},
		&models.BrandSettings{},
		&models.PortRangeConfig{},
		&models.IPPoolSettings{},
		&models.CacheAutoRefreshSettings{},
		&models.StoragePool{},
		&models.AccessToken{},
	); err != nil {
		conn.Close()
		return fmt.Errorf("数据库迁移失败")
	}
	DB = gorm_db
	return nil
}

func open_database(cfg core.DatabaseConfig) (*sql.DB, gorm.Dialector, error) {
	switch cfg.Type {
	case "mysql":
		if !valid_endpoint(cfg.MySQL.Host, cfg.MySQL.Port) {
			return nil, nil, fmt.Errorf("无效的数据库地址")
		}
		params := mysql_driver.NewConfig()
		params.Net = "tcp"
		params.Addr = net.JoinHostPort(cfg.MySQL.Host, strconv.Itoa(cfg.MySQL.Port))
		params.User = cfg.MySQL.User
		params.Passwd = cfg.MySQL.Password
		params.DBName = cfg.MySQL.Database
		params.ParseTime = true
		params.Loc = time.Local
		params.Params = map[string]string{"charset": "utf8mb4"}
		connector, err := mysql_driver.NewConnector(params)
		if err != nil {
			return nil, nil, err
		}
		conn := sql.OpenDB(connector)
		return conn, mysql.New(mysql.Config{Conn: conn}), nil
	case "postgres":
		dsn, err := postgres_dsn(cfg.Postgres)
		if err != nil {
			return nil, nil, err
		}
		params, err := pgx.ParseConfig(dsn)
		if err != nil {
			return nil, nil, err
		}
		params.DefaultQueryExecMode = pgx.QueryExecModeCacheStatement
		conn := stdlib.OpenDB(*params)
		return conn, postgres.New(postgres.Config{Conn: conn}), nil
	default:
		dsn, err := sqlite_dsn(cfg.SQLite.Path)
		if err != nil {
			return nil, nil, err
		}
		conn, err := sql.Open("sqlite", dsn)
		if err != nil {
			return nil, nil, err
		}
		return conn, sqlite.Dialector{Conn: conn}, nil
	}
}

func postgres_dsn(cfg core.PostgresConfig) (string, error) {
	if !valid_endpoint(cfg.Host, cfg.Port) {
		return "", fmt.Errorf("无效的数据库地址")
	}
	params := url.Values{"dbname": {cfg.Database}}
	if cfg.SSLMode != "" {
		switch cfg.SSLMode {
		case "disable", "allow", "prefer", "require", "verify-ca", "verify-full":
			params.Set("sslmode", cfg.SSLMode)
		default:
			return "", fmt.Errorf("无效的数据库加密模式")
		}
	}
	return (&url.URL{
		Scheme:   "postgres",
		Host:     net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port)),
		User:     url.UserPassword(cfg.User, cfg.Password),
		RawQuery: params.Encode(),
	}).String(), nil
}

func valid_endpoint(host string, port int) bool {
	return host != "" && port >= 1 && port <= 65535 && !strings.ContainsAny(host, ",/?#@&= \t\r\n\x00")
}

func sqlite_dsn(path string) (string, error) {
	if strings.TrimSpace(path) == "" || strings.ContainsRune(path, 0) {
		return "", fmt.Errorf("无效的数据库路径")
	}
	params := url.Values{"_pragma": {"foreign_keys(1)", "journal_mode(WAL)", "synchronous(NORMAL)", "busy_timeout(5000)"}}
	if path == ":memory:" {
		return "file::memory:?" + params.Encode(), nil
	}
	abs_path, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return (&url.URL{Scheme: "file", Path: abs_path, RawQuery: params.Encode()}).String(), nil
}

func set_pool_limits(conn *sql.DB, cfg core.DatabaseConfig) error {
	max_open, max_idle := cfg.MaxOpenConns, cfg.MaxIdleConns
	if max_open < 0 || max_open > 256 || max_idle < 0 || max_idle > 256 {
		return fmt.Errorf("数据库连接池配置超出范围")
	}
	if max_open == 0 {
		max_open = 20
		if cfg.Type == "" || cfg.Type == "sqlite" {
			max_open = 1
		}
	}
	if max_idle == 0 {
		max_idle = min(5, max_open)
	}
	if max_idle > max_open {
		return fmt.Errorf("空闲连接数不能超过最大连接数")
	}
	if (cfg.Type == "" || cfg.Type == "sqlite") && cfg.SQLite.Path == ":memory:" {
		max_open, max_idle = 1, 1
	} else {
		conn.SetConnMaxLifetime(30 * time.Minute)
		conn.SetConnMaxIdleTime(5 * time.Minute)
	}
	conn.SetMaxOpenConns(max_open)
	conn.SetMaxIdleConns(max_idle)
	return nil
}
