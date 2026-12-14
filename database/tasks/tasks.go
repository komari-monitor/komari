package tasks

import (
	"context"
	"sync"
	"time"

	"github.com/komari-monitor/komari/database/dbcore"
	"github.com/komari-monitor/komari/database/models"
)

var (
	taskWaitersMu sync.Mutex
	taskWaiters   = make(map[string]map[uint64]chan struct{})
	taskWaiterSeq uint64
)

// RegisterTaskWaiter subscribes to SaveTaskResult notifications for taskId.
// Callers must invoke the returned cancel function when finished.
func RegisterTaskWaiter(taskId string) (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	taskWaitersMu.Lock()
	taskWaiterSeq++
	id := taskWaiterSeq
	if taskWaiters[taskId] == nil {
		taskWaiters[taskId] = make(map[uint64]chan struct{})
	}
	taskWaiters[taskId][id] = ch
	taskWaitersMu.Unlock()

	cancel := func() {
		taskWaitersMu.Lock()
		if group := taskWaiters[taskId]; group != nil {
			delete(group, id)
			if len(group) == 0 {
				delete(taskWaiters, taskId)
			}
		}
		taskWaitersMu.Unlock()
	}
	return ch, cancel
}

func notifyTaskWaiters(taskId string) {
	taskWaitersMu.Lock()
	group := taskWaiters[taskId]
	channels := make([]chan struct{}, 0, len(group))
	for _, ch := range group {
		channels = append(channels, ch)
	}
	taskWaitersMu.Unlock()
	for _, ch := range channels {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

func CreateTask(taskId string, clients []string, command string) error {
	db := dbcore.GetDBInstance()
	task := models.Task{
		TaskId:  taskId,
		Clients: models.StringArray(clients),
		Command: command,
	}
	if err := db.Create(&task).Error; err != nil {
		return err
	}
	var taskResults []models.TaskResult
	for _, client := range clients {
		taskResults = append(taskResults, models.TaskResult{
			TaskId:     taskId,
			Client:     client,
			Result:     "",
			ExitCode:   nil,
			FinishedAt: nil,
			CreatedAt:  time.Now().UTC(),
		})
	}
	if len(taskResults) == 0 {
		return nil
	}
	return db.Create(&taskResults).Error
}
func GetTaskByTaskId(taskId string) (*models.Task, error) {
	var task models.Task
	if err := dbcore.GetDBInstance().Where("task_id = ?", taskId).First(&task).Error; err != nil {
		return nil, err
	}
	return &task, nil
}
func GetTasksByClientId(clientId string) ([]models.Task, error) {
	var tasks []models.Task
	if err := dbcore.GetDBInstance().Where("clients LIKE ?", "%"+clientId+"%").Find(&tasks).Error; err != nil {
		return nil, err
	}
	return tasks, nil
}

func GetSpecificTaskResult(taskId, clientId string) (*models.TaskResult, error) {
	var result models.TaskResult
	if err := dbcore.GetDBInstance().Where("task_id = ? AND client = ?", taskId, clientId).First(&result).Error; err != nil {
		return nil, err
	}
	return &result, nil
}

func GetAllTasks() ([]models.Task, error) {
	var tasks []models.Task
	if err := dbcore.GetDBInstance().Find(&tasks).Error; err != nil {
		return nil, err
	}
	return tasks, nil
}

func GetTaskResultsByTaskId(taskId string) ([]models.TaskResult, error) {
	var results []models.TaskResult
	if err := dbcore.GetDBInstance().Where("task_id = ?", taskId).Find(&results).Error; err != nil {
		return nil, err
	}
	return results, nil
}
func SaveTaskResult(taskId, clientId, result string, exitCode int, timestamp time.Time) error {
	err := dbcore.GetDBInstance().
		Model(&models.TaskResult{}).
		Where("task_id = ? AND client = ?", taskId, clientId).
		Updates(map[string]interface{}{
			"result":      result,
			"exit_code":   exitCode,
			"finished_at": timestamp.UTC(),
		}).Error
	if err == nil {
		notifyTaskWaiters(taskId)
	}
	return err
}

// WaitForTask blocks until all expectedClients finish, timeout elapses, or ctx cancels.
// The caller should pass the channel obtained from RegisterTaskWaiter before dispatching.
func WaitForTask(ctx context.Context, taskId string, expectedClients []string, notifyCh <-chan struct{}, timeout time.Duration) ([]models.TaskResult, bool, error) {
	expected := make(map[string]struct{}, len(expectedClients))
	for _, id := range expectedClients {
		if id != "" {
			expected[id] = struct{}{}
		}
	}

	isComplete := func(results []models.TaskResult) bool {
		if len(expected) == 0 {
			return true
		}
		doneCount := 0
		seen := make(map[string]struct{}, len(expected))
		for _, r := range results {
			if _, ok := expected[r.Client]; !ok {
				continue
			}
			if _, dup := seen[r.Client]; dup {
				continue
			}
			if r.FinishedAt != nil {
				seen[r.Client] = struct{}{}
				doneCount++
			}
		}
		return doneCount == len(expected)
	}

	results, err := GetTaskResultsByTaskId(taskId)
	if err != nil {
		return nil, false, err
	}
	if isComplete(results) || timeout <= 0 {
		return results, isComplete(results), nil
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	// Also poll sparingly as a safety net in case an update occurred out-of-band.
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			results, _ = GetTaskResultsByTaskId(taskId)
			return results, isComplete(results), nil
		case <-timer.C:
			results, _ = GetTaskResultsByTaskId(taskId)
			return results, isComplete(results), nil
		case <-notifyCh:
		case <-ticker.C:
		}
		results, err = GetTaskResultsByTaskId(taskId)
		if err != nil {
			return nil, false, err
		}
		if isComplete(results) {
			return results, true, nil
		}
	}
}

func ClearTaskResultsByTimeBefore(before time.Time) error {
	return dbcore.GetDBInstance().Where("created_at < ?", before.UTC()).Delete(&models.TaskResult{}).Error
}
