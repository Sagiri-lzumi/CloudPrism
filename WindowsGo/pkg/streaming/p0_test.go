package streaming

import (
	"fmt"
	"testing"
	"time"
)

// TestP0RegistryLookupCopyAndLRU 验证按值拷贝避免并发清零竞争，以及满容量 LRU 淘汰。
func TestP0RegistryLookupCopyAndLRU(t *testing.T) {
	reg := NewRegistry()
	var k [32]byte
	for i := range k {
		k[i] = byte(i + 1)
	}
	e := &Entry{
		Kind:       KindStream,
		Token:      "0123456789abcdef0123456789abcdef",
		RemotePath: "a.cpenc",
		Key:        k,
		Created:    time.Now(),
	}
	if _, err := reg.Add(e); err != nil {
		t.Fatal(err)
	}
	cp, ok := reg.Lookup(e.Token)
	if !ok {
		t.Fatal("Lookup 应命中")
	}
	reg.Revoke(e.Token)
	// 原条目已被清零，但按值拷贝的 cp.Key 必须保持完整无竞争
	if cp.Key != k {
		t.Fatal("Revoke 不应影响已拷贝出的副本密钥")
	}

	// 填满 MaxEntries 后再加一条，应淘汰最旧条目而不报错
	base := time.Now().Add(-time.Hour)
	for i := 0; i < MaxEntries; i++ {
		tok := fmt.Sprintf("%032x", i+1)
		if _, err := reg.Add(&Entry{
			Kind:       KindThumb,
			Token:      tok,
			RemotePath: fmt.Sprintf("p/%d", i),
			Created:    base.Add(time.Duration(i) * time.Millisecond),
		}); err != nil {
			t.Fatalf("第 %d 条注册失败: %v", i, err)
		}
	}
	if _, err := reg.Add(&Entry{
		Kind:       KindThumb,
		Token:      "ffffffffffffffffffffffffffffffff",
		RemotePath: "p/new",
		Created:    time.Now(),
	}); err != nil {
		t.Fatalf("满容量 LRU 淘汰失败: %v", err)
	}
	if reg.Len() != MaxEntries {
		t.Fatalf("LRU 淘汰后容量应为 %d，实得 %d", MaxEntries, reg.Len())
	}
}
