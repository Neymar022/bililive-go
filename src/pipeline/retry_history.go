package pipeline

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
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
	merged := make([]StageResult, 0, len(results))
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
	for id, history := range compacted {
		if _, err = tx.Exec(`UPDATE pipeline_tasks SET stage_results_json=? WHERE id=?`, history, id); err != nil {
			return err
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

func (s *SQLiteStore) findRepeatedRetries() (map[int64]string, error) {
	rows, err := s.db.Query(`SELECT id, stage_results_json FROM pipeline_tasks WHERE stage_results_json LIKE ?`, `%"`+retryLaterPrefix+`%`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	compacted := map[int64]string{}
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
		merged := mergeRetryResults(results)
		if len(merged) == len(results) {
			continue
		}
		data, err := json.Marshal(merged)
		if err != nil {
			return nil, err
		}
		compacted[id] = string(data)
	}
	return compacted, rows.Err()
}
