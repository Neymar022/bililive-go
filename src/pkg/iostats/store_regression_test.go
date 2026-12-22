package iostats_test

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bililive-go/bililive-go/src/pkg/iostats"
	"github.com/stretchr/testify/require"
)

func testStore(t testing.TB) (*iostats.SQLiteStore, *sql.DB) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "iostats.db")
	s, err := iostats.NewSQLiteStore(path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	reader, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reader.Close()) })
	return s, reader
}

// 只在临时库持有真实读锁，复现提交忙后同一写连接无法再开启事务。
func TestBusyCommitDoesNotPoisonStats(t *testing.T) {
	s, reader := testStore(t)
	ctx := context.Background()
	tx, err := reader.Begin()
	require.NoError(t, err)
	defer tx.Rollback()
	var count int
	require.NoError(t, tx.QueryRow("SELECT count(*) FROM memory_stats").Scan(&count))
	err = s.SaveMemoryStats(ctx, []*iostats.MemoryStat{{Timestamp: 1, Category: "self"}})
	require.ErrorContains(t, err, "SQLITE_BUSY")
	require.NoError(t, tx.Rollback())
	require.NoError(t, s.SaveDiskIOStats(ctx, []*iostats.DiskIOStat{{Timestamp: 2, DeviceName: "test"}}))
	require.NoError(t, s.SaveMemoryStats(ctx, []*iostats.MemoryStat{{Timestamp: 3, Category: "self"}}))
	var ts int64
	require.NoError(t, reader.QueryRow("SELECT count(*),max(timestamp) FROM memory_stats").Scan(&count, &ts))
	require.Equal(t, 1, count)
	require.Equal(t, int64(3), ts)
	require.NoError(t, reader.QueryRow("SELECT count(*) FROM disk_io_stats").Scan(&count))
	require.Equal(t, 1, count)
}

func seedExpired(t testing.TB, db *sql.DB, n int) {
	t.Helper()
	_, err := db.Exec(`WITH RECURSIVE samples(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM samples WHERE i<?)
        INSERT INTO disk_io_stats(timestamp,device_name) SELECT i,'disk'||(i%20) FROM samples`, n)
	require.NoError(t, err)
}

// 以第一次前台写入等待衡量清理对监听初始化的影响，建库和填充数据不计时。
func BenchmarkCleanupForeground(b *testing.B) {
	var totalWait time.Duration
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		s, db := testStore(b)
		seedExpired(b, db, 100000)
		var path string
		require.NoError(b, db.QueryRow("SELECT file FROM pragma_database_list WHERE name='main'").Scan(&path))
		ctx := context.Background()
		done := make(chan error, 1)
		b.StartTimer()
		go func() { done <- s.Cleanup(ctx, 7) }()
		// 等待本轮清理真正写入回滚日志，拒绝已经结束或未发生竞争的样本。
		for {
			info, statErr := os.Stat(path + "-journal")
			if statErr != nil && !os.IsNotExist(statErr) {
				b.Fatal(statErr)
			}
			select {
			case cleanupErr := <-done:
				require.NoError(b, cleanupErr)
				b.Fatal("清理已结束，未观察到写入重叠")
			default:
			}
			if statErr == nil && info.Size() > 0 {
				break
			}
			time.Sleep(100 * time.Microsecond)
		}
		start := time.Now()
		err := s.SaveRequestStatus(ctx, &iostats.RequestStatus{Timestamp: time.Now().UnixMilli(), LiveID: "test", Platform: "test"})
		waited := time.Since(start)
		require.NoError(b, err)
		require.NoError(b, <-done)
		b.StopTimer()
		totalWait += waited
		var n int
		require.NoError(b, db.QueryRow("SELECT count(*) FROM disk_io_stats").Scan(&n))
		require.Zero(b, n)
	}
	b.ReportMetric(float64(totalWait)/float64(b.N)/float64(time.Millisecond), "ms/write")
}

// 模拟历史清理在中途出错。已提交的过期行无需在下次启动时重新处理。
func TestCleanupResumesAfterInterruptedBatch(t *testing.T) {
	s, db := testStore(t)
	seedExpired(t, db, 5000)
	ctx := context.Background()
	fresh := time.Now().UnixMilli()
	require.NoError(t, s.SaveDiskIOStats(ctx, []*iostats.DiskIOStat{{Timestamp: fresh, DeviceName: "recent"}}))
	_, err := db.Exec(`CREATE TRIGGER stop_cleanup BEFORE DELETE ON disk_io_stats
        WHEN OLD.timestamp=3500 BEGIN SELECT RAISE(ABORT,'interrupted'); END`)
	require.NoError(t, err)
	require.ErrorContains(t, s.Cleanup(ctx, 7), "interrupted")
	var count int
	require.NoError(t, db.QueryRow("SELECT count(*) FROM disk_io_stats WHERE timestamp < ?", fresh).Scan(&count))
	require.Positive(t, count)
	require.Less(t, count, 5000)
	_, err = db.Exec("DROP TRIGGER stop_cleanup")
	require.NoError(t, err)
	require.NoError(t, s.Cleanup(ctx, 7))
	var last int64
	require.NoError(t, db.QueryRow("SELECT count(*),max(timestamp) FROM disk_io_stats").Scan(&count, &last))
	require.Equal(t, 1, count)
	require.Equal(t, fresh, last)
}

// 四类统计都保留最近一周的行。取消的清理不能误报成功或移除数据。
func TestRetentionAcrossTables(t *testing.T) {
	s, db := testStore(t)
	ctx := context.Background()
	now := time.Now()
	for _, days := range []int{8, 6} {
		ts := now.AddDate(0, 0, -days).UnixMilli()
		require.NoError(t, s.SaveIOStat(ctx, &iostats.IOStat{Timestamp: ts, StatType: iostats.StatTypeDiskRecordWrite}))
		require.NoError(t, s.SaveRequestStatus(ctx, &iostats.RequestStatus{Timestamp: ts, LiveID: "unit", Platform: "local"}))
		require.NoError(t, s.SaveDiskIOStats(ctx, []*iostats.DiskIOStat{{Timestamp: ts, DeviceName: "test"}}))
		require.NoError(t, s.SaveMemoryStats(ctx, []*iostats.MemoryStat{{Timestamp: ts, Category: "self"}}))
	}
	stopped, cancel := context.WithCancel(ctx)
	cancel()
	require.ErrorIs(t, s.Cleanup(stopped, 7), context.Canceled)
	for _, table := range []string{"io_stats", "request_status", "disk_io_stats", "memory_stats"} {
		var n int
		require.NoError(t, db.QueryRow("SELECT count(*) FROM "+table).Scan(&n))
		require.Equal(t, 2, n, table)
	}
	require.NoError(t, s.Cleanup(ctx, 7))
	for _, table := range []string{"io_stats", "request_status", "disk_io_stats", "memory_stats"} {
		var n int
		var ts int64
		require.NoError(t, db.QueryRow("SELECT count(*),min(timestamp) FROM "+table).Scan(&n, &ts))
		require.Equal(t, 1, n, table)
		require.Equal(t, now.AddDate(0, 0, -6).UnixMilli(), ts, table)
	}
}
