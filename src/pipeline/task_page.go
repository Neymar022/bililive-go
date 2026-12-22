package pipeline

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sort"
	"time"
)

// TaskSummary 只含列表可见字段。日志、文件和阶段选项留在详情接口。
type TaskSummary struct {
	ID           int64          `json:"id"`
	Status       PipelineStatus `json:"status"`
	RoomName     string         `json:"room_name"`
	Platform     string         `json:"platform"`
	StageNames   []string       `json:"stage_names"`
	CurrentStage int            `json:"current_stage"`
	Progress     int            `json:"progress"`
	StartedAt    *time.Time     `json:"started_at,omitempty"`
	CompletedAt  *time.Time     `json:"completed_at,omitempty"`
}

type TaskPage struct {
	Tasks []TaskSummary `json:"tasks"`
	Total int           `json:"total"`
	Stats *ManagerStats `json:"stats"`
}

func taskSummary(t *PipelineTask) TaskSummary {
	row := TaskSummary{
		ID: t.ID, Status: t.Status, RoomName: t.RecordInfo.RoomName, Platform: t.RecordInfo.Platform,
		CurrentStage: t.CurrentStage, Progress: t.Progress, StartedAt: t.StartedAt, CompletedAt: t.CompletedAt,
		StageNames: []string{},
	}
	if t.PipelineConfig != nil {
		for _, stage := range t.PipelineConfig.Stages {
			if stage.IsEnabled() {
				row.StageNames = append(row.StageNames, stage.Name)
			}
		}
	}
	return row
}

var ErrInvalidTaskPage = errors.New("分页参数无效")
var errTaskSummaryScan = errors.New("任务摘要字段无法读取")

// TaskPage 分页总数按持久化状态计算，卡片中的运行数仍由调度器提供。
func (m *Manager) TaskPage(ctx context.Context, status PipelineStatus, limit, offset int) (*TaskPage, error) {
	if offset < 0 || limit < 1 || limit > 100 {
		return nil, ErrInvalidTaskPage
	}
	page := &TaskPage{Tasks: []TaskSummary{}}
	var counts map[PipelineStatus]int
	if s, ok := m.store.(*SQLiteStore); ok {
		var err error
		counts, page.Tasks, err = s.taskPage(ctx, status, limit, offset)
		if err != nil && !errors.Is(err, errTaskSummaryScan) {
			return nil, err
		}
	}
	if counts == nil {
		// 非 SQLite 存储或异常旧数据走原列表的扫描规则，保证坏行不会阻断整页。
		page.Tasks = []TaskSummary{}
		tasks, err := m.store.ListTasks(ctx, TaskFilter{})
		if err != nil {
			return nil, err
		}
		counts = make(map[PipelineStatus]int)
		var matches []*PipelineTask
		for _, task := range tasks {
			counts[task.Status]++
			if status == "" || task.Status == status {
				matches = append(matches, task)
			}
		}
		sort.Slice(matches, func(i, j int) bool {
			if matches[i].CreatedAt.Equal(matches[j].CreatedAt) {
				return matches[i].ID > matches[j].ID
			}
			return matches[i].CreatedAt.After(matches[j].CreatedAt)
		})
		for i := offset; i < len(matches) && len(page.Tasks) < limit; i++ {
			page.Tasks = append(page.Tasks, taskSummary(matches[i]))
		}
	}
	page.Stats = m.statsFromCounts(counts)
	for key, n := range counts {
		if status == "" || key == status {
			page.Total += n
		}
	}
	return page, nil
}

func (s *SQLiteStore) taskPage(ctx context.Context, status PipelineStatus, limit, offset int) (map[PipelineStatus]int, []TaskSummary, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()
	counts, err := readTaskCounts(ctx, tx)
	if err != nil {
		return nil, nil, err
	}
	// 只投影列表字段；同一创建时间按 ID 倒序，避免翻页时行漂移。
	query := `SELECT id,status,record_info_json,pipeline_config_json,current_stage,progress,started_at,completed_at
        FROM pipeline_tasks WHERE ` + taskListRow
	var args []any
	if status != "" {
		query += " AND status = ?"
		args = append(args, status)
	}
	query += " ORDER BY created_at DESC, id DESC LIMIT ? OFFSET ?"
	rows, err := tx.QueryContext(ctx, query, append(args, limit, offset)...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	items := make([]TaskSummary, 0, limit)
	for rows.Next() {
		var t PipelineTask
		var info, config []byte
		if err = rows.Scan(&t.ID, &t.Status, &info, &config, &t.CurrentStage, &t.Progress, &t.StartedAt, &t.CompletedAt); err != nil {
			return nil, nil, errTaskSummaryScan
		}
		// 与完整列表一致，单个 JSON 字段解析失败时保留其余可读信息。
		_ = json.Unmarshal(info, &t.RecordInfo)
		_ = json.Unmarshal(config, &t.PipelineConfig)
		items = append(items, taskSummary(&t))
	}
	return counts, items, rows.Err()
}
