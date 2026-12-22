package servers

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bililive-go/bililive-go/src/pipeline"
	"github.com/gorilla/mux"
	"github.com/stretchr/testify/require"
)

func TestPipelinePageAndLegacyContracts(t *testing.T) {
	for _, memory := range []bool{false, true} {
		t.Run(map[bool]string{true: "Memory", false: "SQLite"}[memory], func(t *testing.T) {
			ctx := context.Background()
			var store pipeline.Store = pipeline.NewMemoryStore()
			if !memory {
				db, err := pipeline.NewSQLiteStore(filepath.Join(t.TempDir(), "pipeline.db"))
				require.NoError(t, err)
				store = db
			}
			manager := pipeline.NewManager(ctx, store, nil, nil)
			t.Cleanup(func() { manager.Close(ctx) })
			router := mux.NewRouter()
			RegisterPipelineHandlers(router.PathPrefix("/api").Subrouter(), manager)
			get := func(path string, code int) string {
				w := httptest.NewRecorder()
				router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/pipeline/tasks"+path, nil))
				require.Equal(t, code, w.Code)
				return w.Body.String()
			}
			var page struct {
				Tasks []struct {
					ID     int64
					Room   string   `json:"room_name"`
					Stages []string `json:"stage_names"`
				}
				Total int
				Stats pipeline.ManagerStats
			}
			readPage := func(params string) {
				raw := get("/page"+params, 200)
				require.NotContains(t, raw, "hidden")
				require.NotContains(t, raw, "stage_results")
				require.NoError(t, json.Unmarshal([]byte(raw), &page))
				require.NotNil(t, page.Tasks)
			}
			readPage("")
			require.Empty(t, page.Tasks)
			off := false
			for _, state := range []pipeline.PipelineStatus{"failed", "completed", "failed", "running"} {
				task := pipeline.NewPipelineTask(pipeline.RecordInfo{RoomName: "测试房间"}, &pipeline.PipelineConfig{Stages: []pipeline.StageConfig{
					{Name: "skip", Enabled: &off}, {Name: "fix_flv", Options: map[string]any{"value": "hidden-option"}},
				}}, []pipeline.FileInfo{{Path: "hidden-source"}})
				task.Status = state
				task.CreatedAt = time.Unix(1234567890, 0)
				task.StageResults = []pipeline.StageResult{{Logs: strings.Repeat("hidden-log", 1024)}}
				require.NoError(t, store.CreateTask(ctx, task))
			}
			readPage("?limit=2")
			require.Equal(t, 4, page.Total)
			require.Equal(t, 0, page.Stats.RunningCount)
			require.Equal(t, 2, page.Stats.FailedCount)
			require.Len(t, page.Tasks, 2)
			require.EqualValues(t, 4, page.Tasks[0].ID)
			require.EqualValues(t, 3, page.Tasks[1].ID)
			require.Equal(t, "测试房间", page.Tasks[0].Room)
			require.Equal(t, []string{"fix_flv"}, page.Tasks[0].Stages)
			readPage("?status=failed&offset=1&limit=1")
			require.Equal(t, 2, page.Total)
			require.Len(t, page.Tasks, 1)
			require.EqualValues(t, 1, page.Tasks[0].ID)
			require.Equal(t, 1, page.Stats.CompletedCount)
			readPage("?status=running")
			require.Equal(t, 1, page.Total)
			readPage("?offset=42")
			require.Equal(t, 4, page.Total)
			require.Empty(t, page.Tasks)
			for _, p := range []string{"?offset=-1", "?limit=0", "?limit=101", "?limit=x", "?offset=x"} {
				get("/page"+p, 400)
			}
			require.Contains(t, get("", 200), "hidden-log")
			require.Contains(t, get("/1", 200), "hidden-log")
			require.JSONEq(t, `{"max_concurrent":3,"running_count":0,"pending_count":0,"completed_count":1,"failed_count":2,"cancelled_count":0}`, get("/stats", 200))
		})
	}
}

func TestPipelineSSEOptInKeepsLegacyPayload(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(sseHandler))
	defer server.Close()
	for _, path := range []string{"", "?pipeline=id"} {
		t.Run(path, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, "GET", server.URL+path, nil)
			require.NoError(t, err)
			resp, err := server.Client().Do(req)
			require.NoError(t, err)
			defer resp.Body.Close()
			lines := bufio.NewScanner(resp.Body)
			lines.Buffer(nil, 256*1024)
			for lines.Scan() && lines.Text() != "" {
			}
			require.NoError(t, lines.Err())
			task := pipeline.NewPipelineTask(pipeline.RecordInfo{LiveID: "room"}, &pipeline.PipelineConfig{}, nil)
			task.ID = 42
			task.StageResults = []pipeline.StageResult{{Logs: strings.Repeat("x", 65536)}}
			GetSSEHub().BroadcastPipelineTaskUpdate(task)
			require.True(t, lines.Scan())
			require.Equal(t, "event: pipeline_task_update", lines.Text())
			require.True(t, lines.Scan())
			payload := strings.TrimPrefix(lines.Text(), "data: ")
			t.Logf("任务通知 JSON 长度 %d B", len(payload))
			if path == "" {
				require.Contains(t, payload, task.StageResults[0].Logs)
				require.Contains(t, payload, "stage_results")
			} else {
				require.JSONEq(t, `{"type":"pipeline_task_update","room_id":"room","data":{"id":42}}`, payload)
			}
		})
	}
}
