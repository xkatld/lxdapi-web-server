package executor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"lxdapi/internal/core"
	"lxdapi/internal/db"
	"lxdapi/models"
	"lxdapi/pkg/logger"
)

type TaskFunc func(ctx context.Context) error

type taskIDKey struct{}

type Task struct {
	ID            uint
	ContainerName string
	Action        string
	UserID        string
	Params        map[string]interface{}
	Func          TaskFunc
}

type Queue struct {
	tasks   chan *Task
	workers int
	wg      sync.WaitGroup
	mu      sync.Mutex
	stopped bool
	ctx     context.Context
	cancel  context.CancelFunc
}

var GlobalQueue *Queue

func InitQueue() error {
	cfg := core.GlobalConfig.Task
	if !cfg.Enabled {
		logger.Info("异步任务队列未启用")
		return nil
	}
	if cfg.Backend == "redis" {
		return InitRedisQueue()
	}
	ctx, cancel := context.WithCancel(context.Background())
	GlobalQueue = &Queue{
		tasks:   make(chan *Task, cfg.QueueSize),
		workers: cfg.Workers,
		ctx:     ctx,
		cancel:  cancel,
	}
	GlobalQueue.Start()
	logger.OK("异步任务队列初始化成功，Worker数: %d", cfg.Workers)
	return nil
}

func (q *Queue) Start() {
	for i := 0; i < q.workers; i++ {
		q.wg.Add(1)
		go q.worker(i)
	}
}

func (q *Queue) Stop() {
	if q == nil {
		return
	}
	q.mu.Lock()
	if q.stopped {
		q.mu.Unlock()
		return
	}
	q.stopped = true
	q.cancel()
	close(q.tasks)
	q.mu.Unlock()
	q.wg.Wait()
	for task := range q.tasks {
		if err := fail_queued_task(task.ID, fmt.Errorf("任务队列已停止")); err != nil {
			logger.Error("更新任务失败状态失败: %v", err)
		}
	}
	logger.Info("异步任务队列已停止")
}

func (q *Queue) Submit(task *Task) error {
	if q == nil {
		if GlobalRedisQueue != nil {
			if taskExecutors[task.Action] == nil {
				return fmt.Errorf("未知的任务类型: %s", task.Action)
			}
			return GlobalRedisQueue.Submit(task)
		}
		return run_queued_task(task)
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.stopped {
		return fmt.Errorf("任务队列已停止")
	}
	select {
	case q.tasks <- task:
		logger.Info("任务已提交: %s - %s", task.ContainerName, task.Action)
		return nil
	default:
		return fmt.Errorf("任务队列已满")
	}
}

func (q *Queue) worker(id int) {
	defer q.wg.Done()
	logger.Info("Worker %d 已启动", id)
	for {
		select {
		case <-q.ctx.Done():
			return
		case task, ok := <-q.tasks:
			if !ok {
				return
			}
			if err := run_queued_task(task); err != nil {
				if status_err := fail_queued_task(task.ID, err); status_err != nil {
					err = errors.Join(err, status_err)
				}
				logger.Error("任务执行失败: %s - %s, 错误: %v", task.ContainerName, task.Action, err)
			}
		}
	}
}

func run_queued_task(task *Task) error {
	started := time.Now()
	result := db.DB.Model(&models.Task{}).Where("id = ? AND status = ?", task.ID, models.TaskQueued).
		Updates(map[string]interface{}{"status": models.TaskRunning, "started_at": started})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return fmt.Errorf("任务状态已变更")
	}
	ctx := context.Background()
	if cfg := core.GlobalConfig; cfg != nil && cfg.Task.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(cfg.Task.Timeout)*time.Second)
		defer cancel()
	}
	return run_task(ctx, task.ID, task.ContainerName, task.Action, started, task.Func)
}

func run_task(ctx context.Context, id uint, name, action string, started time.Time, fn TaskFunc) (task_err error) {
	logs := []string{
		fmt.Sprintf("[%s] 任务开始执行", started.Format("2006-01-02 15:04:05")),
		fmt.Sprintf("容器: %s, 操作: %s", name, action),
	}
	defer func() {
		if issue := recover(); issue != nil {
			task_err = fmt.Errorf("任务执行异常: %v", issue)
		}
		completed := time.Now()
		duration := completed.Sub(started).Milliseconds()
		logs = append(logs, fmt.Sprintf("[%s] 任务执行完成", completed.Format("2006-01-02 15:04:05")), fmt.Sprintf("耗时: %dms", duration))
		updates := map[string]interface{}{
			"status": models.TaskSuccess, "completed_at": completed, "duration": duration,
		}
		if task_err != nil {
			updates["status"] = models.TaskFailed
			updates["error_msg"] = task_err.Error()
			logs = append(logs, "执行失败: "+task_err.Error())
		} else {
			logs = append(logs, "执行成功")
		}
		updates["logs"] = strings.Join(logs, "\n")
		result := db.DB.Model(&models.Task{}).Where("id = ? AND status = ?", id, models.TaskRunning).Updates(updates)
		if result.Error != nil || result.RowsAffected != 1 {
			task_err = errors.Join(task_err, fmt.Errorf("记录任务执行结果失败: %v", result.Error))
		}
	}()
	if fn == nil {
		return fmt.Errorf("任务缺少处理器")
	}
	return fn(context.WithValue(ctx, taskIDKey{}, id))
}

func fail_queued_task(id uint, err error) error {
	return db.DB.Model(&models.Task{}).Where("id = ? AND status = ?", id, models.TaskQueued).
		Updates(map[string]interface{}{
			"status": models.TaskFailed, "error_msg": err.Error(), "completed_at": time.Now(),
		}).Error
}

func check_existing_task(name string) error {
	var count int64
	if err := db.DB.Model(&models.Task{}).
		Where("container_name = ? AND status IN ?", name, []string{models.TaskQueued, models.TaskRunning}).
		Count(&count).Error; err != nil {
		return err
	}
	if count > 0 {
		return fmt.Errorf("容器正在执行任务，请稍后再试")
	}
	return nil
}

func CreateTask(name, action, user_id string, params map[string]interface{}, fn TaskFunc) (*models.Task, error) {
	if action != "delete" {
		if err := check_existing_task(name); err != nil {
			return nil, err
		}
	}
	var params_json string
	if params != nil {
		data, err := json.Marshal(params)
		if err != nil {
			return nil, fmt.Errorf("序列化任务失败: %w", err)
		}
		params_json = string(data)
	}
	if handle := taskExecutors[action]; handle != nil {
		fn = func(ctx context.Context) error {
			return handle(ctx, name, params_json)
		}
	}
	task := &models.Task{
		ContainerName: name, Action: action, UserID: user_id, Type: "async",
		Status: models.TaskQueued, Params: params_json,
	}
	if err := db.DB.Create(task).Error; err != nil {
		return nil, err
	}
	queued_task := &Task{
		ID: task.ID, ContainerName: name, Action: action, UserID: user_id, Params: params, Func: fn,
	}
	if err := GlobalQueue.Submit(queued_task); err != nil {
		return nil, errors.Join(err, fail_queued_task(task.ID, err))
	}
	if GlobalQueue == nil && GlobalRedisQueue == nil {
		task.Status = models.TaskSuccess
	}
	return task, nil
}

func CreateSyncTask(name, action, user_id string, fn TaskFunc) error {
	if err := check_existing_task(name); err != nil {
		return err
	}
	started := time.Now()
	task := &models.Task{
		ContainerName: name, Action: action, UserID: user_id, Type: "sync",
		Status: models.TaskRunning, StartedAt: &started,
	}
	if err := db.DB.Create(task).Error; err != nil {
		return err
	}
	return run_task(context.Background(), task.ID, task.ContainerName, task.Action, started, fn)
}

func UpdateTaskResult(ctx context.Context, result string) {
	id, ok := ctx.Value(taskIDKey{}).(uint)
	if !ok || id == 0 {
		return
	}
	db.DB.Model(&models.Task{}).Where("id = ?", id).Update("result", result)
}
