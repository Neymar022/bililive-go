//go:build linux || darwin

package servers

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	applog "github.com/bililive-go/bililive-go/src/log"
	"github.com/bililive-go/bililive-go/src/pipeline"
)

// WorkerSubmissionControl 属于当前进程生命周期，只监听私有 Unix socket。
type WorkerSubmissionControl struct {
	server   *http.Server
	listener *net.UnixListener
	lock     *os.File
	path     string
	identity os.FileInfo
}

func controlPrivatePath(path string, private bool) error {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	current := string(filepath.Separator)
	for _, part := range strings.Split(strings.TrimPrefix(absolute, current), string(filepath.Separator)) {
		current = filepath.Join(current, part)
		info, e := os.Lstat(current)
		if e != nil {
			return e
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() || (st.Uid != uint32(os.Geteuid()) && st.Uid != 0) {
			return errors.New("worker control directory ownership invalid")
		}
		if info.Mode().Perm()&0022 != 0 && (info.Mode()&os.ModeSticky == 0 || st.Uid != 0) {
			return errors.New("worker control directory is writable by another account")
		}
	}
	info, err := os.Lstat(absolute)
	if err != nil {
		return err
	}
	st := info.Sys().(*syscall.Stat_t)
	if private && (info.Mode().Perm() != 0700 || st.Uid != uint32(os.Geteuid())) {
		return errors.New("worker control directory must be service-owned 0700")
	}
	return nil
}

// StartConfiguredWorkerSubmissionControl 仅在主服务启动时读取可选的运行目录。
func StartConfiguredWorkerSubmissionControl(appData string, manager *pipeline.Manager) (*WorkerSubmissionControl, error) {
	// 共享媒体目录可以单独指定已有的私有运行根目录，沿用下方全部权限检查。
	if override, set := os.LookupEnv("BILILIVE_WORKER_CONTROL_ROOT"); set {
		if !filepath.IsAbs(override) || filepath.Clean(override) != override {
			return nil, errors.New("worker control root must be a clean absolute path")
		}
		appData = override
	}
	return StartWorkerSubmissionControl(appData, manager)
}

// StartWorkerSubmissionControl 不改变普通 TCP router 的鉴权/路由体系。
func StartWorkerSubmissionControl(appData string, manager *pipeline.Manager) (*WorkerSubmissionControl, error) {
	if manager == nil || appData == "" {
		return nil, errors.New("worker control requires appdata and manager")
	}
	root, err := filepath.Abs(appData)
	if err != nil {
		return nil, err
	}
	if err = controlPrivatePath(root, false); err != nil {
		return nil, err
	}
	directory := filepath.Join(root, "worker-submissions")
	if err = os.Mkdir(directory, 0700); err != nil && !os.IsExist(err) {
		return nil, err
	}
	if err = controlPrivatePath(directory, true); err != nil {
		return nil, err
	}
	lockPath := filepath.Join(directory, ".control.lock")
	fd, err := syscall.Open(lockPath, syscall.O_RDWR|syscall.O_CREAT|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0600)
	if err != nil {
		return nil, err
	}
	lock := os.NewFile(uintptr(fd), lockPath)
	success := false
	defer func() {
		if !success {
			_ = lock.Close()
		}
	}()
	info, err := lock.Stat()
	if err != nil {
		return nil, err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || st.Uid != uint32(os.Geteuid()) {
		return nil, errors.New("worker control lock invalid")
	}
	if err = syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return nil, errors.New("worker control already active")
	}
	path := filepath.Join(directory, "control.sock")
	// 目录为服务私有且已持有独占锁，足以证明旧套接字归本服务所有。
	// 不能再比较设备号或 inode：容器重启后设备号会变化。
	if before, e := os.Lstat(path); e == nil {
		owner, ok := before.Sys().(*syscall.Stat_t)
		if !ok || before.Mode()&os.ModeSocket == 0 || owner.Uid != uint32(os.Geteuid()) {
			return nil, errors.New("worker control path is not an owned socket")
		}
		connection, dialErr := net.DialTimeout("unix", path, 250*time.Millisecond)
		if dialErr == nil {
			_ = connection.Close()
			return nil, errors.New("worker control listener is active")
		}
		if !errors.Is(dialErr, syscall.ECONNREFUSED) {
			return nil, errors.New("worker control listener state unknown")
		}
		current, e := os.Lstat(path)
		if e != nil || !os.SameFile(before, current) {
			return nil, errors.New("worker control socket changed")
		}
		if err = os.Remove(path); err != nil {
			return nil, err
		}
	} else if !os.IsNotExist(e) {
		return nil, e
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, err
	}
	listener.SetUnlinkOnClose(false)
	created, err := os.Lstat(path)
	if err != nil {
		_ = listener.Close()
		return nil, err
	}
	cleanup := func() {
		_ = listener.Close()
		if current, e := os.Lstat(path); e == nil && current.Mode()&os.ModeSocket != 0 && os.SameFile(created, current) {
			_ = os.Remove(path)
		}
	}
	if err = os.Chmod(path, 0600); err != nil {
		cleanup()
		return nil, err
	}
	identity, err := os.Lstat(path)
	if err != nil {
		cleanup()
		return nil, err
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/pipeline/worker-submissions", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			makeWorkerSubmissionsStatusHandler(manager)(w, r)
		case http.MethodPut:
			makeWorkerSubmissionsUpdateHandler(manager)(w, r)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	})
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second}
	control := &WorkerSubmissionControl{server: server, listener: listener, lock: lock, path: path, identity: identity}
	success = true
	go func() {
		if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			manager.BlockWorkerSubmissions()
			applog.GetLogger().WithError(err).Error("本机 worker 提交控制异常退出，本次运行停止新增提交")
		}
	}()
	return control, nil
}
func (c *WorkerSubmissionControl) Close(ctx context.Context) error {
	if c == nil {
		return nil
	}
	err := c.server.Shutdown(ctx)
	if err != nil {
		_ = c.server.Close()
	}
	defer c.lock.Close()
	current, e := os.Lstat(c.path)
	if os.IsNotExist(e) {
		return err
	}
	if e != nil {
		return e
	}
	if current.Mode()&os.ModeSocket == 0 || !os.SameFile(c.identity, current) {
		return errors.New("worker control path replaced; retained")
	}
	if e = os.Remove(c.path); e != nil {
		return e
	}
	return err
}
