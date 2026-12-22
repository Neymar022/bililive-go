package pipeline

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func statsManager(t testing.TB, memory bool) (*Manager, Store) {
	t.Helper()
	var store Store
	if memory {
		store = NewMemoryStore()
	} else {
		db, err := NewSQLiteStore(filepath.Join(t.TempDir(), "pipeline.db"))
		require.NoError(t, err)
		store = db
	}
	manager := NewManager(context.Background(), store, &ManagerConfig{MaxConcurrent: 7}, nil)
	t.Cleanup(func() { manager.Close(context.Background()) })
	return manager, store
}

func TestTaskStatsKeepRuntimeAndScheduledCounts(t *testing.T) {
	for _, memory := range []bool{false, true} {
		t.Run(map[bool]string{false: "SQLite", true: "Memory"}[memory], func(t *testing.T) {
			m, store := statsManager(t, memory)
			ctx := context.Background()
			stats, err := m.GetStats()
			require.NoError(t, err)
			require.Equal(t, ManagerStats{MaxConcurrent: 7}, *stats)
			for _, status := range []PipelineStatus{PipelineStatusPending, PipelineStatusCompleted, PipelineStatusFailed, PipelineStatusCancelled, PipelineStatusRunning, "unknown"} {
				task := NewPipelineTask(RecordInfo{}, &PipelineConfig{}, nil)
				task.Status = status
				if status == PipelineStatusPending {
					future := time.Now().Add(24 * time.Hour)
					task.NotBefore = &future
				}
				require.NoError(t, store.CreateTask(ctx, task))
			}
			stats, err = m.GetStats()
			require.NoError(t, err)
			require.Equal(t, ManagerStats{MaxConcurrent: 7, PendingCount: 1, CompletedCount: 1, FailedCount: 1, CancelledCount: 1}, *stats)
			_, err = m.ClearCompletedTasks()
			require.NoError(t, err)
			stats, err = m.GetStats()
			require.NoError(t, err)
			require.Equal(t, 0, stats.CompletedCount)
		})
	}
}

func seedStatsTasks(t testing.TB, store Store, n, size int) {
	t.Helper()
	log := strings.Repeat("x", size)
	for i := 0; i < n; i++ {
		task := NewPipelineTask(RecordInfo{HostName: "测试频道"}, &PipelineConfig{}, nil)
		task.Status = []PipelineStatus{PipelineStatusCompleted, PipelineStatusCancelled, PipelineStatusPending, PipelineStatusFailed}[i%4]
		task.StageResults = []StageResult{{StageName: "convert_mp4", Status: StageStatusCompleted, Logs: log}}
		require.NoError(t, store.CreateTask(context.Background(), task))
	}
}

func TestTaskStatsAllocationsDoNotScaleWithHistory(t *testing.T) {
	m, store := statsManager(t, false)
	measure := func() float64 {
		return testing.AllocsPerRun(3, func() {
			if _, err := m.GetStats(); err != nil {
				t.Fatal(err)
			}
		})
	}
	seedStatsTasks(t, store, 4, 128)
	small := measure()
	seedStatsTasks(t, store, 128, 4096)
	// 允许驱动内部的固定开销，防止重新按历史行分配并解码任务。
	require.Less(t, measure(), small*2+100)
}

func TestTaskStatsSkipIncompleteRowsLikeList(t *testing.T) {
	m, store := statsManager(t, false)
	ctx := context.Background()
	seedStatsTasks(t, store, 4, 128)
	// 旧表允许空列。完整列表扫描失败的行不计入卡片；非空但无效的 JSON 仍会显示。
	db := store.(*SQLiteStore).db
	_, err := db.Exec("INSERT INTO pipeline_tasks (status) VALUES ('completed')")
	require.NoError(t, err)
	_, err = db.Exec("UPDATE pipeline_tasks SET stage_results_json = 'broken' WHERE status = 'failed'")
	require.NoError(t, err)
	tasks, err := m.ListTasks(TaskFilter{})
	require.NoError(t, err)
	require.Len(t, tasks, 4)
	stats, err := m.GetStats()
	require.NoError(t, err)
	require.Equal(t, 1, stats.CompletedCount)
	require.Equal(t, 1, stats.FailedCount)
	require.NoError(t, store.DeleteTask(ctx, 4))
	stats, err = m.GetStats()
	require.NoError(t, err)
	require.Zero(t, stats.FailedCount)
}

func BenchmarkGetStats(b *testing.B) {
	for _, size := range []int{128, 65536} {
		b.Run(map[int]string{128: "128B", 65536: "64KiB"}[size], func(b *testing.B) {
			m, store := statsManager(b, false)
			seedStatsTasks(b, store, 256, size)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				stats, err := m.GetStats()
				if err != nil || stats.CompletedCount != 64 || stats.FailedCount != 64 || stats.PendingCount != 64 || stats.CancelledCount != 64 {
					b.Fatalf("统计不匹配 %+v %v", stats, err)
				}
			}
		})
	}
}

func TestTaskPageUsesSingleSnapshot(t *testing.T) {
	m, store := statsManager(t, false)
	ctx := context.Background()
	task := NewPipelineTask(RecordInfo{}, &PipelineConfig{}, nil)
	require.NoError(t, store.CreateTask(ctx, task))
	done := make(chan error, 1)
	go func() {
		for i := 0; i < 40; i++ {
			task.Status = []PipelineStatus{PipelineStatusFailed, PipelineStatusCompleted}[i%2]
			if err := store.UpdateTask(ctx, task); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	for i := 0; i < 80; i++ {
		page, err := m.TaskPage(ctx, PipelineStatusFailed, 20, 0)
		require.NoError(t, err)
		require.Equal(t, page.Total, page.Stats.FailedCount)
		require.Len(t, page.Tasks, page.Total)
	}
	require.NoError(t, <-done)
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	_, err := m.TaskPage(cancelled, "", 20, 0)
	require.ErrorIs(t, err, context.Canceled)
}

func TestTaskStatsAndPageSkipUnreadableScalars(t *testing.T) {
	m, store := statsManager(t, false)
	ctx := context.Background()
	seedStatsTasks(t, store, 12, 16)
	db := store.(*SQLiteStore).db
	for i, field := range []string{"progress", "can_retry", "total_stages", "current_stage", "created_at", "started_at", "completed_at", "not_before"} {
		_, err := db.Exec("UPDATE pipeline_tasks SET "+field+" = 'broken' WHERE id = ?", i+1)
		require.NoError(t, err)
	}
	tasks, err := m.ListTasks(TaskFilter{})
	require.NoError(t, err)
	require.Len(t, tasks, 4)
	stats, err := m.GetStats()
	require.NoError(t, err)
	require.Equal(t, ManagerStats{MaxConcurrent: 7, PendingCount: 1, CompletedCount: 1, FailedCount: 1, CancelledCount: 1}, *stats)
	page, err := m.TaskPage(ctx, "", 20, 0)
	require.NoError(t, err)
	require.Equal(t, len(tasks), page.Total)
	require.Len(t, page.Tasks, len(tasks))
	for _, row := range page.Tasks {
		_, err := m.GetTask(row.ID)
		require.NoError(t, err)
	}
}

func TestTaskDatesMatchLegacyScanner(t *testing.T) {
	m, store := statsManager(t, false)
	ctx := context.Background()
	seedStatsTasks(t, store, 12, 128)
	db := store.(*SQLiteStore).db
	for i, value := range []any{
		"2026-12-21 12:00:00broken", "2026-12-21T12:00:00.123456789Z",
		"2026-12-21T12:00:00+08:00", "2026-12-21 12:00:00",
		"2026-12-21", "2026-12-21 12:00:00.123 +0800 CST m=+0.1",
		time.Now(), "12:00:00",
		"2026-12-21 12:00:00 broken +0800 CST", "2026-02-30 12:00:00",
		time.Date(2026, 12, 21, 12, 0, 0, 0, time.FixedZone("+08", 8*3600)),
		"2026-12-21 12:00:00 +0800 +08",
	} {
		_, err := db.Exec("UPDATE pipeline_tasks SET started_at=? WHERE id=?", value, i+1)
		require.NoError(t, err)
	}
	tasks, err := m.ListTasks(TaskFilter{})
	require.NoError(t, err)
	require.Len(t, tasks, 8)
	stats, err := m.GetStats()
	require.NoError(t, err)
	require.Equal(t, 1, stats.CompletedCount)
	require.Equal(t, 2, stats.FailedCount)
	require.Equal(t, 3, stats.PendingCount)
	require.Equal(t, 2, stats.CancelledCount)
	page, err := m.TaskPage(ctx, "", 20, 0)
	require.NoError(t, err)
	require.Equal(t, len(tasks), page.Total)
	require.Len(t, page.Tasks, len(tasks))
}
