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
	"testing"
	"time"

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

// 本机控制不可用时，即使数据库写失败，启动恢复也不能按旧记录放行。
func TestWorkerControlFailedCloseSurvivesStartup(t *testing.T) {
	for _, op := range []string{"INSERT", "UPDATE"} {
		t.Run(op, func(t *testing.T) {
			f := newCompletionFixture(t, 1)
			if op == "UPDATE" {
				require.NoError(t, f.manager.SetWorkerSubmissions(true))
			}
			db, err := sql.Open("sqlite", f.database)
			require.NoError(t, err)
			defer db.Close()
			_, err = db.Exec("CREATE TRIGGER deny_close BEFORE " + op + " ON pipeline_library_recoveries WHEN NEW.operation_id='worker-submissions' BEGIN SELECT RAISE(ABORT,'deny close'); END")
			require.NoError(t, err)
			require.ErrorContains(t, f.manager.BlockWorkerSubmissions(), "deny close")
			_, err = db.Exec("DROP TRIGGER deny_close")
			require.NoError(t, err)
			require.NoError(t, f.manager.Start(f.ctx))
			status, err := f.manager.WorkerSubmissionsStatus()
			require.NoError(t, err)
			require.Equal(t, true, status["configured_accepting"])
			require.Equal(t, false, status["accepting"])
			require.Error(t, f.manager.SetWorkerSubmissions(true))
			require.Zero(t, f.posts.Load())
		})
	}
}
