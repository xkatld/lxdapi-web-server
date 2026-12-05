package opengfw

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
	"lxdapi/models"
	"lxdapi/pkg/fileperm"
)

const MAX_LOG_LINES = 1000
const MAX_LOG_BYTES = 1 << 20
const ENGINE_START_TIMEOUT = 5 * time.Second
const ENGINE_POLL_INTERVAL = 50 * time.Millisecond

var err_invalid_pid = errors.New("防火墙进程编号无效")
var remove_default_forwarding = NewNFTablesManager(NFT_QUEUE_NUM).Remove

type ProcessManager struct {
	bin_path         string
	config_path      string
	rules_path       string
	pid_file         string
	log_file         string
	mu               sync.Mutex
	started_at       time.Time
	started_pid      int
	nftables_manager *NFTablesManager
}

func NewProcessManager(work_dir string) *ProcessManager {
	return &ProcessManager{
		bin_path:    filepath.Join(work_dir, "bin", "OpenGFW-linux-"+runtime.GOARCH),
		config_path: filepath.Join(work_dir, "config.yaml"),
		rules_path:  filepath.Join(work_dir, "rules.yaml"),
		pid_file:    filepath.Join(work_dir, "opengfw.pid"),
		log_file:    filepath.Join(work_dir, "opengfw.log"),
	}
}

func (m *ProcessManager) Start(nftables_manager *NFTablesManager) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.start_runtime(nftables_manager)
}

func (m *ProcessManager) start_runtime(nftables_manager *NFTablesManager) error {
	m.nftables_manager = nftables_manager
	fd, pid, err := m.verified_process()
	if err != nil {
		return err
	}
	if fd >= 0 {
		unix.Close(fd)
		if pid == m.started_pid {
			return setup_forwarding(nftables_manager)
		}
		if err := m.stop_process(); err != nil {
			return err
		}
	}
	if err := nftables_manager.RemoveEngineTable(); err != nil {
		return err
	}
	if err := m.start(); err != nil {
		return errors.Join(err, nftables_manager.RemoveEngineTable())
	}
	err = m.wait_engine_table()
	if err == nil {
		err = setup_forwarding(nftables_manager)
	}
	if err == nil {
		return nil
	}
	if stop_err := m.stop_process(); stop_err != nil {
		return errors.Join(err, stop_err)
	}
	return errors.Join(err, nftables_manager.RemoveEngineTable())
}

func setup_forwarding(nftables_manager *NFTablesManager) error {
	if err := nftables_manager.RemoveEngineTable(); err != nil {
		return err
	}
	return nftables_manager.Setup()
}

func (m *ProcessManager) wait_engine_table() error {
	fd, _, err := m.verified_process()
	if err != nil {
		return err
	}
	if fd < 0 {
		return fmt.Errorf("防火墙进程在初始化时退出")
	}
	defer unix.Close(fd)
	ctx, cancel := context.WithTimeout(context.Background(), ENGINE_START_TIMEOUT)
	defer cancel()
	ticker := time.NewTicker(ENGINE_POLL_INTERVAL)
	defer ticker.Stop()
	for {
		if wait_process_exit(fd, 0) {
			return fmt.Errorf("防火墙进程在初始化时退出")
		}
		exists, err := engine_table_exists(ctx)
		if ctx.Err() != nil {
			return fmt.Errorf("等待防火墙引擎占位表超时")
		}
		if err != nil {
			return err
		}
		if exists {
			if wait_process_exit(fd, 0) {
				return fmt.Errorf("防火墙进程在初始化时退出")
			}
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("等待防火墙引擎占位表超时")
		case <-ticker.C:
		}
	}
}

func (m *ProcessManager) start() error {
	binary, err := os.Lstat(m.bin_path)
	if err != nil || !binary.Mode().IsRegular() || binary.Mode().Perm()&0022 != 0 {
		return fmt.Errorf("防火墙二进制文件不可用")
	}
	if binary.Mode().Perm()&0100 == 0 {
		if err := os.Chmod(m.bin_path, 0700); err != nil {
			return fmt.Errorf("设置防火墙二进制权限失败")
		}
	}
	for _, path := range []string{m.config_path, m.rules_path} {
		if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() {
			return fmt.Errorf("防火墙运行文件不可用")
		}
	}
	log_file, err := open_private(m.log_file, unix.O_CREAT|unix.O_WRONLY|unix.O_APPEND)
	if err != nil {
		return fmt.Errorf("打开防火墙日志失败")
	}
	defer log_file.Close()
	cmd := exec.Command(m.bin_path, "-c", m.config_path, m.rules_path)
	cmd.Stdout, cmd.Stderr = log_file, log_file
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("启动防火墙进程失败")
	}
	pid := cmd.Process.Pid
	if err := fileperm.WritePrivateFile(m.pid_file, []byte(strconv.Itoa(pid))); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return fmt.Errorf("写入进程编号失败")
	}
	started_at := time.Now()
	m.started_at, m.started_pid = started_at, pid
	go func() {
		_ = cmd.Wait()
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.started_pid == pid && m.started_at == started_at {
			m.started_at, m.started_pid = time.Time{}, 0
		}
	}()
	return nil
}

func (m *ProcessManager) Stop() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.stop_with_rules(m.nftables_manager)
}

func (m *ProcessManager) stop_runtime(nftables_manager *NFTablesManager) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.stop_with_rules(nftables_manager)
}

func (m *ProcessManager) stop_with_rules(nftables_manager *NFTablesManager) error {
	stop_err := m.stop_process()
	if nftables_manager == nil {
		return errors.Join(stop_err, remove_default_forwarding())
	}
	m.nftables_manager = nftables_manager
	return errors.Join(stop_err, nftables_manager.Remove())
}

func (m *ProcessManager) stop_process() error {
	fd, _, err := m.verified_process()
	if err != nil {
		return err
	}
	if fd >= 0 {
		defer unix.Close(fd)
		if err := send_process_signal(fd, unix.SIGTERM); err != nil {
			return err
		}
		if !wait_process_exit(fd, 5*time.Second) {
			if err := send_process_signal(fd, unix.SIGKILL); err != nil {
				return err
			}
			if !wait_process_exit(fd, time.Second) {
				return fmt.Errorf("防火墙进程未停止")
			}
		}
	}
	return m.clear_stale_pid()
}

func (m *ProcessManager) Restart(nftables_manager *NFTablesManager) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.stop_with_rules(nftables_manager); err != nil {
		return err
	}
	return m.start_runtime(nftables_manager)
}

func (m *ProcessManager) reload_if_running() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	fd, _, err := m.verified_process()
	if err != nil || fd < 0 {
		return err
	}
	defer unix.Close(fd)
	return send_process_signal(fd, unix.SIGHUP)
}

func (m *ProcessManager) GetStatus() (*models.FirewallStats, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	fd, pid, err := m.verified_process()
	if err != nil {
		return nil, err
	}
	stats := &models.FirewallStats{Running: fd >= 0}
	if stats.Running {
		unix.Close(fd)
		stats.Uptime = "未知"
		if pid == m.started_pid && !m.started_at.IsZero() {
			stats.Uptime = time.Since(m.started_at).Round(time.Second).String()
		}
	}
	return stats, nil
}

func (m *ProcessManager) verified_process() (int, int, error) {
	pid, err := m.read_pid()
	if errors.Is(err, err_invalid_pid) {
		return -1, 0, m.clear_stale_pid()
	}
	if err != nil || pid == 0 {
		return -1, 0, err
	}
	fd, err := unix.PidfdOpen(pid, 0)
	if errors.Is(err, unix.ESRCH) {
		return -1, 0, m.clear_stale_pid()
	}
	if err != nil {
		return -1, 0, fmt.Errorf("打开防火墙进程句柄失败")
	}
	actual, actual_err := os.Stat(filepath.Join("/proc", strconv.Itoa(pid), "exe"))
	if wait_process_exit(fd, 0) {
		unix.Close(fd)
		return -1, 0, m.clear_stale_pid()
	}
	expected, expected_err := os.Lstat(m.bin_path)
	if actual_err != nil || (expected_err != nil && !errors.Is(expected_err, os.ErrNotExist)) {
		unix.Close(fd)
		return -1, 0, fmt.Errorf("防火墙进程身份核验失败")
	}
	if expected_err != nil || !expected.Mode().IsRegular() || !os.SameFile(actual, expected) {
		unix.Close(fd)
		return -1, 0, m.clear_stale_pid()
	}
	return fd, pid, nil
}

func (m *ProcessManager) clear_stale_pid() error {
	if err := os.Remove(m.pid_file); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("清理进程编号失败")
	}
	m.started_at, m.started_pid = time.Time{}, 0
	return nil
}

func (m *ProcessManager) read_pid() (int, error) {
	file, err := open_private(m.pid_file, unix.O_RDONLY)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("读取防火墙进程编号失败")
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, 32))
	if err != nil {
		return 0, fmt.Errorf("读取防火墙进程编号失败")
	}
	if len(data) == 32 {
		return 0, err_invalid_pid
	}
	return parse_pid(string(data))
}

func parse_pid(raw string) (int, error) {
	pid, err := strconv.ParseUint(strings.TrimSpace(raw), 10, 31)
	if err != nil || pid < 2 {
		return 0, err_invalid_pid
	}
	return int(pid), nil
}

func wait_process_exit(fd int, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	poll := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
	for {
		remaining := max(0, time.Until(deadline))
		count, err := unix.Poll(poll, int((remaining+time.Millisecond-1)/time.Millisecond))
		if errors.Is(err, unix.EINTR) && remaining > 0 {
			continue
		}
		return err == nil && count == 1 && poll[0].Revents&(unix.POLLIN|unix.POLLHUP) != 0
	}
}

func send_process_signal(fd int, signal unix.Signal) error {
	if err := unix.PidfdSendSignal(fd, signal, nil, 0); err != nil && !errors.Is(err, unix.ESRCH) {
		return fmt.Errorf("发送防火墙进程信号失败")
	}
	return nil
}

func (m *ProcessManager) GetLogs(lines int) (string, error) {
	if lines < 1 || lines > MAX_LOG_LINES {
		return "", fmt.Errorf("请求的日志行数超出范围")
	}
	file, err := open_private(m.log_file, unix.O_RDONLY)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("读取防火墙日志失败")
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return "", fmt.Errorf("读取防火墙日志失败")
	}
	size := info.Size()
	offset := max(0, size-MAX_LOG_BYTES)
	data, err := io.ReadAll(io.NewSectionReader(file, offset, size-offset))
	if err != nil {
		return "", fmt.Errorf("读取防火墙日志失败")
	}
	end := len(data)
	if end > 0 && data[end-1] == '\n' {
		end--
	}
	for i := 0; i < lines; i++ {
		end = bytes.LastIndexByte(data[:end], '\n')
		if end < 0 {
			return string(data), nil
		}
	}
	return string(data[end+1:]), nil
}

func (m *ProcessManager) ClearLogs() error {
	file, err := open_private(m.log_file, unix.O_WRONLY)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("打开防火墙日志失败")
	}
	defer file.Close()
	if err := file.Truncate(0); err != nil {
		return fmt.Errorf("清空防火墙日志失败")
	}
	return nil
}

func open_private(path string, flags int) (*os.File, error) {
	fd, err := unix.Open(path, flags|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0600)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), path)
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		file.Close()
		return nil, fmt.Errorf("运行文件无效")
	}
	if info.Mode().Perm() != 0600 {
		if err := file.Chmod(0600); err != nil {
			file.Close()
			return nil, err
		}
	}
	return file, nil
}
