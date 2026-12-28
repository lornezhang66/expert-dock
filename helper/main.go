package main

import (
	"archive/zip"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

var (
	apiBase       = "https://ed.lorne.top"
	helperVersion = "0.9.10"
)

// UI/通知/下载进度钩子：Windows GUI（ui_windows.go）运行时赋值；非 Windows（mac 无头）恒为 nil，
// writeStatus/notify/downloadVerified 走原有兜底路径。声明在跨平台文件，避免 main.go 引用平台私有符号。
var (
	uiStatusHook     func(state, message string)
	notifyHook       func(title, message string)
	downloadProgress func(done, total int64)
)

const (
	// 专家包下载上限：Worker 侧 MAX_UPLOAD_BYTES 同为 20MB，两端成对
	maxDownload = 20 << 20
	// helper 自更新包上限：更新 zip 含受管 Node 运行时（v0.9.x 已 40MB+），
	// 不能复用专家包的 20MB 上限（0.2.5 时代遗留，曾致自更新报"升级包元数据无效"）
	maxHelperUpdate = 96 << 20
	maxUnpacked     = 100 << 20
	maxFiles        = 1000
)

type metadata struct {
	Name        string `json:"name"`
	DisplayName string `json:"displayName"`
	Type        string `json:"type"`
	Version     string `json:"version"`
	SHA256      string `json:"sha256"`
	Size        int64  `json:"size"`
	DownloadURL string `json:"downloadUrl"`
	Error       string `json:"error"`
}

type manifest struct {
	Name       string `json:"name"`
	Version    string `json:"version"`
	ExpertType string `json:"expertType"`
}

func main() {
	if cleanup := os.Getenv("EXPERTDOCK_CLEANUP_DIR"); cleanup != "" {
		for attempt := 0; attempt < 20 && exists(cleanup); attempt++ {
			_ = os.RemoveAll(cleanup)
			if exists(cleanup) {
				time.Sleep(250 * time.Millisecond)
			}
		}
	}
	// 注意：takeOverLegacyInstall 绝不放在 main() 顶部——--version/--prepare-env 等
	// 工具调用（CI 校验、Inno Setup 安装步骤）会误触发迁移清扫，把发布 staging 目录
	// 里的 shim 当残留删掉（本仓库真实踩过）。迁移只在 GUI 常驻/安装入口做，见 runGUI。
	if base := os.Getenv("EXPERTDOCK_API_BASE"); base != "" {
		apiBase = strings.TrimRight(base, "/")
	}
	if len(os.Args) == 2 && os.Args[1] == "--version" {
		fmt.Println(helperVersion)
		return
	}
	if len(os.Args) == 2 && os.Args[1] == "--install-protocol" {
		fatal(registerProtocol())
		return
	}
	if len(os.Args) == 2 && os.Args[1] == "--sync-mcp" {
		// GMSCP-7877：常驻启动时同步一次（安装成功路径见 main() 尾部）
		syncWorkBuddyMcp()
		return
	}
	if len(os.Args) == 2 && os.Args[1] == "--prepare-env" {
		// 环境层：Setup/首装后单独触发也可用
		fatal(prepareHelperEnvironment())
		return
	}
	if len(os.Args) == 4 && os.Args[1] == "--replace" {
		fatal(replaceExecutable(os.Args[2], os.Args[3]))
		return
	}
	rawURL := ""
	for _, arg := range os.Args[1:] {
		if strings.HasPrefix(arg, "expertdock://") {
			rawURL = arg
			break
		}
	}
	if runtime.GOOS == "windows" {
		// v0.8.0 起 Windows 裸进程即 GUI：无 URL=常驻托盘；带 URL=进 GUI 跑安装流程
		runGUI(rawURL)
		return
	}
	if rawURL == "" {
		fatal(errors.New("用法：expertdock-helper expertdock://install?token=..."))
		return
	}
	// mac 由 Swift launcher 无头驱动：退出码语义保持（失败非零）
	if err := runInstallFlow(rawURL); err != nil {
		os.Exit(1)
	}
}

// runInstallFlow 完整安装序列：安装 → 状态 → 通知 → MCP 同步 → 环境准备。
// Windows GUI 在后台 goroutine 调用；mac 无头路径直接调用。
func runInstallFlow(rawURL string) error {
	writeStatus("installing", "正在安装专家…")
	message, err := install(rawURL)
	if err != nil {
		writeStatus("failed", err.Error())
		notify("ExpertDock 安装失败", err.Error())
		return err
	}
	writeStatus("ready", message)
	if message != "" {
		notify("ExpertDock", message)
		// GMSCP-7877：安装成功后刷一次 MCP 版本；失败只记日志，不回滚安装结果
		syncWorkBuddyMcp()
		// 环境层同理尽力而为：受管 Node 就位后 WorkBuddy 侧 MCP server 才有确定的 npx 运行时
		if envErr := prepareHelperEnvironment(); envErr != nil {
			helperLog("WARN", "环境", "运行环境准备失败（不影响本次安装）："+envErr.Error())
		}
	}
	return nil
}

func install(rawURL string) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme != "expertdock" || u.Host != "install" {
		return "", errors.New("无效的 ExpertDock 安装链接")
	}
	token := u.Query().Get("token")
	if len(token) < 20 || len(token) > 128 || strings.ContainsAny(token, "/\\") {
		return "", errors.New("无效的分享 Token")
	}

	if u.Query().Get("skip_update") != "1" {
		if updated, updateErr := maybeSelfUpdate(rawURL); updateErr != nil {
			fmt.Printf("ExpertDock 自动升级检查跳过：%v\n", updateErr)
		} else if updated {
			return "", nil
		}
	}

	workBuddy, pluginDir, err := scanWorkBuddy()
	if err != nil {
		return "", err
	}
	releaseLock, err := acquireInstallLock(workBuddy)
	if err != nil {
		return "", err
	}
	defer releaseLock()

	meta, err := fetchMetadata(token)
	if err != nil {
		return "", err
	}
	if !validName(meta.Name) || meta.Size < 1 || meta.Size > maxDownload {
		return "", errors.New("服务端返回了无效的专家元数据")
	}
	if meta.DisplayName == "" {
		meta.DisplayName = meta.Name
	}
	target := filepath.Join(pluginDir, meta.Name)
	if installationHealthy(workBuddy, target, meta) {
		return fmt.Sprintf("%s（%s）已经安装且检查正常，无需重复操作。", meta.DisplayName, meta.Version), nil
	}

	zipPath, err := download(meta)
	if err != nil {
		return "", err
	}
	defer os.Remove(zipPath)

	stage := filepath.Join(pluginDir, ".expertdock-tmp-"+randomID())
	if err := os.MkdirAll(stage, 0o700); err != nil {
		return "", fmt.Errorf("创建临时目录：%w", err)
	}
	defer os.RemoveAll(stage)
	if err := extractAndValidate(zipPath, stage, meta); err != nil {
		return "", err
	}
	backup := ""
	if _, err := os.Stat(target); err == nil {
		backupDir := filepath.Join(filepath.Dir(pluginDir), ".expertdock-backups")
		if err := os.MkdirAll(backupDir, 0o700); err != nil {
			return "", fmt.Errorf("创建备份目录：%w", err)
		}
		backup = filepath.Join(backupDir, meta.Name+"-"+time.Now().Format("20060102-150405")+"-"+randomID())
		// 旧目录树可能被运行中的 MCP server 占用（GMSCP-8075），必须走解锁重试
		if err := renameTreeForInstall(target, backup); err != nil {
			return "", fmt.Errorf("备份旧版本：%w", err)
		}
	}

	if err := renameWithRetry(stage, target); err != nil {
		restore(target, backup)
		return "", fmt.Errorf("安装专家文件：%w", err)
	}
	if err := registerLocalPlugin(workBuddy, target, meta); err != nil {
		restore(target, backup)
		return "", fmt.Errorf("WorkBuddy 注册失败，已回滚：%w", err)
	}
	if backup != "" {
		_ = os.RemoveAll(backup)
	}
	return fmt.Sprintf("%s（%s）安装并检查完成。请重启或刷新 WorkBuddy。", meta.DisplayName, meta.Version), nil
}

func scanWorkBuddy() (root, pluginDir string, err error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", "", fmt.Errorf("读取用户目录：%w", err)
	}
	candidate := filepath.Join(home, ".workbuddy")
	if !isDir(candidate) || !isDir(filepath.Join(candidate, "plugins")) || (!exists(filepath.Join(candidate, "workbuddy.db")) && !isDir(filepath.Join(candidate, "app"))) {
		return "", "", errors.New("无法可靠识别 WorkBuddy 用户目录；未写入任何文件")
	}
	realHome, _ := filepath.EvalSymlinks(home)
	realRoot, err := filepath.EvalSymlinks(candidate)
	if err != nil || (realRoot != realHome && !strings.HasPrefix(realRoot, realHome+string(os.PathSeparator))) {
		return "", "", errors.New("WorkBuddy 用户目录路径不可信；未写入任何文件")
	}
	plugins := filepath.Join(realRoot, "plugins", "marketplaces", "my-experts", "plugins")
	if err := os.MkdirAll(plugins, 0o700); err != nil {
		return "", "", fmt.Errorf("创建私域专家目录：%w", err)
	}
	return realRoot, plugins, nil
}

type fileSnapshot struct {
	path    string
	data    []byte
	mode    os.FileMode
	existed bool
}

func acquireInstallLock(workBuddy string) (func(), error) {
	lock := filepath.Join(workBuddy, ".expertdock-install.lock")
	deadline := time.Now().Add(10 * time.Minute)
	for time.Now().Before(deadline) {
		if err := os.Mkdir(lock, 0o700); err == nil {
			_ = os.WriteFile(filepath.Join(lock, "owner"), []byte(fmt.Sprintf("pid=%d\ntime=%s\n", os.Getpid(), time.Now().UTC().Format(time.RFC3339))), 0o600)
			return func() { _ = os.RemoveAll(lock) }, nil
		} else if !os.IsExist(err) {
			return nil, fmt.Errorf("创建安装锁：%w", err)
		}
		info, statErr := os.Stat(lock)
		if statErr == nil && time.Since(info.ModTime()) > 10*time.Minute {
			if removeErr := os.RemoveAll(lock); removeErr == nil {
				continue
			}
		}
		time.Sleep(250 * time.Millisecond)
	}
	return nil, errors.New("等待另一个 ExpertDock 安装完成超时；请重试")
}

func registerLocalPlugin(workBuddy, sourceDir string, meta metadata) (err error) {
	marketplaceRoot := filepath.Join(workBuddy, "plugins", "marketplaces", "my-experts")
	marketplaceFile := filepath.Join(marketplaceRoot, ".codebuddy-plugin", "marketplace.json")
	registryFile := filepath.Join(workBuddy, "plugins", "installed_plugins.json")
	settingsFile := filepath.Join(workBuddy, "settings.json")
	files, err := takeSnapshots(marketplaceFile, registryFile, settingsFile)
	if err != nil {
		return err
	}

	cacheRoot := filepath.Join(workBuddy, "plugins", "cache", "my-experts", meta.Name)
	cacheTarget := filepath.Join(cacheRoot, meta.Version)
	cacheStage := filepath.Join(cacheRoot, ".staging-"+randomID())
	cacheBackup := filepath.Join(cacheRoot, ".backup-"+randomID())
	backupExists := false
	cacheTouched := false
	committed := false
	defer func() {
		_ = os.RemoveAll(cacheStage)
		if committed {
			_ = os.RemoveAll(cacheBackup)
			return
		}
		if cacheTouched {
			_ = os.RemoveAll(cacheTarget)
			if backupExists {
				_ = renameWithRetry(cacheBackup, cacheTarget)
			}
		}
		_ = restoreSnapshots(files)
	}()

	if err := updateMarketplaceManifest(marketplaceFile, meta); err != nil {
		return err
	}
	if err := copyTree(sourceDir, cacheStage); err != nil {
		return fmt.Errorf("创建插件缓存：%w", err)
	}
	if err := validateInstalledManifest(cacheStage, meta); err != nil {
		return err
	}
	if exists(cacheTarget) {
		// 缓存目录是 MCP server 的运行时落点，同样可能被占用（GMSCP-8075）
		if err := renameTreeForInstall(cacheTarget, cacheBackup); err != nil {
			return fmt.Errorf("备份旧缓存：%w", err)
		}
		backupExists = true
		cacheTouched = true
	}
	if err := renameWithRetry(cacheStage, cacheTarget); err != nil {
		return fmt.Errorf("发布插件缓存：%w", err)
	}
	cacheTouched = true
	if err := updateInstalledRegistry(registryFile, meta, cacheTarget); err != nil {
		return err
	}
	if err := updateEnabledPlugins(settingsFile, meta.Name); err != nil {
		return err
	}
	if err := verifyRegistration(marketplaceFile, registryFile, settingsFile, cacheTarget, meta); err != nil {
		return err
	}
	committed = true
	return nil
}

func takeSnapshots(paths ...string) ([]fileSnapshot, error) {
	result := make([]fileSnapshot, 0, len(paths))
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if os.IsNotExist(err) {
			result = append(result, fileSnapshot{path: path})
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("备份 %s：%w", path, err)
		}
		info, err := os.Stat(path)
		if err != nil {
			return nil, err
		}
		result = append(result, fileSnapshot{path: path, data: data, mode: info.Mode().Perm(), existed: true})
	}
	return result, nil
}

func restoreSnapshots(files []fileSnapshot) error {
	var first error
	for i := len(files) - 1; i >= 0; i-- {
		file := files[i]
		var err error
		if file.existed {
			err = writeFileAtomic(file.path, file.data, file.mode)
		} else {
			err = os.Remove(file.path)
			if os.IsNotExist(err) {
				err = nil
			}
		}
		if err != nil && first == nil {
			first = err
		}
	}
	return first
}

func readJSONObject(path string) (map[string]any, error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return map[string]any{}, nil
	}
	if err != nil {
		return nil, err
	}
	var value map[string]any
	if err := json.Unmarshal(data, &value); err != nil || value == nil {
		return nil, fmt.Errorf("%s 不是有效 JSON，请先修复，ExpertDock 未覆盖该文件", path)
	}
	return value, nil
}

func writeJSONAtomic(path string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return writeFileAtomic(path, data, 0o600)
}

func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	temp, err := os.CreateTemp(filepath.Dir(path), ".expertdock-write-*")
	if err != nil {
		return err
	}
	tempPath := temp.Name()
	defer os.Remove(tempPath)
	if _, err = temp.Write(data); err == nil {
		err = temp.Sync()
	}
	if closeErr := temp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err := os.Chmod(tempPath, mode); err != nil {
		return err
	}
	old := path + ".expertdock-replaced-" + randomID()
	hadOld := exists(path)
	if hadOld {
		if err := renameWithRetry(path, old); err != nil {
			return err
		}
	}
	if err := renameWithRetry(tempPath, path); err != nil {
		if hadOld {
			_ = renameWithRetry(old, path)
		}
		return err
	}
	if hadOld {
		_ = os.Remove(old)
	}
	return nil
}

func updateMarketplaceManifest(path string, meta metadata) error {
	manifest, err := readJSONObject(path)
	if err != nil {
		return err
	}
	if _, ok := manifest["name"]; !ok {
		manifest["name"] = "my-experts"
	}
	if _, ok := manifest["description"]; !ok {
		manifest["description"] = "my-experts marketplace (managed by ExpertDock)"
	}
	plugins, ok := manifest["plugins"].([]any)
	if manifest["plugins"] != nil && !ok {
		return errors.New("my-experts marketplace.json 的 plugins 必须是数组")
	}
	entry := map[string]any{"name": meta.Name, "source": "./plugins/" + meta.Name, "description": meta.Name + " installed by ExpertDock"}
	replaced := false
	for i, raw := range plugins {
		plugin, _ := raw.(map[string]any)
		if plugin != nil && (plugin["name"] == meta.Name || plugin["source"] == "./plugins/"+meta.Name) {
			plugins[i] = entry
			replaced = true
			break
		}
	}
	if !replaced {
		plugins = append(plugins, entry)
	}
	manifest["plugins"] = plugins
	return writeJSONAtomic(path, manifest)
}

func updateInstalledRegistry(path string, meta metadata, installPath string) error {
	registry, err := readJSONObject(path)
	if err != nil {
		return err
	}
	if _, ok := registry["version"]; !ok {
		registry["version"] = 2
	}
	plugins, ok := registry["plugins"].(map[string]any)
	if registry["plugins"] != nil && !ok {
		return errors.New("installed_plugins.json 的 plugins 必须是对象")
	}
	if plugins == nil {
		plugins = map[string]any{}
	}
	id := meta.Name + "@my-experts"
	records, ok := plugins[id].([]any)
	if plugins[id] != nil && !ok {
		return fmt.Errorf("installed_plugins.json 中 %s 必须是数组", id)
	}
	next := make([]any, 0, len(records)+1)
	installedAt := time.Now().UTC().Format(time.RFC3339)
	for _, raw := range records {
		record, _ := raw.(map[string]any)
		if record != nil && record["scope"] == "user" {
			if value, ok := record["installedAt"].(string); ok && value != "" {
				installedAt = value
			}
			continue
		}
		next = append(next, raw)
	}
	next = append(next, map[string]any{
		"scope": "user", "installPath": installPath, "version": meta.Version,
		"installedAt": installedAt, "lastUpdated": time.Now().UTC().Format(time.RFC3339),
	})
	plugins[id] = next
	registry["plugins"] = plugins
	return writeJSONAtomic(path, registry)
}

func updateEnabledPlugins(path, name string) error {
	settings, err := readJSONObject(path)
	if err != nil {
		return err
	}
	enabled, ok := settings["enabledPlugins"].(map[string]any)
	if settings["enabledPlugins"] != nil && !ok {
		return errors.New("settings.json 的 enabledPlugins 必须是对象")
	}
	if enabled == nil {
		enabled = map[string]any{}
	}
	enabled[name+"@my-experts"] = true
	settings["enabledPlugins"] = enabled
	return writeJSONAtomic(path, settings)
}

func verifyRegistration(marketplaceFile, registryFile, settingsFile, cacheTarget string, meta metadata) error {
	if err := validateInstalledManifest(cacheTarget, meta); err != nil {
		return fmt.Errorf("缓存回读校验失败：%w", err)
	}
	marketplace, err := readJSONObject(marketplaceFile)
	if err != nil {
		return err
	}
	found := false
	if plugins, ok := marketplace["plugins"].([]any); ok {
		for _, raw := range plugins {
			plugin, _ := raw.(map[string]any)
			if plugin != nil && plugin["name"] == meta.Name && plugin["source"] == "./plugins/"+meta.Name {
				found = true
			}
		}
	}
	if !found {
		return errors.New("市场清单回读校验失败")
	}
	registry, err := readJSONObject(registryFile)
	if err != nil {
		return err
	}
	plugins, _ := registry["plugins"].(map[string]any)
	records, ok := plugins[meta.Name+"@my-experts"].([]any)
	registered := false
	if ok {
		for _, raw := range records {
			record, _ := raw.(map[string]any)
			if record != nil && record["scope"] == "user" && record["version"] == meta.Version && record["installPath"] == cacheTarget {
				registered = true
			}
		}
	}
	if !registered {
		return errors.New("安装登记表回读校验失败")
	}
	settings, err := readJSONObject(settingsFile)
	if err != nil {
		return err
	}
	enabled, _ := settings["enabledPlugins"].(map[string]any)
	if enabled[meta.Name+"@my-experts"] != true {
		return errors.New("插件启用状态回读校验失败")
	}
	return nil
}

func validateInstalledManifest(root string, meta metadata) error {
	data, err := os.ReadFile(filepath.Join(root, ".codebuddy-plugin", "plugin.json"))
	if err != nil {
		return fmt.Errorf("读取已安装 plugin.json：%w", err)
	}
	var plugin manifest
	if err := json.Unmarshal(data, &plugin); err != nil || plugin.Name != meta.Name || plugin.Version != meta.Version {
		return errors.New("已安装 plugin.json 与下载元数据不一致")
	}
	return nil
}

func copyFile(source, target string, mode os.FileMode) error {
	src, err := os.Open(source)
	if err != nil {
		return err
	}
	defer src.Close()
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return err
	}
	dst, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(dst, src)
	if syncErr := dst.Sync(); copyErr == nil {
		copyErr = syncErr
	}
	if closeErr := dst.Close(); copyErr == nil {
		copyErr = closeErr
	}
	return copyErr
}

func copyTree(source, target string) error {
	return filepath.WalkDir(source, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(source, path)
		if err != nil {
			return err
		}
		destination := filepath.Join(target, rel)
		if entry.IsDir() {
			return os.MkdirAll(destination, 0o700)
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("不支持的文件类型：%s", rel)
		}
		if err := os.MkdirAll(filepath.Dir(destination), 0o700); err != nil {
			return err
		}
		src, err := os.Open(path)
		if err != nil {
			return err
		}
		dst, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, info.Mode().Perm())
		if err != nil {
			src.Close()
			return err
		}
		_, copyErr := io.Copy(dst, src)
		if syncErr := dst.Sync(); copyErr == nil {
			copyErr = syncErr
		}
		src.Close()
		dst.Close()
		return copyErr
	})
}

func renameWithRetry(oldPath, newPath string) error {
	var err error
	for attempt := 0; attempt < 5; attempt++ {
		err = os.Rename(oldPath, newPath)
		if err == nil {
			return nil
		}
		time.Sleep(time.Duration(attempt+1) * 100 * time.Millisecond)
	}
	return err
}

// installRenameRetryWindow 是 renameTreeForInstall 结束占用者后的重试窗口。
// 比快速路径的 ~1.5s 宽裕得多：覆盖句柄释放延迟与零星瞬时占用。
const installRenameRetryWindow = 8 * time.Second

func renameWithRetryWindow(oldPath, newPath string, window time.Duration) error {
	deadline := time.Now().Add(window)
	var err error
	for {
		err = os.Rename(oldPath, newPath)
		if err == nil {
			return nil
		}
		if !time.Now().Before(deadline) {
			return err
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// renameTreeForInstall 供安装路径改名旧目录树使用（GMSCP-8075）。
// 旧专家的 MCP server 等常驻进程持有目录树内句柄（cwd 也算）时，Windows
// 直接拒绝 rename，~1.5s 的快速重试对常驻进程无效，用户被 "Access is denied"
// 永久卡死。失败后：扫描子树占用者 → 结束可结束的（系统目录进程除外）→
// 更长窗口重试；仍失败则点名占用进程，让用户知道该关什么。
// stage 类"本进程刚创建"的目录不走这里——它们不可能有占用者。
func renameTreeForInstall(oldPath, newPath string) error {
	if err := renameWithRetry(oldPath, newPath); err == nil {
		return nil
	}
	if _, statErr := os.Stat(oldPath); statErr != nil {
		// 旧目录已不存在：解锁无对象，重试也不会成，直接透传错误
		return statErr
	}
	blocked := releaseSubtreeLocks(oldPath)
	if err := renameWithRetryWindow(oldPath, newPath, installRenameRetryWindow); err == nil {
		return nil
	} else if len(blocked) > 0 {
		return fmt.Errorf("目录被 %s 占用，已尝试结束仍未释放；请退出相关程序（通常是 WorkBuddy 或它启动的进程）后重试", strings.Join(blocked, "、"))
	}
	return errors.New("目录持续被占用无法改名；请重启 WorkBuddy 或稍后重试")
}

type helperUpdate struct {
	Version     string `json:"version"`
	SHA256      string `json:"sha256"`
	Size        int64  `json:"size"`
	DownloadURL string `json:"downloadUrl"`
}

func maybeSelfUpdate(rawURL string) (bool, error) {
	platform := ""
	switch runtime.GOOS {
	case "darwin":
		platform = "macos"
	case "windows":
		platform = "windows"
	default:
		return false, nil
	}
	response, err := getWithRetry(apiBase + "/api/helper/latest/" + platform)
	if err != nil {
		return false, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return false, fmt.Errorf("升级检查返回 HTTP %d", response.StatusCode)
	}
	var update helperUpdate
	if err := json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&update); err != nil {
		return false, errors.New("升级信息无效")
	}
	if !versionGreater(update.Version, helperVersion) {
		return false, nil
	}
	if update.Size < 1 || update.Size > maxHelperUpdate || len(update.SHA256) != 64 {
		return false, errors.New("升级包元数据无效")
	}
	base, _ := url.Parse(apiBase)
	downloadURL, err := url.Parse(update.DownloadURL)
	if err != nil || downloadURL.Scheme != "https" || downloadURL.Host != base.Host {
		return false, errors.New("升级包地址不可信")
	}
	archive, err := downloadVerified(update.DownloadURL, update.SHA256, update.Size, "expertdock-update-*.zip", maxHelperUpdate)
	if err != nil {
		return false, fmt.Errorf("下载 Helper 升级包：%w", err)
	}
	defer os.Remove(archive)
	staging, err := os.MkdirTemp("", "expertdock-update-*")
	if err != nil {
		return false, err
	}
	if err := extractUpdateArchive(archive, staging); err != nil {
		os.RemoveAll(staging)
		return false, err
	}
	if runtime.GOOS == "windows" {
		newExecutable := filepath.Join(staging, "expertdock-helper.exe")
		if !exists(newExecutable) {
			os.RemoveAll(staging)
			return false, errors.New("Windows 升级包缺少 expertdock-helper.exe")
		}
		current, _ := os.Executable()
		command := exec.Command(newExecutable, "--replace", current, rawURL)
		if err := command.Start(); err != nil {
			os.RemoveAll(staging)
			return false, err
		}
		return true, nil
	}

	current, _ := os.Executable()
	appRoot := filepath.Dir(filepath.Dir(filepath.Dir(current)))
	if filepath.Ext(appRoot) != ".app" {
		os.RemoveAll(staging)
		return false, errors.New("当前 Helper 不是标准 macOS 应用包，跳过自动升级")
	}
	newApp := filepath.Join(staging, "ExpertDock Helper.app")
	if !isDir(newApp) {
		os.RemoveAll(staging)
		return false, errors.New("macOS 升级包缺少 ExpertDock Helper.app")
	}
	script, err := os.CreateTemp("", "expertdock-update-*.sh")
	if err != nil {
		os.RemoveAll(staging)
		return false, err
	}
	scriptText := `#!/bin/sh
sleep 2
old="$1"
new="$2"
url="$3"
retry="${url}&skip_update=1"
backup="${old}.expertdock-old"
rm -rf "$backup"
if ! mv "$old" "$backup"; then open "$retry"; rm -rf "$(dirname "$new")"; rm -f "$0"; exit 0; fi
if ! mv "$new" "$old"; then mv "$backup" "$old"; open "$retry"; rm -rf "$(dirname "$new")"; rm -f "$0"; exit 0; fi
rm -rf "$backup" "$(dirname "$new")"
open "$retry"
rm -f "$0"
`
	if _, err = script.WriteString(scriptText); err == nil {
		err = script.Close()
	} else {
		script.Close()
	}
	if err != nil {
		os.Remove(script.Name())
		os.RemoveAll(staging)
		return false, err
	}
	if err := os.Chmod(script.Name(), 0o700); err != nil {
		return false, err
	}
	if err := exec.Command("/bin/sh", script.Name(), appRoot, newApp, rawURL).Start(); err != nil {
		return false, err
	}
	return true, nil
}

func replaceExecutable(oldExecutable, rawURL string) error {
	current, err := os.Executable()
	if err != nil {
		return err
	}
	retryURL := rawURL + "&skip_update=1"
	// v0.8.0 起删除 0.2.5 时代的 helper-ui.ps1 重装分支：Go 版启动即清扫 stub，该分支永不为真，
	// 且一旦误触发会在 LOCALAPPDATA 外再拉起一份进程——直接走下方通用换名替换路径。
	staged := oldExecutable + ".expertdock-new"
	backup := oldExecutable + ".expertdock-old"
	_ = os.Remove(staged)
	_ = os.Remove(backup)
	if err := copyFile(current, staged, 0o700); err != nil {
		command := exec.Command(oldExecutable, retryURL)
		_ = command.Start()
		return nil
	}
	var renameErr error
	for attempt := 0; attempt < 40; attempt++ {
		renameErr = os.Rename(oldExecutable, backup)
		if renameErr == nil {
			break
		}
		time.Sleep(250 * time.Millisecond)
	}
	if renameErr != nil {
		command := exec.Command(oldExecutable, retryURL)
		_ = command.Start()
		return nil
	}
	if err := os.Rename(staged, oldExecutable); err != nil {
		_ = os.Rename(backup, oldExecutable)
		command := exec.Command(oldExecutable, retryURL)
		_ = command.Start()
		return nil
	}
	_ = os.Remove(backup)
	command := exec.Command(oldExecutable, retryURL)
	command.Env = append(os.Environ(), "EXPERTDOCK_CLEANUP_DIR="+filepath.Dir(current))
	return command.Start()
}

func extractUpdateArchive(archivePath, target string) error {
	archive, err := zip.OpenReader(archivePath)
	if err != nil {
		return errors.New("Helper 升级包不是有效 ZIP")
	}
	defer archive.Close()
	if len(archive.File) == 0 || len(archive.File) > maxFiles {
		return errors.New("Helper 升级包文件数量不合法")
	}
	var total uint64
	for _, file := range archive.File {
		name, err := safeZipPath(file.Name)
		if err != nil {
			return err
		}
		if file.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("Helper 升级包不允许符号链接：%s", name)
		}
		total += file.UncompressedSize64
		if total > maxUnpacked {
			return errors.New("Helper 升级包解压后超过 100 MB")
		}
		destination := filepath.Join(target, filepath.FromSlash(name))
		if file.FileInfo().IsDir() {
			if err := os.MkdirAll(destination, 0o700); err != nil {
				return err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(destination), 0o700); err != nil {
			return err
		}
		src, err := file.Open()
		if err != nil {
			return err
		}
		mode := file.Mode().Perm()
		if mode == 0 {
			mode = 0o600
		}
		dst, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
		if err != nil {
			src.Close()
			return err
		}
		_, copyErr := io.Copy(dst, src)
		src.Close()
		dst.Close()
		if copyErr != nil {
			return copyErr
		}
	}
	return nil
}

func versionGreater(candidate, current string) bool {
	parse := func(value string) [3]int {
		var result [3]int
		value = strings.TrimPrefix(value, "v")
		_, _ = fmt.Sscanf(strings.SplitN(value, "-", 2)[0], "%d.%d.%d", &result[0], &result[1], &result[2])
		return result
	}
	a, b := parse(candidate), parse(current)
	for i := 0; i < 3; i++ {
		if a[i] != b[i] {
			return a[i] > b[i]
		}
	}
	return false
}

func installationHealthy(workBuddy, sourceDir string, meta metadata) bool {
	if validateInstalledManifest(sourceDir, meta) != nil {
		return false
	}
	marketplaceFile := filepath.Join(workBuddy, "plugins", "marketplaces", "my-experts", ".codebuddy-plugin", "marketplace.json")
	registryFile := filepath.Join(workBuddy, "plugins", "installed_plugins.json")
	settingsFile := filepath.Join(workBuddy, "settings.json")
	cacheTarget := filepath.Join(workBuddy, "plugins", "cache", "my-experts", meta.Name, meta.Version)
	return verifyRegistration(marketplaceFile, registryFile, settingsFile, cacheTarget, meta) == nil
}

func fetchMetadata(token string) (metadata, error) {
	var result metadata
	endpoint := apiBase + "/api/helper/install/" + url.PathEscape(token)
	response, err := getWithRetry(endpoint)
	if err != nil {
		return result, fmt.Errorf("获取专家信息：%w", err)
	}
	defer response.Body.Close()
	if err := json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&result); err != nil {
		return result, errors.New("服务端返回无效响应")
	}
	if response.StatusCode != http.StatusOK {
		if result.Error != "" {
			return result, errors.New(result.Error)
		}
		return result, fmt.Errorf("获取专家信息失败：HTTP %d", response.StatusCode)
	}
	base, _ := url.Parse(apiBase)
	download, err := url.Parse(result.DownloadURL)
	if err != nil || download.Scheme != "https" || download.Host != base.Host {
		return result, errors.New("下载地址不可信")
	}
	return result, nil
}

func download(meta metadata) (string, error) {
	path, err := downloadVerified(meta.DownloadURL, meta.SHA256, meta.Size, "expertdock-*.zip", maxDownload)
	if err != nil {
		return "", fmt.Errorf("下载专家包：%w", err)
	}
	return path, nil
}

// progressReader 下载进度：100ms 节流回报字节进度；仅 downloadProgress 钩子存在时才会被装配
type progressReader struct {
	reader io.Reader
	total  int64
	done   int64
	last   time.Time
}

func (p *progressReader) Read(b []byte) (int, error) {
	n, err := p.reader.Read(b)
	if n > 0 && downloadProgress != nil {
		p.done += int64(n)
		if time.Since(p.last) >= 100*time.Millisecond {
			p.last = time.Now()
			downloadProgress(p.done, p.total)
		}
	}
	return n, err
}

// downloadVerified 带大小上限的校验下载：expectedSize 逐字节核对 + maxBytes 硬上限
// （专家包与 helper 自更新包上限不同，见 maxDownload / maxHelperUpdate）
func downloadVerified(downloadURL, expectedHash string, expectedSize int64, pattern string, maxBytes int64) (string, error) {
	response, err := getWithRetry(downloadURL)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %d", response.StatusCode)
	}
	file, err := os.CreateTemp("", pattern)
	if err != nil {
		return "", err
	}
	path := file.Name()
	hash := sha256.New()
	source := io.LimitReader(response.Body, maxBytes+1)
	if downloadProgress != nil {
		source = &progressReader{reader: source, total: expectedSize}
	}
	written, copyErr := io.Copy(io.MultiWriter(file, hash), source)
	if downloadProgress != nil {
		downloadProgress(written, expectedSize) // 收尾刷新，别让进度停在 99%
	}
	closeErr := file.Close()
	if copyErr != nil || closeErr != nil || written > maxBytes || written != expectedSize {
		os.Remove(path)
		return "", errors.New("下载不完整或超过大小限制")
	}
	if !strings.EqualFold(hex.EncodeToString(hash.Sum(nil)), expectedHash) {
		os.Remove(path)
		return "", errors.New("SHA-256 校验失败")
	}
	return path, nil
}

func getWithRetry(endpoint string) (*http.Response, error) {
	var last error
	for attempt := 0; attempt < 3; attempt++ {
		response, err := httpClient().Get(endpoint)
		if err == nil && response.StatusCode != http.StatusTooManyRequests && response.StatusCode < 500 {
			return response, nil
		}
		if response != nil {
			io.Copy(io.Discard, io.LimitReader(response.Body, 4096))
			response.Body.Close()
			last = fmt.Errorf("HTTP %d", response.StatusCode)
		} else {
			last = err
		}
		time.Sleep(time.Duration(attempt+1) * 500 * time.Millisecond)
	}
	return nil, last
}

func extractAndValidate(zipPath, stage string, meta metadata) error {
	archive, err := zip.OpenReader(zipPath)
	if err != nil {
		return errors.New("专家包不是有效 ZIP")
	}
	defer archive.Close()
	if len(archive.File) == 0 || len(archive.File) > maxFiles {
		return errors.New("专家包文件数量不合法")
	}
	manifestPath := ""
	var total uint64
	for _, file := range archive.File {
		name, err := safeZipPath(file.Name)
		if err != nil {
			return err
		}
		if file.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("专家包不允许符号链接：%s", name)
		}
		total += file.UncompressedSize64
		if total > maxUnpacked {
			return errors.New("专家包解压后超过 100 MB")
		}
		if name == ".codebuddy-plugin/plugin.json" || strings.HasSuffix(name, "/.codebuddy-plugin/plugin.json") {
			if manifestPath != "" {
				return errors.New("专家包包含多个 plugin.json")
			}
			manifestPath = name
		}
	}
	if manifestPath == "" {
		return errors.New("专家包缺少 .codebuddy-plugin/plugin.json")
	}
	root := strings.TrimSuffix(manifestPath, ".codebuddy-plugin/plugin.json")
	root = strings.TrimSuffix(root, "/")
	for _, file := range archive.File {
		name, _ := safeZipPath(file.Name)
		rel := name
		if root != "" {
			prefix := root + "/"
			if name == root || !strings.HasPrefix(name, prefix) {
				return errors.New("专家包包含专家目录以外的文件")
			}
			rel = strings.TrimPrefix(name, prefix)
		}
		if rel == "" {
			continue
		}
		target := filepath.Join(stage, filepath.FromSlash(rel))
		if file.FileInfo().IsDir() {
			if err := os.MkdirAll(target, 0o700); err != nil {
				return err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			return err
		}
		src, err := file.Open()
		if err != nil {
			return err
		}
		mode := file.Mode().Perm()
		if mode == 0 {
			mode = 0o600
		}
		dst, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
		if err != nil {
			src.Close()
			return err
		}
		_, copyErr := io.Copy(dst, src)
		src.Close()
		dst.Close()
		if copyErr != nil {
			return copyErr
		}
	}
	data, err := os.ReadFile(filepath.Join(stage, ".codebuddy-plugin", "plugin.json"))
	if err != nil || len(data) > 1<<20 {
		return errors.New("无法读取 plugin.json")
	}
	var plugin manifest
	if json.Unmarshal(data, &plugin) != nil || plugin.Name != meta.Name || plugin.Version != meta.Version || !validName(plugin.Name) {
		return errors.New("plugin.json 与分享元数据不一致")
	}
	return nil
}

func safeZipPath(name string) (string, error) {
	name = strings.ReplaceAll(name, "\\", "/")
	clean := strings.TrimPrefix(name, "./")
	if clean == "" || strings.HasPrefix(clean, "/") || strings.Contains(clean, ":/") {
		return "", fmt.Errorf("ZIP 路径不安全：%s", name)
	}
	for _, part := range strings.Split(clean, "/") {
		if part == ".." {
			return "", fmt.Errorf("ZIP 路径不安全：%s", name)
		}
	}
	return clean, nil
}

func restore(target, backup string) {
	_ = os.RemoveAll(target)
	if backup != "" {
		_ = renameWithRetry(backup, target)
	}
}

// takeOverLegacyInstall 处理 v0.7.x(ps1) → v0.8.0(Go) 的迁移收尾。v0.7.x 的自更新链路
// 强制要求更新包内存在 helper-ui.ps1（v0.8.0 包内放的是过渡 stub，见 build/legacy-shim.ps1），
// Go 版接管后：协议重注册到 Go 本体（自愈）→ 清扫 stub 与旧脚本残留。全部尽力而为：
// 文件被占用（杀软扫描中）就静默跳过、下次启动再试，绝不影响启动（对齐蓝本清扫语义）。
func takeOverLegacyInstall() {
	exe, err := os.Executable()
	if err != nil {
		return
	}
	dir := filepath.Dir(exe)
	if !exists(filepath.Join(dir, "helper-ui.ps1")) {
		return // 非 ps1 迁移场景（Setup 全新安装）：无 stub 即无事可做
	}
	if err := registerProtocol(); err != nil {
		helperLog("WARN", "迁移", "协议重注册失败："+err.Error())
	}
	for _, name := range []string{
		"helper-ui.ps1", "helper-ui.ps1.old", "helper-ui.ps1.new",
		"helper-env.ps1", "helper-env.ps1.old", "helper-env.ps1.new",
		"install.cmd",
	} {
		if rmErr := os.Remove(filepath.Join(dir, name)); rmErr == nil {
			helperLog("INFO", "迁移", "已清理旧版文件："+name)
		}
	}
}

func registerProtocol() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	switch runtime.GOOS {
	case "windows":
		commands := [][]string{
			{"add", `HKCU\Software\Classes\expertdock`, "/ve", "/d", "URL:ExpertDock Protocol", "/f"},
			{"add", `HKCU\Software\Classes\expertdock`, "/v", "URL Protocol", "/d", "", "/f"},
			{"add", `HKCU\Software\Classes\expertdock\shell\open\command`, "/ve", "/d", fmt.Sprintf(`"%s" "%%1"`, exe), "/f"},
		}
		for _, args := range commands {
			if output, err := exec.Command("reg.exe", args...).CombinedOutput(); err != nil {
				return fmt.Errorf("注册协议：%w: %s", err, output)
			}
		}
	case "linux":
		home, _ := os.UserHomeDir()
		dir := filepath.Join(home, ".local", "share", "applications")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		content := fmt.Sprintf("[Desktop Entry]\nName=ExpertDock Helper\nExec=%s %%u\nType=Application\nNoDisplay=true\nMimeType=x-scheme-handler/expertdock;\n", exe)
		file := filepath.Join(dir, "expertdock-helper.desktop")
		if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
			return err
		}
		if output, err := exec.Command("xdg-mime", "default", "expertdock-helper.desktop", "x-scheme-handler/expertdock").CombinedOutput(); err != nil {
			return fmt.Errorf("注册协议：%w: %s", err, output)
		}
	case "darwin":
		return errors.New("macOS 请使用发布包中的 ExpertDock Helper.app；协议已由应用包注册")
	default:
		return errors.New("当前系统暂不支持")
	}
	notify("ExpertDock", "expertdock:// 协议注册成功。")
	return nil
}

// statusJSONPath 状态文件唯一路径源：配置目录走 os.UserConfigDir()（Windows %AppData% /
// macOS ~/Library/Application Support / Linux $XDG_CONFIG_HOME 或 ~/.config）。
// 写侧（Go core）与读侧（mac launcher AppDelegate.swift 的 applicationSupportDirectory）
// 靠同一契约对齐——0.9.x 曾写死相对路径，安装版 GUI 读到的 status.json 一直是旧格式。
func statusJSONPath() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "ExpertDock", "status.json"), nil
}

// writeStatus 双路状态：status.json（launcher/外部读取契约不变）+ GUI 状态窗钩子（Windows）。
// UserConfigDir 失败（HOME/AppData 未设等极端环境）只降级为跳过落盘并记 WARN，不阻断 GUI 钩子。
func writeStatus(state, message string) {
	if path, err := statusJSONPath(); err != nil {
		helperLog("WARN", "状态", "status.json 落盘跳过（无用户配置目录）："+err.Error())
	} else if writeErr := writeJSONAtomic(path, map[string]string{
		"state": state, "message": message, "version": helperVersion, "updatedAt": time.Now().UTC().Format(time.RFC3339),
	}); writeErr != nil {
		helperLog("WARN", "状态", "status.json 写入失败："+writeErr.Error())
	}
	if uiStatusHook != nil {
		uiStatusHook(state, message)
	}
}

func notify(title, message string) {
	if notifyHook != nil {
		notifyHook(title, message)
		fmt.Printf("%s: %s\n", title, message)
		return
	}
	switch runtime.GOOS {
	case "darwin":
		_ = exec.Command("osascript", "-e", `on run argv`, "-e", `display dialog (item 2 of argv) with title (item 1 of argv) buttons {"好"} default button 1`, "-e", `end run`, "--", title, message).Run()
	case "windows":
		_ = exec.Command("msg.exe", "*", title+": "+message).Run()
	default:
		_ = exec.Command("zenity", "--info", "--title="+title, "--text="+message).Run()
	}
	fmt.Printf("%s: %s\n", title, message)
}

func httpClient() *http.Client { return &http.Client{Timeout: 60 * time.Second} }
func exists(path string) bool  { _, err := os.Stat(path); return err == nil }
func isDir(path string) bool   { info, err := os.Stat(path); return err == nil && info.IsDir() }
func validName(value string) bool {
	if len(value) < 2 || len(value) > 64 {
		return false
	}
	for i, char := range value {
		if !((char >= 'a' && char <= 'z') || (char >= '0' && char <= '9') || (char == '-' && i > 0)) {
			return false
		}
	}
	return !strings.HasSuffix(value, "-")
}
func randomID() string { b := make([]byte, 8); _, _ = rand.Read(b); return hex.EncodeToString(b) }
func fatal(err error) {
	if err != nil {
		notify("ExpertDock", err.Error())
		os.Exit(1)
	}
}
