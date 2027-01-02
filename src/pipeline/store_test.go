package pipeline

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSQLiteStoreMigratesOldSchemaWithNotBefore(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "pipeline.db")
	db, err := sql.Open("sqlite", dbPath)
	require.NoError(t, err)
	_, err = db.Exec(`
		CREATE TABLE pipeline_tasks (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			status TEXT NOT NULL DEFAULT 'pending',
			record_info_json TEXT,
			pipeline_config_json TEXT,
			initial_files_json TEXT,
			current_files_json TEXT,
			current_stage INTEGER DEFAULT 0,
			total_stages INTEGER DEFAULT 0,
			stage_results_json TEXT,
			progress INTEGER DEFAULT 0,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			started_at TIMESTAMP,
			completed_at TIMESTAMP,
			error_message TEXT,
			can_retry INTEGER DEFAULT 1
		)
	`)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	store, err := NewSQLiteStore(dbPath)
	require.NoError(t, err)
	defer store.Close()

	future := time.Now().Add(time.Hour)
	task := NewPipelineTask(RecordInfo{HostName: "migrated"}, &PipelineConfig{Stages: []StageConfig{{Name: "passthrough"}}}, []FileInfo{NewVideoFileInfo("/tmp/video.mp4")})
	task.NotBefore = &future
	require.NoError(t, store.CreateTask(context.Background(), task))

	stored, err := store.GetTask(context.Background(), task.ID)
	require.NoError(t, err)
	require.NotNil(t, stored.NotBefore)
	assert.WithinDuration(t, future, *stored.NotBefore, time.Second)
}

func TestSQLiteStorePendingTasksHonorsNotBefore(t *testing.T) {
	store, err := NewSQLiteStore(filepath.Join(t.TempDir(), "pipeline.db"))
	require.NoError(t, err)
	defer store.Close()

	ctx := context.Background()
	now := time.Now()

	dueTask := NewPipelineTask(RecordInfo{HostName: "due"}, &PipelineConfig{Stages: []StageConfig{{Name: "passthrough"}}}, []FileInfo{NewVideoFileInfo("/tmp/due.mp4")})
	pendingTask := NewPipelineTask(RecordInfo{HostName: "future"}, &PipelineConfig{Stages: []StageConfig{{Name: "passthrough"}}}, []FileInfo{NewVideoFileInfo("/tmp/future.mp4")})
	future := now.Add(time.Hour)
	pendingTask.NotBefore = &future

	require.NoError(t, store.CreateTask(ctx, dueTask))
	require.NoError(t, store.CreateTask(ctx, pendingTask))

	tasks, err := store.GetPendingTasks(ctx, 10)
	require.NoError(t, err)
	require.Len(t, tasks, 1)
	assert.Equal(t, dueTask.ID, tasks[0].ID)

	past := now.Add(-time.Minute)
	pendingTask.NotBefore = &past
	require.NoError(t, store.UpdateTask(ctx, pendingTask))

	tasks, err = store.GetPendingTasks(ctx, 10)
	require.NoError(t, err)
	require.Len(t, tasks, 2)
	assert.Equal(t, dueTask.ID, tasks[0].ID)
	assert.Equal(t, pendingTask.ID, tasks[1].ID)
}

func TestSQLiteStorePreservesRecordInfoLiveSessionID(t *testing.T) {
	store, err := NewSQLiteStore(filepath.Join(t.TempDir(), "pipeline.db"))
	require.NoError(t, err)
	defer store.Close()

	ctx := context.Background()
	task := NewPipelineTask(
		RecordInfo{
			HostName:      "建筑师 linkai",
			RoomName:      "设计师还在加班画图吗？进来看看！",
			LiveSessionID: "session-20260601-linkai",
		},
		&PipelineConfig{Stages: []StageConfig{{Name: "passthrough"}}},
		[]FileInfo{NewVideoFileInfo("/tmp/linkai.mp4")},
	)

	require.NoError(t, store.CreateTask(ctx, task))

	stored, err := store.GetTask(ctx, task.ID)
	require.NoError(t, err)
	assert.Equal(t, "session-20260601-linkai", stored.RecordInfo.LiveSessionID)
}

func TestNullHistoryCanBeReadClaimedAndSaved(t *testing.T) {
	m, store := newPauseManager(t, filepath.Join(t.TempDir(), "pipeline.db"))
	task := NewPipelineTask(RecordInfo{}, &PipelineConfig{}, nil)
	require.NoError(t, store.CreateTask(m.ctx, task))
	_, err := store.db.Exec("UPDATE pipeline_tasks SET stage_results_json=NULL WHERE id=?", task.ID)
	require.NoError(t, err)
	list, err := store.ListTasks(m.ctx, TaskFilter{})
	require.NoError(t, err)
	assert.Len(t, list, 1)
	page, err := m.TaskPage(m.ctx, "", 10, 0)
	require.NoError(t, err)
	assert.Equal(t, 1, page.Total)
	_, err = store.GetTask(m.ctx, task.ID)
	assert.NoError(t, err)
	require.NoError(t, store.ClaimTask(m.ctx, task, time.Now()))
	require.Empty(t, task.StageResults)
	task.MarkCompleted()
	require.NoError(t, store.saveClaimedTask(m.ctx, task, *task.StartedAt))
	got, err := store.GetTask(m.ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, PipelineStatusCompleted, got.Status)
}

func TestInvalidPendingRecordInfoWarnsOnceAtStartup(t *testing.T) {
	m, store := newPauseManager(t, filepath.Join(t.TempDir(), "pipeline.db"))
	_, err := store.db.Exec(`INSERT INTO pipeline_tasks (status, record_info_json) VALUES
		('pending', 'broken'), ('pending', ''), ('pending', NULL),
		('running', ' '), ('completed', 'broken')`)
	require.NoError(t, err)
	good := NewPipelineTask(RecordInfo{}, &PipelineConfig{}, nil)
	require.NoError(t, store.CreateTask(m.ctx, good))
	previous := logrus.StandardLogger().ReplaceHooks(make(logrus.LevelHooks))
	defer logrus.StandardLogger().ReplaceHooks(previous)
	hook := logtest.NewGlobal()
	require.NoError(t, m.Start(context.Background()))
	for i := 0; i < 3; i++ {
		m.scheduleNextTasks()
	}
	require.Eventually(t, func() bool {
		task, err := store.GetTask(m.ctx, good.ID)
		return err == nil && task.Status == PipelineStatusCompleted
	}, time.Second, time.Millisecond)

	warnings := map[int64]int{}
	for _, entry := range hook.AllEntries() {
		if id, ok := entry.Data["task_id"].(int64); ok && entry.Level == logrus.WarnLevel {
			warnings[id]++
		}
	}
	require.Equal(t, map[int64]int{1: 1, 2: 1, 3: 1, 4: 1}, warnings)
}

func TestInvalidHistoryRefusesClaimOnceWithoutBlockingQueue(t *testing.T) {
	m, store := newPauseManager(t, filepath.Join(t.TempDir(), "pipeline.db"))
	bad := NewPipelineTask(RecordInfo{}, &PipelineConfig{}, nil)
	good := NewPipelineTask(RecordInfo{}, &PipelineConfig{}, nil)
	require.NoError(t, store.CreateTask(m.ctx, bad))
	require.NoError(t, store.CreateTask(m.ctx, good))
	const broken = `[{"stage_index":"坏数据"}]`
	_, err := store.db.Exec("UPDATE pipeline_tasks SET stage_results_json=? WHERE id=?", broken, bad.ID)
	require.NoError(t, err)
	previous := logrus.StandardLogger().ReplaceHooks(make(logrus.LevelHooks))
	defer logrus.StandardLogger().ReplaceHooks(previous)
	hook := logtest.NewGlobal()
	for i := 0; i < 3; i++ {
		m.scheduleNextTasks()
		m.wg.Wait()
	}
	var raw, status string
	require.NoError(t, store.db.QueryRow("SELECT stage_results_json,status FROM pipeline_tasks WHERE id=?", bad.ID).Scan(&raw, &status))
	assert.Equal(t, broken, raw)
	assert.Equal(t, "pending", status)
	valid, err := store.GetTask(m.ctx, good.ID)
	require.NoError(t, err)
	assert.Equal(t, PipelineStatusCompleted, valid.Status)
	warnings := 0
	for _, entry := range hook.AllEntries() {
		if entry.Data["task_id"] == bad.ID && entry.Level <= logrus.WarnLevel {
			warnings++
		}
	}
	assert.Equal(t, 1, warnings)
	_, err = store.db.Exec("UPDATE pipeline_tasks SET stage_results_json='[]' WHERE id=?", bad.ID)
	require.NoError(t, err)
	require.NoError(t, store.ClaimTask(m.ctx, bad, time.Now()), "修复数据后可以重新领取")
}
