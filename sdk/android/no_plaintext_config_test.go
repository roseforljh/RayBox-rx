package raybox

import (
	"os"
	"path/filepath"
	"testing"
)

type noopHandler struct{}

func (noopHandler) ServiceStop() error   { return nil }
func (noopHandler) ServiceReload() error { return nil }
func (noopHandler) GetSystemProxyStatus() (*SystemProxyStatus, error) {
	return &SystemProxyStatus{}, nil
}
func (noopHandler) SetSystemProxyEnabled(bool) error { return nil }
func (noopHandler) TriggerNativeCrash() error        { return nil }
func (noopHandler) WriteDebugMessage(string)         {}
func (noopHandler) ConnectSSHAgent() (int32, error)  { return -1, nil }

type noopPlatform struct {
	PlatformInterface
}

func (noopPlatform) LocalDNSTransport() LocalDNSTransport                       { return nil }
func (noopPlatform) UseProcFS() bool                                            { return false }
func (noopPlatform) RegisterMyInterface(string)                                 {}
func (noopPlatform) UnderNetworkExtension() bool                                { return false }
func (noopPlatform) IncludeAllNetworks() bool                                   { return false }
func (noopPlatform) UsePlatformAutoDetectInterfaceControl() bool                { return false }
func (noopPlatform) StartDefaultInterfaceMonitor(InterfaceUpdateListener) error { return nil }
func (noopPlatform) CloseDefaultInterfaceMonitor(InterfaceUpdateListener) error { return nil }
func (noopPlatform) StartNeighborMonitor(NeighborUpdateListener) error          { return nil }
func (noopPlatform) CloseNeighborMonitor(NeighborUpdateListener) error          { return nil }

// 回归门禁：无论调用方是否传开关，Setup 与 StartOrReloadService 均不得在磁盘残留明文配置或诊断报告。
func TestSetupAndStartLeaveNoPlaintextConfig(t *testing.T) {
	base := t.TempDir()
	working := filepath.Join(base, "working")
	tmp := filepath.Join(base, "tmp")
	if err := os.MkdirAll(working, 0o755); err != nil {
		t.Fatal(err)
	}
	legacyFiles := []string{
		filepath.Join(base, "configuration.json"),
		filepath.Join(working, "CrashReport-SimpleNet.log"),
		filepath.Join(working, "CrashReport-SimpleNet.log.old"),
		filepath.Join(working, "PlatformMetadata-SimpleNet.json"),
	}
	legacyDirs := []string{
		filepath.Join(working, "oom_draft"),
		filepath.Join(working, "oom_reports"),
		filepath.Join(working, "crash_reports"),
		filepath.Join(working, "power_draft"),
		filepath.Join(working, "power_reports"),
	}
	for _, f := range legacyFiles {
		if err := os.WriteFile(f, []byte(`{"secret":"vless"}`), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, d := range legacyDirs {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "configuration.json"), []byte(`{"secret":"vless"}`), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	if err := Setup(&SetupOptions{
		BasePath:           base,
		WorkingPath:        working,
		TempPath:           tmp,
		CrashReportSource:  "SimpleNet",
		OomKillerEnabled:   true,
		PowerReportEnabled: true,
	}); err != nil {
		t.Fatalf("Setup failed: %v", err)
	}

	for _, p := range append(legacyFiles, legacyDirs...) {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("Setup must remove legacy artifact: %s", p)
		}
	}

	srv, err := NewCommandServer(noopHandler{}, noopPlatform{})
	if err != nil {
		t.Fatalf("NewCommandServer failed: %v", err)
	}
	defer srv.Close()

	for i := 0; i < 2; i++ {
		if err := srv.StartOrReloadService(`{"outbounds":[{"type":"direct","tag":"direct"}]}`, &OverrideOptions{}); err != nil {
			t.Fatalf("start/reload %d: %v", i, err)
		}
		if _, err := os.Stat(legacyFiles[0]); !os.IsNotExist(err) {
			t.Fatalf("plaintext snapshot after start/reload %d: %v", i, err)
		}
	}
	if err := srv.CloseService(); err != nil {
		t.Fatal(err)
	}

	for _, p := range append(legacyFiles, legacyDirs...) {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("StartOrReloadService must not create artifact: %s", p)
		}
	}
}
