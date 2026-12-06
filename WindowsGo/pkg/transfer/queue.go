// Package transfer 提供并发传输任务队列：并发调度、聚合进度与自动重试。
//
// 职责对齐参考实现 transfer_queue.py 的 TransferQueue，
// 队列只负责状态机——补位调度、自动重试、取消与字节级聚合进度——并通过回调
// 把事件推给上层（由 web 帧循环转发到前端）。
//
// 状态机与 Python 逐态对齐：waiting / running / done / failed / cancelled；
// 失败自动重试 1 次（AUTO_RETRIES），仍失败置 failed 供界面手动重试。
package transfer

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/session"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/storage"
)

// 任务状态机取值（与 Python 字符串逐字一致，供持久化与前端透传）。
const (
	StateWaiting   = "waiting"
	StateRunning   = "running"
	StateDone      = "done"
	StateFailed    = "failed"
	StateCancelled = "cancelled"
)

// 任务方向。
//
// DirDelete 复用同一队列（而非另起一套进度上报）：删除与传输共享同一个
// 「等待→进行→终态」状态机、同一个并发上限、同一份取消/清空语义，也因此
// 天然出现在传输任务列表与底部聚合栏里 —— 用户 2026-09-27 的诉求正是
// 「删除也要能在传输中看到、知道删好没删好」。
//
// 删除任务与传输任务的唯一差别是**进度口径**：它没有字节进度（目录大小
// 事先不可知），只有**条目数**，见 DoneItems/TotalItems。
const (
	DirUpload   = "upload"
	DirDownload = "download"
	DirDelete   = "delete"
)

// IsDirDelete 判方向是否为删除（供上层免字节口径分支使用）。
func IsDirDelete(direction string) bool { return direction == DirDelete }

// AutoRetries 失败后自动重试次数（网络容错；超出置 failed 供手动重试）。
// 对照 transfer_queue.py:38。
const AutoRetries = 1

// HeaderEstimate 是加密文件头估算长度（magic 8 + version 4 + hl 4 +
// saltlen 1 + salt 16 + ivlen 1 + iv 16 + flags 1 = 51）。
//
// 下载任务启动时用它从远端大小估算明文总字节（下载真正的头长要到解密
// 时才可知，进度条需要一个先验值）；对照 transfer_queue.py:28。
const HeaderEstimate = 51

// 任务 ID 分配器：绑定层以 ID 为稳定句柄引用任务（快照无指针语义，
// 前端无法持有 *Task，重试/移除必须靠 ID 定位）。
var nextTaskID atomic.Int64

// Task 是单个传输任务的状态载体。
//
// 与 Python dataclass(eq=False) 对齐：任务以指针身份比较，不做按值语义。
// mu 为指针字段是有意设计：队列需要跨 goroutine 锁任务，快照拷贝时
// 不想连带锁对象（快照不可变，无人加锁）；指针化后值拷贝对调用方透明。
type Task struct {
	ID          int64   // 进程内稳定标识（NewTask 时分配，不参与持久化）
	LocalPath   string  // 本地文件路径
	RemotePath  string  // 后端上的目标路径（含 .cpenc）
	RemoteDir   string  // 目标父目录（上传任务：UI 目录 remote，根为空串；下载任务为空）
	DisplayName string  // 界面显示名；空时取本地文件名
	Direction   string  // "upload" / "download" / "delete"
	State       string  // 状态机取值（见上）
	Progress    float64 // 0.0~1.0
	TotalBytes  int64   // 总字节（上传=本地大小；下载=远端大小-头估算；删除恒为 0）
	DoneBytes   int64   // 已完成字节（progress × total 的整数投影）
	// DoneItems/TotalItems 是**条目型任务（删除）**的进度口径：目录的字节数
	// 与条目总数事先都不可知（预遍历一遍等于把工作量翻倍），所以 TotalItems
	// 在过程中为 0（前端按「已删 N 项」展示），任务成功收尾时才由执行器补上
	// 真实值。传输任务恒为 0，互不干扰。
	DoneItems  int
	TotalItems int
	Retries    int    // 已自动重试次数
	ErrorMsg   string // 最近一次错误信息（failed 时展示）

	mu *sync.Mutex // 保护上述可变字段；队列回调在锁外执行（NewTask 初始化）
}

// lock/unlock 暴露给队列内部使用（字段更新与快照读取的临界区）。
//
// 小写私有化是有意设计：Go vet 的 copylocks 把「定义 Lock/Unlock 方法对
// 的类型」一律视为不可拷贝，而本类型需要 Snapshot 值拷贝（快照/持久化）；
// 且 mu 为包私有字段，导出锁方法外部也无从使用，私有化零损失。
func (t *Task) lock()   { t.mu.Lock() }
func (t *Task) unlock() { t.mu.Unlock() }

// Snapshot 返回任务的不可变拷贝（前端/持久化读取，避免锁穿透接口）。
//
// 逐字段构造而非整体解引用：Task 持锁指针，直接 `return *t` 会连锁指针
// 一同拷贝（快照与任务将共享同一把锁）；构造字面量不带 mu 字段（快照的
// 锁指针为 nil），语义上不可变，杜绝误锁。
func (t *Task) Snapshot() Task {
	t.mu.Lock()
	defer t.mu.Unlock()
	return Task{
		ID:          t.ID,
		LocalPath:   t.LocalPath,
		RemotePath:  t.RemotePath,
		RemoteDir:   t.RemoteDir,
		DisplayName: t.DisplayName,
		Direction:   t.Direction,
		State:       t.State,
		Progress:    t.Progress,
		TotalBytes:  t.TotalBytes,
		DoneBytes:   t.DoneBytes,
		DoneItems:   t.DoneItems,
		TotalItems:  t.TotalItems,
		Retries:     t.Retries,
		ErrorMsg:    t.ErrorMsg,
	}
}

// NewTask 构造任务；Direction 缺省按 upload。
func NewTask(localPath, remotePath, direction string) *Task {
	t := &Task{
		ID:         nextTaskID.Add(1),
		LocalPath:  localPath,
		RemotePath: remotePath,
		Direction:  direction,
		State:      StateWaiting,
	}
	if t.Direction == "" {
		t.Direction = DirUpload
	}
	t.DisplayName = filepath.Base(localPath)
	t.mu = &sync.Mutex{}
	return t
}

// Runner 执行单个任务的传输动作（由上层注入）。
//
// report 以 0.0~1.0 回调进度（可能从任意 goroutine 调用，实现需并发安全）。
// 返回 nil 表示成功；返回 context.Canceled 表示被取消；其余错误触发自动
// 重试逻辑。ctx 取消时 Runner 应在分块边界尽快退出。
type Runner func(ctx context.Context, task *Task, report func(float64)) error

// Queue 是并发传输队列（任务级并行 + 字节级聚合进度）。
type Queue struct {
	Session *session.Session
	Backend storage.Backend
	KDFSalt []byte // 上传加密复用的 KDF 盐（密库元信息盐，连接时注入）

	Chunk         int // 传输分块大小（默认 1MiB）
	MaxWorkers    int // 单任务并行加密核数
	MaxConcurrent int

	// 回调（均锁外调用，可 nil）：事件转发到上层（web 帧循环）。
	OnTaskProgress func(*Task)
	OnTaskFinished func(*Task, bool) // success 表示成功与否
	OnAggregate    func(done, total int64)

	// runner 实际执行传输；nil 时任务启动即失败。私有化是有意设计：
	// 调度循环（pumpOnce 锁内读、runOne 锁内取快照后锁外调用）与锁外
	// 直接赋值构成数据竞争 —— 竞争窗口内 runOne 可能读到半初始化的函数
	// 值。一律经 SetRunner 在锁内写入（连接时注入、测试替换）。
	runner Runner

	mu        sync.Mutex
	wg        sync.WaitGroup // 跟踪全部在飞 runOne worker，支撑优雅退出/锁库等待收尾
	rootCtx   context.Context
	cancelAll context.CancelFunc
	tasks     []*Task
	running   map[*Task]context.CancelFunc
	gen       uint64 // 连接/清场代际号：Clear 与 Bind 递增，屏蔽旧连接在飞 worker 回调穿透新连接
	draining  bool   // Clear 后置位：运行中任务终态不再回调
	pumping   bool
	notify    chan struct{}
}

// New 构造队列并绑定根 ctx（进程退出/锁库时用 CancelAll/Clear 中断）。
func New() *Queue {
	ctx, cancel := context.WithCancel(context.Background())
	return &Queue{
		Chunk:         1 << 20,
		MaxWorkers:    1,
		MaxConcurrent: 2, // 对照 transfer_queue.py:92
		rootCtx:       ctx,
		cancelAll:     cancel,
		running:       map[*Task]context.CancelFunc{},
		notify:        make(chan struct{}, 1),
	}
}

// Bind 绑定一次成功连接（连接密库后调用），并唤醒可能因未绑定而停摆的调度。
//
// draining 随 Clear 置位、随新连接复位：draining 只服务于「当前连接内」的
// 静默清场（锁库打断），下一次连接意味着新生命周期，终态回调必须恢复。
// 注意 Bind 不动 runner：执行器由 SetRunner 单独注入（两者生命周期独立）。
func (q *Queue) Bind(session *session.Session, backend storage.Backend, kdfSalt []byte) {
	q.mu.Lock()
	// 若未先 Clear 即重新 Bind，先取消并摘除上一代 running 映射，避免旧 worker 因 gen 变化而永久泄漏并发槽位
	var staleCancels []context.CancelFunc
	if len(q.running) > 0 {
		staleCancels = make([]context.CancelFunc, 0, len(q.running))
		for _, c := range q.running {
			staleCancels = append(staleCancels, c)
		}
		q.running = map[*Task]context.CancelFunc{}
	}
	q.Session = session
	q.Backend = backend
	q.KDFSalt = kdfSalt
	q.gen++
	q.draining = false
	q.mu.Unlock()
	for _, c := range staleCancels {
		c()
	}
	q.kick()
}

// SetRunner 注入或替换任务执行器（连接装配时调用，测试亦可替换）。
// 锁内赋值消除与调度循环的数据竞争：pumpOnce 在锁内读判 bound，runOne
// 在锁内取快照后锁外调用 —— 任何锁外直接写字段都会与两者竞争。
// 替换后 kick 唤醒可能因未绑定而停摆的等待任务。
func (q *Queue) SetRunner(r Runner) {
	q.mu.Lock()
	q.runner = r
	q.mu.Unlock()
	q.kick()
}

// Options 是队列当前传输参数快照（线程安全读：AppState 的 Runner 在任务
// 启动时实时取，避免直接读字段与 SetTransferOptions 写并发产生数据竞争）。
type Options struct {
	Chunk         int // 分块大小（字节）
	MaxWorkers    int // 单任务并行加密核数
	MaxConcurrent int // 并发任务数
}

// Options 返回当前传输参数快照。
func (q *Queue) Options() Options {
	q.mu.Lock()
	defer q.mu.Unlock()
	return Options{Chunk: q.Chunk, MaxWorkers: q.MaxWorkers, MaxConcurrent: q.MaxConcurrent}
}

// SetTransferOptions 同步设置页的分块大小与并行加密核数。
func (q *Queue) SetTransferOptions(chunk, maxWorkers int) {
	q.mu.Lock()
	if chunk > 0 {
		q.Chunk = chunk
	}
	if maxWorkers > 0 {
		q.MaxWorkers = maxWorkers
	}
	q.mu.Unlock()
}

// SetMaxConcurrent 调整并发上限；调大时立即补位启动等待中的任务。
func (q *Queue) SetMaxConcurrent(n int) {
	q.mu.Lock()
	if n < 1 {
		n = 1
	}
	q.MaxConcurrent = n
	q.mu.Unlock()
	q.kick()
}

// Gen 返回当前队列连接/清场代际号（供上层在原子入队 EnqueueForGen 时校验连接未切换）。
func (q *Queue) Gen() uint64 {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.gen
}

// Enqueue 入队一批任务并立即调度（等待中任务也计入聚合进度，避免进度条
// 在任务启动时跳变——上传任务在此预统计本地大小）。
func (q *Queue) Enqueue(tasks []*Task) {
	if len(tasks) == 0 {
		return
	}
	PrepareTasks(tasks)
	q.mu.Lock()
	q.tasks = append(q.tasks, tasks...)
	q.mu.Unlock()
	q.NotifyEnqueued()
}

// EnqueueForGen 仅当代际号仍等于 gen 且未处于清场态时原子追加任务切片，不执行
// 磁盘 os.Stat 或调度 kick（调用方在持外部读锁前先调 PrepareTasks，释放外部锁后
// 再调 NotifyEnqueued，避免大批量导入阻塞外部读/写锁）。
func (q *Queue) EnqueueForGen(gen uint64, tasks []*Task) bool {
	q.mu.Lock()
	if q.draining || q.gen != gen {
		q.mu.Unlock()
		return false
	}
	if len(tasks) > 0 {
		q.tasks = append(q.tasks, tasks...)
	}
	q.mu.Unlock()
	return true
}

// NotifyEnqueued 在 EnqueueForGen 返回 true 并释放外部锁后调用，触发聚合更新与并发调度。
func (q *Queue) NotifyEnqueued() {
	q.emitAggregate()
	q.kick()
}

// PrepareTasks 预填上传任务本地字节数并初始化为等待态（无队列锁开销，可在锁外执行）。
func PrepareTasks(tasks []*Task) {
	for _, t := range tasks {
		t.lock()
		if t.Direction == DirUpload && t.TotalBytes == 0 {
			if st, err := os.Stat(t.LocalPath); err == nil {
				t.TotalBytes = st.Size() // 预统计；失败留待启动时再试
			}
		}
		t.State = StateWaiting
		t.unlock()
	}
}

// Retry 手动重试失败/取消的任务（重置状态重新入队）。
func (q *Queue) Retry(task *Task) bool {
	task.lock()
	if task.State != StateFailed && task.State != StateCancelled {
		task.unlock()
		return false
	}
	task.State = StateWaiting
	task.Progress = 0
	task.DoneBytes = 0
	task.DoneItems = 0
	task.TotalItems = 0
	task.Retries = 0
	task.ErrorMsg = ""
	task.unlock()
	q.emitAggregate()
	q.kick()
	return true
}

// CancelTask 按任务 ID 取消单个等待中或进行中的任务（不影响其余队列任务）。
func (q *Queue) CancelTask(id int64) bool {
	q.mu.Lock()
	gen := q.gen
	var target *Task
	for _, t := range q.tasks {
		t.lock()
		match := t.ID == id
		t.unlock()
		if match {
			target = t
			break
		}
	}
	if target == nil {
		q.mu.Unlock()
		return false
	}
	target.lock()
	state := target.State
	if state == StateWaiting {
		target.State = StateCancelled
		target.ErrorMsg = ""
		target.unlock()
		q.mu.Unlock()
		q.notifyFinished(target, gen, false)
		q.emitAggregate()
		q.kick()
		return true
	}
	target.unlock()
	cancel, isRunning := q.running[target]
	q.mu.Unlock()
	if isRunning && cancel != nil {
		cancel()
		return true
	}
	return false
}

// CancelAll 取消全部任务：运行中的在分块边界停止，等待中的直接标记终态。
func (q *Queue) CancelAll() {
	q.mu.Lock()
	gen := q.gen
	finished := make([]*Task, 0)
	for _, t := range q.tasks {
		t.lock()
		if t.State == StateWaiting {
			t.State = StateCancelled
			finished = append(finished, t)
		}
		t.unlock()
	}
	cancels := make([]context.CancelFunc, 0, len(q.running))
	for _, c := range q.running {
		cancels = append(cancels, c)
	}
	q.mu.Unlock()

	for _, c := range cancels {
		c() // 运行中的任务：ctx 取消，在分块边界停止
	}
	for _, t := range finished {
		q.notifyFinished(t, gen, false)
	}
	q.emitAggregate()
	q.kick()
}

// Clear 锁库时调用：静默停止全部任务、清空状态并彻底解绑会话/后端/执行器。
//
// 运行中的 goroutine 可能在分块边界后仍在收尾：置 draining 并递增 gen 后，
// 其终态不再触发任何回调；同时清空 Session/Backend/KDFSalt/runner，
// 确保锁库后任何误入任务都无法执行，并及时释放已锁密库连接闭包供 GC 回收。
func (q *Queue) Clear() {
	q.mu.Lock()
	q.gen++
	q.draining = true
	q.Session = nil
	q.Backend = nil
	q.KDFSalt = nil
	q.runner = nil
	cancels := make([]context.CancelFunc, 0, len(q.running))
	for _, c := range q.running {
		cancels = append(cancels, c)
	}
	q.tasks = nil
	q.running = map[*Task]context.CancelFunc{}
	q.mu.Unlock()

	for _, c := range cancels {
		c()
	}
	// 唤醒可能停在 <-q.notify 的 pump 协程，令其及时检查空状态退出而不常驻阻塞
	select {
	case q.notify <- struct{}{}:
	default:
	}
}

// ClearAndWait 清场取消全部任务并等待在飞 worker 退出（最多等待 timeout），
// 确保锁库/退出时句柄及时关闭、明文暂存清理不撞占用；全部退出返回 true，超时返回 false。
func (q *Queue) ClearAndWait(timeout time.Duration) bool {
	q.Clear()
	if timeout <= 0 {
		return true
	}
	done := make(chan struct{})
	go func() {
		q.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-time.After(timeout):
		return false
	}
}

// HasActive 是否有运行中或等待中的任务（自动锁定豁免用）。
func (q *Queue) HasActive() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.running) > 0 {
		return true
	}
	for _, t := range q.tasks {
		t.lock()
		active := t.State == StateWaiting
		t.unlock()
		if active {
			return true
		}
	}
	return false
}

// IsIdle 与 HasActive 相反。
func (q *Queue) IsIdle() bool { return !q.HasActive() }

// AllTasks 返回全部任务指针（按入队顺序；供绑定层按 ID 定位重试目标）。
// 调用方不得持有指针跨终态使用——任务可能被 Clear/RemoveFinished 回收，
// 定位后应立即完成操作。
func (q *Queue) AllTasks() []*Task {
	q.mu.Lock()
	defer q.mu.Unlock()
	out := make([]*Task, len(q.tasks))
	copy(out, q.tasks)
	return out
}

// FindByID 按任务 ID 定位任务指针；不存在返回 nil（任务已被回收/清除）。
func (q *Queue) FindByID(id int64) *Task {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, t := range q.tasks {
		t.lock()
		match := t.ID == id
		t.unlock()
		if match {
			return t
		}
	}
	return nil
}

// RemoveFinished 移除全部终态任务（done/failed/cancelled），任务列表
// 只保留可继续操作项。传输页「清空完成」按钮调用。
func (q *Queue) RemoveFinished() {
	q.mu.Lock()
	defer q.mu.Unlock()
	kept := q.tasks[:0]
	for _, t := range q.tasks {
		t.lock()
		finished := t.State == StateDone || t.State == StateFailed || t.State == StateCancelled
		t.unlock()
		if finished {
			continue
		}
		kept = append(kept, t)
	}
	q.tasks = kept
}

// UnfinishedTasks 未完成（waiting/running）的任务快照（供活跃态统计）。
func (q *Queue) UnfinishedTasks() []Task {
	q.mu.Lock()
	defer q.mu.Unlock()
	out := make([]Task, 0, len(q.tasks))
	for _, t := range q.tasks {
		snap := t.Snapshot()
		if snap.State == StateWaiting || snap.State == StateRunning {
			out = append(out, snap)
		}
	}
	return out
}

// ResumableTasks 返回所有可续传任务快照（含 waiting / running / failed），
// 确保弱网失败任务在锁库重连后仍可从续传横幅恢复，直至显式清空或成功。
func (q *Queue) ResumableTasks() []Task {
	q.mu.Lock()
	defer q.mu.Unlock()
	out := make([]Task, 0, len(q.tasks))
	for _, t := range q.tasks {
		snap := t.Snapshot()
		if snap.State == StateWaiting || snap.State == StateRunning || snap.State == StateFailed {
			out = append(out, snap)
		}
	}
	return out
}

// Aggregate 当前聚合进度（已完成字节, 总字节）。
func (q *Queue) Aggregate() (done, total int64) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.computeAggregateLocked()
}

// ---------------------------------------------------------------------------
// 内部调度
// ---------------------------------------------------------------------------

// kick 唤醒调度（幂等）：发通知 + 启动 pump goroutine。pump 内部单飞，
// 重复 kick 只会多创建几个立刻退出的 goroutine，无副作用。
func (q *Queue) kick() {
	select {
	case q.notify <- struct{}{}:
	default:
	}
	go q.pump()
}

// pump 是调度主循环：单飞（同一时刻至多一个），无活动任务即退出。
func (q *Queue) pump() {
	q.mu.Lock()
	if q.pumping {
		q.mu.Unlock()
		return
	}
	q.pumping = true
	q.mu.Unlock()
	defer func() {
		q.mu.Lock()
		q.pumping = false
		// 退出窗口竞态：pumping 置位期间若任务被加回 waiting（如失败重试
		// 的 kick 落在这轮 pump 退出后），这里兜底再唤醒一轮，避免任务
		// 滞留无人调度；未绑定且无运行任务时直接退出避免空转阻塞。
		bound := q.Session != nil && q.Backend != nil && q.runner != nil
		active := len(q.running) > 0 || (bound && q.hasWaitingLocked())
		q.mu.Unlock()
		if active {
			q.kick()
		}
	}()

	for q.pumpOnce() {
		<-q.notify
	}
}

// pumpOnce 补位一轮：并发未满时启动等待中的任务。返回是否有活任务。
func (q *Queue) pumpOnce() bool {
	q.mu.Lock()
	defer q.mu.Unlock()

	bound := q.Session != nil && q.Backend != nil && q.runner != nil
	for _, t := range q.tasks {
		if len(q.running) >= q.MaxConcurrent {
			break
		}
		t.lock()
		waiting := t.State == StateWaiting
		t.unlock()
		if !waiting {
			continue
		}
		if !bound {
			// 未绑定：不启动也不移除，等待 Bind 后 kick 再补位
			break
		}
		ctx, cancel := context.WithCancel(q.rootCtx)
		gen := q.gen
		q.running[t] = cancel
		t.lock()
		t.State = StateRunning
		t.unlock()
		q.wg.Add(1)
		go q.runOne(ctx, t, gen)
	}
	return len(q.running) > 0 || (bound && q.hasWaitingLocked())
}

func (q *Queue) hasWaitingLocked() bool {
	for _, t := range q.tasks {
		t.lock()
		w := t.State == StateWaiting
		t.unlock()
		if w {
			return true
		}
	}
	return false
}

// runOne 执行单个任务并落地终态（成功/失败/重试/取消）。
// 携带启动时的代际号 gen：若期间发生 Clear/Bind 切库，陈旧 worker 的一切状态写回与回调
// 均被静默忽略，彻底杜绝旧连接任务取消回调穿透到新密库并清空新库续传记录。
func (q *Queue) runOne(ctx context.Context, task *Task, gen uint64) {
	defer q.wg.Done()
	defer func() {
		if rec := recover(); rec != nil {
			q.finish(task, gen, false, fmt.Sprintf("传输任务内部异常: %v", rec), false)
		}
	}()
	// 启动前准备：统计总字节；失败（如源文件丢失）直接置 failed，不触发自动重试
	if err := q.prepare(ctx, task, gen); err != nil {
		q.finish(task, gen, false, err.Error(), false)
		return
	}

	report := func(p float64) {
		q.mu.Lock()
		stale := q.gen != gen
		q.mu.Unlock()
		if stale {
			return
		}
		q.report(task, p)
	}
	// 锁内取执行器快照再锁外调用：SetRunner 可在连接切换时并发替换，
	// 直接锁外读 q.runner 会与其构成数据竞争。
	q.mu.Lock()
	if q.gen != gen {
		q.mu.Unlock()
		return
	}
	runner := q.runner
	q.mu.Unlock()
	if runner == nil {
		// 防御分支：启动后被 Clear/SetRunner(nil) 介入 —— 按无法启动收尾，不重试。
		q.finish(task, gen, false, "队列未绑定执行器", false)
		return
	}
	err := runner(ctx, task, report)

	switch {
	case err == nil:
		q.finish(task, gen, true, "", false)
	case ctx.Err() != nil:
		// 取消（CancelAll/根 ctx 中断）：先置终态并完成终态回调，再释放 running 槽位，
		// 确保 IsIdle() 返回 true 时所有 OnTaskFinished 副作用（暂存回收/续传落盘）已执行完毕。
		q.mu.Lock()
		if q.gen != gen {
			q.mu.Unlock()
			return
		}
		q.mu.Unlock()
		task.lock()
		task.State = StateCancelled
		task.ErrorMsg = ""
		task.unlock()
		q.notifyFinished(task, gen, false)
		q.mu.Lock()
		if q.gen == gen {
			delete(q.running, task)
		}
		q.mu.Unlock()
		q.emitAggregate()
		q.kick()
	default:
		q.finish(task, gen, false, err.Error(), true)
	}
}

// finish 统一收尾：成功 → done；可重试失败 → 自动重试 1 次；其余 → failed。
func (q *Queue) finish(task *Task, gen uint64, success bool, errMsg string, retryable bool) {
	q.mu.Lock()
	if q.gen != gen {
		q.mu.Unlock()
		return
	}
	q.mu.Unlock()

	task.lock()
	if success {
		task.State = StateDone
		task.Progress = 1.0
		task.DoneBytes = task.TotalBytes
		task.ErrorMsg = ""
	} else {
		task.Progress = 0.0
		task.DoneBytes = 0
		task.ErrorMsg = errMsg
		if retryable && task.Retries < AutoRetries {
			// 自动重试一次（网络抖动容错）：回 waiting 后释放 running 槽位等待补位
			task.Retries++
			task.State = StateWaiting
			task.unlock()
			q.mu.Lock()
			if q.gen == gen {
				delete(q.running, task)
			}
			q.mu.Unlock()
			q.emitAggregate()
			q.kick()
			return
		}
		task.State = StateFailed
	}
	task.unlock()

	// 先完成终态回调再释放 running 槽位，确保 IsIdle()/HasActive() 与回调副作用严格同步
	q.notifyFinished(task, gen, success)
	q.mu.Lock()
	if q.gen == gen {
		delete(q.running, task)
	}
	q.mu.Unlock()
	q.emitAggregate()
	q.kick()
}

// prepare 启动前准备：上传统计本地大小，下载按远端大小减头估算。
// 错误表示任务无法启动（如源文件丢失），直接置 failed 不自动重试。
func (q *Queue) prepare(ctx context.Context, task *Task, gen uint64) error {
	if task.Direction == DirUpload {
		st, err := os.Stat(task.LocalPath)
		if err != nil {
			return err
		}
		task.lock()
		task.TotalBytes = st.Size()
		task.unlock()
		return nil
	}

	// 删除：无字节进度，进度走条目口径（ReportItems）。
	if task.Direction == DirDelete {
		task.lock()
		task.TotalBytes = 0
		task.DoneBytes = 0
		task.unlock()
		return nil
	}

	// 下载：仅当代际号仍匹配时读取当前 Backend，防止切库后探测到目标新库
	q.mu.Lock()
	if q.gen != gen {
		q.mu.Unlock()
		return context.Canceled
	}
	backend := q.Backend
	q.mu.Unlock()
	total := int64(0)
	if backend != nil {
		if size, err := backend.GetSize(ctx, task.RemotePath); err == nil {
			total = size - HeaderEstimate
			if total < 0 {
				total = 0
			}
		}
	}
	task.lock()
	task.TotalBytes = total
	task.unlock()
	return nil
}

// report 单任务进度更新（锁外回调）。
func (q *Queue) report(task *Task, p float64) {
	task.lock()
	if task.State != StateRunning {
		task.unlock()
		return // 终态后的迟到进度忽略
	}
	task.Progress = p
	task.DoneBytes = int64(p * float64(task.TotalBytes))
	task.unlock()
	q.notifyProgress(task)
	q.emitAggregate()
}

// ReportItems 更新条目型任务（删除）的已处理条目数并回调进度。
//
// total 传负数表示「总数仍未知」（过程中一直如此），传非负值则一并落定
// （执行器在成功收尾时把真实的 1:1 总数补上，界面才能从「已删 12 项」变成
// 「12 / 12 项」）。
//
// 不触发 emitAggregate：聚合是以字节为口径的，删除任务字节恒为 0，
// 每删一个条目就重算一遍全队列纯属浪费。
func (q *Queue) ReportItems(task *Task, done, total int) {
	task.lock()
	if task.State != StateRunning {
		task.unlock()
		return // 终态后的迟到进度忽略
	}
	task.DoneItems = done
	if total >= 0 {
		task.TotalItems = total
	}
	task.unlock()
	q.notifyProgress(task)
}

// notifyProgress 回调包装（draining 时不发）。
func (q *Queue) notifyProgress(task *Task) {
	q.mu.Lock()
	draining := q.draining
	cb := q.OnTaskProgress
	q.mu.Unlock()
	if !draining && cb != nil {
		cb(task)
	}
}

// notifyFinished 终态回调包装（draining 或代际过期时不发）。
func (q *Queue) notifyFinished(task *Task, gen uint64, success bool) {
	q.mu.Lock()
	stale := q.draining || q.gen != gen
	cb := q.OnTaskFinished
	q.mu.Unlock()
	if !stale && cb != nil {
		cb(task, success)
	}
}

// emitAggregate 按字节聚合全部任务进度并回调（完成的任务计满额）。
// 对照 transfer_queue.py:371-381。
func (q *Queue) emitAggregate() {
	q.mu.Lock()
	done, total := q.computeAggregateLocked()
	draining := q.draining
	cb := q.OnAggregate
	q.mu.Unlock()
	if !draining && cb != nil {
		cb(done, total)
	}
}

// computeAggregateLocked 按字节聚合未终结与成功任务；失败/取消任务不计入剩余字节，
// 避免任务失败或取消后 done < total 长期成立导致前端传输态永久卡死。
func (q *Queue) computeAggregateLocked() (done, total int64) {
	for _, t := range q.tasks {
		t.lock()
		switch t.State {
		case StateDone:
			total += t.TotalBytes
			done += t.TotalBytes
		case StateRunning, StateWaiting:
			total += t.TotalBytes
			done += t.DoneBytes
		}
		t.unlock()
	}
	return done, total
}
