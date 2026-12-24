package fakeip

import (
	"context"
	"net/netip"
	"testing"

	"github.com/roseforljh/RayBox-rx/adapter"
	"github.com/sagernet/sing/common/logger"
)

type recordingStorage struct {
	*MemoryStorage
	reserves int
	resets   int
	lastMeta *adapter.FakeIPMetadata
}

func (s *recordingStorage) FakeIPReserve(metadata *adapter.FakeIPMetadata, _ netip.Addr, _ netip.Addr) error {
	s.reserves++
	copied := *metadata
	s.lastMeta = &copied
	return nil
}

func (s *recordingStorage) FakeIPReset() error {
	s.resets++
	return s.MemoryStorage.FakeIPReset()
}

func TestNewStoreValidatesHostBits(t *testing.T) {
	t.Parallel()
	invalid := []struct {
		v4 string
		v6 string
	}{
		{v4: "198.18.0.0/31"},
		{v4: "198.18.0.1/32"},
		{v6: "fc00::/127"},
		{v6: "fc00::1/128"},
	}
	for _, tc := range invalid {
		var p4, p6 netip.Prefix
		if tc.v4 != "" {
			p4 = netip.MustParsePrefix(tc.v4)
		}
		if tc.v6 != "" {
			p6 = netip.MustParsePrefix(tc.v6)
		}
		if _, err := NewStore(context.Background(), logger.NOP(), p4, p6); err == nil {
			t.Fatalf("expected error for v4=%q v6=%q", tc.v4, tc.v6)
		}
	}
	if _, err := NewStore(context.Background(), logger.NOP(), netip.MustParsePrefix("198.18.0.0/30"), netip.MustParsePrefix("fc00::/126")); err != nil {
		t.Fatalf("expected valid /30 and /126 prefixes: %v", err)
	}
}

func TestStoreReserveAndReset(t *testing.T) {
	t.Parallel()
	store, err := NewStore(context.Background(), logger.NOP(), netip.MustParsePrefix("198.18.0.0/30"), netip.Prefix{})
	if err != nil {
		t.Fatal(err)
	}
	storage := &recordingStorage{MemoryStorage: NewMemoryStorage()}
	store.storage = storage
	store.inet4.current = netip.MustParseAddr("198.18.0.1")
	store.inet4.reservedEnd = store.inet4.current

	ip1, err := store.Create("a.example", false)
	if err != nil {
		t.Fatal(err)
	}
	if ip1 != netip.MustParseAddr("198.18.0.2") {
		t.Fatalf("unexpected first ip: %s", ip1)
	}
	if storage.reserves != 1 {
		t.Fatalf("expected 1 reserve before first alloc, got %d", storage.reserves)
	}
	if err := store.Reset(); err != nil {
		t.Fatal(err)
	}
	if storage.resets != 1 || store.inet4.reservedCount != 0 || store.inet4.reservedEnd != store.inet4.current {
		t.Fatalf("reset did not clear reservation state: resets=%d count=%d end=%s cur=%s", storage.resets, store.inet4.reservedCount, store.inet4.reservedEnd, store.inet4.current)
	}
	ip2, err := store.Create("b.example", false)
	if err != nil {
		t.Fatal(err)
	}
	if ip2 != netip.MustParseAddr("198.18.0.2") || storage.reserves != 2 {
		t.Fatalf("expected wrap and second reserve: ip=%s reserves=%d", ip2, storage.reserves)
	}
}
