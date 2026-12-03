package service

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"testing"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
	"lxdapi/internal/core"
	"lxdapi/internal/db"
	"lxdapi/internal/lxc"
	"lxdapi/models"
	app_logger "lxdapi/pkg/logger"
)

type BoundaryBackend struct {
	ContainerBackend
	exists        bool
	exists_calls  int
	config_calls  int
	rebuild_calls int
	create_calls  int
	start_calls   int
	privileged    bool
	nesting       bool
	image         string
	failure       error
}

func (b *BoundaryBackend) ContainerExists(context.Context, string) bool {
	b.exists_calls++
	return b.exists
}

func (b *BoundaryBackend) GetContainerInfo(context.Context, string) (*lxc.ContainerInfo, error) {
	return &lxc.ContainerInfo{Status: "Stopped"}, nil
}

func (b *BoundaryBackend) UpdateContainerConfig(_ context.Context, _ string, _ int, _, _, _, _, _, _, _ string, _ int, privileged, _, nesting *bool) error {
	b.config_calls++
	if privileged != nil {
		b.privileged = *privileged
	}
	if nesting != nil {
		b.nesting = *nesting
	}
	return b.failure
}

func (b *BoundaryBackend) RebuildContainer(_ context.Context, _, image string) error {
	b.rebuild_calls++
	b.image = image
	return nil
}

func (b *BoundaryBackend) CreateContainerWithConfig(_ context.Context, _, image, _ string, _ int, _, _, _, _ string, nesting, _, privileged bool, _, _, _, _ string, _ int) error {
	b.create_calls++
	b.image = image
	b.privileged = privileged
	b.nesting = nesting
	return b.failure
}

func (b *BoundaryBackend) StartContainer(context.Context, string) error {
	b.start_calls++
	return nil
}

func (b *BoundaryBackend) ExecInContainer(context.Context, string, []string) (string, error) {
	return "", nil
}

func (b *BoundaryBackend) GetContainerIP(context.Context, string) (string, error) {
	return "192.0.2.1", nil
}

func (b *BoundaryBackend) GetContainerIPv6(context.Context, string) (string, error) {
	return "2001:db8::1", nil
}

func setup_boundary_db(t *testing.T) {
	t.Helper()
	app_logger.Init("release", false)
	previous_config := core.GlobalConfig
	core.GlobalConfig = &core.Config{}
	t.Cleanup(func() { core.GlobalConfig = previous_config })
	conn, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	conn.SetMaxOpenConns(1)
	previous := db.DB
	t.Cleanup(func() { db.DB = previous; conn.Close() })
	db.DB, err = gorm.Open(sqlite.Dialector{Conn: conn}, &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.DB.AutoMigrate(&models.User{}, &models.Container{}, &models.Template{}, &models.StoragePool{}); err != nil {
		t.Fatal(err)
	}
	for _, row := range []any{
		&models.User{Username: "owner", Status: "active"},
		&models.Container{Name: "demo", UserID: "owner", CPU: 1, Privileged: true, AllowNesting: true, PrivateIP: "192.0.2.1", PrivateIPv6: "2001:db8::1", Image: "sample"},
		&models.Template{Alias: "sample", Fingerprint: strings.Repeat("a", 64), AllowedUsers: "[\"owner\"]"},
		&models.Template{Alias: "restricted", Fingerprint: strings.Repeat("b", 64), AllowedUsers: "[\"other\"]"},
		&models.Template{Alias: "malformed", Fingerprint: strings.Repeat("c", 64), AllowedUsers: "null"},
	} {
		if err := db.DB.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
}

func TestUpdate_config_checks_policy_and_keeps_database_on_backend_error(t *testing.T) {
	setup_boundary_db(t)
	backend := &BoundaryBackend{exists: true}
	svc := &ContainerService{lxcClient: backend}
	ctx := context.Background()
	caller := ContainerCaller{Role: "user", Username: "owner"}
	enabled := true
	cpu := 2
	for _, test := range []struct {
		caller ContainerCaller
		config models.UpdateContainerConfigRequest
	}{
		{ContainerCaller{}, models.UpdateContainerConfigRequest{CPU: &cpu}},
		{ContainerCaller{Role: "user", Username: "other"}, models.UpdateContainerConfigRequest{CPU: &cpu}},
		{caller, models.UpdateContainerConfigRequest{Privileged: &enabled}},
		{caller, models.UpdateContainerConfigRequest{AllowNesting: &enabled}},
	} {
		if _, err := svc.UpdateConfigAs(ctx, test.caller, "demo", &test.config); err == nil {
			t.Fatal("越权更新未被拦截")
		}
	}
	if backend.exists_calls != 0 {
		t.Fatal("越权更新触及底层")
	}
	backend.failure = errors.New("底层配置失败")
	config := &models.UpdateContainerConfigRequest{CPU: &cpu}
	if _, err := svc.UpdateConfigAs(ctx, caller, "demo", config); err == nil {
		t.Fatal("底层错误未返回")
	}
	row, err := svc.Get("demo")
	if err != nil || row.CPU != 1 || !row.Privileged || !row.AllowNesting {
		t.Fatal("底层失败后数据库被修改")
	}
	backend.failure = nil
	if _, err := svc.UpdateConfigAs(ctx, caller, "demo", config); err != nil {
		t.Fatal(err)
	}
	row, err = svc.Get("demo")
	if err != nil || row.CPU != 2 || row.Privileged || row.AllowNesting || backend.privileged || backend.nesting || backend.config_calls != 2 {
		t.Fatal("合法更新未同步安全配置")
	}
}

func TestReinstall_enforces_owner_policy_on_both_paths(t *testing.T) {
	for _, test := range []struct {
		name    string
		exists  bool
		nesting bool
		failure bool
	}{
		{"重装现有容器", true, false, false},
		{"按策略允许嵌套", true, true, false},
		{"重建缺失容器", false, false, false},
		{"底层配置失败", true, false, true},
		{"底层创建失败", false, false, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			setup_boundary_db(t)
			if err := db.DB.Model(&models.User{}).Where("username = ?", "owner").Update("allow_nesting", test.nesting).Error; err != nil {
				t.Fatal(err)
			}
			backend := &BoundaryBackend{exists: test.exists}
			if test.failure {
				backend.failure = errors.New("底层拒绝配置")
			}
			svc := &ContainerService{lxcClient: backend}
			ctx := context.Background()
			if err := svc.ReinstallAs(ctx, ContainerCaller{Role: "container", Username: "owner", ContainerName: "other"}, "demo", "sample", ""); err == nil || backend.exists_calls != 0 {
				t.Fatal("凭据与容器不符时未及时拦截")
			}
			caller := ContainerCaller{Role: "user", Username: "owner"}
			if err := svc.ReinstallAs(ctx, caller, "demo", "restricted", ""); !errors.Is(err, ErrTemplateForbidden) || backend.exists_calls != 0 {
				t.Fatal("受限模板未及时拦截")
			}
			err := svc.ReinstallAs(ctx, caller, "demo", "", "")
			if (err != nil) != test.failure {
				t.Fatalf("重装结果不匹配: %v", err)
			}
			row, err := svc.Get("demo")
			if err != nil {
				t.Fatal(err)
			}
			if test.failure {
				if backend.start_calls != 0 || backend.rebuild_calls != 0 || !row.Privileged || !row.AllowNesting || row.Image != "sample" {
					t.Fatal("底层失败后继续了重装或修改了数据库")
				}
				return
			}
			if backend.start_calls != 1 || backend.rebuild_calls+backend.create_calls != 1 || backend.privileged || row.Privileged || backend.nesting != test.nesting || row.AllowNesting != test.nesting || row.Image != "local:"+strings.Repeat("a", 64) || backend.image != row.Image {
				t.Fatal("重装未按最新策略同步配置")
			}
		})
	}
}

func TestUser_template_authorization_and_update_type(t *testing.T) {
	setup_boundary_db(t)
	fingerprint := strings.Repeat("a", 64)
	for _, id := range []string{"sample", fingerprint, "local:" + fingerprint} {
		if image, err := ResolveUserTemplate("owner", id); err != nil || image != "local:"+fingerprint {
			t.Fatalf("授权模板解析失败: %v", err)
		}
	}
	for _, id := range []string{"restricted", "malformed", "unknown", "images:sample"} {
		if _, err := ResolveUserTemplate("owner", id); !errors.Is(err, ErrTemplateForbidden) {
			t.Fatalf("模板应被拦截: %q", id)
		}
	}
	backend := &BoundaryBackend{}
	svc := &ContainerService{lxcClient: backend}
	for _, image := range []string{"restricted", "unknown"} {
		request := &models.CreateContainerRequest{Name: "new-demo", Username: "owner", Image: image}
		if err := svc.CreateAs(context.Background(), ContainerCaller{Role: "user", Username: "owner"}, request); !errors.Is(err, ErrTemplateForbidden) || backend.exists_calls != 0 {
			t.Fatalf("创建容器未提前拒绝未授权的模板: %v", err)
		}
	}
	user, err := GetUserByUsername("owner")
	if err != nil {
		t.Fatal(err)
	}
	if err := UpdateUser(strconv.FormatUint(uint64(user.ID), 10), map[string]interface{}{"status": true}); err == nil {
		t.Fatal("错误的状态类型未被拒绝")
	}
}
