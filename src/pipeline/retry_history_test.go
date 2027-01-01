package pipeline

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bililive-go/bililive-go/src/subtitle"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func legacyRetryStore(t *testing.T, count int) (*SQLiteStore, string, *PipelineTask) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "pipeline.db")
	store, err := NewSQLiteStore(path)
	require.NoError(t, err)
	t.Cleanup(func() { store.Close() })
	retry := StageResult{StageName: "s", Status: StageStatusFailed, ErrorMessage: "retry later after 5m0s: 离线"}
	task := NewPipelineTask(RecordInfo{}, &PipelineConfig{Stages: []StageConfig{{Name: "s"}}}, nil)
	task.StageResults = []StageResult{retry, retry}
	for i := 0; i < count; i++ {
		require.NoError(t, store.CreateTask(context.Background(), task))
	}
	_, err = store.db.Exec("PRAGMA user_version=0")
	require.NoError(t, err)
	return store, path, task
}

func TestRetryCompactionRollsBackChangedBatch(t *testing.T) {
	for name, trigger := range map[string]string{
		"历史变动": `AFTER UPDATE OF stage_results_json ON pipeline_tasks WHEN NEW.stage_results_json <> '[]'
			BEGIN UPDATE pipeline_tasks SET stage_results_json='[]' WHERE id<>NEW.id; END`,
		"更新被忽略": `BEFORE UPDATE OF stage_results_json ON pipeline_tasks WHEN OLD.id=2
			BEGIN SELECT RAISE(IGNORE); END`,
	} {
		t.Run(name, func(t *testing.T) {
			store, path, task := legacyRetryStore(t, 2)
			_, err := store.db.Exec("CREATE TRIGGER conflict " + trigger)
			require.NoError(t, err)
			require.Error(t, store.compactRetryHistory(path))
			var version int
			require.NoError(t, store.db.QueryRow("PRAGMA user_version").Scan(&version))
			require.Zero(t, version)
			for id := int64(1); id <= 2; id++ {
				current, err := store.GetTask(context.Background(), id)
				require.NoError(t, err)
				require.Equal(t, task.StageResults, current.StageResults)
			}
		})
	}
}

func saveRetryReceipt(t *testing.T, store *SQLiteStore, task *PipelineTask, state string) {
	t.Helper()
	record := &LibraryRecoveryRecord{
		OperationID: fmt.Sprintf("task-%d", task.ID), Kind: "task", TaskID: task.ID,
		CompletionRefs: []CompletionRef{{State: state, ExpectedTaskFields: cloneCompletionTask(task), Request: subtitle.WorkerCompletionRequest{Schema: 1}}},
	}
	require.NoError(t, store.saveLibraryRecovery(context.Background(), record))
}

func TestRetryMigrationKeepsUnfinishedReceiptHistory(t *testing.T) {
	for _, tc := range []struct {
		status PipelineStatus
		state  string
		keep   bool
	}{
		{PipelineStatusPending, "accepted", true},
		{PipelineStatusRunning, "queued_unsent", true},
		{PipelineStatusFailed, "registered", true},
		{PipelineStatusFailed, "superseded", false},
		{PipelineStatusCompleted, "accepted", false},
		{PipelineStatusCancelled, "registered", false},
	} {
		t.Run(string(tc.status)+"/"+tc.state, func(t *testing.T) {
			store, path, task := legacyRetryStore(t, 2)
			task.Status = tc.status
			require.NoError(t, store.UpdateTask(context.Background(), task))
			saveRetryReceipt(t, store, task, tc.state)
			require.NoError(t, store.Close())
			store, err := NewSQLiteStore(path)
			require.NoError(t, err)
			defer store.Close()
			got, err := store.GetTask(context.Background(), task.ID)
			require.NoError(t, err)
			if tc.keep {
				require.Equal(t, task.StageResults, got.StageResults)
			} else {
				require.Len(t, got.StageResults, 1)
			}
			other, err := store.GetTask(context.Background(), 1)
			require.NoError(t, err)
			require.Len(t, other.StageResults, 1)
		})
	}
}

func TestRetryExecutionPreservesAcceptedReceiptPrefix(t *testing.T) {
	m, store := newPauseManager(t, filepath.Join(t.TempDir(), "pipeline.db"))
	task := NewPipelineTask(RecordInfo{}, &PipelineConfig{Stages: []StageConfig{{Name: "s"}}}, nil)
	task.StageResults = []StageResult{{StageName: "s", Status: StageStatusFailed, ErrorMessage: "retry later after 5m0s: 离线"}}
	require.NoError(t, store.CreateTask(m.ctx, task))
	saveRetryReceipt(t, store, task, "accepted")
	m.RegisterStage("s", func(StageConfig) (Stage, error) {
		return funcStage{"s", func([]FileInfo) ([]FileInfo, error) {
			return nil, NewRetryLaterError(errors.New("离线"), time.Nanosecond)
		}}, nil
	})
	for i := 0; i < 2; i++ {
		m.scheduleNextTasks()
		m.wg.Wait()
	}
	got, err := m.GetTask(task.ID)
	require.NoError(t, err)
	require.Len(t, got.StageResults, 2)
	require.Equal(t, got.LibraryRecovery.CompletionRefs[0].ExpectedTaskFields.StageResults, got.StageResults[:1], "旧版本要求逐条匹配历史前缀")
	require.Equal(t, 2, got.StageResults[1].RepeatCount)
}

// 模拟正式备份已写完、历史迁移尚未提交就退出，重启时不能依赖临时文件。
func TestRetryCompactionReusesOnlyMatchingBackup(t *testing.T) {
	for _, mode := range []string{"中断后重开", "空间不足", "含统计表", "重复行已变", "历史已变", "控制设置已变", "备份损坏", "备份带未合并日志"} {
		t.Run(mode, func(t *testing.T) {
			store, path, task := legacyRetryStore(t, 1)
			if mode == "含统计表" {
				_, err := store.db.Exec("ANALYZE")
				require.NoError(t, err)
			}
			if mode == "重复行已变" {
				_, err := store.db.Exec(`CREATE TABLE extra (value TEXT); INSERT INTO extra VALUES ('相同')`)
				require.NoError(t, err)
			}
			require.NoError(t, store.backupBeforeCompaction(path))
			pattern := path + ".before-retry-compaction.*.sqlite"
			files, err := filepath.Glob(pattern)
			require.NoError(t, err)
			require.Len(t, files, 1)
			old := files[0]
			want := 2
			switch mode {
			case "中断后重开", "空间不足", "含统计表":
				want = 1
				if mode == "空间不足" {
					require.NoError(t, os.MkdirAll(path+".before-retry-compaction.partial/occupied", 0755))
				}
			case "重复行已变":
				_, err := store.db.Exec(`INSERT INTO extra VALUES ('相同')`)
				require.NoError(t, err)
			case "历史已变":
				task.StageResults = append(task.StageResults, task.StageResults[0])
				require.NoError(t, store.UpdateTask(context.Background(), task))
			case "控制设置已变":
				require.NoError(t, store.saveLibraryRecovery(context.Background(), &LibraryRecoveryRecord{
					OperationID: "worker-submissions", Kind: "control", WorkerSubmissionsAccepting: new(bool),
				}))
			case "备份带未合并日志":
				backup, err := sql.Open("sqlite", old)
				require.NoError(t, err)
				defer backup.Close()
				_, err = backup.Exec("PRAGMA journal_mode=WAL; UPDATE pipeline_tasks SET progress=50")
				require.NoError(t, err)
			case "备份损坏":
				require.NoError(t, os.Truncate(old, 100))
			}
			require.NoError(t, store.Close())
			before, err := os.ReadFile(old)
			require.NoError(t, err)
			store, err = NewSQLiteStore(path)
			require.NoError(t, err)
			defer store.Close()
			got, err := store.GetTask(context.Background(), task.ID)
			require.NoError(t, err)
			require.Len(t, got.StageResults, 1)
			require.Equal(t, len(task.StageResults), got.StageResults[0].RepeatCount)
			files, err = filepath.Glob(pattern)
			require.NoError(t, err)
			require.Len(t, files, want)
			after, err := os.ReadFile(old)
			require.NoError(t, err)
			require.Equal(t, before, after, "不改写用户备份")
			backup, err := sql.Open("sqlite", files[len(files)-1])
			require.NoError(t, err)
			defer backup.Close()
			var count int
			require.NoError(t, backup.QueryRow("SELECT json_array_length(stage_results_json) FROM pipeline_tasks").Scan(&count))
			require.Equal(t, len(task.StageResults), count)
			if mode == "控制设置已变" {
				require.NoError(t, backup.QueryRow("SELECT count(*) FROM pipeline_library_recoveries").Scan(&count))
				require.Equal(t, 1, count)
			}
		})
	}
}

// 迁移失败后既要保留旧版未知字段，也要防止本次运行新增的重试无限增长。
func TestUnmigratedRawPrefixAndNewRetryTail(t *testing.T) {
	store, path, task := legacyRetryStore(t, 1)
	const entry = `{"stage_name":"s","status":"failed","error_message":"retry later after 5m0s: 离线","legacy_id":9007199254740993}`
	_, err := store.db.Exec("UPDATE pipeline_tasks SET stage_results_json=?", "["+entry+","+entry+"]")
	require.NoError(t, err)
	require.NoError(t, store.Close())
	require.NoError(t, os.MkdirAll(path+".before-retry-compaction.partial/occupied", 0755))
	m, store := newPauseManager(t, path)
	m.RegisterStage("s", func(StageConfig) (Stage, error) {
		return funcStage{"s", func([]FileInfo) ([]FileInfo, error) {
			return nil, NewRetryLaterError(errors.New("离线"), time.Nanosecond)
		}}, nil
	})
	for i := 0; i < 2; i++ {
		m.scheduleNextTasks()
		m.wg.Wait()
	}
	var raw string
	require.NoError(t, store.db.QueryRow("SELECT stage_results_json FROM pipeline_tasks WHERE id=?", task.ID).Scan(&raw))
	var history []json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(raw), &history))
	assert.Equal(t, entry, string(history[0]))
	assert.Equal(t, entry, string(history[1]))
	assert.Len(t, history, 3)
	got, err := store.GetTask(m.ctx, task.ID)
	require.NoError(t, err)
	assert.Equal(t, 2, got.StageResults[2].RepeatCount)
}
