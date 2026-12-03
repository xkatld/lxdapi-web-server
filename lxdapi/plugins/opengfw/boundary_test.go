package opengfw

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"golang.org/x/sys/unix"
	"lxdapi/internal/core"
	"lxdapi/models"
	"lxdapi/pkg/response"
)

func TestAdmin_routes_deny_anonymous_requests(t *testing.T) {
	old_config := core.GlobalConfig
	core.GlobalConfig = &core.Config{Admin: core.AdminConfig{Enabled: true}}
	t.Cleanup(func() { core.GlobalConfig = old_config })
	router := gin.New()
	NewOpenGFWPlugin().RegisterRoutes(router)
	for _, route := range router.Routes() {
		check_firewall_response(t, router, route.Method, route.Path, "", 401)
	}
}

func TestRule_document_boundaries(t *testing.T) {
	valid := "- name: demo\n  action: block\n  log: true\n  expr: tls != nil\n"
	for _, input := range []struct {
		body  string
		count int
	}{
		{" \n", 0}, {"[]", 0}, {valid, 1},
		{"- name: observe\n  log: true\n  expr: true\n", 1},
	} {
		if count, err := validate_rules(input.body); err != nil || count != input.count {
			t.Errorf("有效规则计数错误: %d %v", count, err)
		}
	}
	for _, input := range []string{
		"[", "name: demo", "- null", "- name: demo\n  expr: true",
		"- name: demo\n  action: invalid\n  expr: true",
		"- name: demo\n  action: modify\n  expr: true",
		"- name: demo\n  action: block\n  expr: [true]",
		"- name: demo\n  action: block\n  log: 'true'\n  expr: true",
		valid + "  action: allow\n", valid + "---\n[]", strings.Repeat("a", MAX_RULE_BYTES+1),
	} {
		if _, err := validate_rules(input); err == nil {
			t.Error("无效规则未被拦截")
		}
	}
	for _, raw := range []string{"", "0", "1", "-10", "2.5", "23 abc", "99999999999999"} {
		if _, err := parse_pid(raw); err == nil {
			t.Errorf("错误接受进程编号 %q", raw)
		}
	}
	if pid, err := parse_pid("42\n"); err != nil || pid != 42 {
		t.Fatalf("合法进程编号解析失败: %d %v", pid, err)
	}
}

func TestProcess_identity_and_private_runtime_files(t *testing.T) {
	path := t.TempDir()
	manager := NewProcessManager(path)
	fd, err := unix.PidfdOpen(os.Getpid(), 0)
	if err != nil {
		t.Fatalf("当前环境无法验证进程句柄: %v", err)
	}
	unix.Close(fd)
	if err := os.MkdirAll(filepath.Dir(manager.bin_path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(manager.bin_path, []byte("测试占位文件"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, pid := range []int{os.Getpid(), 2147483647} {
		for _, operation := range []func() error{
			func() error {
				stats, err := manager.GetStatus()
				if err == nil && (stats == nil || stats.Running) {
					t.Fatalf("进程编号 %d 对应的防火墙状态应为未运行", pid)
				}
				return err
			},
			manager.reload_if_running,
			manager.Stop,
		} {
			if err := os.WriteFile(manager.pid_file, []byte(strconv.Itoa(pid)), 0600); err != nil {
				t.Fatal(err)
			}
			if err := operation(); err != nil {
				t.Fatalf("清理过期进程编号 %d 失败: %v", pid, err)
			}
			if _, err := os.Lstat(manager.pid_file); !os.IsNotExist(err) {
				t.Fatalf("过期进程编号 %d 的文件未清理: %v", pid, err)
			}
		}
	}
	plugin := &OpenGFWPlugin{work_dir: path}
	if err := plugin.generate_files(models.FirewallConfig{}); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{manager.config_path, manager.rules_path} {
		if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0600 {
			t.Fatalf("运行文件权限异常: %v %v", info, err)
		}
	}
	if err := plugin.generate_files(models.FirewallConfig{Rules: "not a sequence"}); err == nil {
		t.Fatal("生成器接受了无效规则")
	}
	if data, err := os.ReadFile(manager.rules_path); err != nil || string(data) != "[]" {
		t.Fatalf("校验失败时覆盖了规则文件: %s %v", data, err)
	}
}

func TestLog_bounds_and_error_redaction(t *testing.T) {
	for _, raw := range []string{"0", "-1", "1001", "20.5", "9x"} {
		if _, err := parse_log_lines(raw); err == nil {
			t.Errorf("错误接受日志行数 %q", raw)
		}
	}
	if count, err := parse_log_lines("1000"); err != nil || count != 1000 {
		t.Fatalf("最大合法日志行数解析失败: %d %v", count, err)
	}
	path := t.TempDir()
	manager := NewProcessManager(path)
	if err := os.WriteFile(manager.log_file, []byte("one\ntwo\nthree\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if log, err := manager.GetLogs(2); err != nil || log != "two\nthree\n" {
		t.Fatalf("日志行数不符: %q %v", log, err)
	}
	if err := manager.ClearLogs(); err != nil {
		t.Fatal(err)
	}
	if log, err := manager.GetLogs(2); err != nil || log != "" {
		t.Fatalf("日志清理失败: %q %v", log, err)
	}
	if err := os.Remove(manager.log_file); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(path, "private.log"), manager.log_file); err != nil {
		t.Fatal(err)
	}
	handler := NewAPIHandlerV2(&OpenGFWPlugin{process_manager: manager})
	router := gin.New()
	router.GET("/logs", handler.GetLogs)
	router.PUT("/config", handler.UpdateConfig)
	check_firewall_response(t, router, http.MethodGet, "/logs?lines=1001", "", 400)
	body := check_firewall_response(t, router, http.MethodGet, "/logs?lines=1", "", 500)
	if strings.Contains(body, path) || strings.Contains(body, "symlink") {
		t.Fatal("日志接口泄漏内部错误")
	}
	check_firewall_response(t, router, http.MethodPut, "/config", `{"rules":"invalid"}`, 400)
}

func check_firewall_response(t *testing.T, router http.Handler, method, path, body string, expected int) string {
	t.Helper()
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	writer := httptest.NewRecorder()
	router.ServeHTTP(writer, request)
	var result response.Response
	if err := json.Unmarshal(writer.Body.Bytes(), &result); err != nil || result.Code != expected {
		t.Fatalf("%s %s 期望状态 %d，响应 %s", method, path, expected, writer.Body.String())
	}
	return writer.Body.String()
}
