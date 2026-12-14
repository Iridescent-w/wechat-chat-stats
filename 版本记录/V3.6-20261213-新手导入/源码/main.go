// 微信聊天统计
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ---------------- 全局 ----------------

var (
	version    = "3.6.0"
	dbPath     string // SQLite 索引路径
	dataDir    string // 数据目录
	port       = "7860"
	GDB        *DB
	browserPID = 0
)

func init() {
	// 以 exe 所在目录为根（兼容双击运行）；--data/--port 可覆盖（见 main）
	wd = exeDir()
	dataDir = filepath.Join(wd, "data")
	dbPath = filepath.Join(dataDir, "chats.db")
}

var wd string

func exeDir() string {
	if p, err := os.Executable(); err == nil {
		return filepath.Dir(p)
	}
	if p, err := os.Getwd(); err == nil {
		return p
	}
	return "."
}

// ---------------- 入口 ----------------

func main() {
	noBrowser := flag.Bool("nobrowser", false, "不自动打开浏览器")
	keepIndex := flag.Bool("keep-index", false, "保留现有索引，跳过启动时的自动导入")
	dataFlag := flag.String("data", "", "数据目录（默认 exe 同级 data/，用于多份部署隔离）")
	portFlag := flag.String("port", "", "HTTP 端口（默认 7860）")
	flag.Parse()

	if *dataFlag != "" {
		dataDir = *dataFlag
		dbPath = filepath.Join(dataDir, "chats.db")
	}
	if err := os.MkdirAll(dataDir, 0755); err != nil {
		log.Fatalf("创建数据目录失败: %v", err)
	}
	if *portFlag != "" {
		port = *portFlag
	}

	log.SetOutput(os.Stdout)
	fmt.Println(strings.Repeat("=", 54))
	fmt.Println("微信聊天统计")
	fmt.Println("服务地址: http://127.0.0.1:" + port)
	fmt.Println("数据目录:", dataDir)
	fmt.Println(strings.Repeat("=", 54))

	// 打开/创建 SQLite 索引
	var err error
	GDB, err = OpenDB(dbPath)
	if err != nil {
		log.Fatalf("打开数据库失败: %v", err)
	}
	defer GDB.Close()

	// 全文索引就绪（FTS5 分批后台回填，不阻塞启动/API）
	go func() {
		for {
			if GDB.ensureFTSBatch() {
				time.Sleep(80 * time.Millisecond)
			} else {
				time.Sleep(time.Second)
			}
		}
	}()

	// 自动发现数据源：优先 data/ 下已识别的导出文件，其次自动搜索微信目录
	if !*keepIndex || GDB.Count() == 0 {
		go autoLoadData()
	}

	// HTTP 服务（端口占用给出明确提示）
	ln, err := net.Listen("tcp", "127.0.0.1:"+port)
	if err != nil {
		log.Fatalf("端口 %s 被占用：可能已有微信聊天统计实例在运行（或换 --port 指定其他端口）。错误: %v", port, err)
	}
	mux := http.NewServeMux()
	// 静态页面
	mux.Handle("/", http.FileServer(webAssets()))
	// API
	mux.HandleFunc("/api/", apiHandler)

	server := &http.Server{Handler: mux}

	if !*noBrowser {
		go openBrowserAndWatch("http://127.0.0.1:"+port, func() {
			log.Println("浏览器已关闭，服务停止")
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = server.Shutdown(ctx)
			os.Exit(0)
		})
	}

	log.Println("服务已启动，按 Ctrl+C 停止")
	if err := server.Serve(ln); err != nil && err != http.ErrServerClosed {
		log.Fatal(err)
	}
}

// ---------------- 浏览器管理 ----------------

// openBrowserAndWatch 打开默认浏览器；检测到浏览器新进程退出后调用 onExit
func openBrowserAndWatch(url string, onExit func()) {
	// 启动前快照浏览器进程
	before := browserProcesses()
	launchBrowser(url)
	time.Sleep(3 * time.Second)
	after := browserProcesses()
	newPIDs := []int{}
	for _, p := range after {
		if !contains(before, p) {
			newPIDs = append(newPIDs, p)
		}
	}
	if len(newPIDs) == 0 {
		// 复用已有浏览器进程（无新进程），无法精确跟踪：轮询该浏览器是否整体退出
		for {
			cur := browserProcesses()
			alive := 0
			for _, p := range cur {
				if contains(before, p) {
					alive++
				}
			}
			if alive == 0 {
				onExit()
				return
			}
			time.Sleep(5 * time.Second)
		}
	}
	// 跟踪新打开的浏览器进程
	for {
		alive := false
		for _, pid := range newPIDs {
			if processAlive(pid) {
				alive = true
				break
			}
		}
		if !alive {
			onExit()
			return
		}
		time.Sleep(5 * time.Second)
	}
}

func launchBrowser(url string) {
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.Command("cmd", "/c", "start", "", url)
	} else {
		cmd = exec.Command("xdg-open", url)
	}
	_ = cmd.Start()
}

var procRe = regexp.MustCompile(`\s+(\d+)\s+chrome\.exe|\s+(\d+)\s+msedge\.exe|\s+(\d+)\s+firefox\.exe|\s+(\d+)\s+360se\.exe|\s+(\d+)\s+QQBrowser\.exe|\s+(\d+)\s+opera\.exe|\s+(\d+)\s+brave\.exe`)

// browserProcesses 返回当前常见浏览器进程 PID
func browserProcesses() []int {
	out, err := exec.Command("tasklist", "/FI", "IMAGENAME eq chrome.exe").Output()
	ids := []int{}
	if err == nil {
		ids = append(ids, parsePIDs(string(out))...)
	}
	for _, name := range []string{"msedge.exe", "firefox.exe", "360se.exe", "QQBrowser.exe", "opera.exe", "brave.exe", "iexplore.exe"} {
		if o, err := exec.Command("tasklist", "/FI", "IMAGENAME eq "+name).Output(); err == nil {
			ids = append(ids, parsePIDs(string(o))...)
		}
	}
	return ids
}

func parsePIDs(out string) []int {
	ids := []int{}
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 {
			if pid, err := strconv.Atoi(fields[1]); err == nil {
				ids = append(ids, pid)
			}
		}
	}
	return ids
}

func processAlive(pid int) bool {
	out, err := exec.Command("tasklist", "/FI", fmt.Sprintf("PID eq %d", pid)).Output()
	if err != nil {
		return false
	}
	return strings.Contains(string(out), strconv.Itoa(pid))
}

func contains(s []int, v int) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

// ---------------- 数据加载 ----------------

var loadOnce sync.Once

func autoLoadData() {
	loadOnce.Do(func() {
		GDB.mu.RLock()
		skip := GDB.metaGet("skip_auto_import") == "1"
		GDB.mu.RUnlock()
		if skip {
			log.Println("已从备份恢复，保留恢复结果；可在数据页主动合并新的 JSONL")
			return
		}
		// 合并当前工作目录的数据源并去重
		srcs := SourceInfos()
		if len(srcs) > 0 {
			files := []string{}
			var gb float64
			for _, s := range srcs {
				files = append(files, s.Path)
				gb += float64(s.Size) / 1e9
			}
			log.Printf("发现 %d 个聊天记录数据源（合计约 %.2f GB），合并去重导入…", len(srcs), gb)
			if GDB.Exists() {
				GDB.indexMu.Lock()
				GDB.importFilesLocked(files, nil, false, true)
				return
			}
			GDB.EnsureIndexMulti(files, func(done int64, total int64) {
				if total > 0 && done%500000 == 0 {
					log.Printf("导入进度: %d / %d", done, total)
				}
			})
			return
		}
		// 2) 无 JSONL 时自动搜索微信目录（注册表/默认/各盘 xwechat_files）
		log.Println("未发现 JSONL 导出，自动搜索微信目录…")
		res := DiscoverWeChatDirs()
		if dirs, ok := res["dirs"].([]WeChatDir); ok && len(dirs) > 0 {
			log.Printf("自动发现 %d 个微信数据目录，首选: %s（%s，%d 个账号，%d 个消息库）。", len(dirs), dirs[0].Path, dirs[0].Format, dirs[0].Accounts, dirs[0].MessageDBs)
		} else if GDB.Count() == 0 {
			log.Println("尚无本地聊天索引且没有发现微信数据目录")
		}
	})
}

func findJSONL() string {
	// 在 exe 同级 data/ 中查找最大的 JSONL 导出
	roots := []string{filepath.Join(dataDir, "*.jsonl"), filepath.Join(dataDir, "*.json")}
	best, bestSize := "", int64(0)
	for _, pat := range roots {
		files, _ := filepath.Glob(pat)
		for _, f := range files {
			if st, err := os.Stat(f); err == nil && st.Size() > bestSize {
				best, bestSize = f, st.Size()
			}
		}
	}
	return best
} // ---------------- API ----------------

func apiHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	path := strings.TrimPrefix(r.URL.Path, "/api/")
	path = strings.TrimSuffix(path, "/")
	q := r.URL.Query()

	writeJSON := func(v interface{}) {
		_ = json.NewEncoder(w).Encode(v)
	}
	writeErr := func(msg string, code int) {
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
	}
	if path == "backup" || path == "restore" {
		handleBackupAPI(w, r, path)
		return
	}
	if path == "import" || path == "import_upload" || path == "reindex" || path == "export" || path == "open_exporter" {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			writeErr("此操作需要 POST 请求", http.StatusMethodNotAllowed)
			return
		}
		if !isLocalRequest(r) {
			writeErr("此操作只能从本机同一地址的统计网页发起", http.StatusForbidden)
			return
		}
	}

	switch {
	case path == "exporter":
		writeJSON(map[string]interface{}{"installed": installedExporter() != ""})
	case path == "open_exporter":
		if err := openInstalledExporter(); err != nil {
			writeErr("未能打开导出工具。请从开始菜单打开 WeFlow 或 WeFlow Lite；尚未安装时可查看首次使用指引。", http.StatusNotFound)
			return
		}
		writeJSON(map[string]interface{}{"ok": true})
	case path == "meta":
		state := GDB.ImportStatus()
		writeJSON(map[string]interface{}{
			"version":   version,
			"engine":    "go",
			"db_exists": state.Count > 0,
			"db_count":  state.Count,
			"indexing":  state.Indexing,
			"data_dir":  dataDir,
		})
	case path == "sources":
		state := GDB.ImportStatus()
		response := map[string]interface{}{"sources": SourceInfos(), "count": state.Count, "import": state}
		if !state.Indexing {
			response["source"] = GDB.Source()
			response["summary"] = GDB.DataSummary()
		}
		writeJSON(response)
	case path == "reindex":
		srcs := SourceInfos()
		files := []string{}
		for _, s := range srcs {
			files = append(files, s.Path)
		}
		if len(files) == 0 {
			writeErr("没有找到可识别的聊天记录导出文件", 400)
			return
		}
		if !GDB.StartMergeIndexMulti(files) {
			writeErr("已有导入任务正在运行", http.StatusConflict)
			return
		}
		writeJSON(map[string]interface{}{"ok": true, "msg": "正在合并去重重建索引…", "files": len(files)})
	case path == "discover":
		writeJSON(DiscoverWeChatDirs())
	case path == "import":
		p := q.Get("path")
		if p == "" {
			writeErr("缺少 path 参数", 400)
			return
		}
		info, err := os.Stat(p)
		if err != nil || !info.Mode().IsRegular() || info.Size() == 0 || !supportedChatExport(p) {
			writeErr("这个文件不像可识别的聊天记录导出文件；请选 WeFlow/WeFlow Lite 导出的 JSON 或 ChatLab 逐行 JSON 文件", http.StatusBadRequest)
			return
		}
		if !GDB.StartMergeIndexMulti([]string{p}) {
			writeErr("已有导入任务正在运行", http.StatusConflict)
			return
		}
		writeJSON(map[string]interface{}{"ok": true, "msg": "后台导入中…"})
	case path == "import_upload":
		r.Body = http.MaxBytesReader(w, r.Body, 8<<30)
		if err := r.ParseMultipartForm(32 << 20); err != nil {
			writeErr("读取上传文件失败："+err.Error(), http.StatusBadRequest)
			return
		}
		if r.MultipartForm != nil {
			defer r.MultipartForm.RemoveAll()
		}
		files := r.MultipartForm.File["files"]
		if len(files) == 0 {
			files = r.MultipartForm.File["file"]
		}
		if len(files) == 0 {
			writeErr("请选择聊天记录导出文件", http.StatusBadRequest)
			return
		}
		if err := os.MkdirAll(dataDir, 0755); err != nil {
			writeErr("无法创建数据目录："+err.Error(), http.StatusInternalServerError)
			return
		}
		saved := []string{}
		cleanup := func() {
			for _, path := range saved {
				_ = os.Remove(path)
			}
		}
		var totalBytes int64
		for _, header := range files {
			ext := strings.ToLower(filepath.Ext(header.Filename))
			if (ext != ".jsonl" && ext != ".json") || header.Size == 0 {
				cleanup()
				writeErr("请选择非空的聊天记录导出文件", http.StatusBadRequest)
				return
			}
			file, err := header.Open()
			if err != nil {
				cleanup()
				writeErr("读取上传文件失败："+err.Error(), http.StatusBadRequest)
				return
			}
			dst, err := os.CreateTemp(dataDir, "upload_*"+ext+".tmp")
			if err != nil {
				file.Close()
				cleanup()
				writeErr("无法保存上传文件："+err.Error(), http.StatusInternalServerError)
				return
			}
			tempPath := dst.Name()
			written, copyErr := io.Copy(dst, file)
			file.Close()
			closeErr := dst.Close()
			if copyErr != nil || closeErr != nil || written == 0 {
				_ = os.Remove(tempPath)
				cleanup()
				writeErr("保存上传文件失败", http.StatusInternalServerError)
				return
			}
			finalPath := strings.TrimSuffix(tempPath, ".tmp")
			if err := os.Rename(tempPath, finalPath); err != nil {
				_ = os.Remove(tempPath)
				cleanup()
				writeErr("完成上传文件保存失败："+err.Error(), http.StatusInternalServerError)
				return
			}
			if !supportedChatExport(finalPath) {
				_ = os.Remove(finalPath)
				cleanup()
				writeErr("这个文件无法识别为聊天记录导出。请导出 WeFlow JSON、ChatLab JSON 或逐行 JSON 文件；微信数据库不能直接导入。", http.StatusBadRequest)
				return
			}
			saved = append(saved, finalPath)
			totalBytes += written
		}
		if !GDB.startImport(saved, true, true, cleanup) {
			cleanup()
			writeErr("已有导入任务正在运行", http.StatusConflict)
			return
		}
		writeJSON(map[string]interface{}{"ok": true, "files": len(saved), "size": totalBytes})
	case path == "status":
		state := GDB.ImportStatus()
		response := map[string]interface{}{"indexing": state.Indexing, "count": state.Count, "import": state}
		if !state.Indexing {
			response["jsonl"] = GDB.Source()
			response["summary"] = GDB.DataSummary()
		}
		writeJSON(response)
	case path == "chats":
		// min=最小条数（默认 30），limit=数量上限（0=全部），前端"显示全部"用 min=1&limit=0
		min := atoiOr(q.Get("min"), 30)
		limit := atoiOr(q.Get("limit"), 500)
		chats := GDB.Chats2(min, limit)
		writeJSON(map[string]interface{}{"chats": chats, "count": len(chats)})
	case path == "global_characters":
		writeJSON(GDB.GlobalCharacters())
	case path == "text_stats":
		threshold := 100
		if value := q.Get("long_threshold"); value != "" {
			var err error
			threshold, err = strconv.Atoi(value)
			if err != nil || threshold < 1 || threshold > 100000 {
				writeErr("长文本阈值须为1到100000的整数", 400)
				return
			}
		}
		var bounds [2]int64
		for i, key := range []string{"from", "to"} {
			if value := q.Get(key); value != "" {
				date, err := time.ParseInLocation("2006-01-02", value, time.Local)
				if err != nil {
					writeErr("日期格式须为YYYY-MM-DD", 400)
					return
				}
				if i == 1 {
					date = date.AddDate(0, 0, 1)
				}
				bounds[i] = date.Unix()
			}
		}
		if bounds[0] > 0 && bounds[1] > 0 && bounds[0] >= bounds[1] {
			writeErr("开始日期不能晚于结束日期", 400)
			return
		}
		writeJSON(GDB.TextStats(q.Get("chat"), threshold, bounds[:]...))
	case path == "call_stats":
		window := 30
		if value := q.Get("window_minutes"); value != "" {
			var err error
			window, err = strconv.Atoi(value)
			if err != nil || window < 1 || window > 1440 {
				writeErr("通话关联窗口须为 1 到 1440 分钟的整数", 400)
				return
			}
		}
		writeJSON(GDB.CallStats(q.Get("chat"), window))
	case path == "annual_report":
		chat := q.Get("chat")
		if chat == "" {
			writeErr("缺少 chat 参数", 400)
			return
		}
		year := atoiOr(q.Get("year"), time.Now().Year())
		gap := atoiOr(q.Get("reply_gap_minutes"), 30)
		if gap < 1 || gap > 10080 {
			writeErr("回复间隔须为 1 到 10080 分钟的整数", 400)
			return
		}
		writeJSON(GDB.AnnualStats(chat, year, gap))
	case path == "annual_years":
		chat := q.Get("chat")
		if chat == "" {
			writeErr("缺少 chat 参数", 400)
			return
		}
		writeJSON(map[string]interface{}{"years": GDB.AnnualYears(chat)})
	case path == "stats":
		chat := q.Get("chat")
		if chat == "" {
			writeErr("缺少 chat 参数", 400)
			return
		}
		gap := 30
		if value := q.Get("reply_gap_minutes"); value != "" {
			var err error
			gap, err = strconv.Atoi(value)
			if err != nil || gap < 1 || gap > 10080 {
				writeErr("回复间隔须为 1 到 10080 分钟的整数", 400)
				return
			}
		}
		writeJSON(GDB.Stats(chat, gap))
	case path == "sentiment" || strings.HasPrefix(path, "sentiment_"):
		writeErr("旧情感与关系评分已移除，请使用 stats 中的互动统计", http.StatusGone)
	case path == "search":
		// FTS5 全文搜索：支持会话、类型、发送方与时间筛选，并汇总命中分布。
		kw := q.Get("q")
		page := atoiOr(q.Get("page"), 1)
		ps := atoiOr(q.Get("ps"), 50)
		from, err := parseSearchDate(q.Get("from"), false)
		if err != nil {
			writeErr("开始日期格式须为 YYYY-MM-DD", 400)
			return
		}
		to, err := parseSearchDate(q.Get("to"), true)
		if err != nil {
			writeErr("结束日期格式须为 YYYY-MM-DD", 400)
			return
		}
		if from > 0 && to > 0 && from >= to {
			writeErr("开始日期不能晚于结束日期", 400)
			return
		}
		sender := atoiOr(q.Get("sender"), -1)
		if sender < -1 || sender > 1 {
			writeErr("发送方筛选无效", 400)
			return
		}
		writeJSON(GDB.SearchMessagesFiltered(kw, q.Get("chat"), q.Get("type"), sender, page, ps, from, to))
	case path == "search_filters":
		writeJSON(GDB.SearchFilterOptions())
	case path == "export":
		chat := q.Get("chat")
		fmt := q.Get("fmt")
		if fmt == "" {
			fmt = "json"
		}
		writeJSON(GDB.Export(chat, fmt))
	case path == "import_scan":
		p := q.Get("path")
		var files []ChatExportFile
		if p != "" {
			files = findChatExportsInDir(p, 4)
		}
		writeJSON(map[string]interface{}{"exports": files})
	default:
		writeErr("not found: "+path, 404)
	}
}

func isLocalRequest(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return false
	}
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	parsed, err := url.Parse(origin)
	if err != nil {
		return false
	}
	return parsed.Scheme == "http" && parsed.Host == r.Host &&
		(parsed.Hostname() == "127.0.0.1" || parsed.Hostname() == "localhost" || parsed.Hostname() == "::1")
}

func parseSearchDate(value string, exclusiveEnd bool) (int64, error) {
	if value == "" {
		return 0, nil
	}
	date, err := time.ParseInLocation("2006-01-02", value, time.Local)
	if err != nil {
		return 0, err
	}
	if exclusiveEnd {
		date = date.AddDate(0, 0, 1)
	}
	return date.Unix(), nil
}

func atoiOr(s string, def int) int {
	if v, err := strconv.Atoi(s); err == nil {
		return v
	}
	return def
}
