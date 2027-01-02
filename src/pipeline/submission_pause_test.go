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
	"github.com/stretchr/testify/assert"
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
	task := NewPipelineTask(RecordInfo{}, &PipelineConfig{Stages: []StageConfig{{Name: "s"}}}, nil)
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
	manager := NewManager(context.Background(), store, nil, nil)
	manager.RegisterStage("s", func(StageConfig) (Stage, error) {
		return funcStage{"s", func([]FileInfo) ([]FileInfo, error) {
			return nil, NewRetryLaterError(errors.New("离线"), time.Hour)
		}}, nil
	})
	manager.scheduleNextTasks()
	manager.wg.Wait()
	manager.Close(context.Background())

	// 备份仍失败时再次开库，旧记录和新结果都应逐条存在。
	store, err = NewSQLiteStore(database)
	require.NoError(t, err)
	got, err = store.GetTask(context.Background(), task.ID)
	require.NoError(t, err)
	require.Len(t, got.StageResults, 3)
	require.Equal(t, task.StageResults, got.StageResults[:2])
	require.Contains(t, got.StageResults[2].ErrorMessage, "离线")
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
	require.Equal(t, 3, got.StageResults[0].RepeatCount)
	backups, err = filepath.Glob(database + ".before-retry-compaction.*.sqlite")
	require.NoError(t, err)
	require.Len(t, backups, 1)
	backup, err := sql.Open("sqlite", backups[0])
	require.NoError(t, err)
	defer backup.Close()
	var count int
	require.NoError(t, backup.QueryRow("SELECT json_array_length(stage_results_json) FROM pipeline_tasks WHERE id=?", task.ID).Scan(&count))
	require.Equal(t, 3, count)
}

// 正常执行只允许把本次重试并入末条，不能顺带整理更早的记录。
func TestExecutionOnlyMergesLastRetry(t *testing.T) {
	manager, store := newPauseManager(t, filepath.Join(t.TempDir(), "pipeline.db"))
	manager.RegisterStage("s", func(StageConfig) (Stage, error) {
		return funcStage{"s", func([]FileInfo) ([]FileInfo, error) {
			return nil, NewRetryLaterError(errors.New("离线"), time.Hour)
		}}, nil
	})
	task := NewPipelineTask(RecordInfo{}, &PipelineConfig{Stages: []StageConfig{{Name: "s"}}}, nil)
	retry := StageResult{StageName: "s", Status: StageStatusFailed, ErrorMessage: "retry later after 5m0s: 离线"}
	task.StageResults = []StageResult{retry, retry}
	require.NoError(t, store.CreateTask(manager.ctx, task))
	manager.scheduleNextTasks()
	manager.wg.Wait()
	got, err := manager.GetTask(task.ID)
	require.NoError(t, err)
	require.Len(t, got.StageResults, 2)
	require.Equal(t, retry, got.StageResults[0])
	require.Equal(t, 2, got.StageResults[1].RepeatCount)
}

func TestExplicitRetryKeepsUnmigratedHistory(t *testing.T) {
	database := filepath.Join(t.TempDir(), "pipeline.db")
	store, err := NewSQLiteStore(database)
	require.NoError(t, err)
	task := NewPipelineTask(RecordInfo{}, &PipelineConfig{Stages: []StageConfig{{Name: "s"}}}, nil)
	retry := StageResult{StageName: "s", Status: StageStatusFailed, ErrorMessage: "retry later after 5m0s: 离线"}
	task.Status, task.StageResults = PipelineStatusFailed, []StageResult{retry, retry}
	require.NoError(t, store.CreateTask(context.Background(), task))
	_, err = store.db.Exec("PRAGMA user_version=0")
	require.NoError(t, err)
	require.NoError(t, store.Close())
	require.NoError(t, os.MkdirAll(database+".before-retry-compaction.partial/occupied", 0755))
	manager, reopened := newPauseManager(t, database)
	saveRetryReceipt(t, reopened, task, "accepted")
	manager.RegisterStage("s", func(StageConfig) (Stage, error) {
		return funcStage{"s", func(in []FileInfo) ([]FileInfo, error) { return in, nil }}, nil
	})
	require.NoError(t, manager.RetryTask(task.ID))
	require.Eventually(t, func() bool {
		current, err := manager.GetTask(task.ID)
		return err == nil && current.Status == PipelineStatusCompleted
	}, 2*time.Second, 5*time.Millisecond)
	got, err := manager.GetTask(task.ID)
	require.NoError(t, err)
	require.Len(t, got.StageResults, 3)
	require.Equal(t, task.StageResults, got.StageResults[:2])
	require.Equal(t, "superseded", got.LibraryRecovery.CompletionRefs[0].State)
}

// 等待提交不创建截止时间，也不能把已有的时间来源改成稍后重试。
func TestSubmissionWaitLeavesDeadlineUntouched(t *testing.T) {
	for _, mode := range []string{"无记录", "已有时间约束", "已有稍后重试", "真正稍后重试"} {
		t.Run(mode, func(t *testing.T) {
			m, store := newPauseManager(t, filepath.Join(t.TempDir(), "pipeline.db"))
			task := NewPipelineTask(RecordInfo{}, &PipelineConfig{Stages: []StageConfig{{Name: StageNameSubtitleGenerate}}}, nil)
			if mode == "已有时间约束" || mode == "已有稍后重试" {
				due := time.Now().UTC().Add(-time.Hour)
				task.NotBefore = &due
			}
			require.NoError(t, store.CreateTask(m.ctx, task))
			if mode == "已有稍后重试" {
				tx, err := store.db.Begin()
				require.NoError(t, err)
				defer tx.Rollback()
				require.NoError(t, saveCompletionDeadlineTx(m.ctx, tx, task.ID, task.NotBefore, task.NotBefore, "retry_due", *task.NotBefore))
				require.NoError(t, tx.Commit())
			}
			before, err := m.completionRecord(task.ID)
			require.NoError(t, err)
			m.RegisterStage(StageNameSubtitleGenerate, func(StageConfig) (Stage, error) {
				return funcStage{StageNameSubtitleGenerate, func([]FileInfo) ([]FileInfo, error) {
					if mode == "真正稍后重试" {
						return nil, NewRetryLaterError(errors.New("离线"), time.Hour)
					}
					return nil, NewRetryLaterError(subtitle.CheckWorkerSubmissions(), time.Hour)
				}}, nil
			})
			require.NoError(t, m.SetWorkerSubmissions(mode == "真正稍后重试"))
			m.scheduleNextTasks()
			m.wg.Wait()
			got, err := store.GetTask(m.ctx, task.ID)
			require.NoError(t, err)
			require.Equal(t, PipelineStatusPending, got.Status)
			after, err := m.completionRecord(task.ID)
			require.NoError(t, err)
			if mode == "真正稍后重试" {
				require.NotNil(t, after.Deadline)
				require.NotNil(t, after.Deadline.RetryDue)
				require.True(t, after.Deadline.RetryDue.After(time.Now()))
				return
			}
			require.Equal(t, subtitle.ErrWorkerSubmissionsClosed.Error(), got.ErrorMessage)
			require.Equal(t, before, after)
			require.Equal(t, task.NotBefore, got.NotBefore)
		})
	}
}

func requestSubmissionStop(t *testing.T, m *Manager, mode string) <-chan error {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		if mode == "故障阻断" {
			m.BlockWorkerSubmissions()
			done <- nil
			return
		}
		done <- m.SetWorkerSubmissions(false)
	}()
	assert.Eventually(t, func() bool {
		return errors.Is(subtitle.CheckWorkerSubmissions(), subtitle.ErrWorkerSubmissionsClosed)
	}, time.Second, time.Millisecond, "解锁前就应拒绝新提交")
	return done
}

func TestWorkerSubmissionsCloseWhileDatabaseBusy(t *testing.T) {
	for _, mode := range []string{"人工停提", "故障阻断"} {
		for _, busy := range []string{"读取状态", "开启提交"} {
			t.Run(mode+"/"+busy, func(t *testing.T) {
				m, store := newPauseManager(t, filepath.Join(t.TempDir(), "pipeline.db"))
				require.NoError(t, m.SetWorkerSubmissions(true))
				store.db.SetMaxOpenConns(1)
				tx, err := store.db.Begin()
				require.NoError(t, err)
				defer tx.Rollback()
				_, err = tx.Exec("UPDATE pipeline_library_recoveries SET revision=revision")
				require.NoError(t, err)
				waits := store.db.Stats().WaitCount
				var snapshot map[string]any
				done := make(chan error, 1)
				go func() {
					if busy == "开启提交" {
						done <- m.SetWorkerSubmissions(true)
						return
					}
					var err error
					snapshot, err = m.WorkerSubmissionsStatus()
					done <- err
				}()
				require.Eventually(t, func() bool {
					return store.db.Stats().WaitCount > waits
				}, time.Second, time.Millisecond)

				closed := requestSubmissionStop(t, m, mode)
				require.NoError(t, tx.Rollback())
				require.NoError(t, <-done)
				require.NoError(t, <-closed)
				if busy == "读取状态" {
					require.Equal(t, true, snapshot["accepting"])
					require.NotContains(t, snapshot, "reason_code")
				}
				require.ErrorIs(t, subtitle.CheckWorkerSubmissions(), subtitle.ErrWorkerSubmissionsClosed)
				status, err := m.WorkerSubmissionsStatus()
				require.NoError(t, err)
				require.Equal(t, false, status["accepting"])
				require.Equal(t, mode == "故障阻断", status["configured_accepting"])
				if mode == "故障阻断" {
					require.Equal(t, "worker_submission_control_unavailable", status["reason_code"])
				} else {
					require.Equal(t, "worker_submissions_paused", status["reason_code"])
				}
			})
		}
	}
}

func TestWorkerSubmissionsStayClosedWhileEarlierOpenFinishes(t *testing.T) {
	for _, mode := range []string{"人工停提", "故障阻断"} {
		t.Run(mode, func(t *testing.T) {
			m, _ := newPauseManager(t, filepath.Join(t.TempDir(), "pipeline.db"))
			require.NoError(t, m.SetWorkerSubmissions(true))
			// 开启请求已经通过检查并持锁，关闭请求先挡住入场，在等这把锁。
			m.gateMu.Lock()
			done := requestSubmissionStop(t, m, mode)
			assert.NoError(t, m.setWorkerSubmissionsLocked(true))
			assert.ErrorIs(t, subtitle.CheckWorkerSubmissions(), subtitle.ErrWorkerSubmissionsClosed,
				"早先的开启写库成功后也不能短暂放行")
			m.gateMu.Unlock()
			require.NoError(t, <-done)
		})
	}
}

// 模拟关闭入场后、持久化前的窗口。读取必须等整次设置结束。
func TestWorkerSubmissionStatusWaitsForSetting(t *testing.T) {
	m, _ := newPauseManager(t, filepath.Join(t.TempDir(), "pipeline.db"))
	require.NoError(t, m.SetWorkerSubmissions(true))
	m.gateMu.Lock()
	subtitle.ConfigureWorkerSubmissions(false)
	result := make(chan map[string]any, 1)
	go func() {
		status, _ := m.WorkerSubmissionsStatus()
		result <- status
	}()
	select {
	case <-result:
		m.gateMu.Unlock()
		t.Fatal("不能读到设置只完成一半时的状态")
	case <-time.After(50 * time.Millisecond):
	}
	err := m.setWorkerSubmissionsLocked(false)
	m.gateMu.Unlock()
	require.NoError(t, err)
	select {
	case status := <-result:
		require.Equal(t, false, status["configured_accepting"])
		require.Equal(t, "worker_submissions_paused", status["reason_code"])
	case <-time.After(time.Second):
		t.Fatal("设置完成后仍无法读取状态")
	}
	require.NoError(t, m.restoreWorkerSubmissions())
}

func TestSubmissionWaitCountBeforeFirstPoll(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pipeline.db")
	m, store := newPauseManager(t, path)
	require.NoError(t, m.SetWorkerSubmissions(false))
	pipeline := &PipelineConfig{Stages: []StageConfig{{Name: StageNameSubtitleGenerate}}}
	m.RegisterStage(StageNameSubtitleGenerate, func(StageConfig) (Stage, error) {
		return funcStage{StageNameSubtitleGenerate, func([]FileInfo) ([]FileInfo, error) {
			return nil, NewRetryLaterError(subtitle.CheckWorkerSubmissions(), time.Hour)
		}}, nil
	})
	parked := NewPipelineTask(RecordInfo{}, pipeline, nil)
	require.NoError(t, store.CreateTask(m.ctx, parked))
	m.scheduleNextTasks()
	m.wg.Wait()
	message := subtitle.ErrWorkerSubmissionsClosed.Error()
	got, err := store.GetTask(m.ctx, parked.ID)
	require.NoError(t, err)
	require.Equal(t, message, got.ErrorMessage)

	add := func(info RecordInfo, reason string, due *time.Time) *PipelineTask {
		task := NewPipelineTask(info, pipeline, []FileInfo{NewVideoFileInfo("segment.mp4")})
		task.NotBefore, task.ErrorMessage = due, reason
		require.NoError(t, store.CreateTask(m.ctx, task))
		require.NoError(t, store.UpdateTask(m.ctx, task))
		return task
	}
	future := time.Now().UTC().Add(time.Hour)
	add(RecordInfo{}, message, &future)
	add(RecordInfo{}, "", nil)
	add(RecordInfo{}, "转写端离线", nil)
	require.NoError(t, store.OpenRecordingSession(m.ctx, "session", "room"))
	origin, err := store.BeginRecordingProducer(m.ctx, "room")
	require.NoError(t, err)
	sealing := add(RecordInfo{LiveSessionID: origin.SessionID, RecordingProducerID: origin.ProducerID}, message, nil)
	require.NoError(t, store.CompleteRecordingTaskMedia(m.ctx, origin.SessionID, sealing.ID, []SessionMediaSource{
		{InputPath: "segment.mp4", LibraryPath: "work.mp4", MetadataPath: "work.subtitle.json"},
	}))
	m.Close(context.Background())
	restarted, _ := newPauseManager(t, path)
	require.NoError(t, restarted.restoreWorkerSubmissions())
	status, err := restarted.WorkerSubmissionsStatus()
	require.NoError(t, err)
	require.Equal(t, 1, status["waiting_tasks"], "只统计真正因停提等待且已具备调度条件的任务")
}

func TestReclaimedTaskClearsPauseMessage(t *testing.T) {
	m, store := newPauseManager(t, filepath.Join(t.TempDir(), "pipeline.db"))
	task := NewPipelineTask(RecordInfo{}, &PipelineConfig{}, nil)
	require.NoError(t, store.CreateTask(m.ctx, task))
	task.ErrorMessage = subtitle.ErrWorkerSubmissionsClosed.Error()
	require.NoError(t, store.UpdateTask(m.ctx, task))
	m.scheduleNextTasks()
	m.wg.Wait()
	got, err := store.GetTask(m.ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, PipelineStatusCompleted, got.Status)
	require.Empty(t, got.ErrorMessage)
}

func TestSubmissionRestoreIndependentOfTaskData(t *testing.T) {
	m, store := newPauseManager(t, filepath.Join(t.TempDir(), "pipeline.db"))
	require.NoError(t, m.SetWorkerSubmissions(false))
	require.NoError(t, store.OpenRecordingSession(m.ctx, "session", "room"))
	task := NewPipelineTask(RecordInfo{}, &PipelineConfig{Stages: []StageConfig{{Name: StageNameSubtitleGenerate}}}, nil)
	require.NoError(t, store.CreateTask(m.ctx, task))
	_, err := store.db.Exec("UPDATE pipeline_tasks SET record_info_json='broken' WHERE id=?", task.ID)
	require.NoError(t, err)
	require.NoError(t, m.restoreWorkerSubmissions(), "恢复控制设置不应依赖任务统计")
	status, err := m.WorkerSubmissionsStatus()
	require.NoError(t, err)
	require.Equal(t, "worker_submissions_paused", status["reason_code"])
	require.Equal(t, 0, status["waiting_tasks"])
}

func TestSubmissionCountUsesPersistedReasonCode(t *testing.T) {
	m, store := newPauseManager(t, filepath.Join(t.TempDir(), "pipeline.db"))
	require.NoError(t, m.SetWorkerSubmissions(false))
	for _, message := range []string{"worker_submissions_closed: 旧版等待提示", "其他错误: worker_submissions_closed: 旧版等待提示"} {
		task := NewPipelineTask(RecordInfo{}, &PipelineConfig{Stages: []StageConfig{{Name: StageNameSubtitleGenerate}}}, nil)
		require.NoError(t, store.CreateTask(m.ctx, task))
		task.ErrorMessage = message
		require.NoError(t, store.UpdateTask(m.ctx, task))
	}
	status, err := m.WorkerSubmissionsStatus()
	require.NoError(t, err)
	require.Equal(t, 1, status["waiting_tasks"])
}
