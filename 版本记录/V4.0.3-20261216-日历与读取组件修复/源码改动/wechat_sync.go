package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
)

const weChatSyncTempPrefix = "wechat-chat-stats-sync-"

type WeChatSyncState struct {
	Running       bool   `json:"running"`
	Stage         string `json:"stage"`
	Progress      int    `json:"progress"`
	Message       string `json:"message"`
	Rows          int64  `json:"rows"`
	Imported      int64  `json:"imported"`
	Duplicates    int64  `json:"duplicates"`
	Invalid       int64  `json:"invalid"`
	MissingTS     int64  `json:"missing_timestamp"`
	MissingSender int64  `json:"missing_sender"`
	Error         string `json:"error,omitempty"`
	CleanupWarn   string `json:"cleanup_warning,omitempty"`
}

var weChatSyncJob = struct {
	sync.RWMutex
	state WeChatSyncState
}{}

func weChatSyncState() WeChatSyncState {
	weChatSyncJob.RLock()
	defer weChatSyncJob.RUnlock()
	return weChatSyncJob.state
}

func updateWeChatSync(update func(*WeChatSyncState)) {
	weChatSyncJob.Lock()
	update(&weChatSyncJob.state)
	weChatSyncJob.Unlock()
}

func handleWeChatSyncAPI(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeSyncError(w, "此操作需要 POST 请求", http.StatusMethodNotAllowed)
		return
	}
	if !isLocalRequest(r) {
		writeSyncError(w, "此操作只能从本机统计网页发起", http.StatusForbidden)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	var request struct {
		Confirmed bool `json:"confirmed"`
	}
	if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
		writeSyncError(w, "读取确认信息失败", http.StatusBadRequest)
		return
	}
	if err := startWeChatSync(request.Confirmed); err != nil {
		writeSyncError(w, err.Error(), http.StatusConflict)
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]interface{}{"ok": true})
}

func writeSyncError(w http.ResponseWriter, message string, status int) {
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": message})
}

func startWeChatSync(confirmed bool) error {
	if !confirmed {
		return errors.New("请先阅读并确认本机读取说明")
	}
	if GDB == nil {
		return errors.New("统计数据库尚未就绪")
	}
	if GDB.Indexing() {
		return errors.New("当前已有导入任务，请等它完成后再同步")
	}

	weChatSyncJob.Lock()
	if weChatSyncJob.state.Running {
		weChatSyncJob.Unlock()
		return errors.New("微信同步任务已在运行")
	}
	weChatSyncJob.state = WeChatSyncState{
		Running:  true,
		Stage:    "准备",
		Progress: 1,
		Message:  "正在检查本机运行环境…",
	}
	weChatSyncJob.Unlock()

	go runWeChatSync()
	return nil
}

func runWeChatSync() {
	defer updateWeChatSync(func(state *WeChatSyncState) { state.Running = false })

	python := filepath.Join(wd, "runtime", "python.exe")
	script := filepath.Join(wd, "scripts", "decrypt_wechat.py")
	missing := make([]string, 0, 2)
	if !isRegularFile(python) {
		missing = append(missing, `runtime\python.exe`)
	}
	if !isRegularFile(script) {
		missing = append(missing, `scripts\decrypt_wechat.py`)
	}
	if len(missing) > 0 {
		failWeChatSync("缺少便携读取组件：" + strings.Join(missing, "、") + "。请将完整 V4.0.3 压缩包解压到新文件夹后运行，不要只复制 EXE。")
		return
	}
	if GDB.Indexing() {
		failWeChatSync("当前已有导入任务，请等它完成后再同步。")
		return
	}

	workDir, err := os.MkdirTemp(os.TempDir(), weChatSyncTempPrefix+strconv.Itoa(os.Getpid())+"-")
	if err != nil {
		failWeChatSync("无法创建本机临时工作目录：" + err.Error())
		return
	}
	defer func() {
		if err := removeWeChatSyncTempDir(os.TempDir(), workDir); err != nil {
			updateWeChatSync(func(state *WeChatSyncState) {
				state.CleanupWarn = "临时解密数据未能自动清理，请手动检查：" + workDir
			})
		}
	}()

	exportPath := filepath.Join(workDir, "messages.jsonl")
	updateWeChatSync(func(state *WeChatSyncState) {
		state.Stage = "读取微信"
		state.Progress = 5
		state.Message = "正在定位已登录的微信账号并读取数据库密钥…"
	})
	cmd := exec.Command(python, script, "--out", exportPath, "--work-dir", workDir)
	cmd.Env = replaceEnvironment(os.Environ(), map[string]string{
		"TMP":                     workDir,
		"TEMP":                    workDir,
		"WECHATAUTO_KEYS_DIR":     filepath.Join(workDir, "keys"),
		"PYTHONDONTWRITEBYTECODE": "1",
		"PYTHONNOUSERSITE":        "1",
		"PYTHONUTF8":              "1",
	})
	cmd.Stdout = io.Discard
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		failWeChatSync("无法启动本机读取组件：" + err.Error())
		return
	}
	if err := cmd.Start(); err != nil {
		failWeChatSync("无法启动本机读取组件：" + err.Error())
		return
	}
	scanner := bufio.NewScanner(stderr)
	scanner.Buffer(make([]byte, 4096), 1<<20)
	for scanner.Scan() {
		handleWeChatSyncOutput(scanner.Text())
	}
	scanErr := scanner.Err()
	waitErr := cmd.Wait()
	if scanErr != nil {
		failWeChatSync("读取组件输出失败：" + scanErr.Error())
		return
	}
	if waitErr != nil {
		state := weChatSyncState()
		message := state.Error
		if message == "" {
			message = explainWeChatSyncFailure(waitErr)
		}
		failWeChatSync(message)
		return
	}
	info, err := os.Stat(exportPath)
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		failWeChatSync("微信读取未生成消息数据。请确认微信已登录，并检查是否支持当前微信版本。")
		return
	}

	var rows int64
	_, err = walkImportRows(exportPath, func(_ JSONLRow, _ bool) error {
		rows++
		return nil
	})
	if err != nil {
		failWeChatSync("读取临时消息数据失败，原有统计没有改变。")
		return
	}
	if rows == 0 {
		failWeChatSync("没有发现可导入的聊天消息，原有统计没有改变。")
		return
	}
	updateWeChatSync(func(state *WeChatSyncState) {
		state.Stage = "合并记录"
		state.Progress = 76
		state.Rows = rows
		state.Message = fmt.Sprintf("已读取 %s 条消息，正在与已有统计去重合并…", fmtCount(rows))
	})

	if !GDB.StartMergeIndexMulti([]string{exportPath}) {
		failWeChatSync("已有导入任务正在运行，微信数据尚未合并。")
		return
	}
	for GDB.Indexing() {
		importState := GDB.ImportStatus()
		if importState.Estimated > 0 {
			progress := 76 + int(importState.Processed*22/importState.Estimated)
			if progress > 98 {
				progress = 98
			}
			updateWeChatSync(func(state *WeChatSyncState) {
				state.Progress = progress
				state.Message = fmt.Sprintf("正在合并记录：%s / %s 条…", fmtCount(importState.Processed), fmtCount(importState.Estimated))
			})
		}
		time.Sleep(250 * time.Millisecond)
	}
	importState := GDB.ImportStatus()
	if importState.Error != "" {
		failWeChatSync("合并失败，原有统计已保留：" + importState.Error)
		return
	}
	GDB.markDirectWeChatSync()
	updateWeChatSync(func(state *WeChatSyncState) {
		state.Stage = "完成"
		state.Progress = 100
		state.Rows = importState.Processed
		state.Imported = importState.Imported
		state.Duplicates = importState.Duplicates
		state.Invalid = importState.Invalid
		state.MissingTS = importState.MissingTS
		state.MissingSender = importState.MissingSender
		state.Message = fmt.Sprintf(
			"同步完成：新增 %s 条，已存在 %s 条；跳过无效 %s 条、缺少时间 %s 条、无法确认发送方 %s 条。",
			fmtCount(importState.Imported), fmtCount(importState.Duplicates),
			fmtCount(importState.Invalid), fmtCount(importState.MissingTS), fmtCount(importState.MissingSender),
		)
	})
}

func (d *DB) markDirectWeChatSync() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.source = "微信本机数据库"
	d.metaSet("last_import_source", d.source)
	d.metaSet("direct_wechat_sync", "1")
}

func handleWeChatSyncOutput(line string) {
	line = strings.TrimSpace(line)
	if strings.HasPrefix(line, "[ERROR]") {
		message := strings.TrimSpace(strings.TrimPrefix(line, "[ERROR]"))
		updateWeChatSync(func(state *WeChatSyncState) { state.Error = message })
		return
	}
	if strings.HasPrefix(line, "[DONE]") {
		fields := parseWeChatSyncFields(strings.TrimSpace(strings.TrimPrefix(line, "[DONE]")))
		updateWeChatSync(func(state *WeChatSyncState) {
			if rows, err := strconv.ParseInt(fields["total"], 10, 64); err == nil {
				state.Rows = rows
			}
			state.Stage = "核对数据"
			state.Progress = 72
			state.Message = "正在核对消息并准备合并…"
		})
		return
	}
	if !strings.HasPrefix(line, "[PROGRESS]") {
		return
	}
	fields := parseWeChatSyncFields(strings.TrimSpace(strings.TrimPrefix(line, "[PROGRESS]")))
	stage := fields["stage"]
	updateWeChatSync(func(state *WeChatSyncState) {
		switch stage {
		case "keys":
			state.Stage = "解锁数据库"
			state.Progress = 20
			state.Message = "已找到微信数据库，正在验证密钥…"
		case "sender_index":
			state.Stage = "识别发送方"
			state.Progress = 25
			state.Message = "正在按消息分片校准发送方，未知归属不会猜测。"
		case "nickname":
			state.Stage = "识别会话"
			state.Progress = 30
			state.Message = "正在读取会话名称…"
		case "export":
			state.Stage = "读取消息"
			state.Progress = 35
			state.Message = "正在读取微信消息分片…"
		case "rows":
			if rows, err := strconv.ParseInt(fields["count"], 10, 64); err == nil {
				state.Rows = rows
				state.Progress = 35 + int(minInt64(rows, 250000)*35/250000)
				state.Message = fmt.Sprintf("已读取 %s 条消息…", fmtCount(rows))
			}
		}
	})
}

func parseWeChatSyncFields(value string) map[string]string {
	fields := make(map[string]string)
	for _, item := range strings.Fields(value) {
		key, val, ok := strings.Cut(item, "=")
		if ok {
			fields[key] = val
		}
	}
	return fields
}

func explainWeChatSyncFailure(err error) string {
	text := strings.ToLower(err.Error())
	switch {
	case strings.Contains(text, "permission"), strings.Contains(text, "access is denied"):
		return "无法读取微信进程。请确认微信已登录，并让统计工具与微信以相同的 Windows 权限运行。"
	case strings.Contains(text, "no module named"), strings.Contains(text, "modulenotfounderror"):
		return "便携读取组件不完整，请重新解压完整程序包。"
	default:
		return "读取微信失败。请确认微信桌面版已登录并保持运行；如果仍失败，可能是微信更新后需要兼容适配。"
	}
}

func failWeChatSync(message string) {
	updateWeChatSync(func(state *WeChatSyncState) {
		state.Stage = "失败"
		state.Progress = 0
		state.Error = message
		state.Message = message
	})
}

func replaceEnvironment(env []string, overrides map[string]string) []string {
	keys := make(map[string]string, len(overrides))
	for key := range overrides {
		keys[strings.ToUpper(key)] = key
	}
	out := make([]string, 0, len(env)+len(overrides))
	for _, item := range env {
		key, _, ok := strings.Cut(item, "=")
		if !ok {
			continue
		}
		if _, replaced := keys[strings.ToUpper(key)]; replaced {
			continue
		}
		out = append(out, item)
	}
	for key, value := range overrides {
		out = append(out, key+"="+value)
	}
	return out
}

func cleanupStaleWeChatSyncDirs(root string) {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return
	}
	entries, err := os.ReadDir(absRoot)
	if err != nil {
		return
	}
	re := regexp.MustCompile(`^` + regexp.QuoteMeta(weChatSyncTempPrefix) + `(\d+)-`)
	for _, entry := range entries {
		match := re.FindStringSubmatch(entry.Name())
		if len(match) != 2 {
			continue
		}
		pid, err := strconv.ParseUint(match[1], 10, 32)
		if err != nil || uint32(pid) == uint32(os.Getpid()) || syncProcessAlive(uint32(pid)) {
			continue
		}
		path := filepath.Join(absRoot, entry.Name())
		info, err := os.Lstat(path)
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		if time.Since(info.ModTime()) < 24*time.Hour {
			continue
		}
		_ = removeWeChatSyncTempDir(absRoot, path)
	}
}

func syncProcessAlive(pid uint32) bool {
	handle, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err == nil {
		_ = windows.CloseHandle(handle)
		return true
	}
	return errors.Is(err, windows.ERROR_ACCESS_DENIED)
}

func removeWeChatSyncTempDir(expectedRoot, path string) error {
	root, err := filepath.Abs(expectedRoot)
	if err != nil {
		return err
	}
	target, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	if filepath.Dir(target) != root || !strings.HasPrefix(filepath.Base(target), weChatSyncTempPrefix) {
		return errors.New("拒绝清理非本程序临时目录")
	}
	info, err := os.Lstat(target)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("临时目录类型不安全，未删除")
	}
	return os.RemoveAll(target)
}

func isRegularFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

func minInt64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}

func fmtCount(n int64) string {
	value := strconv.FormatInt(n, 10)
	start := 0
	if strings.HasPrefix(value, "-") {
		start = 1
	}
	var formatted strings.Builder
	for i := 0; i < len(value); i++ {
		if i > start && (len(value)-i)%3 == 0 {
			formatted.WriteByte(',')
		}
		formatted.WriteByte(value[i])
	}
	return formatted.String()
}

func handleWeChatSyncScanner(reader io.Reader) error {
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 4096), 1<<20)
	for scanner.Scan() {
		handleWeChatSyncOutput(scanner.Text())
	}
	return scanner.Err()
}
