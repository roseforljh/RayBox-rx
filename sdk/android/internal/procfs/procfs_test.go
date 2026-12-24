package procfs

import (
	"net/netip"
	"os"
	"path/filepath"
	"testing"
)

func TestSocketOwnerPrefersExactPeer(t *testing.T) {
	local, remote, uid, inode := netIndexOfLocal, netIndexOfRemote, netIndexOfUid, netIndexOfInode
	defer func() { netIndexOfLocal, netIndexOfRemote, netIndexOfUid, netIndexOfInode = local, remote, uid, inode }()
	netIndexOfLocal, netIndexOfRemote, netIndexOfUid, netIndexOfInode = 0, 1, 2, 3
	src := netip.MustParseAddrPort("192.0.2.5:3000")
	dst := netip.MustParseAddrPort("192.0.2.7:443")
	path := filepath.Join(t.TempDir(), "udp")
	table := "00000000:0BB8 00000000:0000 100 1\n" +
		formatSocketAddress(src) + " 00000000:0000 101 2\n" +
		formatSocketAddress(src) + " " + formatSocketAddress(dst) + " 102 3\n"
	if err := os.WriteFile(path, []byte(table), 0600); err != nil {
		t.Fatal(err)
	}
	for _, network := range []string{"tcp", "udp"} {
		if id, rank := searchSocketTable(path, network, src, dst); id != 102 || rank != 3 {
			t.Fatalf("%s: uid=%d rank=%d", network, id, rank)
		}
	}
	other := netip.MustParseAddrPort("192.0.2.8:443")
	if id, _ := searchSocketTable(path, "tcp", src, other); id != -1 {
		t.Fatal("matched a different TCP peer")
	}
	table = "00000000:0BB8 00000000:0000 100 1\n" + formatSocketAddress(src) + " " + formatSocketAddress(dst) + " 102 3\n"
	if err := os.WriteFile(path, []byte(table), 0600); err != nil {
		t.Fatal(err)
	}
	if id, _ := searchSocketTable(path, "udp", src, other); id != 100 {
		t.Fatalf("UDP wildcard lost to unrelated peer: %d", id)
	}
}
