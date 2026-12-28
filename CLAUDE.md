# CLAUDE.md — 专家云盘（ExpertDock）

> 面向 AI 会话的项目事实源。基线版本 **v0.9.8**（2026-11-26 起）。历史细节见 `docs/ARCHITECTURE.md`（有历史标记头）与跨项目记忆库 `facts/projects/ExpertDock.md`。

## 产品是什么

WorkBuddy「专家」分享平台。管理员在 Worker 上传专家 ZIP 包（WorkBuddy 2.4 规范）→ 生成分享链接 → 访客点「安装到 WorkBuddy」唤起 `expertdock://` 协议 → 本地 Helper 下载校验安装，并同步专家包的 MCP 依赖版本到用户级 `~/.workbuddy/mcp.json`。

- 线上：https://ed.lorne.top （workers.dev：18660190869.workers.dev）
- 双端 Helper：Windows（wails v2 GUI + systray 托盘）/ macOS（Swift launcher + Go core，universal binary）
- pi 适配已剔除（2026-11 产品决策），勿再加回

## 目录布局

```
repo/
├── worker/index.js      Worker 事实源（esbuild bundle，明文可读，--no-bundle 直接部署）
├── wrangler.jsonc        Worker 配置（HELPER_VERSION 等 vars）
├── helper/               Go helper（跨平台核心 + 平台 UI）
│   ├── main.go           核心：install/自更新/协议注册/状态文件（--version --sync-mcp --prepare-env --replace）
│   ├── sync.go           GMSCP-7877：包内 .mcp.json → 用户级 mcp.json 合并（硬约束见文件头注释）
│   ├── env.go/env_windows.go 环境层：受管 Node 22.22.2 + npm-workbuddy.rc（内网 nexus 凭据在此）
│   ├── ui_windows.go     wails 窗口 + systray 托盘 + 前端绑定
│   ├── ui_other.go       非 Windows 占位桩（mac 由 Swift launcher 无头驱动）
│   ├── frontend/         HTML/CSS 界面（设计令牌在 :root）
│   ├── winres/           go-winres 配置（manifest/版本/图标；图标组必须 "#3" 供 wails 标题栏用）
│   ├── assets/           expertdock.ico（托盘）+ icon.png（头部/资源）
│   └── macos/AppDelegate.swift  mac 托盘 launcher（CI 上 swiftc 编译）
├── build/
│   ├── build-release.ps1 发布编排（汇总产物→ZIP→Inno→latest.json→R2→线上校验）
│   ├── legacy-shim.ps1   v0.7.x 旧更新链路的过渡 helper-ui.ps1（头部版本标记是防降级依据）
│   ├── install.cmd       ZIP 手动安装入口
│   └── runtime/          node-runtime-win-x64.zip（37MB，gitignore，哈希钉死在 env.go）
├── installer/            Inno Setup 脚本（AppId 不变保证原地升级）
├── docs/                 ARCHITECTURE（历史）/ ENVIRONMENT / legacy-windows-helper/（ps1 蓝本）
├── migrations/ test/     D1 迁移与历史测试
└── .github/workflows/    ci.yml（PR 门禁）+ release-helper.yml（tag 触发双端构建）
```

## 常用命令

```bash
# Helper 测试（25 组，含 7877 硬约束 + zip-slip 用例）
cd helper && go test -count=1 .

# Helper 本机构建（Windows GUI）
go build -tags "desktop,production" -ldflags "-H windowsgui -s -w -X main.helperVersion=X.Y.Z" -o out.exe .

# Worker 本地/部署
npx wrangler dev
npx wrangler deploy --keep-vars --no-bundle   # 凭据在本机 wrangler OAuth

# 发布（CI tag 构建后，产物落 build/release/vX.Y.Z，再执行）
powershell build/build-release.ps1 -Version X.Y.Z -MacosZipPath <CI mac zip> -Publish -DeployWorker
```

## 发布纪律（不可破坏，教训固化）

1. **latest.json 必须最后上传**——先传三包（windows zip/macos zip/setup exe）→ Worker 部署 → 版本声明，避免"版本已更新但包缺失"窗口
2. **wrangler r2 object put 必须 --remote**——默认写本地 Miniflate 模拟器，是假象
3. **线上回读校验带随机 nonce**——下载响应 max-age=3600 immutable，同版本重发有缓存窗口
4. **更新 ZIP 六件套**：exe + shim(helper-ui.ps1) + ico + install.cmd + helper-env.ps1 + node zip——v0.7.x 旧更新器强制校验四件套，缺任一将永久卡旧版；shim 头 20 行必须含 vX.Y.Z（包内防降级检查）
5. macOS zip 先传、latest.json 最后
6. **deploy 前双核对（2026-11-24 双线分叉事故教训）**：先 `git fetch` 确认 origin/main 无未合并改动（双线曾分叉 4 天互不知情，一次 deploy 把线上 HELPER_VERSION 打回旧值致下载全 404）；再核对本地 `wrangler.jsonc` 的 HELPER_VERSION 与线上 `/api/helper/latest/macos` 返回的 version 一致——R2 保留策略只留 2 版，旧版本声明指向的包可能已被 GC
7. **动线上前（`-Publish -DeployWorker`）把三个发布物的哈希与版本核对结果发老板确认一次**（2026-11-27 起）；CI 出包 → 取回 → 本机汇总发布为既定口径，staging 在 `build/release/vX.Y.Z/`，CI mac zip 经 `-MacosZipPath` 传入

## 版本号六处对齐（每次发版；v0.9.8 起从五处扩为六处）

`helper/main.go` helperVersion / `wrangler.jsonc` HELPER_VERSION / `build/legacy-shim.ps1` 头部 v 标记 / `helper/winres/winres.json`（改后必须 `go-winres make` 重生成两个 syso 并一并提交）/ `helper/Info.plist` CFBundleShortVersionString（CI 构建时 PlistBuddy 会以 tag 注入值覆盖，仓库内值是本地裸构建的兜底显示，勿滞后）/ git tag 名。`wrangler.jsonc` 的 HELPER_VERSION 同时是 release-helper.yml 三个 job 手动 dispatch 兜底的唯一来源（v0.9.8 起），勿在 workflow 里写死版本号

## R2 保留策略（自动治理，2026-11-16 起）

- **专家包**：同名专家上传自动合并为版本（不再新建条目）；每专家保留最新 3 版，超限版本的 R2 对象/分享/版本行在上传时自动清除（sweepExpertRetention）
- **helper 发布物**：每版约 90MB，仅保留最近 2 版；客户端每次更新检查（/api/helper/latest）触发 waitUntil 自愈清扫（sweepHelperReleases）
- **手动全量 GC**：管理员会话下 POST /api/admin/gc（保留 3 版专家 + 2 版 helper）
- **流水线删除接口**（2026-11-19）：`DELETE /api/pipeline/expert-versions?name=<plugin名>&version=<版本>`，头 `Authorization: Bearer <PIPELINE_TOKEN>`（`wrangler secret put PIPELINE_TOKEN`，本地 .dev.vars）。幂等（查无目标仍 200）：删 R2 对象→shares→版本行，专家删空连 experts 行。用途：发布流水线上传成功但后续步骤失败后，重试前先调它，规避 expert_versions 的 UNIQUE(expert_id, version) 同版本重传 500
- 历史包袱：git 历史含 0.8.0 时代 staging 二进制约 180MB（filter-repo 评估后放弃）

## 高频踩坑（已付过学费，勿重蹈）

- **双轨产物字节差异（v0.9.8 实测）**：GitHub release 资产是 CI 原件（Compress-Archive 打包 + CI 的 Inno 6），R2 包是本机 build-release.ps1 产物（ZipArchive + 本机 Inno 7），两个 Windows 文件字节不同属预期——更新 zip 包内六件逐文件哈希一致，macOS zip 完全一致；latest.json 由本机三包同源自产，不会失配。校验线上用线上回读（nonce 下载比哈希），勿拿 GitHub digest 比 R2 包
- **PS5.1**：跑 build/测试脚本前先重置 `PSModulePath`（否则 Get-FileHash 不可见）；`-File` 脚本里 `& gui-exe --version` 管道捕获返回空，用 `System.Diagnostics.Process` 重定向
- **wails**：生产构建必须 `-tags "desktop,production"`；v2 无 SystemTray（systray 独立线程补位）；标题栏图标取 RT_GROUP_ICON **#3**；go-winres 配置各段必须包语言层（RT_VERSION "0000"、RT_MANIFEST "0409"）；多帧 ICO 需抽 PNG 帧喂给 go-winres
- **GUI 测试**：多实例前先清场进程（单实例锁静默重试 8s）；windowsgui 构建的日志不可见，调试用 console 版；截图被遮挡用 `PrintWindow + PW_RENDERFULLCONTENT`
- **迁移清扫**：takeOverLegacyInstall 只在 runGUI 入口调用，绝不放 main() 顶部（--version 等工具调用会误删发布 staging 的 shim——真踩过）
- **测试脚本**：dot-source helper-ui.ps1 会挂起常驻托盘；AST 抽函数（Parser::ParseFile）跑
- **凭据**：内网 nexus 只读凭据以 AES-256-GCM 加密存储于 env.go/sync.go（密钥两半分置）；轮换用 `go run ./cmd/gencred -value 'base64(user:pass)'` 生成粘贴（-value 收 _auth 可直用的 base64 形态，勿传明文）；发布前 curl 实测；go test 严禁 `| tail` 掩码退出码（0.9.2 假绿事故）
- **目录占用解锁（GMSCP-8075）**：Windows 下旧专家被运行中的 MCP server 占用（cwd/打开的文件句柄）时 rename 直接 Access is denied，1.5s 重试救不了常驻进程。解法在 `helper/lock_windows.go`：先 PEB 走查（CurDir.DosPath，毫秒级）后全量句柄扫描兜底。句柄扫描四坑已付学费：①SystemExtendedHandleInformation 头部是两个 ULONG_PTR（16 字节），按 class16 的 4 字节头解析 PID 全错位；②进程 cwd/CreateFile 打开的目录在对象管理器里都是 File 类型（索引相同），只需一个索引，且参考句柄必须在句柄表快照**之前**创建；③命名管道/过滤设备句柄会让名称查询永久阻塞，必须限时 goroutine（超时的句柄随 goroutine 滞留，绝不二次关闭）；④占用者多为新派生进程（表尾），倒序扫描+命中即收工，正序会把毒句柄预算烧光。系统目录下的进程只报告不杀（杀软/系统组件），同 exe 实例绝不自杀

## 语言与风格

中文交流；方案先行，高影响改动先给方案；>3 文件改动分段执行；写完带 Bug 清单与测试用例。
