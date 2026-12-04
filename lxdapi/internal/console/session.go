package console

import (
	"context"
	"errors"
	"fmt"
	"io"
	"lxdapi/pkg/logger"
	"os/exec"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

const (
	MAX_CONCURRENT_SESSIONS  = 32
	MAX_SESSIONS_PER_OWNER   = 8
	MAX_SESSIONS_CONTAINER   = 4
	SESSION_IDLE_TIMEOUT     = 15 * time.Minute
	SESSION_CLEANUP_INTERVAL = 1 * time.Minute
	SESSION_WRITE_TIMEOUT    = 10 * time.Second
)

var (
	ErrSessionLimitReached   = errors.New("控制台并发会话数已达上限，请稍后再试")
	ErrOwnerSessionLimit     = errors.New("当前用户控制台并发会话数已达上限")
	ErrContainerSessionLimit = errors.New("当前容器控制台并发会话数已达上限")
)

type Session struct {
	ID          string
	ContainerID string
	Owner       string
	Conn        *websocket.Conn
	Cmd         *exec.Cmd
	StdinPipe   io.WriteCloser
	StdoutPipe  io.ReadCloser
	StderrPipe  io.ReadCloser
	Cancel      context.CancelFunc
	LastActive  time.Time
	state_mu    sync.Mutex
	stdin_mu    sync.Mutex
	ws_mu       sync.Mutex
	readers_wg  sync.WaitGroup
	closed      bool
}

type Manager struct {
	sessions map[string]*Session
	mutex    sync.RWMutex
}

var (
	session_manager = &Manager{
		sessions: make(map[string]*Session),
	}
	session_seq          uint64
	session_janitor_once sync.Once
)

func start_session_janitor() {
	session_janitor_once.Do(func() {
		go func() {
			ticker := time.NewTicker(SESSION_CLEANUP_INTERVAL)
			defer ticker.Stop()
			for range ticker.C {
				cleanup_idle_sessions()
			}
		}()
	})
}

func cleanup_idle_sessions() {
	session_manager.mutex.RLock()
	snapshot := make([]*Session, 0, len(session_manager.sessions))
	for _, s := range session_manager.sessions {
		snapshot = append(snapshot, s)
	}
	session_manager.mutex.RUnlock()

	now := time.Now()
	for _, s := range snapshot {
		s.state_mu.Lock()
		idle := !s.closed && now.Sub(s.LastActive) > SESSION_IDLE_TIMEOUT
		s.state_mu.Unlock()
		if idle {
			logger.Info("清理空闲超时控制台会话: %s", s.ID)
			s.Close()
		}
	}
}

func check_session_quota_locked(owner, container_name string) error {
	if len(session_manager.sessions) >= MAX_CONCURRENT_SESSIONS {
		return ErrSessionLimitReached
	}
	owner_count := 0
	container_count := 0
	for _, s := range session_manager.sessions {
		if owner != "" && s.Owner == owner {
			owner_count++
		}
		if s.ContainerID == container_name {
			container_count++
		}
	}
	if owner != "" && owner_count >= MAX_SESSIONS_PER_OWNER {
		return ErrOwnerSessionLimit
	}
	if container_count >= MAX_SESSIONS_CONTAINER {
		return ErrContainerSessionLimit
	}
	return nil
}

func terminate_console_process(cmd *exec.Cmd, cancel context.CancelFunc, pipes ...io.Closer) {
	if cancel != nil {
		cancel()
	}
	for _, pipe := range pipes {
		if pipe != nil {
			_ = pipe.Close()
		}
	}
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}
}

func CreateSession(containerName string, conn *websocket.Conn) (*Session, error) {
	return CreateSessionWithOwner("", containerName, conn)
}

func CreateSessionWithOwner(owner, containerName string, conn *websocket.Conn) (*Session, error) {
	if owner == "" {
		owner = "container:" + containerName
	}

	session_manager.mutex.RLock()
	quota_err := check_session_quota_locked(owner, containerName)
	session_manager.mutex.RUnlock()
	if quota_err != nil {
		return nil, quota_err
	}

	seq := atomic.AddUint64(&session_seq, 1)
	session_id := fmt.Sprintf("%s_%d_%d", containerName, time.Now().UnixNano(), seq)

	ctx, cancel := context.WithCancel(context.Background())

	cmd := exec.CommandContext(ctx, "lxc", "exec", containerName,
		"-t",
		"--env", "TERM=xterm-256color",
		"--env", "COLORTERM=truecolor",
		"--", "/bin/sh", "-c", "if [ -x /bin/bash ]; then exec /bin/bash -i; else exec /bin/sh -i; fi")

	stdin_pipe, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return nil, fmt.Errorf("创建stdin管道失败: %v", err)
	}

	stdout_pipe, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin_pipe.Close()
		cancel()
		return nil, fmt.Errorf("创建stdout管道失败: %v", err)
	}

	stderr_pipe, err := cmd.StderrPipe()
	if err != nil {
		_ = stdin_pipe.Close()
		_ = stdout_pipe.Close()
		cancel()
		return nil, fmt.Errorf("创建stderr管道失败: %v", err)
	}

	if err := cmd.Start(); err != nil {
		_ = stdin_pipe.Close()
		_ = stdout_pipe.Close()
		_ = stderr_pipe.Close()
		cancel()
		return nil, fmt.Errorf("启动控制台命令失败: %v", err)
	}

	session := &Session{
		ID:          session_id,
		ContainerID: containerName,
		Owner:       owner,
		Conn:        conn,
		Cmd:         cmd,
		StdinPipe:   stdin_pipe,
		StdoutPipe:  stdout_pipe,
		StderrPipe:  stderr_pipe,
		Cancel:      cancel,
		LastActive:  time.Now(),
	}

	session_manager.mutex.Lock()
	if err := check_session_quota_locked(owner, containerName); err != nil {
		session_manager.mutex.Unlock()
		terminate_console_process(cmd, cancel, stdin_pipe, stdout_pipe, stderr_pipe)
		return nil, err
	}
	session.readers_wg.Add(2)
	session_manager.sessions[session_id] = session
	session_manager.mutex.Unlock()

	start_session_janitor()
	logger.Info("控制台会话创建成功: %s", session_id)

	go session.handle_output()
	go session.handle_error()

	return session, nil
}

func (s *Session) write_text(data []byte) error {
	s.state_mu.Lock()
	if s.closed || s.Conn == nil {
		s.state_mu.Unlock()
		return fmt.Errorf("连接已关闭")
	}
	s.LastActive = time.Now()
	conn := s.Conn
	s.state_mu.Unlock()

	s.ws_mu.Lock()
	defer s.ws_mu.Unlock()

	s.state_mu.Lock()
	closed := s.closed || s.Conn != conn
	s.state_mu.Unlock()
	if closed {
		return fmt.Errorf("连接已关闭")
	}

	_ = conn.SetWriteDeadline(time.Now().Add(SESSION_WRITE_TIMEOUT))
	return conn.WriteMessage(websocket.TextMessage, data)
}

func (s *Session) WriteMessageText(text string) error {
	return s.write_text([]byte(text))
}

func (s *Session) handle_output() {
	defer s.Close()
	defer s.readers_wg.Done()
	defer func() {
		if r := recover(); r != nil {
			logger.Error("控制台输出处理异常: %v", r)
		}
	}()

	buffer := make([]byte, 4096)
	for {
		n, err := s.StdoutPipe.Read(buffer)
		if err != nil {
			if err != io.EOF {
				logger.Error("读取控制台输出错误: %v", err)
			}
			break
		}

		if n > 0 {
			if err := s.write_text(buffer[:n]); err != nil {
				logger.Error("发送输出到WebSocket失败: %v", err)
				break
			}
		}
	}
}

func (s *Session) handle_error() {
	defer s.readers_wg.Done()
	defer func() {
		if r := recover(); r != nil {
			logger.Error("控制台错误处理异常: %v", r)
		}
	}()

	buffer := make([]byte, 4096)
	for {
		n, err := s.StderrPipe.Read(buffer)
		if err != nil {
			if err != io.EOF {
				logger.Error("读取控制台错误输出错误: %v", err)
			}
			break
		}

		if n > 0 {
			if err := s.write_text(buffer[:n]); err != nil {
				logger.Error("发送错误输出到WebSocket失败: %v", err)
				break
			}
		}
	}
}

func (s *Session) WriteInput(data []byte) error {
	s.state_mu.Lock()
	if s.closed || s.StdinPipe == nil {
		s.state_mu.Unlock()
		return fmt.Errorf("stdin管道已关闭")
	}
	s.LastActive = time.Now()
	stdin := s.StdinPipe
	s.state_mu.Unlock()

	s.stdin_mu.Lock()
	defer s.stdin_mu.Unlock()

	s.state_mu.Lock()
	closed := s.closed || s.StdinPipe != stdin
	s.state_mu.Unlock()
	if closed {
		return fmt.Errorf("stdin管道已关闭")
	}

	_, err := stdin.Write(data)
	if err != nil {
		logger.Error("写入控制台输入失败: %v", err)
		return err
	}

	if f, ok := stdin.(interface{ Sync() error }); ok {
		_ = f.Sync()
	}

	return nil
}

func (s *Session) Close() {
	session_manager.mutex.Lock()
	delete(session_manager.sessions, s.ID)
	session_manager.mutex.Unlock()

	s.state_mu.Lock()
	if s.closed {
		s.state_mu.Unlock()
		return
	}
	s.closed = true
	conn := s.Conn
	stdin := s.StdinPipe
	stdout := s.StdoutPipe
	stderr := s.StderrPipe
	cancel := s.Cancel
	cmd := s.Cmd
	s.Conn = nil
	s.StdinPipe = nil
	s.Cancel = nil
	s.state_mu.Unlock()

	logger.Info("关闭控制台会话: %s", s.ID)

	if conn != nil {
		_ = conn.Close()
	}
	if stdin != nil {
		_ = stdin.Close()
	}
	if cancel != nil {
		cancel()
	}
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}

	readers_done := make(chan struct{})
	go func() {
		s.readers_wg.Wait()
		close(readers_done)
	}()

	select {
	case <-readers_done:
	case <-time.After(2 * time.Second):
		if stdout != nil {
			_ = stdout.Close()
		}
		if stderr != nil {
			_ = stderr.Close()
		}
		<-readers_done
	}

	if cmd != nil {
		_ = cmd.Wait()
	}
}
