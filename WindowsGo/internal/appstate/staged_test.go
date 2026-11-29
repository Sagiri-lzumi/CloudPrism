package appstate

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/paths"
)

// TestIsStagedUploadPath 钉住「哪些本地路径属于浏览器上传暂存」的判据。
//
// 判据错一边都会出事：漏判 → 暂存明文永久留在 data/tmp；误判 → 删掉用户的
// 真实文件（包含恰好命名为 cp-upload-* 的用户目录）。两条都要覆盖。
func TestIsStagedUploadPath(t *testing.T) {
	dataDir := t.TempDir()
	t.Setenv("CLOUDPRISM_DATA_DIR", dataDir)
	tmp, ok := paths.TempDir(true)
	if !ok {
		t.Fatal("无法创建测试用自管临时目录")
	}
	outside := t.TempDir()

	stageRoot := filepath.Join(tmp, StagedUploadDirPrefix+"123456")
	cases := []struct {
		name  string
		local string
		want  bool
	}{
		{"暂存根下的一级文件", filepath.Join(stageRoot, "a.txt"), true},
		{"暂存根下的嵌套文件", filepath.Join(stageRoot, "photos", "2026", "a.jpg"), true},
		{"即便目录已不存在也认得出（按路径判据）", filepath.Join(stageRoot, "ghost.bin"), true},

		{"外部磁盘同名 cp-upload-* 用户目录绝不能误判", filepath.Join(outside, StagedUploadDirPrefix+"user", "secret.txt"), false},
		{"普通用户文件", filepath.Join(tmp, "photo.jpg"), false},
		{"下载落盘目录", filepath.Join(tmp, "downloads", "a.txt"), false},
		{"前缀相似但不是暂存根", filepath.Join(tmp, "cp-uploadX", "a.txt"), false},
		{"空路径", "", false},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := isStagedUploadPath(c.local); got != c.want {
				t.Fatalf("isStagedUploadPath(%q) = %v, 期望 %v", c.local, got, c.want)
			}
		})
	}
}

// TestReapStagedUpload 钉住回收行为：删文件 + 逐级回收空目录到暂存根，
// 但同批还有别的文件在传时不得提前删掉它们的父目录，且外部 cp-upload-* 绝不误删。
func TestReapStagedUpload(t *testing.T) {
	t.Run("嵌套目录全量回收", func(t *testing.T) {
		t.Setenv("CLOUDPRISM_DATA_DIR", t.TempDir())
		tmp, _ := paths.TempDir(true)
		root := filepath.Join(tmp, StagedUploadDirPrefix+"aaa")
		target := filepath.Join(root, "photos", "2026", "a.jpg")
		mustWriteFile(t, target, "x")

		reapStagedUpload(target)

		if _, err := os.Stat(target); !os.IsNotExist(err) {
			t.Fatalf("暂存文件应被删除，实际 Stat err=%v", err)
		}
		if _, err := os.Stat(root); !os.IsNotExist(err) {
			t.Fatalf("暂存根应被回收，实际 Stat err=%v", err)
		}
	})

	t.Run("同批仍有文件时不删父目录", func(t *testing.T) {
		t.Setenv("CLOUDPRISM_DATA_DIR", t.TempDir())
		tmp, _ := paths.TempDir(true)
		root := filepath.Join(tmp, StagedUploadDirPrefix+"bbb")
		done := filepath.Join(root, "photos", "a.jpg")
		other := filepath.Join(root, "photos", "b.jpg")
		mustWriteFile(t, done, "x")
		mustWriteFile(t, other, "y")

		reapStagedUpload(done)

		if _, err := os.Stat(done); !os.IsNotExist(err) {
			t.Fatalf("已完成的暂存文件应被删除")
		}
		if _, err := os.Stat(other); err != nil {
			t.Fatalf("同批其它文件不得被删: %v", err)
		}
		if _, err := os.Stat(filepath.Join(root, "photos")); err != nil {
			t.Fatalf("仍有文件占用时父目录不得被删: %v", err)
		}

		// 最后一个文件收尾后，目录链应被完整回收
		reapStagedUpload(other)
		if _, err := os.Stat(root); !os.IsNotExist(err) {
			t.Fatalf("收尾后暂存根应被回收，实际 err=%v", err)
		}
	})

	t.Run("非暂存路径与外部同名 cp-upload 目录一律不动", func(t *testing.T) {
		t.Setenv("CLOUDPRISM_DATA_DIR", t.TempDir())
		outside := t.TempDir()
		keep1 := filepath.Join(outside, "user", "important.txt")
		keep2 := filepath.Join(outside, StagedUploadDirPrefix+"myproject", "important.txt")
		mustWriteFile(t, keep1, "keep me")
		mustWriteFile(t, keep2, "keep me too")

		reapStagedUpload(keep1)
		reapStagedUpload(keep2)

		if _, err := os.Stat(keep1); err != nil {
			t.Fatalf("用户文件被误删: %v", err)
		}
		if _, err := os.Stat(keep2); err != nil {
			t.Fatalf("外部 cp-upload-* 用户源文件被误删: %v", err)
		}
	})

	t.Run("内层同名 cp-upload 目录不提前中止外层暂存根回收", func(t *testing.T) {
		t.Setenv("CLOUDPRISM_DATA_DIR", t.TempDir())
		tmp, _ := paths.TempDir(true)
		outer := filepath.Join(tmp, StagedUploadDirPrefix+"outer")
		target := filepath.Join(outer, StagedUploadDirPrefix+"inner", "a.txt")
		mustWriteFile(t, target, "payload")

		reapStagedUpload(target)

		if _, err := os.Stat(outer); !os.IsNotExist(err) {
			t.Fatalf("外层暂存根目录应一并被回收，实际 err=%v", err)
		}
		if _, err := os.Stat(tmp); err != nil {
			t.Fatalf("自管 tmp 根目录本身绝不得被删除: %v", err)
		}
	})
}

// mustWriteFile 建父目录并写文件，测试用。
func mustWriteFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("建目录失败: %v", err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("写文件失败: %v", err)
	}
}
