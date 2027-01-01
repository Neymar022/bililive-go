//go:build darwin || linux

package pipeline_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/bililive-go/bililive-go/src/pipeline"
	"github.com/bililive-go/bililive-go/src/servers"
	"github.com/stretchr/testify/require"
)

func TestWorkerPrivateControlRoot(t *testing.T) {
	f := newCompletionFixture(t, 1)
	root, err := os.MkdirTemp("/tmp", "bgr-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	root, err = filepath.EvalSymlinks(root)
	require.NoError(t, err)
	media := filepath.Join(root, "media")
	require.NoError(t, os.Mkdir(media, 0700))
	require.NoError(t, os.Chmod(media, 0777))
	private := filepath.Join(root, "run")
	require.NoError(t, os.Mkdir(private, 0755))
	const key = "BILILIVE_WORKER_CONTROL_ROOT"
	require.NoError(t, f.manager.SetWorkerSubmissions(false))
	t.Setenv(key, private)
	ctl, err := servers.StartConfiguredWorkerSubmissionControl(media, f.manager)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ctl.Close(context.Background()) })
	socket := filepath.Join(private, "worker-submissions", "control.sock")
	info, err := os.Lstat(socket)
	require.NoError(t, err)
	require.NotZero(t, info.Mode()&os.ModeSocket)
	require.Equal(t, os.FileMode(0600), info.Mode().Perm())
	require.NoDirExists(t, filepath.Join(media, "worker-submissions"))
	client := &http.Client{Timeout: time.Second, Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}}
	defer client.CloseIdleConnections()
	response, err := client.Get("http://unix/api/pipeline/worker-submissions")
	require.NoError(t, err)
	defer response.Body.Close()
	require.Equal(t, http.StatusOK, response.StatusCode)
	var status map[string]any
	require.NoError(t, json.NewDecoder(response.Body).Decode(&status))
	require.Equal(t, false, status["accepting"])
	require.Equal(t, false, status["configured_accepting"])
	link := filepath.Join(root, "link")
	require.NoError(t, os.Symlink(root, link))
	for _, unsafe := range []string{"", "relative", media, link, private + "/..", filepath.Join(root, "missing")} {
		t.Setenv(key, unsafe)
		extra, err := servers.StartConfiguredWorkerSubmissionControl(root, f.manager)
		if extra != nil {
			_ = extra.Close(context.Background())
		}
		require.Error(t, err, "非法覆盖路径不能回落到默认路径")
	}
}

// 显式指定根目录的调用方不应受到宿主进程环境的影响。
func TestWorkerControlExplicitRootIgnoresEnvironment(t *testing.T) {
	f := newCompletionFixture(t, 1)
	root, err := os.MkdirTemp("/tmp", "bge-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	root, err = filepath.EvalSymlinks(root)
	require.NoError(t, err)
	override := filepath.Join(root, "other")
	require.NoError(t, os.Mkdir(override, 0700))
	t.Setenv("BILILIVE_WORKER_CONTROL_ROOT", override)
	ctl, err := servers.StartWorkerSubmissionControl(root, f.manager)
	require.NoError(t, err)
	defer ctl.Close(context.Background())
	require.FileExists(t, filepath.Join(root, "worker-submissions", "control.sock"))
	require.NoDirExists(t, filepath.Join(override, "worker-submissions"))
}

// 容器重启会保留可写层中的旧套接字，但文件系统设备号可能改变，标记也可能因崩溃缺失。
func TestWorkerControlRecoversOwnStaleSocketAfterRestart(t *testing.T) {
	for name, marker := range map[string]string{
		"device_changed": `{"schema":1,"kind":"worker_submissions","uid":0,"device":85,"inode":177998837}`,
		"marker_missing": "",
	} {
		t.Run(name, func(t *testing.T) {
			f := newCompletionFixture(t, 1)
			root, err := os.MkdirTemp("/tmp", "bgd-")
			require.NoError(t, err)
			t.Cleanup(func() { _ = os.RemoveAll(root) })
			root, err = filepath.EvalSymlinks(root)
			require.NoError(t, err)
			directory := filepath.Join(root, "worker-submissions")
			require.NoError(t, os.Mkdir(directory, 0700))
			socket := filepath.Join(directory, "control.sock")
			stale, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
			require.NoError(t, err)
			stale.SetUnlinkOnClose(false)
			require.NoError(t, os.Chmod(socket, 0600))
			require.NoError(t, stale.Close())
			if marker != "" {
				require.NoError(t, os.WriteFile(filepath.Join(directory, ".socket-owner.json"), []byte(marker), 0600))
			}
			ctl, err := servers.StartWorkerSubmissionControl(root, f.manager)
			require.NoError(t, err)
			defer ctl.Close(context.Background())
			connection, err := net.DialTimeout("unix", socket, time.Second)
			require.NoError(t, err)
			require.NoError(t, connection.Close())
		})
	}
}

// 故障阻断只影响本次运行，不能改写操作者保存的停提设置。
func TestWorkerControlFaultDoesNotOverwriteOperatorSetting(t *testing.T) {
	for _, configured := range []bool{true, false} {
		t.Run(strconv.FormatBool(configured), func(t *testing.T) {
			f := newCompletionFixture(t, 1)
			require.NoError(t, f.manager.SetWorkerSubmissions(configured))
			f.manager.BlockWorkerSubmissions()
			require.NoError(t, f.manager.Start(f.ctx))
			status, err := f.manager.WorkerSubmissionsStatus()
			require.NoError(t, err)
			require.Equal(t, configured, status["configured_accepting"])
			require.Equal(t, false, status["accepting"])
			require.Equal(t, "worker_submission_control_unavailable", status["reason_code"])
			require.Error(t, f.manager.SetWorkerSubmissions(true))
			require.Zero(t, f.posts.Load())
			f.manager.Close(f.ctx)

			store, err := pipeline.NewSQLiteStore(f.database)
			require.NoError(t, err)
			restarted := pipeline.NewManager(f.ctx, store, nil, nil)
			defer restarted.Close(f.ctx)
			require.NoError(t, restarted.Start(f.ctx))
			status, err = restarted.WorkerSubmissionsStatus()
			require.NoError(t, err)
			require.Equal(t, configured, status["accepting"])
			if !configured {
				require.Equal(t, "worker_submissions_paused", status["reason_code"])
			}
		})
	}
}

// 回执登记后，任务的重试记录可能继续合并；已完成的结果仍须能被领取。
func TestReceiptAcceptedAfterRetryHistoryIsMerged(t *testing.T) {
	f := newCompletionFixture(t, 1)
	retry := func(count int) map[string]any {
		r := map[string]any{"stage_name": "subtitle_generate", "stage_index": 0, "status": "failed", "started_at": time.Now().UTC(), "error_message": "retry later after 5m0s: 转写端离线"}
		if count > 1 {
			r["repeat_count"] = count
		}
		return r
	}
	f.editRecord(t, func(record map[string]any) {
		ref := record["completion_refs"].([]any)[0].(map[string]any)
		ref["expected_task_fields"].(map[string]any)["stage_results"] = []any{retry(1), retry(1)}
	})
	history, err := json.Marshal([]any{retry(5)})
	require.NoError(t, err)
	db, err := sql.Open("sqlite", f.database)
	require.NoError(t, err)
	_, err = db.Exec("UPDATE pipeline_tasks SET stage_results_json=? WHERE id=?", string(history), f.task.ID)
	require.NoError(t, err)
	require.NoError(t, db.Close())
	require.NoError(t, f.manager.Start(f.ctx))
	require.Eventually(t, func() bool { return f.memberReady(t) }, 2*time.Second, 10*time.Millisecond)
	require.Zero(t, f.posts.Load())
}
