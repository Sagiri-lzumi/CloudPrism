package appstate

import (
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/protocol"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/session"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/settings"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/storage"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/transfer"
)

// TestLockedQueueOpsPreserveAllPendingTransfers 回归防线：未连接/锁库状态下调用
// ClearFinished / CancelAll / persistPendingFor(nil) 绝不得清空其他密库的续传记录。
func TestLockedQueueOpsPreserveAllPendingTransfers(t *testing.T) {
	dir := t.TempDir()
	store, err := settings.Open(filepath.Join(dir, "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	seed := []map[string]any{
		{"local": "C:/a.bin", "remote": "a.cpenc", "direction": "upload", "vault_scope": "local|V1||aa"},
		{"local": "C:/b.bin", "remote": "b.cpenc", "direction": "upload", "vault_scope": "local|V2||bb"},
	}
	store.SetJSONList(settings.KeyPendingTransfers, seed)
	if err := store.Sync(); err != nil {
		t.Fatal(err)
	}

	st := New(Config{
		Store: store,
		Queue: transfer.New(),
		Log:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	})

	st.ClearFinished()
	st.CancelAll()
	st.persistPendingFor(nil)

	got := store.JSONList(settings.KeyPendingTransfers)
	if len(got) != 2 {
		t.Fatalf("锁态清队列不应破坏已有续传记录，期望 2 条，实得 %d 条: %+v", len(got), got)
	}
}

// TestCleanSubPathAndReservedVaultEntry 验证路径穿越防护与系统元数据文件保护。
func TestCleanSubPathAndReservedVaultEntry(t *testing.T) {
	bad := []string{
		"..",
		"../secret",
		"a/../b",
		"a\\b",
		"C:foo",
		"a/b\x00c",
		".",
	}
	for _, p := range bad {
		if _, err := cleanSubPath(p); err == nil {
			t.Errorf("cleanSubPath(%q) 应拒绝非法路径", p)
		}
	}
	okCases := map[string]string{
		"":          "",
		"/":         "",
		"a/b/c":     "a/b/c",
		"/sub/dir/": "sub/dir",
	}
	for in, want := range okCases {
		got, err := cleanSubPath(in)
		if err != nil || got != want {
			t.Errorf("cleanSubPath(%q) = (%q, %v), 期望 (%q, nil)", in, got, err, want)
		}
	}

	if !isReservedVaultEntry(protocol.VaultMarkerName) || !isReservedVaultEntry("sub/"+protocol.SyncIndexName) {
		t.Fatal("系统元数据文件必须被识别为受保护条目")
	}
	if isReservedVaultEntry("normal.cpenc") {
		t.Fatal("普通文件不应误判为系统元数据")
	}
}

// TestTransferActiveClearsOnFailedTask 验证失败任务不会让 Snapshot().TransferActive 永久卡死。
func TestTransferActiveClearsOnFailedTask(t *testing.T) {
	dir := t.TempDir()
	store, err := settings.Open(filepath.Join(dir, "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	q := transfer.New()
	st := New(Config{
		Store: store,
		Queue: q,
		Log:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	})

	// 注入必然失败的 Runner 并绑定本地后端以启动调度，投递一条带字节大小的任务
	b, err := storage.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sess := session.New("test-pw")
	defer sess.Close()
	q.Bind(sess, b, make([]byte, protocol.SaltLen))
	q.SetRunner(func(ctx context.Context, task *transfer.Task, report func(float64)) error {
		return context.DeadlineExceeded
	})
	src := filepath.Join(dir, "file.bin")
	mustWriteFile(t, src, "0123456789abcdef")
	task := transfer.NewTask(src, "file.cpenc", transfer.DirUpload)
	q.Enqueue([]*transfer.Task{task})

	// 等待任务进入失败终态（含自动重试）
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if task.Snapshot().State == transfer.StateFailed && len(q.UnfinishedTasks()) == 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if task.Snapshot().State != transfer.StateFailed {
		t.Fatalf("期望任务进入 failed 终态，实得 %s", task.Snapshot().State)
	}
	if snap := st.Snapshot(); snap.TransferActive {
		t.Fatalf("失败终态后 TransferActive 应为 false，实得 %+v", snap)
	}
	done, total := q.Aggregate()
	if total != 0 || done != 0 {
		t.Fatalf("仅剩失败任务时聚合字节应为 (0,0)，实得 (%d,%d)", done, total)
	}
}
