package pipeline

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bililive-go/bililive-go/src/configs"
	"github.com/bililive-go/bililive-go/src/subtitle"
	"github.com/stretchr/testify/require"
)

type funcStage struct {
	name string
	run  func([]FileInfo) ([]FileInfo, error)
}

func (s funcStage) Name() string { return s.name }
func (s funcStage) Execute(_ *PipelineContext, input []FileInfo) ([]FileInfo, error) {
	return s.run(input)
}

func newPauseManager(t *testing.T, database string) (*Manager, *SQLiteStore) {
	t.Helper()
	previous := configs.GetCurrentConfig()
	cfg := configs.NewConfig()
	cfg.Subtitle.Enabled = true
	configs.SetCurrentConfig(cfg)
	store, err := NewSQLiteStore(database)
	require.NoError(t, err)
	manager := NewManager(context.Background(), store, &ManagerConfig{MaxConcurrent: 1, PollInterval: 10 * time.Millisecond}, nil)
	t.Cleanup(func() {
		manager.Close(context.Background())
		configs.SetCurrentConfig(previous)
		subtitle.ConfigureWorkerSubmissions(true)
	})
	return manager, store
}

// 停提期间，任务完成前置阶段后原地等待；恢复提交后无需人工重试即可继续。
func TestPausedSubmissionsParkTaskUntilResumed(t *testing.T) {
	manager, store := newPauseManager(t, filepath.Join(t.TempDir(), "pipeline.db"))
	var prefix, attempts atomic.Int32
	manager.RegisterStage("prefix", func(StageConfig) (Stage, error) {
		return funcStage{"prefix", func(in []FileInfo) ([]FileInfo, error) { prefix.Add(1); return in, nil }}, nil
	})
	manager.RegisterStage(StageNameSubtitleGenerate, func(StageConfig) (Stage, error) {
		return funcStage{StageNameSubtitleGenerate, func(in []FileInfo) ([]FileInfo, error) {
			attempts.Add(1)
			if err := subtitle.CheckWorkerSubmissions(); err != nil {
				return nil, NewRetryLaterError(err, time.Millisecond)
			}
			return in, nil
		}}, nil
	})
	require.NoError(t, manager.SetWorkerSubmissions(false))
	task := NewPipelineTask(RecordInfo{HostName: "主播"}, &PipelineConfig{Stages: []StageConfig{{Name: "disabled", Enabled: new(bool)}, {Name: "prefix"}, {Name: StageNameSubtitleGenerate}}}, []FileInfo{NewVideoFileInfo("/tmp/a.mp4")})
	require.NoError(t, store.CreateTask(context.Background(), task))
	require.NoError(t, manager.Start(context.Background()))

	require.Eventually(t, func() bool { return attempts.Load() > 0 }, 2*time.Second, 5*time.Millisecond)
	time.Sleep(200 * time.Millisecond)
	require.EqualValues(t, 1, attempts.Load(), "停提期间不得反复领取")
	parked, err := manager.GetTask(task.ID)
	require.NoError(t, err)
	require.Equal(t, PipelineStatusPending, parked.Status)
	require.Len(t, parked.StageResults, 1, "等待不是一次失败，不写入历史")
	require.Equal(t, "prefix", parked.StageResults[0].StageName)
	status, err := manager.WorkerSubmissionsStatus()
	require.NoError(t, err)
	require.Equal(t, 1, status["waiting_tasks"])

	require.NoError(t, manager.SetWorkerSubmissions(true))
	require.Eventually(t, func() bool {
		current, err := manager.GetTask(task.ID)
		return err == nil && current.Status == PipelineStatusCompleted
	}, 2*time.Second, 5*time.Millisecond)
	require.EqualValues(t, 1, prefix.Load())
}

// 相同原因的连续重试合并为一条，保留次数和首末时间；不同原因仍分别保留。
func TestRepeatedRetryLaterIsRecordedOnce(t *testing.T) {
	manager, store := newPauseManager(t, filepath.Join(t.TempDir(), "pipeline.db"))
	var attempts atomic.Int32
	manager.RegisterStage("flaky", func(StageConfig) (Stage, error) {
		return funcStage{"flaky", func(in []FileInfo) ([]FileInfo, error) {
			switch n := attempts.Add(1); {
			case n <= 3:
				return nil, NewRetryLaterError(errors.New("转写端离线"), time.Millisecond)
			case n == 4:
				return nil, NewRetryLaterError(errors.New("转写端繁忙"), time.Millisecond)
			}
			return in, nil
		}}, nil
	})
	task := NewPipelineTask(RecordInfo{}, &PipelineConfig{Stages: []StageConfig{{Name: "flaky"}}}, []FileInfo{NewVideoFileInfo("/tmp/a.mp4")})
	require.NoError(t, store.CreateTask(context.Background(), task))
	require.NoError(t, manager.Start(context.Background()))
	require.Eventually(t, func() bool {
		current, err := manager.GetTask(task.ID)
		return err == nil && current.Status == PipelineStatusCompleted
	}, 3*time.Second, 5*time.Millisecond)
	done, err := manager.GetTask(task.ID)
	require.NoError(t, err)
	require.Len(t, done.StageResults, 3)
	require.Equal(t, 3, done.StageResults[0].RepeatCount)
	require.NotNil(t, done.StageResults[0].FirstStartedAt)
	require.True(t, done.StageResults[0].FirstStartedAt.Before(done.StageResults[0].StartedAt))
	require.Contains(t, done.StageResults[1].ErrorMessage, "转写端繁忙")
	require.Zero(t, done.StageResults[1].RepeatCount)
	require.Equal(t, StageStatusCompleted, done.StageResults[2].Status)
}

// 一次调度不得把失败或等待任务的历史日志载入内存，否则 SQLite 会为排序溢写临时文件。
func TestSchedulingDoesNotLoadStageHistory(t *testing.T) {
	manager, store := newPauseManager(t, filepath.Join(t.TempDir(), "pipeline.db"))
	logs := strings.Repeat("x", 1<<20)
	future := time.Now().Add(time.Hour)
	for i := 0; i < 40; i++ {
		task := NewPipelineTask(RecordInfo{}, &PipelineConfig{Stages: []StageConfig{{Name: "other"}}}, nil)
		task.StageResults = []StageResult{{StageName: "other", Status: StageStatusFailed, Logs: logs}}
		task.Status = PipelineStatusFailed
		if i%2 == 0 {
			task.Status, task.NotBefore = PipelineStatusPending, &future
		}
		require.NoError(t, store.CreateTask(context.Background(), task))
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	manager.scheduleNextTasks()
	runtime.ReadMemStats(&after)
	require.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(5<<20))
}

// 精简调度查询不能在任务执行后丢掉既有历史。
func TestScheduledTaskKeepsEarlierHistory(t *testing.T) {
	manager, store := newPauseManager(t, filepath.Join(t.TempDir(), "pipeline.db"))
	manager.RegisterStage("ok", func(StageConfig) (Stage, error) {
		return funcStage{"ok", func(in []FileInfo) ([]FileInfo, error) { return in, nil }}, nil
	})
	task := NewPipelineTask(RecordInfo{}, &PipelineConfig{Stages: []StageConfig{{Name: "ok"}}}, nil)
	task.StageResults = []StageResult{{StageName: "earlier", Status: StageStatusCompleted, Logs: "既有日志"}}
	require.NoError(t, store.CreateTask(context.Background(), task))
	require.NoError(t, manager.Start(context.Background()))
	require.Eventually(t, func() bool {
		current, err := manager.GetTask(task.ID)
		return err == nil && current.Status == PipelineStatusCompleted
	}, 2*time.Second, 5*time.Millisecond)
	done, err := manager.GetTask(task.ID)
	require.NoError(t, err)
	require.Len(t, done.StageResults, 2)
	require.Equal(t, "既有日志", done.StageResults[0].Logs)
}

// 升级时先备份，再合并旧版本留下的重复记录；再次打开不重复处理。
func TestOpeningStoreCompactsLegacyRetryHistoryOnce(t *testing.T) {
	database := filepath.Join(t.TempDir(), "pipeline.db")
	store, err := NewSQLiteStore(database)
	require.NoError(t, err)
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	retry := func(i int) StageResult {
		at := start.Add(time.Duration(i) * 5 * time.Minute)
		end := at.Add(time.Second)
		return StageResult{StageName: StageNameSubtitleGenerate, StageIndex: 1, Status: StageStatusFailed, StartedAt: at, CompletedAt: &end, ErrorMessage: "retry later after 5m0s: worker_submissions_closed: 本地尚未提交"}
	}
	legacy := []StageResult{{StageName: "fix_flv", Status: StageStatusCompleted, StartedAt: start, Logs: "修复日志"}}
	for i := 1; i <= 100; i++ {
		legacy = append(legacy, retry(i))
	}
	failed := StageResult{StageName: "fix_flv", Status: StageStatusFailed, StartedAt: start, ErrorMessage: "真实失败"}
	task := NewPipelineTask(RecordInfo{}, &PipelineConfig{}, nil)
	task.Status, task.StageResults = PipelineStatusCancelled, legacy
	require.NoError(t, store.CreateTask(context.Background(), task))
	other := NewPipelineTask(RecordInfo{}, &PipelineConfig{}, nil)
	other.Status, other.StageResults = PipelineStatusFailed, []StageResult{failed, failed}
	require.NoError(t, store.CreateTask(context.Background(), other))
	require.NoError(t, store.Close())
	raw, err := sql.Open("sqlite", database)
	require.NoError(t, err)
	_, err = raw.Exec("PRAGMA user_version=0")
	require.NoError(t, err)
	require.NoError(t, raw.Close())

	for round := 0; round < 2; round++ {
		store, err = NewSQLiteStore(database)
		require.NoError(t, err)
		got, err := store.GetTask(context.Background(), task.ID)
		require.NoError(t, err)
		require.Len(t, got.StageResults, 2)
		require.Equal(t, "修复日志", got.StageResults[0].Logs)
		merged := got.StageResults[1]
		require.Equal(t, 100, merged.RepeatCount)
		require.True(t, merged.FirstStartedAt.Equal(start.Add(5*time.Minute)))
		require.True(t, merged.StartedAt.Equal(start.Add(500*time.Minute)))
		kept, err := store.GetTask(context.Background(), other.ID)
		require.NoError(t, err)
		require.Len(t, kept.StageResults, 2, "真实失败不合并")
		require.NoError(t, store.Close())
	}
	backups, err := filepath.Glob(database + ".before-retry-compaction.*.sqlite")
	require.NoError(t, err)
	require.Len(t, backups, 1)
	raw, err = sql.Open("sqlite", backups[0])
	require.NoError(t, err)
	defer raw.Close()
	var history string
	require.NoError(t, raw.QueryRow("SELECT stage_results_json FROM pipeline_tasks WHERE id=?", task.ID).Scan(&history))
	var original []StageResult
	require.NoError(t, json.Unmarshal([]byte(history), &original))
	require.Len(t, original, 101)
}

// 字幕阶段放在并行组里时，停提同样只尝试一次。
func TestPausedSubmissionsParkParallelSubtitleStage(t *testing.T) {
	manager, store := newPauseManager(t, filepath.Join(t.TempDir(), "pipeline.db"))
	var attempts atomic.Int32
	manager.RegisterStage(StageNameSubtitleGenerate, func(StageConfig) (Stage, error) {
		return funcStage{StageNameSubtitleGenerate, func(in []FileInfo) ([]FileInfo, error) {
			attempts.Add(1)
			if err := subtitle.CheckWorkerSubmissions(); err != nil {
				return nil, NewRetryLaterError(err, time.Hour)
			}
			return in, nil
		}}, nil
	})
	require.NoError(t, manager.SetWorkerSubmissions(false))
	task := NewPipelineTask(RecordInfo{}, &PipelineConfig{Stages: []StageConfig{{Parallel: []StageConfig{{Name: StageNameSubtitleGenerate}}}}}, []FileInfo{NewVideoFileInfo("/tmp/a.mp4")})
	require.NoError(t, store.CreateTask(context.Background(), task))
	require.NoError(t, manager.Start(context.Background()))
	require.Eventually(t, func() bool { return attempts.Load() > 0 }, 2*time.Second, 5*time.Millisecond)
	time.Sleep(200 * time.Millisecond)
	require.EqualValues(t, 1, attempts.Load())
	status, err := manager.WorkerSubmissionsStatus()
	require.NoError(t, err)
	require.Equal(t, 1, status["waiting_tasks"])
	require.NoError(t, manager.SetWorkerSubmissions(true))
	require.Eventually(t, func() bool {
		current, err := manager.GetTask(task.ID)
		return err == nil && current.Status == PipelineStatusCompleted
	}, 2*time.Second, 5*time.Millisecond)
}

// 等待时长每次不同但原因相同，仍是同一条历史。
func TestRetryHistoryIgnoresDelayDifferences(t *testing.T) {
	merged := mergeRetryResults([]StageResult{
		{StageName: "s", Status: StageStatusFailed, ErrorMessage: NewRetryLaterError(errors.New("等待同步"), 40*time.Second).Error()},
		{StageName: "s", Status: StageStatusFailed, ErrorMessage: NewRetryLaterError(errors.New("等待同步"), 25*time.Second).Error()},
	})
	require.Len(t, merged, 1)
	require.Equal(t, 2, merged[0].RepeatCount)
}

// 无法备份时保留原历史并继续启动，也不留下看似有效的备份。
func TestHistoryIsKeptWhenBackupFails(t *testing.T) {
	database := filepath.Join(t.TempDir(), "pipeline.db")
	store, err := NewSQLiteStore(database)
	require.NoError(t, err)
	retry := StageResult{StageName: "s", Status: StageStatusFailed, ErrorMessage: "retry later after 5m0s: 离线"}
	task := NewPipelineTask(RecordInfo{}, &PipelineConfig{}, nil)
	task.StageResults = []StageResult{retry, retry}
	require.NoError(t, store.CreateTask(context.Background(), task))
	_, err = store.db.Exec("PRAGMA user_version=0")
	require.NoError(t, err)
	require.NoError(t, store.Close())
	// 占用临时文件名，使备份无法写入。
	blocker := database + ".before-retry-compaction.partial"
	require.NoError(t, os.MkdirAll(filepath.Join(blocker, "occupied"), 0755))

	store, err = NewSQLiteStore(database)
	require.NoError(t, err)
	got, err := store.GetTask(context.Background(), task.ID)
	require.NoError(t, err)
	require.Len(t, got.StageResults, 2)
	require.NoError(t, store.Close())
	backups, err := filepath.Glob(database + ".before-retry-compaction.*.sqlite")
	require.NoError(t, err)
	require.Empty(t, backups)

	require.NoError(t, os.RemoveAll(blocker))
	store, err = NewSQLiteStore(database)
	require.NoError(t, err)
	defer store.Close()
	got, err = store.GetTask(context.Background(), task.ID)
	require.NoError(t, err)
	require.Len(t, got.StageResults, 1)
}
