package storage

import (
	"testing"
	"time"
)

// TestBaiduEntryCacheDlinkSurvivesEntryRefresh 验证 5 分钟条目保鲜期过期后，
// 只要 fsid 未变且 dlink 仍在 6 小时保鲜期内，dlink 不会被误清（纯内存，不依赖 socket）。
func TestBaiduEntryCacheDlinkSurvivesEntryRefresh(t *testing.T) {
	c := newBaiduEntryCache()
	now := time.Now()
	c.items["/vault/video.cpenc"] = cachedEntry{
		fsid:       42,
		size:       1024,
		isdir:      false,
		dlink:      "https://d.pcs.baidu.com/file/abc?fid=42",
		dlinkValid: true,
		entryAt:    now.Add(-10 * time.Minute), // 超过 5 分钟条目 TTL
		dlinkAt:    now.Add(-1 * time.Hour),    // 仍在 6 小时 dlink TTL 内
	}

	if freshEntry(c.items["/vault/video.cpenc"].entryAt) {
		t.Fatal("10 分钟前的 entryAt 应判定为过期")
	}
	if freshDlink(c.items["/vault/video.cpenc"]) {
		t.Fatal("entryAt 已过期时 freshDlink 应为 false（需先复核 fsid）")
	}
	if !dlinkNotExpired(c.items["/vault/video.cpenc"]) {
		t.Fatal("1 小时前的 dlink 本身仍在 6 小时保鲜期内，dlinkNotExpired 应为 true")
	}

	// ListDir 回填同一 fsid：应刷新 entryAt 且完整保留原 dlink
	c.seedDir("/vault", []baiduEntry{
		{Name: "video.cpenc", IsDir: false, Size: 1024, FsID: 42},
		{Name: "new.cpenc", IsDir: false, Size: 2048, FsID: 99},
	})
	got := c.items["/vault/video.cpenc"]
	if !freshDlink(got) || got.dlink != "https://d.pcs.baidu.com/file/abc?fid=42" {
		t.Fatalf("fsid 未变时 seedDir 应保留有效 dlink，实得 %+v", got)
	}
	if gotNew, ok := c.items["/vault/new.cpenc"]; !ok || gotNew.fsid != 99 || gotNew.size != 2048 {
		t.Fatalf("seedDir 应写入新条目，实得 %+v (ok=%v)", gotNew, ok)
	}

	// 同名文件被替换为新 fsid=43：必须作废旧 dlink 防止读到旧内容
	c.seedDir("/vault", []baiduEntry{
		{Name: "video.cpenc", IsDir: false, Size: 4096, FsID: 43},
	})
	replaced := c.items["/vault/video.cpenc"]
	if replaced.dlinkValid || replaced.dlink != "" || replaced.fsid != 43 {
		t.Fatalf("fsid 变更后必须丢弃旧 dlink，实得 %+v", replaced)
	}
}
