package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSafeZipPath(t *testing.T) {
	for _, path := range []string{"expert/agents/main.md", ".codebuddy-plugin/plugin.json"} {
		if _, err := safeZipPath(path); err != nil {
			t.Fatalf("safe path rejected: %s: %v", path, err)
		}
	}
	for _, path := range []string{"../outside", "/absolute", `C:\outside`} {
		if _, err := safeZipPath(path); err == nil {
			t.Fatalf("unsafe path accepted: %s", path)
		}
	}
}

func TestValidName(t *testing.T) {
	for _, name := range []string{"demo-expert", "expert2"} {
		if !validName(name) {
			t.Fatalf("valid name rejected: %s", name)
		}
	}
	for _, name := range []string{"A-bad", "-bad", "bad-", "../bad"} {
		if validName(name) {
			t.Fatalf("invalid name accepted: %s", name)
		}
	}
}

func TestInstallLockWaitsForCurrentInstall(t *testing.T) {
	root := t.TempDir()
	release, err := acquireInstallLock(root)
	if err != nil {
		t.Fatal(err)
	}

	go func() {
		time.Sleep(50 * time.Millisecond)
		release()
	}()
	secondRelease, err := acquireInstallLock(root)
	if err != nil {
		t.Fatal(err)
	}
	secondRelease()
}

// TestRenameTreeForInstallFallback：无占用场景下 renameTreeForInstall 等价于
// 普通 rename（跨平台兜底路径；Windows 占用场景的专项用例在 lock_windows_test.go）。
func TestRenameTreeForInstallFallback(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "old")
	dst := filepath.Join(root, "new")
	if err := os.Mkdir(src, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "f.txt"), []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := renameTreeForInstall(src, dst); err != nil {
		t.Fatalf("无占用改名失败：%v", err)
	}
	if _, err := os.Stat(filepath.Join(dst, "f.txt")); err != nil {
		t.Fatalf("改名后文件缺失：%v", err)
	}

	// 源不存在必须报错，且不能静默成功
	if err := renameTreeForInstall(filepath.Join(root, "missing"), filepath.Join(root, "dst2")); err == nil {
		t.Fatal("源目录不存在时应报错")
	}
}
