package pipeline

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"time"

	"github.com/sirupsen/logrus"
)

// retryHistoryVersion 写入 PRAGMA user_version，标记旧的重复重试记录已合并。
const retryHistoryVersion = 1

func isRetryLaterResult(r StageResult) bool {
	return r.Status == StageStatusFailed && strings.HasPrefix(r.ErrorMessage, retryLaterPrefix)
}

// retryCause 去掉等待时长，只保留重试原因。
func retryCause(message string) string {
	if _, cause, found := strings.Cut(message, ": "); found {
		return cause
	}
	return message
}

// mergeRetryResults 合并连续且原因相同的“稍后重试”。真实的失败和成功记录保持原样。
func mergeRetryResults(results []StageResult) []StageResult {
	return appendRetryResults(make([]StageResult, 0, len(results)), results)
}

// appendRetryResults 仅用新结果与末条比较，运行时不重新合并历史前缀。
func appendRetryResults(merged, results []StageResult) []StageResult {
	for _, next := range results {
		if len(merged) == 0 || !isRetryLaterResult(next) {
			merged = append(merged, next)
			continue
		}
		last := merged[len(merged)-1]
		if !isRetryLaterResult(last) || last.StageName != next.StageName || last.StageIndex != next.StageIndex ||
			retryCause(last.ErrorMessage) != retryCause(next.ErrorMessage) || !equalJSON(last.InputFiles, next.InputFiles) {
			merged = append(merged, next)
			continue
		}
		first := last.StartedAt
		if last.FirstStartedAt != nil {
			first = *last.FirstStartedAt
		}
		next.FirstStartedAt = &first
		next.RepeatCount = max(last.RepeatCount, 1) + max(next.RepeatCount, 1)
		merged[len(merged)-1] = next
	}
	return merged
}

// withoutRetryResults 用于归属比对：重试记录会被合并，不能当作任务身份的一部分。
func withoutRetryResults(results []StageResult) []StageResult {
	kept := make([]StageResult, 0, len(results))
	for _, r := range results {
		if !isRetryLaterResult(r) {
			kept = append(kept, r)
		}
	}
	return kept
}

// 旧版本逐条校验回执登记时的历史前缀。迁移传 0，跳过所有仍持有回执的未结束任务；
// 运行时传末条序号（从 1 起），只合并所有回执前缀之后的重试。坏记录保守跳过。
const retryHistoryWritable = `(status IN ('completed', 'cancelled') OR NOT EXISTS (
	SELECT 1 FROM pipeline_library_recoveries AS r
	WHERE r.operation_id = 'task-' || pipeline_tasks.id
	AND CASE WHEN json_valid(r.record_json) THEN EXISTS (
		SELECT 1 FROM json_each(r.record_json, '$.completion_refs') AS ref
		WHERE json_extract(ref.value, '$.state') IS NOT 'superseded'
		AND COALESCE(json_array_length(ref.value, '$.expected_task_fields.stage_results'), ?) >= ?
	) ELSE 1 END
))`

func (s *SQLiteStore) canMergeLastRetry(id int64, length int) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if prefix, known := s.unmigratedHistory[id]; s.unmigratedHistory != nil && (!known || length <= prefix) {
		return false
	}
	var writable bool
	err := s.db.QueryRow(`SELECT `+retryHistoryWritable+` FROM pipeline_tasks WHERE id=?`, length, length, id).Scan(&writable)
	return err == nil && writable
}

// prepareTaskUpdate 供普通保存和领取后保存共用。迁移失败时原样保留旧条目，
// 避免进度更新或显式重试把旧版未知字段、大整数等转成当前结构后再写回。
func (s *SQLiteStore) prepareTaskUpdate(ctx context.Context, tx *sql.Tx, task *PipelineTask) (*PipelineTask, []byte, error) {
	var raw []byte
	current, err := scanTaskWithHistory(tx.QueryRowContext(ctx, taskCompletionSelect, task.ID), &raw)
	if err != nil {
		return nil, nil, err
	}
	prefix, known := s.unmigratedHistory[task.ID]
	if s.unmigratedHistory != nil && !known {
		prefix = len(current.StageResults)
	}
	if prefix == 0 {
		data, err := json.Marshal(task.StageResults)
		return current, data, err
	}
	if len(task.StageResults) < prefix || len(current.StageResults) < prefix {
		return nil, nil, fmt.Errorf("任务 %d 的未迁移历史不完整", task.ID)
	}
	if len(task.StageResults) == prefix && len(current.StageResults) == prefix {
		return current, raw, nil
	}
	var entries []json.RawMessage
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil, nil, err
	}
	entries = entries[:prefix]
	for _, result := range task.StageResults[prefix:] {
		data, err := json.Marshal(result)
		if err != nil {
			return nil, nil, err
		}
		entries = append(entries, data)
	}
	data, err := json.Marshal(entries)
	return current, data, err
}

// compactRetryHistory 首次升级时合并旧版本逐次追加的重试记录。合并不可逆，因此先做在线备份。
func (s *SQLiteStore) compactRetryHistory(dbPath string) error {
	var version int
	if err := s.db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil || version >= retryHistoryVersion {
		return err
	}
	compacted, err := s.findRepeatedRetries()
	if err != nil {
		return err
	}
	if len(compacted) > 0 {
		if err = s.backupBeforeCompaction(dbPath); err != nil {
			return fmt.Errorf("合并前备份失败: %w", err)
		}
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, change := range compacted {
		// 备份期间可能已有其他写入。在同一事务内逐条核对前像、合并并更新。
		var raw []byte
		if err := tx.QueryRow(`SELECT stage_results_json FROM pipeline_tasks WHERE id=?`, change.id).Scan(&raw); err != nil {
			return err
		}
		if sha256.Sum256(raw) != change.digest {
			return fmt.Errorf("任务 %d 的历史已变化，取消本次合并", change.id)
		}
		var results []StageResult
		if err := json.Unmarshal(raw, &results); err != nil {
			return err
		}
		data, err := json.Marshal(mergeRetryResults(results))
		if err != nil {
			return err
		}
		result, err := tx.Exec(`UPDATE pipeline_tasks SET stage_results_json=? WHERE id=? AND `+retryHistoryWritable, string(data), change.id, 0, 0)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return fmt.Errorf("任务 %d 未能更新，取消本次合并", change.id)
		}
	}
	if _, err = tx.Exec(fmt.Sprintf(`PRAGMA user_version=%d`, retryHistoryVersion)); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	if len(compacted) > 0 {
		logrus.WithField("tasks", len(compacted)).Info("已备份数据库并合并重复的重试记录")
	}
	return nil
}

// backupBeforeCompaction 写完整后才改为正式名称，避免残缺文件被当作有效备份或逐次累积。
func (s *SQLiteStore) backupBeforeCompaction(dbPath string) error {
	// 改名后、事务提交前中断时，优先复用最近一次仍与当前数据库相符的备份。
	entries, err := os.ReadDir(filepath.Dir(dbPath))
	if err != nil {
		return err
	}
	for i := len(entries) - 1; i >= 0; i-- {
		name := entries[i].Name()
		if entries[i].Type().IsRegular() && strings.HasPrefix(name, filepath.Base(dbPath)+".before-retry-compaction.") &&
			strings.HasSuffix(name, ".sqlite") && matchingRetryBackup(dbPath, filepath.Join(filepath.Dir(dbPath), name)) {
			return nil
		}
	}
	partial := dbPath + ".before-retry-compaction.partial"
	discard := func() {
		_ = os.Remove(partial)
		_ = os.Remove(partial + "-journal")
	}
	discard()
	if _, err := s.db.Exec(`VACUUM INTO ?`, partial); err != nil {
		discard()
		return err
	}
	return os.Rename(partial, fmt.Sprintf("%s.before-retry-compaction.%d.sqlite", dbPath, time.Now().UnixNano()))
}

// 在开始写事务前完成只读比对并释放游标。VACUUM 会重新排列页面和 sqlite_schema 中的对象。
func matchingRetryBackup(dbPath, backupPath string) bool {
	// 只认独立、完整的备份。只读模式不能忽略用户后续写入的日志。
	for _, suffix := range []string{"-wal", "-journal"} {
		info, err := os.Lstat(backupPath + suffix)
		if !os.IsNotExist(err) && (err != nil || info.Size() != 0) {
			return false
		}
	}
	path, err := filepath.Abs(backupPath)
	if err != nil {
		return false
	}
	uri := url.URL{Scheme: "file", Path: filepath.ToSlash(path), RawQuery: "mode=ro&immutable=1"}
	db, err := sql.Open("sqlite", uri.String())
	if err != nil {
		return false
	}
	defer db.Close()
	tx, err := db.Begin()
	if err != nil {
		return false
	}
	defer tx.Rollback()
	var check string
	if tx.QueryRow("PRAGMA integrity_check").Scan(&check) != nil || check != "ok" {
		return false
	}
	if _, err := tx.Exec("ATTACH DATABASE ? AS live", dbPath); err != nil {
		return false
	}
	var version, current int
	if tx.QueryRow("PRAGMA user_version").Scan(&version) != nil || tx.QueryRow("PRAGMA live.user_version").Scan(&current) != nil || version != current {
		return false
	}
	if !sameRetryBackupRows(tx, "type, name, tbl_name, sql", "sqlite_schema", "type, name, tbl_name, sql") {
		return false
	}
	// 普通表按未被同名列遮蔽的行号排序。WITHOUT ROWID 表按主键的实际索引顺序扫描。
	// 一元 + 保留 SQLite 原值，避免驱动把不同的 TIMESTAMP 文本解析成同一时间。
	rows, err := tx.Query(`
		SELECT printf('"%w"', t.name),
			(SELECT group_concat(printf('+"%w"', name), ',') FROM pragma_table_xinfo(t.name, 'live')),
			coalesce(
				(SELECT group_concat(printf('"%w" COLLATE "%w" %s', name, coll, iif("desc", 'DESC', 'ASC')), ',')
				 FROM pragma_index_xinfo(t.name, 'live') WHERE key),
				(SELECT alias FROM (SELECT 'rowid' AS alias UNION ALL SELECT '_rowid_' UNION ALL SELECT 'oid')
				 WHERE alias NOT IN (SELECT lower(name) FROM pragma_table_xinfo(t.name, 'live')) LIMIT 1))
		FROM live.sqlite_schema AS t WHERE type='table'`)
	if err != nil {
		return false
	}
	defer rows.Close()
	for rows.Next() {
		var table, columns, order string
		if rows.Scan(&table, &columns, &order) != nil || !sameRetryBackupRows(tx, columns, table, order) {
			return false
		}
	}
	return rows.Err() == nil
}

// 同一只读快照内同步推进两个游标，逐行比较存储类型和值，重复行也必须一一对应。
func sameRetryBackupRows(tx *sql.Tx, columns, table, order string) bool {
	query := func(schema string) (*sql.Rows, error) {
		return tx.Query("SELECT " + columns + " FROM " + schema + "." + table + " ORDER BY " + order)
	}
	backup, err := query("main")
	if err != nil {
		return false
	}
	defer backup.Close()
	live, err := query("live")
	if err != nil {
		return false
	}
	defer live.Close()
	names, err := backup.Columns()
	if err != nil {
		return false
	}
	backupRow, liveRow := make([]any, len(names)), make([]any, len(names))
	for i := range names {
		backupRow[i], liveRow[i] = new(any), new(any)
	}
	for backup.Next() {
		if !live.Next() || backup.Scan(backupRow...) != nil || live.Scan(liveRow...) != nil || !reflect.DeepEqual(backupRow, liveRow) {
			return false
		}
	}
	return backup.Err() == nil && !live.Next() && live.Err() == nil
}

type retryHistoryChange struct {
	id     int64
	digest [sha256.Size]byte
}

func (s *SQLiteStore) findRepeatedRetries() ([]retryHistoryChange, error) {
	rows, err := s.db.Query(`SELECT id, stage_results_json FROM pipeline_tasks WHERE stage_results_json LIKE ? AND `+retryHistoryWritable, `%"`+retryLaterPrefix+`%`, 0, 0)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var compacted []retryHistoryChange
	for rows.Next() {
		var id int64
		var raw sql.RawBytes
		if err = rows.Scan(&id, &raw); err != nil {
			return nil, err
		}
		var results []StageResult
		if json.Unmarshal(raw, &results) != nil {
			continue // 保留无法解析的旧数据
		}
		if len(mergeRetryResults(results)) < len(results) {
			compacted = append(compacted, retryHistoryChange{id: id, digest: sha256.Sum256(raw)})
		}
	}
	return compacted, rows.Err()
}
