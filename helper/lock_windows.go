//go:build windows

package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// GMSCP-8075：Windows 不允许 rename 被占用的目录树——旧专家的 MCP server
// （WorkBuddy 派生的常驻进程）cwd 或打开的文件句柄落在插件目录内时，
// "备份旧版本" 的 rename 直接 Access is denied，用户被永久卡死。
// 这里复刻 Sysinternals handle.exe 的思路：枚举全系统句柄 → 复制到本进程
// → 查最终路径 → 找出落在目标子树内的占用者，交由安装流程结束并重试。

const (
	// systemHandleInformationClass = SystemExtendedHandleInformation（ Vista+）。
	// 不用 class 16：其 entry 的 PID/handle 是 USHORT 截断，现代系统 PID 超过
	// 65535 会被截错；EX 版本全宽且字段含权限位。
	systemHandleInformationClass = 64
	ntStatusInfoLengthMismatch   = 0xC0000004
	ntStatusSuccess              = 0
	objectNameInformationClass   = 1
	processBasicInformationClass = 0

	// PEB 走查用偏移（x64 实证布局，工具圈通用口径）：
	// PEB+0x20 = ProcessParameters 指针；RTL_USER_PROCESS_PARAMETERS+0x38
	// = CurDir.DosPath（UNICODE_STRING）。仅适用 64 位目标进程——WorkBuddy
	// 派生的 node/MCP 均为 x64，32 位 WOW64 目标读不到时按"无占用"跳过。
	pebProcessParametersOffset = 0x20
	processParametersCurDirOffset = 0x38
	maxCwdPathBytes             = 2048

	// 重型句柄扫描（层2）上限：类型过滤后只查文件类句柄；超时说明撞上了内核
	// 阻塞类句柄，用已有结果兜底（可能漏检，但绝不卡死安装流程）。
	handleScanDeadline = 10 * time.Second
	// 单次名称查询限时。部分句柄（命名管道、过滤设备控制对象等）会让查询在
	// 内核永久阻塞，Sysinternals handle.exe 处理的正是同类问题；超时的查询
	// goroutine 滞留至内核返回，进程退出时由内核统一回收。
	handleNameQueryTimeout = 150 * time.Millisecond
	// 毒句柄预算：全扫描最多容忍这么多次查询超时，超过即停止名称解析，
	// 用已有结果兜底——保住扫描时间上限，宁可漏检不可卡死。
	poisonHandleBudget = 60
	// 单进程毒句柄上限：一个进程撞 1 次就跳过它剩余句柄，
	// 防止单个毒句柄大户烧穿全局预算（实测一个进程可连撞 2-3 次）。
	poisonPerProcessBudget = 1
	// 进程被结束到句柄完全释放有延迟，统一等一拍再进入 rename 重试。
	subtreeKillSettle = 400 * time.Millisecond
)

var (
	ntdll                        = windows.NewLazySystemDLL("ntdll.dll")
	procNtQuerySystemInformation = ntdll.NewProc("NtQuerySystemInformation")
	procNtQueryObject            = ntdll.NewProc("NtQueryObject")
)

// SYSTEM_HANDLE_TABLE_ENTRY_INFO_EX，x64 布局（ULONG_PTR 字段随指针宽度）。
// 头部 SYSTEM_HANDLE_INFORMATION_EX = { ULONG NumberOfHandles; ULONG Reserved; }
type systemHandleTableEntryInfoEx struct {
	Object           uintptr // offset 0
	ProcessID        uintptr // offset 8，全宽 PID
	Handle           uintptr // offset 16，全宽句柄值
	GrantedAccess    uint32  // offset 24
	CreatorBackTrace uint16  // offset 28
	ObjectTypeIndex  uint16  // offset 30
	HandleAttributes uint32  // offset 32
	Reserved         uint32  // offset 36
}

// UNICODE_STRING 头部（OBJECT_NAME_INFORMATION / OBJECT_TYPE_INFORMATION 共用前缀）。
type unicodeString struct {
	Length        uint16
	MaximumLength uint16
	Buffer        uintptr
}

type lockerProcess struct {
	pid  uint32
	name string // 进程映像名（取不到时为空，仅用 pid 描述）
	exe  string // 映像全路径（取不到时为空）
}

func (lp lockerProcess) label() string {
	if lp.name != "" {
		return fmt.Sprintf("%s(pid=%d)", lp.name, lp.pid)
	}
	return fmt.Sprintf("pid=%d", lp.pid)
}

// procScanState 单个占用候选进程在扫描期的一次性状态。
type procScanState struct {
	init       bool           // 已完成映像路径判定
	skip       bool           // 系统/保护/不可归属进程，整进程跳过
	exe        string         // 映像全路径
	dup        windows.Handle // PROCESS_DUP_HANDLE 句柄
	poisonHits int            // 该进程名下查询超时的句柄数
}

// subtreeKillExclusions 名单内前缀的进程只报告不结束：系统目录下的组件/杀软
// 持有句柄多为瞬时行为，强杀弊大于利且基本无权限成功。测试可整体替换。
var subtreeKillExclusions = defaultSubtreeKillExclusions()

func defaultSubtreeKillExclusions() []string {
	windir := os.Getenv("SystemRoot")
	if windir == "" {
		windir = `C:\Windows`
	}
	return []string{normalizeWinPath(windir)}
}

func pathUnderAny(path string, prefixes []string) bool {
	for _, prefix := range prefixes {
		if pathUnder(path, prefix) {
			return true
		}
	}
	return false
}

// normalizeWinPath 统一小写、去掉 \\?\ 前缀（含 UNC 形态），便于前缀比较。
func normalizeWinPath(path string) string {
	low := strings.ToLower(path)
	switch {
	case strings.HasPrefix(low, `\\?\unc\`):
		low = `\\` + low[len(`\\?\unc\`):]
	case strings.HasPrefix(low, `\\?\`):
		low = low[len(`\\?\`):]
	}
	return filepath.Clean(low)
}

func pathUnder(path, root string) bool {
	if root == "" {
		return false
	}
	return path == root || strings.HasPrefix(path, root+`\`)
}

// enumSystemHandles 拉取全系统句柄表。缓冲区按返回需求递增重试。
func enumSystemHandles() ([]systemHandleTableEntryInfoEx, error) {
	length := uint32(1 << 20)
	entrySize := unsafe.Sizeof(systemHandleTableEntryInfoEx{})
	for attempt := 0; attempt < 8; attempt++ {
		buf := make([]byte, length)
		var returnLength uint32
		status, _, _ := procNtQuerySystemInformation.Call(
			uintptr(systemHandleInformationClass),
			uintptr(unsafe.Pointer(&buf[0])),
			uintptr(length),
			uintptr(unsafe.Pointer(&returnLength)),
		)
		if status == ntStatusSuccess {
			// SYSTEM_HANDLE_INFORMATION_EX 头部是两个 ULONG_PTR（x64 16 字节）：
			// NumberOfHandles + Reserved，条目从偏移 16 起。别按 class 16 的
			// 4 字节头解析——PID 会整体错位（已踩）。
			count := uintptr(*(*uintptr)(unsafe.Pointer(&buf[0])))
			need := uintptr(16) + uintptr(count)*entrySize
			if need > uintptr(len(buf)) {
				return nil, fmt.Errorf("句柄表条目数异常：%d", count)
			}
			entries := make([]systemHandleTableEntryInfoEx, count)
			base := unsafe.Add(unsafe.Pointer(&buf[0]), 16)
			for i := range entries {
				entries[i] = *(*systemHandleTableEntryInfoEx)(unsafe.Add(base, uintptr(i)*entrySize))
			}
			return entries, nil
		}
		if status != ntStatusInfoLengthMismatch {
			return nil, fmt.Errorf("NtQuerySystemInformation 状态 0x%x", status)
		}
		if returnLength > length {
			length = returnLength
		} else {
			length *= 2
		}
	}
	return nil, errors.New("句柄表缓冲区重试超限")
}

// cwdLockers 快速层：走查全部进程 PEB 的 CurDir.DosPath，找出 cwd 落在 root
// 子树内的进程。每进程 4 次 ReadProcessMemory，全表毫秒级、零阻塞风险。
// GMSCP-8075 的主占用形态正是 WorkBuddy 以插件目录为 cwd 派生的 MCP server。
// 局限：只能看见 cwd 占用，看不见"打开文件"型占用（由 handleWalkLockers 兜底）；
// 32 位 WOW64 目标读不出（按无占用跳过）。
func cwdLockers(root string) []lockerProcess {
	rootNorm := normalizeWinPath(root)
	selfPID := windows.GetCurrentProcessId()
	selfExe := selfExeExclude()
	excludeExes := subtreeKillExclusions
	lockers := make([]lockerProcess, 0, 4)
	for _, pid := range snapshotProcessIDs() {
		if pid == selfPID || pid <= 4 {
			continue
		}
		img, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
		if err != nil {
			continue // 打不开的进程同样杀不掉，不报
		}
		exe := queryFullImageName(img)
		windows.CloseHandle(img)
		if exe == "" || pathUnderAny(normalizeWinPath(exe), excludeExes) || normalizeWinPath(exe) == selfExe {
			continue
		}
		cwd := processCwdPath(pid)
		if cwd != "" && pathUnder(normalizeWinPath(cwd), rootNorm) {
			lockers = append(lockers, lockerProcess{pid: pid, name: filepath.Base(exe), exe: exe})
		}
	}
	return lockers
}

// processCwdPath 读目标进程 PEB 的 CurDir.DosPath，失败返回空串。
func processCwdPath(pid uint32) string {
	handle, err := windows.OpenProcess(windows.PROCESS_QUERY_INFORMATION|windows.PROCESS_VM_READ, false, pid)
	if err != nil {
		return ""
	}
	defer windows.CloseHandle(handle)
	var pbi processBasicInformation
	if err := windows.NtQueryInformationProcess(handle, processBasicInformationClass, unsafe.Pointer(&pbi), uint32(unsafe.Sizeof(pbi)), nil); err != nil {
		return ""
	}
	if pbi.PebBaseAddress == 0 {
		return ""
	}
	var paramsPtr uintptr
	if !readProcessUintptr(handle, pbi.PebBaseAddress+pebProcessParametersOffset, &paramsPtr) || paramsPtr == 0 {
		return ""
	}
	var dosPath unicodeString
	if !readProcessBuffer(handle, paramsPtr+processParametersCurDirOffset, unsafe.Pointer(&dosPath), unsafe.Sizeof(dosPath)) {
		return ""
	}
	if dosPath.Length == 0 || dosPath.Buffer == 0 || dosPath.Length > maxCwdPathBytes {
		return ""
	}
	buf := make([]uint16, uintptr(dosPath.Length)/2)
	if !readProcessBuffer(handle, dosPath.Buffer, unsafe.Pointer(&buf[0]), uintptr(dosPath.Length)) {
		return ""
	}
	return windows.UTF16ToString(buf)
}

// processBasicInformation 对应 PROCESS_BASIC_INFORMATION（x64）。
type processBasicInformation struct {
	Reserved1       uintptr
	PebBaseAddress  uintptr
	Reserved2       [2]uintptr
	UniqueProcessId uintptr
	Reserved3       uintptr
}

func readProcessUintptr(handle windows.Handle, addr uintptr, out *uintptr) bool {
	return readProcessBuffer(handle, addr, unsafe.Pointer(out), unsafe.Sizeof(*out))
}

func readProcessBuffer(handle windows.Handle, addr uintptr, buf unsafe.Pointer, size uintptr) bool {
	var read uintptr
	return windows.ReadProcessMemory(handle, addr, (*byte)(buf), size, &read) == nil && read == size
}

// snapshotProcessIDs 列出全部 PID。
func snapshotProcessIDs() []uint32 {
	pids := make([]uint32, 0, 256)
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return pids
	}
	defer windows.CloseHandle(snapshot)
	entry := windows.ProcessEntry32{Size: uint32(unsafe.Sizeof(windows.ProcessEntry32{}))}
	if err := windows.Process32First(snapshot, &entry); err != nil {
		return pids
	}
	for {
		pids = append(pids, entry.ProcessID)
		if err := windows.Process32Next(snapshot, &entry); err != nil {
			break
		}
	}
	return pids
}

// handleWalkLockers 重型层：全系统句柄表扫描，返回在 root 子树内持有文件类
// 句柄的进程（去重、按 PID）。cwd 也是一张打开的文件类句柄，天然被覆盖——
// 这正是 GMSCP-8075 的主占用形态。
func handleWalkLockers(root string) []lockerProcess {
	// 参考句柄必须在句柄表快照【之前】创建：快照里得先有它，
	// 才能反查 File 的类型索引（顺序反了探测必空手，已踩）。
	fileHandle, closeRef := openReferenceFileHandle()
	defer closeRef()
	entries, err := enumSystemHandles()
	if err != nil {
		helperLog("WARN", "安装", "目录占用扫描失败："+err.Error())
		return nil
	}
	// File 的类型索引全系统一致（每次开机内核分配），用本进程的已知文件句柄
	// 反查一次，之后绝大多数非文件句柄零系统调用跳过——没有这层过滤，
	// 17 万条目逐个查名必超时（已踩）。注意：进程 cwd、CreateFile 打开的目录
	// 在对象管理器里都是 File 类型（实测索引相同），一个索引全盖住。
	fileIdx, typedOK := matchFileIndex(entries, fileHandle)
	deadline := time.Now().Add(handleScanDeadline)
	poisonLeft := poisonHandleBudget
	rootNorm := normalizeWinPath(root)
	selfPID := windows.GetCurrentProcessId()

	lockers := make(map[uint32]lockerProcess)
	processNames := snapshotProcessNames()
	// 系统目录下的进程整进程跳过——它们在不结束名单里，扫了也不能杀，还全是
	// 毒句柄重灾区（设备/管道控制对象）；映像路径取不到的同样跳过（无法归属）。
	procState := make(map[uint32]*procScanState)
	defer func() {
		for _, st := range procState {
			if st.dup != 0 && st.dup != windows.InvalidHandle {
				windows.CloseHandle(st.dup)
			}
		}
	}()
	// 倒序扫描：Windows PID 单调递增（溢出回绕前），占用者几乎都是新派生的
	// 进程（MCP server、WorkBuddy 子进程），落在句柄表尾部；正序扫描会把
	// 毒句柄预算烧在这些目标之前（已踩）。
	for i := len(entries) - 1; i >= 0; i-- {
		entry := entries[i]
		pid := uint32(entry.ProcessID)
		if pid == selfPID || pid <= 4 {
			continue
		}
		if typedOK && entry.ObjectTypeIndex != fileIdx {
			continue
		}
		if time.Now().After(deadline) {
			helperLog("WARN", "安装", "目录占用扫描超时，结果可能不完整")
			break
		}
		st, known := procState[pid]
		if !known {
			st = &procScanState{init: true}
			procState[pid] = st
			if img, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid); err == nil {
				st.exe = queryFullImageName(img)
				windows.CloseHandle(img)
			}
			if st.exe == "" || pathUnderAny(normalizeWinPath(st.exe), subtreeKillExclusions) {
				st.skip = true
			} else if h, err := windows.OpenProcess(windows.PROCESS_DUP_HANDLE, false, pid); err == nil {
				st.dup = h
			} else {
				st.skip = true
			}
		}
		if st.skip || st.dup == 0 || st.dup == windows.InvalidHandle {
			continue
		}
		var dup windows.Handle
		dupErr := windows.DuplicateHandle(st.dup, windows.Handle(entry.Handle), windows.CurrentProcess(), &dup, 0, false, windows.DUPLICATE_SAME_ACCESS)
		if dupErr != nil || dup == 0 || dup == windows.InvalidHandle {
			continue
		}
		path, finished := finalPathOfHandle(dup, entry.GrantedAccess, deadline)
		if finished {
			windows.CloseHandle(dup) // 超时滞留的句柄由内核在进程退出时回收，这里绝不补关
		} else {
			poisonLeft--
			st.poisonHits++
			if st.poisonHits >= poisonPerProcessBudget {
				st.skip = true // 毒句柄大户：剩余句柄放弃解析
			}
			if poisonLeft <= 0 {
				helperLog("WARN", "安装", "目录占用扫描撞到过多阻塞句柄，提前收敛，结果可能不完整")
				break
			}
		}
		if path == "" || !pathUnder(normalizeWinPath(path), rootNorm) {
			continue
		}
		if _, seen := lockers[pid]; seen {
			continue
		}
		locker := lockerProcess{pid: pid, name: processNames[pid], exe: st.exe}
		if normalizeWinPath(locker.exe) == selfExeExclude() {
			continue // 另一个 helper 实例（单实例锁语义下不应存在），绝不自杀
		}
		lockers[pid] = locker
		// 拿到占用者即收工：杀掉它再重试；残余的多余占用者极罕见，
		// 且有"目录被占用"错误信息兜底，不值得为它扫完整张表。
		helperLog("INFO", "安装", "句柄扫描命中占用进程："+locker.label()+"，提前收敛")
		break
	}
	result := make([]lockerProcess, 0, len(lockers))
	for _, locker := range lockers {
		result = append(result, locker)
	}
	return result
}

// openReferenceFileHandle 创建一个已知文件句柄，供 matchFileIndex 在句柄表里
// 反查 File 的类型索引。
func openReferenceFileHandle() (windows.Handle, func()) {
	file, err := os.CreateTemp("", "expertdock-scan-*")
	if err != nil {
		return 0, func() {}
	}
	return windows.Handle(file.Fd()), func() {
		file.Close()
		os.Remove(file.Name())
	}
}

// matchFileIndex 在句柄表快照里定位参考文件句柄的类型索引。取不到（理论极端）
// 返回 ok=false，调用方退化为全量查询。
func matchFileIndex(entries []systemHandleTableEntryInfoEx, fileHandle windows.Handle) (fileIdx uint16, ok bool) {
	self := windows.GetCurrentProcessId()
	for i := range entries {
		entry := entries[i]
		if uint32(entry.ProcessID) != self {
			continue
		}
		if windows.Handle(entry.Handle) == fileHandle {
			return entry.ObjectTypeIndex, entry.ObjectTypeIndex != 0
		}
	}
	return 0, false
}

// finalPathOfHandle 取复制句柄指向对象的最终路径。finished=false 表示查询超时
// 未完结：句柄已随滞留的查询 goroutine 滞留（见 queryBounded），调用方不得再
// CloseHandle。finished=true 时句柄交回调用方关闭。
func finalPathOfHandle(dup windows.Handle, grantedAccess uint32, deadline time.Time) (string, bool) {
	p, ok := queryBounded(dup, handleNameQueryTimeout, getFinalPath)
	if !ok {
		return "", false // 主查询已超时：大概率毒句柄，不做兜底避免二次滞留
	}
	if p != "" {
		return p, true
	}
	if grantedAccess == 0 || time.Now().After(deadline) {
		return "", true
	}
	nt, ok := queryBounded(dup, handleNameQueryTimeout, ntObjectNameRaw)
	if !ok {
		return "", false
	}
	if nt == "" {
		return "", true
	}
	return ntPathToDosPath(nt), true
}

// queryBounded 在限时 goroutine 里跑一次句柄名称查询。所有名称类查询都必须走
// 这里：部分句柄（命名管道、过滤设备控制对象等）会让查询在内核永久阻塞，
// Sysinternals handle.exe 处理的正是同类问题。超时后该 goroutine 与复制的
// 句柄一并滞留（不再有任何动作），进程退出时由内核统一回收——绝不二次关闭
// 句柄，避免句柄值复用后误关他人句柄；单次扫描至多泄漏几把，可接受。
func queryBounded(h windows.Handle, timeout time.Duration, query func(windows.Handle) (string, error)) (string, bool) {
	done := make(chan string, 1)
	go func() {
		p, err := query(h)
		if err != nil {
			p = ""
		}
		done <- p // 超时分支下无人接收，goroutine 由此滞留，句柄随之滞留
	}()
	select {
	case p := <-done:
		return p, true
	case <-time.After(timeout):
		return "", false
	}
}

func ntObjectNameRaw(h windows.Handle) (string, error) {
	var buf [2048]byte
	var returnLength uint32
	status, _, _ := procNtQueryObject.Call(
		uintptr(h),
		uintptr(objectNameInformationClass),
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(len(buf)),
		uintptr(unsafe.Pointer(&returnLength)),
	)
	if status != ntStatusSuccess {
		return "", fmt.Errorf("NtQueryObject 状态 0x%x", status)
	}
	us := (*unicodeString)(unsafe.Pointer(&buf[0]))
	if us.Length == 0 || us.Buffer == 0 {
		return "", nil
	}
	// 名称数据就在 buf 内部：Buffer 指向紧随 UNICODE_STRING 头的字节，
	// 按偏移切回本缓冲区读取（避免 uintptr→Pointer 的 vet 误用形态）。
	base := uintptr(unsafe.Pointer(&buf[0]))
	if us.Buffer < base || us.Buffer+uintptr(us.Length) > base+uintptr(len(buf)) {
		return "", nil
	}
	offset := us.Buffer - base
	return windows.UTF16ToString(unsafe.Slice((*uint16)(unsafe.Add(unsafe.Pointer(&buf[0]), offset)), uintptr(us.Length/2))), nil
}

func getFinalPath(h windows.Handle) (string, error) {
	for size := uint32(512); ; size *= 2 {
		buf := make([]uint16, size)
		n, err := windows.GetFinalPathNameByHandle(h, &buf[0], size, 0)
		if err != nil {
			return "", err
		}
		if n == 0 {
			return "", errors.New("空路径")
		}
		if n <= size {
			return windows.UTF16ToString(buf[:n]), nil
		}
	}
}

// selfExeExcludeOverride 测试覆盖位：非空时视为"自身映像"参与同 exe 排除。
// 生产代码恒用真实 os.Executable()——回归测试用测试二进制自身充当占用子进程，
// 同 exe 会被排除逻辑误放行，测试把它指向一个永不匹配的路径来放行。
var selfExeExcludeOverride string

func selfExeExclude() string {
	if selfExeExcludeOverride != "" {
		return normalizeWinPath(selfExeExcludeOverride)
	}
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	return normalizeWinPath(exe)
}

var (
	dosDeviceMapOnce sync.Once
	dosDeviceMap     map[string]string // NT 设备名 → 盘符，如 \device\harddiskvolume3 → c:
)

// ntPathToDosPath 把 \Device\HarddiskVolume3\... 形态映射为普通盘符路径。
func ntPathToDosPath(ntPath string) string {
	dosDeviceMapOnce.Do(func() {
		dosDeviceMap = make(map[string]string)
		drives, err := windows.GetLogicalDrives()
		if err != nil {
			return
		}
		var target [512]uint16
		for c := 0; c < 26; c++ {
			if drives&(1<<uint(c)) == 0 {
				continue
			}
			letter := string(rune('A'+c)) + ":"
			n, err := windows.QueryDosDevice(windows.StringToUTF16Ptr(letter), &target[0], uint32(len(target)))
			if err != nil || n == 0 {
				continue
			}
			seq := target[:n]
			for i, r := range seq {
				if r == 0 {
					seq = seq[:i]
					break
				}
			}
			dosDeviceMap[strings.ToLower(windows.UTF16ToString(seq))] = strings.ToLower(letter)
		}
	})
	low := strings.ToLower(ntPath)
	for device, letter := range dosDeviceMap {
		if low == device {
			return letter + `\`
		}
		if strings.HasPrefix(low, device+`\`) {
			return letter + ntPath[len(device):]
		}
	}
	return ""
}

// snapshotProcessNames 一次 Toolhelp 快照拿到全部 PID → 映像名（仅用于报错展示）。
func snapshotProcessNames() map[uint32]string {
	names := make(map[uint32]string)
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return names
	}
	defer windows.CloseHandle(snapshot)
	entry := windows.ProcessEntry32{Size: uint32(unsafe.Sizeof(windows.ProcessEntry32{}))}
	if err := windows.Process32First(snapshot, &entry); err != nil {
		return names
	}
	for {
		names[entry.ProcessID] = windows.UTF16ToString(entry.ExeFile[:])
		if err := windows.Process32Next(snapshot, &entry); err != nil {
			break
		}
	}
	return names
}

func queryFullImageName(h windows.Handle) string {
	var size uint32 = 512
	for attempt := 0; attempt < 3; attempt++ {
		buf := make([]uint16, size)
		err := windows.QueryFullProcessImageName(h, 0, &buf[0], &size)
		if err == nil {
			return windows.UTF16ToString(buf[:size])
		}
	}
	return ""
}

// releaseSubtreeLocks 结束持有 root 子树句柄的进程，返回"未能结束"的占用者
// 描述（用于错误信息点名）。检测分两层：先走 PEB cwd 快查（毫秒级、零风险，
// 覆盖 GMSCP-8075 主形态），一无所获才付重型句柄扫描的代价。杀成功的记日志；
// 被排除名单挡下的（系统目录进程）计入未结束，让用户自己关。
func releaseSubtreeLocks(root string) []string {
	lockers := cwdLockers(root)
	if len(lockers) == 0 {
		lockers = handleWalkLockers(root)
	}
	if len(lockers) == 0 {
		return nil
	}
	var killed, blocked []string
	for _, locker := range lockers {
		if pathUnderAny(normalizeWinPath(locker.exe), subtreeKillExclusions) {
			blocked = append(blocked, locker.label())
			continue
		}
		if terminateProcess(locker.pid) {
			killed = append(killed, locker.label())
		} else {
			blocked = append(blocked, locker.label())
		}
	}
	if len(killed) > 0 {
		helperLog("INFO", "安装", "已结束占用安装目录的进程："+strings.Join(killed, "、"))
		time.Sleep(subtreeKillSettle)
	}
	if len(blocked) > 0 {
		helperLog("WARN", "安装", "以下进程占用安装目录且未结束："+strings.Join(blocked, "、"))
	}
	return blocked
}

func terminateProcess(pid uint32) bool {
	h, err := windows.OpenProcess(windows.PROCESS_TERMINATE, false, pid)
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)
	if err := windows.TerminateProcess(h, 1); err != nil {
		return false
	}
	// 等进程真正终止（句柄在终止时变为已通知态），失败也不回头——
	// 后面的重试窗口本身就是兜底。
	event, waitErr := windows.WaitForSingleObject(h, 3000)
	_ = event
	_ = waitErr
	return true
}
