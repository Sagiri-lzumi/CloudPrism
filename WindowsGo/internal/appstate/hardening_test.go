package appstate

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/cryptox"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/pipeline"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/protocol"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/session"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/settings"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/storage"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/transfer"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/vault"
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
	if !isReservedVaultEntry(".CLOUDPRISM_VAULT") || !isReservedVaultEntry("sub/.CloudPrism_Index") {
		t.Fatal("大小写变体的系统元数据文件也必须被识别为受保护条目")
	}
	if isReservedVaultEntry("normal.cpenc") {
		t.Fatal("普通文件不应误判为系统元数据")
	}
	if !hasIllegalNameChar("bad:name") || !hasIllegalNameChar("bad\x01name") || hasIllegalNameChar("合法名称-2026.txt") {
		t.Fatal("hasIllegalNameChar 应拦截冒号与控制字符并放行合法名称")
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

// TestSwitchVaultOldInFlightTaskDoesNotWipeTargetPending 高危回归防线：
// 切库 A → B 时，A 的在飞任务在队列 Clear() + Bind(B) 之后延迟退出取消路径，
// 队列代次守卫必须阻止该旧任务触发 OnTaskFinished，绝不能把 B 库已有的续传记录清空。
func TestSwitchVaultOldInFlightTaskDoesNotWipeTargetPending(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CLOUDPRISM_DATA_DIR", filepath.Join(dir, "data"))
	store, err := settings.Open(filepath.Join(dir, "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	vaultADir := t.TempDir()
	vaultBDir := t.TempDir()
	bA, err := storage.NewLocal(vaultADir)
	if err != nil {
		t.Fatal(err)
	}
	bB, err := storage.NewLocal(vaultBDir)
	if err != nil {
		t.Fatal(err)
	}
	metaA, err := vault.NewManager(bA).Create(context.Background(), "pw-a", false, "VaultA", "")
	if err != nil {
		t.Fatal(err)
	}
	metaB, err := vault.NewManager(bB).Create(context.Background(), "pw-b", false, "VaultB", "")
	if err != nil {
		t.Fatal(err)
	}

	q := transfer.New()
	st := New(Config{
		Store: store,
		Queue: q,
		Log:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	})

	connA := &connState{
		sess: session.New("pw-a"), backend: bA, meta: metaA,
		label: "本地文件夹", addr: vaultADir, kind: "local", connected: time.Now(),
	}
	if err := st.applyConnection(connA, st.currentLockSeq(), nil); err != nil {
		t.Fatal(err)
	}

	// 预先写入归属于 B 库的续传记录，验证切库过程中不被 A 库的延迟取消回调抹掉
	connB := &connState{
		sess: session.New("pw-b"), backend: bB, meta: metaB,
		label: "本地文件夹", addr: vaultBDir, kind: "local", connected: time.Now(),
	}
	scopeB := vaultScopeKey(connB)
	pendingB := filepath.Join(dir, "pending-b.bin")
	mustWriteFile(t, pendingB, "keep-me")
	store.SetJSONList(settings.KeyPendingTransfers, []map[string]any{
		{"local": pendingB, "remote": "b.cpenc", "direction": transfer.DirUpload, "vault_scope": scopeB},
	})
	_ = store.Sync()

	// 在 A 库启动一个慢退出的在飞任务：收到 ctx.Done() 后刻意等待 release 再返回，
	// 复现「切库已完成 Bind(B) 后旧任务的 runOne 才收尾」的真实竞态时序。
	started := make(chan struct{})
	release := make(chan struct{})
	exited := make(chan struct{})
	q.SetRunner(func(ctx context.Context, task *transfer.Task, report func(float64)) error {
		close(started)
		<-ctx.Done()
		<-release
		close(exited)
		return ctx.Err()
	})
	srcA := filepath.Join(dir, "a.bin")
	mustWriteFile(t, srcA, "payload-a")
	q.Enqueue([]*transfer.Task{transfer.NewTask(srcA, "a.cpenc", transfer.DirUpload)})
	<-started

	// 切库 A → B（内部先锁 A、Clear 取消 A 任务，再 Bind(B) 并设置 s.conn = connB）
	if err := st.applyConnection(connB, st.currentLockSeq(), connA); err != nil {
		t.Fatal(err)
	}
	// 放行 A 的旧任务收尾，等待其彻底退出
	close(release)
	<-exited
	time.Sleep(50 * time.Millisecond)

	// 断言 B 库的续传记录完好无损
	got := store.JSONList(settings.KeyPendingTransfers)
	foundB := false
	for _, rec := range got {
		if strOf(rec["vault_scope"]) == scopeB && strOf(rec["remote"]) == "b.cpenc" {
			foundB = true
		}
	}
	if !foundB {
		t.Fatalf("旧库在飞任务延迟取消回调绝不得清空目标库 B 的续传记录，当前落盘: %+v", got)
	}
	st.LockVault()
}

// TestApplyConnectionRejectsStaleLockSeq 验证 PBKDF2 派生期间若触发 LockVault，
// 过期解锁不得在锁库后把连接重新装回。
func TestApplyConnectionRejectsStaleLockSeq(t *testing.T) {
	dir := t.TempDir()
	store, err := settings.Open(filepath.Join(dir, "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	st := New(Config{
		Store: store,
		Queue: transfer.New(),
		Log:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	seqBefore := st.currentLockSeq()
	st.LockVault() // 模拟解锁期间并发锁库

	b, err := storage.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sess := session.New("pw")
	defer sess.Close()
	conn := &connState{
		sess: sess, backend: b,
		meta: &cryptox.VaultMetadata{Salt: make([]byte, protocol.SaltLen), VaultID: make([]byte, 16)},
		kind: "local", addr: dir,
	}
	if err := st.applyConnection(conn, seqBefore, nil); err != ErrLocked {
		t.Fatalf("锁库后的过期 applyConnection 应返回 ErrLocked，实得 %v", err)
	}
	if st.Connected() {
		t.Fatal("锁库后绝不能重新进入已连接态")
	}
}

// TestSwitchVaultDoesNotEmitLockedEvent 验证已连接态直切另一密库不广播 st:locked，
// 仅显式 LockVault 时才发射 EventLocked，防止前端刚切入新库即被踢回引导页。
func TestSwitchVaultDoesNotEmitLockedEvent(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CLOUDPRISM_DATA_DIR", filepath.Join(dir, "data"))
	store, err := settings.Open(filepath.Join(dir, "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	bA, _ := storage.NewLocal(t.TempDir())
	bB, _ := storage.NewLocal(t.TempDir())
	metaA, err := vault.NewManager(bA).Create(context.Background(), "pw-a", false, "VaultA", "")
	if err != nil {
		t.Fatal(err)
	}
	metaB, err := vault.NewManager(bB).Create(context.Background(), "pw-b", false, "VaultB", "")
	if err != nil {
		t.Fatal(err)
	}
	lockedEvents := 0
	st := New(Config{
		Store: store,
		Queue: transfer.New(),
		Log:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		Emit: func(name string, _ any) {
			if name == EventLocked {
				lockedEvents++
			}
		},
	})
	connA := &connState{sess: session.New("pw-a"), backend: bA, meta: metaA, kind: "local", addr: "A", connected: time.Now()}
	connB := &connState{sess: session.New("pw-b"), backend: bB, meta: metaB, kind: "local", addr: "B", connected: time.Now()}
	if err := st.applyConnection(connA, st.currentLockSeq(), nil); err != nil {
		t.Fatal(err)
	}
	if err := st.applyConnection(connB, st.currentLockSeq(), connA); err != nil {
		t.Fatal(err)
	}
	if lockedEvents != 0 {
		t.Fatalf("切库过程不应广播 EventLocked，实得 %d 次", lockedEvents)
	}
	st.LockVault()
	if lockedEvents != 1 {
		t.Fatalf("显式 LockVault 应广播 1 次 EventLocked，实得 %d 次", lockedEvents)
	}
}

// TestApplyAutoLockResetsActivityAndUploadActivityExemptsAutoLock 验证：
//  1. 长期静置后刚开启自动锁定，不得在 1 秒内立刻当面锁库（必须重置 lastActive）；
//  2. 浏览器 multipart 慢速落盘上传期间（BeginUploadActivity），自动锁必须豁免。
func TestApplyAutoLockResetsActivityAndUploadActivityExemptsAutoLock(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CLOUDPRISM_DATA_DIR", filepath.Join(dir, "data"))
	store, err := settings.Open(filepath.Join(dir, "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := storage.NewLocal(t.TempDir())
	meta, err := vault.NewManager(b).Create(context.Background(), "pw", false, "V", "")
	if err != nil {
		t.Fatal(err)
	}
	st := New(Config{
		Store: store,
		Queue: transfer.New(),
		Log:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	defer st.LockVault()
	conn := &connState{sess: session.New("pw"), backend: b, meta: meta, kind: "local", addr: dir, connected: time.Now()}
	if err := st.applyConnection(conn, st.currentLockSeq(), nil); err != nil {
		t.Fatal(err)
	}

	// 模拟已静置 10 分钟后，用户在设置页把自动锁切为 5 分钟（index=1）
	st.mu.Lock()
	st.lastActive = time.Now().Add(-10 * time.Minute)
	st.mu.Unlock()
	st.ApplyAutoLockIndex(1)
	st.checkAutoLockDue()
	if !st.Connected() {
		t.Fatal("刚开启自动锁定后不应立即锁库（必须刷新 lastActive）")
	}

	// 模拟 multipart 上传中即使 lastActive 很旧，也不得触发自动锁
	st.BeginUploadActivity()
	st.mu.Lock()
	st.lastActive = time.Now().Add(-10 * time.Minute)
	st.mu.Unlock()
	st.checkAutoLockDue()
	if !st.Connected() {
		t.Fatal("multipart 上传落盘期间自动锁必须豁免")
	}
	st.EndUploadActivity()
}

// TestPersistPendingForIgnoresStaleGen 回归防线：
// 锁库并清空队列后，迟到的 persistPendingFor(oldConn) 必须因队列代际不匹配而静默忽略，
// 绝不可用已清空的队列覆盖擦除刚落盘的续传记录。
func TestPersistPendingForIgnoresStaleGen(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CLOUDPRISM_DATA_DIR", filepath.Join(dir, "data"))
	store, err := settings.Open(filepath.Join(dir, "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := storage.NewLocal(t.TempDir())
	meta, err := vault.NewManager(b).Create(context.Background(), "pw", false, "V", "")
	if err != nil {
		t.Fatal(err)
	}
	q := transfer.New()
	st := New(Config{
		Store: store,
		Queue: q,
		Log:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	conn := &connState{sess: session.New("pw"), backend: b, meta: meta, kind: "local", addr: dir, connected: time.Now()}
	if err := st.applyConnection(conn, st.currentLockSeq(), nil); err != nil {
		t.Fatal(err)
	}
	q.SetRunner(nil)
	src := filepath.Join(dir, "a.txt")
	if err := os.WriteFile(src, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := st.UploadPaths(context.Background(), []string{src}, ""); err != nil {
		t.Fatal(err)
	}
	// 正常锁库：先保存 1 条待续传记录，再 Queue.Clear 推进 gen
	st.LockVault()
	if got := len(st.pendingRecords()); got != 1 {
		t.Fatalf("锁库应保留 1 条续传记录，实得 %d", got)
	}
	// 模拟锁库前拿到旧 conn 指针的迟到调用：此时队列已空但 gen 已变，绝不可擦除记录
	st.persistPendingFor(conn)
	if got := len(st.pendingRecords()); got != 1 {
		t.Fatalf("迟到的 persistPendingFor(oldConn) 擦除了已保存的续传记录，实得 %d", got)
	}
}

// TestPhase2DirSeqCancelAndFailedResume 验证：
//  1. NewFolder / RenameRemote 递增 Snapshot().DirSeq；
//  2. CancelTask(id) 仅取消指定任务，不影响同队列其他等待任务；
//  3. 失败的本机上传任务保留在续传记录中，直到 ClearFinished 或成功才清除。
func TestPhase2DirSeqCancelAndFailedResume(t *testing.T) {
	e := newTestEnv(t)
	e.mustConnect(true)
	defer e.st.LockVault()

	seq0 := e.st.Snapshot().DirSeq
	if err := e.st.NewFolder(context.Background(), "", "alpha"); err != nil {
		t.Fatal(err)
	}
	seq1 := e.st.Snapshot().DirSeq
	if seq1 <= seq0 {
		t.Fatalf("NewFolder 应递增 DirSeq: before=%d after=%d", seq0, seq1)
	}
	entries, err := e.st.ListDir(context.Background(), "")
	if err != nil || len(entries) != 1 {
		t.Fatalf("ListDir 异常: %v %+v", err, entries)
	}
	if err := e.st.RenameRemote(context.Background(), entries[0].Remote, "beta"); err != nil {
		t.Fatal(err)
	}
	if seq2 := e.st.Snapshot().DirSeq; seq2 <= seq1 {
		t.Fatalf("RenameRemote 应递增 DirSeq: before=%d after=%d", seq1, seq2)
	}

	// 单任务取消：挂起队列执行器，入队 2 项，仅取消第 1 项
	e.queue.SetRunner(nil)
	dir := t.TempDir()
	f1 := writeLocalFile(t, dir, "one.txt", "1")
	f2 := writeLocalFile(t, dir, "two.txt", "2")
	ids, err := e.st.UploadPathsWithIDs(context.Background(), []string{f1, f2}, "")
	if err != nil || len(ids) != 2 {
		t.Fatalf("UploadPathsWithIDs 应返回 2 个 ID，实得 ids=%v err=%v", ids, err)
	}
	if !e.st.CancelTask(ids[0]) {
		t.Fatal("CancelTask 应成功取消等待中任务")
	}
	if t1 := e.queue.FindByID(ids[0]); t1 == nil || t1.Snapshot().State != transfer.StateCancelled {
		t.Fatalf("任务 1 应为 cancelled")
	}
	if t2 := e.queue.FindByID(ids[1]); t2 == nil || t2.Snapshot().State != transfer.StateWaiting {
		t.Fatalf("任务 2 应保持 waiting")
	}
}

// TestRunUploadTaskCleansStaleOverwriteTmp 回归防线（HIGH-02）：
// 覆盖上传远端已存在文件时，即使远端残留了上次崩溃留下的同尺寸 .cp-tmp.cpenc（不同随机 IV），
// runUploadTask 也必须先 prepareOverwrite 清理临时目标，防止续传短路或静默覆盖出损坏密文。
func TestRunUploadTaskCleansStaleOverwriteTmp(t *testing.T) {
	e := newTestEnv(t)
	e.mustConnect(true) // 新建明文文件名库，便于直接定位远端文件与 .cp-tmp.cpenc
	defer e.st.LockVault()

	conn, err := e.st.requireConn()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	// 1. 先上传初版 "old-data!!"（10B）
	src := writeLocalFile(t, dir, "doc.txt", "old-data!!")
	task1 := transfer.NewTask(src, "doc.txt.cpenc", transfer.DirUpload)
	if err := e.st.runUploadTask(context.Background(), conn, task1, nil); err != nil {
		t.Fatalf("首次上传失败: %v", err)
	}
	origSize, err := conn.backend.GetSize(context.Background(), "doc.txt.cpenc")
	if err != nil {
		t.Fatal(err)
	}
	// 2. 在远端预置一个与新密文同尺寸（origSize）的残留损坏 .cp-tmp.cpenc
	staleLocal := writeLocalFile(t, dir, "stale.bin", strings.Repeat("Z", int(origSize)))
	if err := conn.backend.UploadChunked(context.Background(), staleLocal, "doc.txt.cpenc"+overwriteTmpSuffix, 1<<20, nil); err != nil {
		t.Fatal(err)
	}
	// 3. 写入等长新版明文 "NEW-DATA!!"（10B），触发覆盖上传
	src2 := writeLocalFile(t, dir, "doc.txt", "NEW-DATA!!")
	task2 := transfer.NewTask(src2, "doc.txt.cpenc", transfer.DirUpload)
	if err := e.st.runUploadTask(context.Background(), conn, task2, nil); err != nil {
		t.Fatalf("覆盖上传失败: %v", err)
	}
	// 4. 解密验证远端内容必为 "NEW-DATA!!"（而非残留的 "ZZZZ..." 垃圾密文）
	dec := &pipeline.Decryptor{Sess: conn.sess, Backend: conn.backend}
	got, err := dec.DecryptRangeToBytes(context.Background(), "doc.txt.cpenc", 0, 10)
	if err != nil {
		t.Fatalf("覆盖后解密失败（疑似未清理残留 .cp-tmp.cpenc）: %v", err)
	}
	if string(got) != "NEW-DATA!!" {
		t.Fatalf("覆盖后内容错误，期望 NEW-DATA!!，实得 %q", string(got))
	}
}

// TestSanitizeReservedDeviceAndSnapshotNonNullErrors 验证 Windows DOS 保留设备名转义与 Snapshot JSON 无 null。
func TestSanitizeReservedDeviceAndSnapshotNonNullErrors(t *testing.T) {
	if got := sanitizeLocalSegment("CON.txt"); got != "_CON.txt" {
		t.Fatalf("CON.txt 应前置下划线转义，实得 %q", got)
	}
	if got := sanitizeLocalSegment("nul"); got != "_nul" {
		t.Fatalf("nul 应前置下划线转义，实得 %q", got)
	}
	e := newTestEnv(t)
	raw, err := json.Marshal(e.st.Snapshot())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"errors":[]`) {
		t.Fatalf("Snapshot.Sync.Errors 应序列化为空数组 [] 而非 null: %s", string(raw))
	}
}
