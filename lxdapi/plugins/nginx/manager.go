package nginx

import (
	"context"
	"fmt"
	"lxdapi/pkg/logger"
	"os/exec"
	"strings"
)

type NginxManager struct{}

func NewNginxManager() *NginxManager {
	return &NginxManager{}
}

func (m *NginxManager) CheckInstalled() error {
	cmd := exec.Command("nginx", "-v")
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("nginx未安装或不可用")
	}
	return nil
}

func (m *NginxManager) GetVersion() (string, error) {
	cmd := exec.Command("nginx", "-v")
	output, err := cmd.CombinedOutput()
	if err != nil {
		return "", err
	}

	version := strings.TrimSpace(string(output))
	if _, part, ok := strings.Cut(version, "nginx/"); ok {
		if fields := strings.Fields(part); len(fields) > 0 {
			return fields[0], nil
		}
	}

	return version, nil
}

func (m *NginxManager) test_config(ctx context.Context) error {
	cmd := exec.CommandContext(ctx, "nginx", "-t")
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("反向代理配置测试失败: %w", err)
	}

	logger.Info("Nginx配置测试通过")
	return nil
}

func (m *NginxManager) Reload() error {
	return m.reload(context.Background())
}

func (m *NginxManager) reload(ctx context.Context) error {
	cmd := exec.CommandContext(ctx, "systemctl", "reload", "nginx")
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("重载反向代理服务失败: %w", err)
	}

	logger.Info("Nginx已重载")
	return nil
}

func (m *NginxManager) Start() error {
	return m.start(context.Background())
}

func (m *NginxManager) start(ctx context.Context) error {
	cmd := exec.CommandContext(ctx, "systemctl", "start", "nginx")
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("启动反向代理服务失败: %w", err)
	}

	logger.OK("Nginx服务已启动")
	return nil
}

func (m *NginxManager) Stop() error {
	return m.stop(context.Background())
}

func (m *NginxManager) stop(ctx context.Context) error {
	cmd := exec.CommandContext(ctx, "systemctl", "stop", "nginx")
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("停止反向代理服务失败: %w", err)
	}

	logger.OK("Nginx服务已停止")
	return nil
}

func (m *NginxManager) Restart() error {
	cmd := exec.Command("systemctl", "restart", "nginx")
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("重启反向代理服务失败: %w", err)
	}

	logger.OK("Nginx服务已重启")
	return nil
}

func (m *NginxManager) IsRunning() bool {
	return m.is_running(context.Background())
}

func (m *NginxManager) is_running(ctx context.Context) bool {
	cmd := exec.CommandContext(ctx, "systemctl", "is-active", "nginx")
	output, err := cmd.Output()
	if err != nil {
		return false
	}

	return strings.TrimSpace(string(output)) == "active"
}

func (m *NginxManager) GetStatus() (map[string]interface{}, error) {
	status := make(map[string]interface{})

	status["running"] = m.IsRunning()

	version, err := m.GetVersion()
	if err == nil {
		status["version"] = version
	}

	cmd := exec.Command("systemctl", "show", "nginx", "--property=ActiveEnterTimestamp", "--value")
	output, err := cmd.Output()
	if err == nil {
		status["started_at"] = strings.TrimSpace(string(output))
	}

	return status, nil
}
