package cachefile

import (
	"context"
	"net/netip"
	"path/filepath"
	"testing"

	"github.com/roseforljh/RayBox-rx/adapter"
	"github.com/roseforljh/RayBox-rx/option"
	"github.com/sagernet/sing/common/logger"
)

func newTestCacheFile(t *testing.T) *CacheFile {
	t.Helper()
	cf := New(context.Background(), logger.NOP(), option.CacheFileOptions{
		Path:        filepath.Join(t.TempDir(), "cache.db"),
		StoreFakeIP: true,
	})
	if err := cf.start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cf.database().Close()
	})
	return cf
}

func TestFakeIPMetadataPreservedOnRead(t *testing.T) {
	t.Parallel()
	cf := newTestCacheFile(t)
	meta := &adapter.FakeIPMetadata{
		Inet4Range:   netip.MustParsePrefix("198.18.0.0/16"),
		Inet4Current: netip.MustParseAddr("198.18.0.5"),
	}
	if err := cf.FakeIPSaveMetadata(meta); err != nil {
		t.Fatal(err)
	}
	first := cf.FakeIPMetadata()
	second := cf.FakeIPMetadata()
	if first == nil || second == nil || second.Inet4Current != meta.Inet4Current {
		t.Fatalf("metadata not preserved across reads: first=%v second=%v", first, second)
	}
}

func TestFakeIPStoreKeepsUpdatedReverseEntry(t *testing.T) {
	t.Parallel()
	cf := newTestCacheFile(t)
	addr1 := netip.MustParseAddr("198.18.0.2")
	addr2 := netip.MustParseAddr("198.18.0.3")
	if err := cf.FakeIPStore(addr1, "a.example"); err != nil {
		t.Fatal(err)
	}
	if err := cf.FakeIPStore(addr2, "a.example"); err != nil {
		t.Fatal(err)
	}
	// 复用 addr1 给 b.example 时，不能删除已经指向 addr2 的 a.example 反向映射
	if err := cf.FakeIPStore(addr1, "b.example"); err != nil {
		t.Fatal(err)
	}
	got, ok := cf.FakeIPLoadDomain("a.example", false)
	if !ok || got != addr2 {
		t.Fatalf("expected a.example -> %s, got %s (%v)", addr2, got, ok)
	}
	got, ok = cf.FakeIPLoadDomain("b.example", false)
	if !ok || got != addr1 {
		t.Fatalf("expected b.example -> %s, got %s (%v)", addr1, got, ok)
	}
}

func TestFakeIPReserveDeletesRangeAndPreservesOtherEntries(t *testing.T) {
	t.Parallel()
	cf := newTestCacheFile(t)
	a2 := netip.MustParseAddr("198.18.0.2")
	a3 := netip.MustParseAddr("198.18.0.3")
	a4 := netip.MustParseAddr("198.18.0.4")
	a6 := netip.MustParseAddr("fc00::2")

	for _, e := range []struct {
		addr   netip.Addr
		domain string
	}{
		{a2, "d2.example"},
		{a3, "d3.example"},
		{a4, "d4.example"},
		{a6, "d6.example"},
	} {
		if err := cf.FakeIPStore(e.addr, e.domain); err != nil {
			t.Fatal(err)
		}
	}

	// 回绕场景：删除 (a3, a2]，应清理 a4 和 a2，保留 a3 与 IPv6 的 a6
	meta := &adapter.FakeIPMetadata{
		Inet4Range:   netip.MustParsePrefix("198.18.0.0/29"),
		Inet6Range:   netip.MustParsePrefix("fc00::/120"),
		Inet4Current: a2,
		Inet6Current: a6,
	}
	if err := cf.FakeIPReserve(meta, a3, a2); err != nil {
		t.Fatal(err)
	}
	if _, ok := cf.FakeIPLoad(a2); ok {
		t.Fatal("expected a2 deleted")
	}
	if _, ok := cf.FakeIPLoad(a4); ok {
		t.Fatal("expected a4 deleted")
	}
	if _, ok := cf.FakeIPLoadDomain("d2.example", false); ok {
		t.Fatal("expected d2.example reverse deleted")
	}
	if _, ok := cf.FakeIPLoadDomain("d4.example", false); ok {
		t.Fatal("expected d4.example reverse deleted")
	}
	if d, ok := cf.FakeIPLoad(a3); !ok || d != "d3.example" {
		t.Fatalf("expected a3 preserved, got %q (%v)", d, ok)
	}
	if d, ok := cf.FakeIPLoad(a6); !ok || d != "d6.example" {
		t.Fatalf("expected a6 preserved, got %q (%v)", d, ok)
	}
	loadedMeta := cf.FakeIPMetadata()
	if loadedMeta == nil || loadedMeta.Inet4Current != a2 {
		t.Fatalf("unexpected saved metadata: %v", loadedMeta)
	}
}
