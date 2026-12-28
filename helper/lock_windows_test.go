//go:build windows

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// TestHelperCwdChildProcess 只作为其他用例的子进程运行：可选进入指定目录
// （cwd 占用形态）并可选持有一个无 FILE_SHARE_DELETE 的文件句柄（打开文件
// 占用形态），模拟 GMSCP-8075 的真实占用者（WorkBuddy 派生的 MCP server）。
// 父进程写 exit 标记或 60 秒超时后退出。
func TestHelperCwdChildProcess(t *testing.T) {
	lockDir := os.Getenv("EXPERTDOCK_TEST_CHILD_LOCK_DIR")
	openFile := os.Getenv("EXPERTDOCK_TEST_CHILD_OPEN_FILE")
	if lockDir == "" && openFile == "" {
		t.Skip("仅限子进程模式运行（父进程未设置 EXPERTDOCK_TEST_CHILD_* 环境变量）")
	}
	if lockDir != "" {
		if err := os.Chdir(lockDir); err != nil {
			t.Fatalf("子进程 chdir 失败：%v", err)
		}
	}
	if openFile != "" {
		// 不带 FILE_SHARE_DELETE 打开：这正是能阻止父目录 rename 的句柄形态
		handle, err := windows.CreateFile(
			windows.StringToUTF16Ptr(openFile),
			windows.GENERIC_READ,
			windows.FILE_SHARE_READ,
			nil,
			windows.OPEN_EXISTING,
			0,
			0,
		)
		if err != nil {
			t.Fatalf("子进程打开占用文件失败：%v", err)
		}
		defer windows.CloseHandle(handle)
	}
	if ready := os.Getenv("EXPERTDOCK_TEST_CHILD_READY"); ready != "" {
		if err := os.WriteFile(ready, []byte("ok"), 0o600); err != nil {
			t.Fatalf("子进程写 ready 标记失败：%v", err)
		}
	}
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(os.Getenv("EXPERTDOCK_TEST_CHILD_EXIT")); err == nil {
			os.Exit(0)
		}
		time.Sleep(100 * time.Millisecond)
	}
	os.Exit(1)
}

// spawnChildHolder 用测试二进制自身起一个占用子进程。
// 不用系统工具（cmd/ping 在 SystemRoot 下，属默认不结束名单），
// 测试二进制在 go-build 临时目录，落在名单外，杀得掉。
func spawnChildHolder(t *testing.T, lockDir, openFile string) (*exec.Cmd, string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("取测试二进制路径失败：%v", err)
	}
	ready := filepath.Join(t.TempDir(), "ready")
	exit := filepath.Join(t.TempDir(), "exit")
	cmd := exec.Command(exe, "-test.run=TestHelperCwdChildProcess")
	cmd.Env = append(os.Environ(),
		"EXPERTDOCK_TEST_CHILD_LOCK_DIR="+lockDir,
		"EXPERTDOCK_TEST_CHILD_OPEN_FILE="+openFile,
		"EXPERTDOCK_TEST_CHILD_READY="+ready,
		"EXPERTDOCK_TEST_CHILD_EXIT="+exit,
	)
	if err := cmd.Start(); err != nil {
		t.Fatalf("启动子进程失败：%v", err)
	}
	// 子进程兜底：测试结束前放行，避免孤儿进程拖 60 秒
	t.Cleanup(func() {
		_ = os.WriteFile(exit, []byte("bye"), 0o600)
		done := make(chan struct{})
		go func() { _ = cmd.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			_ = cmd.Process.Kill()
			<-done
		}
	})
	waitForFile(t, ready, 10*time.Second)
	return cmd, exit
}

func waitForFile(t *testing.T, path string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("等待标记文件超时：%s", path)
}

// allowSameExeChild 放行"同 exe 子进程"：生产逻辑把与自身同映像的进程视为
// 另一个 helper 实例而排除，测试里子进程就是测试二进制自身，须临时放行。
func allowSameExeChild(t *testing.T) {
	t.Helper()
	saved := selfExeExcludeOverride
	selfExeExcludeOverride = "\x00never-matches"
	t.Cleanup(func() { selfExeExcludeOverride = saved })
}

func lockerPIDs(lockers []lockerProcess) map[uint32]bool {
	result := make(map[uint32]bool, len(lockers))
	for _, lp := range lockers {
		result[lp.pid] = true
	}
	return result
}

// TestCwdLockersFindsCwdHolder：层1（PEB 走查）必须检出 cwd 在子树内的进程，
// 且不误报子树外进程。
func TestCwdLockersFindsCwdHolder(t *testing.T) {
	allowSameExeChild(t)
	root := t.TempDir()
	nested := filepath.Join(root, "plugins", "demo-expert")
	if err := os.MkdirAll(nested, 0o700); err != nil {
		t.Fatal(err)
	}
	outsideRoot := t.TempDir()

	insideCmd, _ := spawnChildHolder(t, nested, "")
	outsideCmd, outsideExit := spawnChildHolder(t, outsideRoot, "")

	found := lockerPIDs(cwdLockers(root))
	if !found[uint32(insideCmd.Process.Pid)] {
		t.Fatalf("cwd 层未检出子树内进程，结果：%v", found)
	}
	if found[uint32(outsideCmd.Process.Pid)] {
		t.Fatalf("cwd 层误报子树外进程，结果：%v", found)
	}
	_ = os.WriteFile(outsideExit, []byte("bye"), 0o600)
}

// TestHandleWalkLockersFindsOpenFileHolder：层2（句柄扫描）必须检出仅在树内
// 持有打开文件句柄（非 cwd）的进程——这是 cwd 层覆盖不了的形态。
func TestHandleWalkLockersFindsOpenFileHolder(t *testing.T) {
	allowSameExeChild(t)
	root := t.TempDir()
	nested := filepath.Join(root, "plugins", "demo-expert")
	if err := os.MkdirAll(nested, 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(nested, "server.log")
	if err := os.WriteFile(target, []byte("log"), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd, _ := spawnChildHolder(t, "", target) // cwd 不动，只开文件句柄

	found := lockerPIDs(handleWalkLockers(root))
	if !found[uint32(cmd.Process.Pid)] {
		t.Fatalf("句柄层未检出打开文件占用者，结果：%v", found)
	}
}

// TestRenameTreeForInstallRecoversFromLiveLocker：GMSCP-8075 直接回归用例——
// 占用者活着时裸 rename 必然失败（先证明缺陷存在），renameTreeForInstall
// 必须结束占用者并完成改名。
func TestRenameTreeForInstallRecoversFromLiveLocker(t *testing.T) {
	allowSameExeChild(t)
	root := t.TempDir()
	nested := filepath.Join(root, "plugins", "demo-expert")
	if err := os.MkdirAll(nested, 0o700); err != nil {
		t.Fatal(err)
	}
	payload := filepath.Join(nested, "plugin.json")
	if err := os.WriteFile(payload, []byte(`{"name":"demo-expert"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd, _ := spawnChildHolder(t, nested, "")

	backup := filepath.Join(filepath.Dir(filepath.Dir(nested)), ".expertdock-backups", "demo-expert-test")
	if err := os.MkdirAll(filepath.Dir(backup), 0o700); err != nil {
		t.Fatal(err)
	}
	// 前置证明：占用者活着，普通重试窗口（renameWithRetry 语义）救不了
	if err := renameWithRetry(nested, backup); err == nil {
		t.Fatal("预期裸 rename 被占用失败，但成功了——回归场景失效")
	}
	if err := renameTreeForInstall(nested, backup); err != nil {
		t.Fatalf("renameTreeForInstall 应结束占用者后完成改名，实际失败：%v", err)
	}
	if _, err := os.Stat(nested); !os.IsNotExist(err) {
		t.Fatalf("旧目录应已移走，stat=%v", err)
	}
	moved, err := os.ReadFile(filepath.Join(backup, "plugin.json"))
	if err != nil || string(moved) != `{"name":"demo-expert"}` {
		t.Fatalf("改名后内容不完整：err=%v data=%s", err, moved)
	}
	// 子进程应已被生产代码结束
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("占用者进程未被 renameTreeForInstall 结束")
	}
}

// TestSubtreeKillExclusionsDefault：默认不结束名单必须包含系统目录，
// 防止未来重构时误把强杀范围扩到系统组件。
func TestSubtreeKillExclusionsDefault(t *testing.T) {
	windir := os.Getenv("SystemRoot")
	if windir == "" {
		windir = `C:\Windows`
	}
	for _, prefix := range subtreeKillExclusions {
		if pathUnder(normalizeWinPath(windir), prefix) {
			return
		}
	}
	t.Fatalf("默认不结束名单应覆盖系统目录 %s，实际：%v", windir, subtreeKillExclusions)
}
