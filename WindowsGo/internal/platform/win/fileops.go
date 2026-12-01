//go:build windows

package win

import (
	"os"

	"golang.org/x/sys/windows"
)

// fsctlSetSparse 是 Windows NTFS 稀疏文件控制码（FSCTL_SET_SPARSE）。
const fsctlSetSparse uint32 = 0x000900C4

// ConfirmMessage 弹出阻塞式「是 / 否」确认框（默认焦点在「否」防误触），
// 供托盘退出前在有活跃传输任务时征询用户确认。
func ConfirmMessage(title, text string) bool {
	caption, err1 := windows.UTF16PtrFromString(title)
	body, err2 := windows.UTF16PtrFromString(text)
	if err1 != nil || err2 != nil {
		return true
	}
	// MB_YESNO(0x04) | MB_ICONWARNING(0x30) | MB_DEFBUTTON2(0x100) | MB_SYSTEMMODAL(0x1000)
	const flags = 0x04 | 0x30 | 0x100 | 0x1000
	const idYes = 6
	ret, err := windows.MessageBox(0, body, caption, flags)
	return err == nil && ret == idYes
}

// SetSparseFile 将新建/打开的缓存块文件标记为 NTFS 稀疏文件，
// 避免手机/网页端拖动大视频进度条 Seek 写入尾部时把中间未下载的空洞写实占满磁盘。
func SetSparseFile(f *os.File) error {
	if f == nil {
		return nil
	}
	var bytesReturned uint32
	return windows.DeviceIoControl(
		windows.Handle(f.Fd()),
		fsctlSetSparse,
		nil, 0,
		nil, 0,
		&bytesReturned,
		nil,
	)
}

// AtomicReplace 使用 Windows MoveFileExW 原子替换已存在目标文件，
// 消除传统「先 os.Remove 再 os.Rename」两步间进程崩溃导致元信息丢失的空窗。
func AtomicReplace(src, dst string) error {
	from, err := windows.UTF16PtrFromString(src)
	if err != nil {
		return err
	}
	to, err := windows.UTF16PtrFromString(dst)
	if err != nil {
		return err
	}
	return windows.MoveFileEx(from, to, windows.MOVEFILE_REPLACE_EXISTING|windows.MOVEFILE_WRITE_THROUGH)
}
