//go:build !windows

package win

import "os"

// ConfirmMessage 在非 Windows 平台默认返回 true（便于跨平台构建与单测）。
func ConfirmMessage(_, _ string) bool { return true }

// SetSparseFile 在 POSIX 文件系统原生支持稀疏文件，无需额外 ioctl。
func SetSparseFile(_ *os.File) error { return nil }

// AtomicReplace 在 POSIX 平台直接走原子 os.Rename。
func AtomicReplace(src, dst string) error { return os.Rename(src, dst) }
