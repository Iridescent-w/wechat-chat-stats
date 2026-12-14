package main

import (
	"crypto/md5"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// ---------------- 时间工具 ----------------

func timeUnix(ts int64) time.Time {
	return time.Unix(ts, 0).Local()
}
func timeUnixNow() int64 {
	return time.Now().Unix()
}

// ---------------- 微信目录自动发现 ----------------

// WeChatDir 一个微信数据目录候选（结构化，供前端列表选择）
type WeChatDir struct {
	Path         string   `json:"path"`
	Name         string   `json:"name"`
	Format       string   `json:"format"` // "new"=微信4.0 xwechat_files, "old"=旧版 WeChat Files
	Accounts     int      `json:"accounts"`
	AccountsList []string `json:"accounts_list"`
	JSONL        []string `json:"jsonl"` // 目录内（浅层递归）发现的 JSONL 导出
	Updated      string   `json:"updated"`
	Verified     bool     `json:"verified"`
	MessageDBs   int      `json:"message_dbs"`
	Origin       string   `json:"origin"`
}

type ChatExportFile struct {
	Path    string `json:"path"`
	Name    string `json:"name"`
	Format  string `json:"format"`
	Size    int64  `json:"size"`
	Updated string `json:"updated"`
}

type discoveryRoot struct{ path, origin string }

func DiscoverWeChatDirs() map[string]interface{} {
	cands := []WeChatDir{}
	exports := discoverChatExports()

	for _, root := range discoverWeChatRoots() {
		if d := analyzeWeChatRoot(root.path); d != nil {
			d.Origin = root.origin
			cands = append(cands, *d)
			for _, file := range findChatExportsInDir(root.path, 3) {
				exports = append(exports, file)
			}
		}
	}

	return map[string]interface{}{
		"dirs":    cands,
		"exports": uniqueChatExports(exports),
		"jsonl":   SourceInfos(), // 保留旧前端字段
	}
}

func discoverChatExports() []ChatExportFile {
	home, _ := os.UserHomeDir()
	docs, _ := windows.KnownFolderPath(windows.FOLDERID_Documents, 0)
	desktop, _ := windows.KnownFolderPath(windows.FOLDERID_Desktop, 0)
	downloads, _ := windows.KnownFolderPath(windows.FOLDERID_Downloads, 0)
	roots := []string{desktop, filepath.Join(home, "Desktop"), downloads, filepath.Join(home, "Downloads"), docs, filepath.Join(home, "Documents")}
	seen := map[string]bool{}
	var files []ChatExportFile
	add := func(root string) {
		if root == "" {
			return
		}
		key := strings.ToLower(filepath.Clean(root))
		if seen[key] {
			return
		}
		seen[key] = true
		files = append(files, findChatExportsInDir(root, 4)...)
	}
	for _, root := range roots {
		add(root)
	}
	if dataDir != "" && !strings.EqualFold(filepath.Base(dataDir), "data") {
		add(filepath.Join(filepath.Dir(dataDir), "data"))
	}
	for _, source := range SourceInfos() {
		if file := chatExportFile(source.Path); file.Path != "" {
			files = append(files, file)
		}
	}
	return uniqueChatExports(files)
}

func chatExportFile(path string) ChatExportFile {
	if !supportedChatExport(path) {
		return ChatExportFile{}
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		return ChatExportFile{}
	}
	format := "聊天记录导出"
	if strings.EqualFold(filepath.Ext(path), ".jsonl") {
		format = "逐条聊天记录导出"
	}
	return ChatExportFile{
		Path:    path,
		Name:    filepath.Base(path),
		Format:  format,
		Size:    info.Size(),
		Updated: info.ModTime().Format("2006-01-02 15:04"),
	}
}

func uniqueChatExports(files []ChatExportFile) []ChatExportFile {
	seen := make(map[string]bool, len(files))
	out := make([]ChatExportFile, 0, len(files))
	for _, file := range files {
		if file.Path == "" {
			continue
		}
		key := strings.ToLower(filepath.Clean(file.Path))
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, file)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Updated != out[j].Updated {
			return out[i].Updated > out[j].Updated
		}
		return out[i].Name < out[j].Name
	})
	if len(out) > 80 {
		out = out[:80]
	}
	return out
}

func discoverWeChatRoots() []discoveryRoot {
	roots := []discoveryRoot{}
	seen := map[string]bool{}
	add := func(d, origin string) {
		d = strings.TrimSpace(d)
		if d == "" {
			return
		}
		if fi, err := os.Stat(d); err == nil && fi.IsDir() {
			d = filepath.Clean(d)
			k := strings.ToLower(d)
			if !seen[k] {
				seen[k] = true
				roots = append(roots, discoveryRoot{d, origin})
			}
		}
	}

	addLocation := func(base, origin string) {
		for _, p := range wechatRootCandidates(base) {
			add(p, origin)
		}
	}

	// 1) 用户文档默认路径
	home, _ := os.UserHomeDir()
	docs, _ := windows.KnownFolderPath(windows.FOLDERID_Documents, 0)
	if docs == "" && home != "" {
		docs = filepath.Join(home, "Documents")
	}
	add(configuredWeChatRoot(os.Getenv("APPDATA"), docs), "微信配置")
	for _, base := range []string{docs, home} {
		if base != "" {
			add(filepath.Join(base, "xwechat_files"), "默认目录")
			add(filepath.Join(base, "WeChat Files"), "默认目录")
		}
	}

	// 2) 注册表（微信安装信息里的数据保存路径）
	for _, reg := range []string{
		`HKEY_CURRENT_USER\Software\Tencent\WeChat`,
		`HKEY_CURRENT_USER\Software\Tencent\Weixin`,
		`HKEY_CURRENT_USER\Software\Tencent\xwechat`,
		`HKEY_LOCAL_MACHINE\Software\Tencent\WeChat`,
		`HKEY_LOCAL_MACHINE\Software\Tencent\xwechat`,
		`HKEY_LOCAL_MACHINE\Software\WOW6432Node\Tencent\WeChat`,
		`HKEY_LOCAL_MACHINE\Software\WOW6432Node\Tencent\xwechat`,
	} {
		for _, p := range regSavePaths(reg) {
			addLocation(p, "注册表")
		}
	}

	// 3) 全盘扫描：每个盘符根目录 + 一级子目录
	for _, drive := range listDrives() {
		root := drive + `:\`
		add(filepath.Join(root, "xwechat_files"), "固定磁盘搜索")
		add(filepath.Join(root, "WeChat Files"), "固定磁盘搜索")
		if entries, err := os.ReadDir(root); err == nil {
			for _, e := range entries {
				if !e.IsDir() {
					continue
				}
				n := strings.ToLower(e.Name())
				if strings.Contains(n, "wechat") {
					addLocation(filepath.Join(root, e.Name()), "固定磁盘搜索")
				}
			}
		}
	}
	return roots
}

func wechatRootCandidates(base string) []string {
	return []string{
		base,
		filepath.Join(base, "xwechat_files"),
		filepath.Join(base, "WeChat Files"),
	}
}

// regSavePaths 从注册表查询微信数据保存路径（FileSavePath / DataPath）
func regSavePaths(reg string) []string {
	hive, keyPath, _ := strings.Cut(reg, `\`)
	root := registry.CURRENT_USER
	if hive == "HKEY_LOCAL_MACHINE" {
		root = registry.LOCAL_MACHINE
	}
	key, err := registry.OpenKey(root, keyPath, registry.QUERY_VALUE)
	if err != nil {
		return nil
	}
	defer key.Close()
	var paths []string
	for _, name := range []string{"FileSavePath", "FileSavePathX", "FileSavePathOld", "DataPath"} {
		p, kind, err := key.GetStringValue(name)
		if err == nil {
			if kind == registry.EXPAND_SZ {
				p, _ = registry.ExpandString(p)
			}
			p = strings.Trim(strings.TrimSpace(p), `"`)
			if filepath.IsAbs(p) {
				paths = append(paths, filepath.Clean(p))
			}
		}
	}
	return paths
}

func configuredWeChatRoot(appData, documents string) string {
	if appData == "" {
		return ""
	}
	name := fmt.Sprintf("%x.ini", md5.Sum([]byte("KEY_LAST_XWEACHAT_FILE_DIR")))
	path := filepath.Join(appData, "Tencent", "xwechat", "config", name)
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 8192 {
		return ""
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 8193))
	if err != nil || len(b) > 8192 {
		return ""
	}
	value := string(b)
	if len(b) >= 2 && (string(b[:2]) == "\xff\xfe" || string(b[:2]) == "\xfe\xff") {
		if len(b)%2 != 0 {
			return ""
		}
		units := make([]uint16, 0, len(b)/2-1)
		for i := 2; i < len(b); i += 2 {
			a, z := b[i], b[i+1]
			if b[0] == 0xfe {
				a, z = z, a
			}
			units = append(units, uint16(a)|uint16(z)<<8)
		}
		value = string(utf16.Decode(units))
	}
	value = strings.TrimSpace(strings.TrimPrefix(value, "\ufeff"))
	switch strings.ToLower(value) {
	case "mydocument", "mydocument:", "mydocument:5", "mydocument:32773":
		value = documents
	}
	if !utf8.ValidString(value) || !filepath.IsAbs(value) || strings.ContainsAny(value, "\x00\r\n") || strings.HasPrefix(value, `\\`) {
		return ""
	}
	value = filepath.Clean(value)
	if !strings.EqualFold(filepath.Base(value), "xwechat_files") {
		value = filepath.Join(value, "xwechat_files")
	}
	return value
}

func listDrives() []string {
	drives := []string{}
	mask, err := windows.GetLogicalDrives()
	if err != nil {
		return drives
	}
	for i := 0; i < 26; i++ {
		if mask&(1<<i) == 0 {
			continue
		}
		drive := string(rune('A' + i))
		root, _ := windows.UTF16PtrFromString(drive + `:\`)
		if windows.GetDriveType(root) == windows.DRIVE_FIXED {
			drives = append(drives, drive)
		}
	}
	return drives
}

// ---------------- 目录校验（目录名 + 内部特征 双重判定） ----------------

// 新版微信 4.0 账号目录：wxid_xxx_序号（如 wxid_example_1234_1）
var newAcctRe = regexp.MustCompile(`(?i)^wxid_[\w-]+_[0-9a-f]{2,}$`)

// 旧版账号目录：wxid_xxx（也可能是中文联系人名）
var newMessageDB = regexp.MustCompile(`(?i)^message_\d+\.db$`)
var oldMessageDB = regexp.MustCompile(`(?i)^(?:multimsg\d*|msg\d*)\.db$`)

// 明显不是账号目录的通用名称（两版通用）
var nonAccountNames = map[string]bool{
	"all_users": true, "all users": true, "backup": true, "old_backup": true,
	"applet": true, "wmpf": true, "temp": true, "cache": true, "config": true,
	"resource": true, "msg": true, "db_storage": true, "apm_record": true,
	"business": true, "migrate": true, "wechat": true,
}

// analyzeWeChatRoot 分析一个微信根目录，返回结构化候选；无有效账号目录时返回 nil
func analyzeWeChatRoot(root string) *WeChatDir {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	lower := strings.ToLower(root)
	isNew := strings.Contains(lower, "xwechat")
	isOld := strings.Contains(lower, "wechat files") || strings.Contains(lower, "wechat_files")

	valid := []string{}
	latest := time.Time{}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		sub := filepath.Join(root, e.Name())
		if isWeChatAccountDir(sub, e.Name(), isNew) {
			valid = append(valid, e.Name())
			if fi, err := os.Stat(sub); err == nil && fi.ModTime().After(latest) {
				latest = fi.ModTime()
			}
		}
	}
	if len(valid) == 0 {
		return nil // 根目录存在但无有效账号目录 → 不列为候选
	}

	format := "old"
	if isNew {
		format = "new"
	} else if !isOld {
		// 目录名不含特征时按第一个有效账号的内部结构判定
		if hasFeatureDir(filepath.Join(root, valid[0]), "db_storage") {
			format = "new"
		}
	}
	upd := ""
	if !latest.IsZero() {
		upd = latest.Format("2006-01-02 15:04")
	}
	return &WeChatDir{
		Path:         root,
		Name:         filepath.Base(root),
		Format:       format,
		Accounts:     len(valid),
		AccountsList: valid,
		JSONL:        chatExportPaths(findChatExportsInDir(root, 3)),
		Updated:      upd,
		Verified:     true,
		MessageDBs:   countMessageDBs(root, valid, format),
	}
}

func countMessageDBs(root string, accounts []string, format string) int {
	total := 0
	for _, name := range accounts {
		dirs := []string{filepath.Join(root, name, "Msg"), filepath.Join(root, name, "Msg", "Multi")}
		pattern := oldMessageDB
		if format == "new" {
			dirs = []string{filepath.Join(root, name, "db_storage", "message")}
			pattern = newMessageDB
		}
		for _, dir := range dirs {
			entries, _ := os.ReadDir(dir)
			for _, entry := range entries {
				if !pattern.MatchString(entry.Name()) {
					continue
				}
				if info, err := entry.Info(); err == nil && info.Mode().IsRegular() && info.Size() > 0 {
					total++
				}
			}
		}
	}
	return total
}

// isWeChatAccountDir 双重校验：目录名 + 内部特征文件
// 新版: wxid_xxx_序号 且含 db_storage；旧版: 名称不限（联系人名），含 Msg/FileStorage/Account
func isWeChatAccountDir(path, name string, isNew bool) bool {
	if isNonAccountName(name) {
		return false
	}
	if isNew {
		if !newAcctRe.MatchString(name) {
			return false
		}
		return hasFeatureDir(path, "db_storage")
	}
	// 旧版或格式未定：优先要求 wxid 名或任意名，但必须含特征目录
	for _, f := range []string{"Msg", "FileStorage", "Account"} {
		if hasFeatureDir(path, f) {
			return true
		}
	}
	return false
}

func isNonAccountName(name string) bool {
	return nonAccountNames[strings.ToLower(name)]
}

func hasFeatureDir(path, name string) bool {
	fi, err := os.Stat(filepath.Join(path, name))
	return err == nil && fi.IsDir()
}

// ---------------- 目录内 JSONL 查找 ----------------

// 跳过的大数据/二进制目录（避免全盘递归拖慢扫描）
var skipJSONLDirs = map[string]bool{
	"db_storage": true, "msg": true, "cache": true, "temp": true,
	"resource": true, "filestorage": true, "emoticon": true,
	"head_image": true, "hardlink": true, "migrate": true, "sns": true,
	"solitaire": true, "third_app_icon": true, "apm_record": true,
	"business": true, "backup": true, "backupfiles": true, "applet": true,
	"wmpf": true, "all_users": true, "image": true, "video": true,
	"node_modules": true, ".git": true, "program files": true,
	"windows": true, "appdata": true, "runtime": true,
}

// findChatExportsInDir 在已知目录内有限深度查找可识别的聊天导出。
func findChatExportsInDir(root string, depth int) []ChatExportFile {
	out := []ChatExportFile{}
	visited := 0
	var walk func(dir string, d int)
	walk = func(dir string, d int) {
		if d > depth || visited >= 2500 || len(out) >= 80 {
			return
		}
		if info, err := os.Lstat(dir); err != nil || info.Mode()&os.ModeSymlink != 0 {
			return
		} else if stat, ok := info.Sys().(*syscall.Win32FileAttributeData); ok && stat.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
			return
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		visited++
		for _, e := range entries {
			if len(out) >= 80 {
				break
			}
			full := filepath.Join(dir, e.Name())
			if e.IsDir() {
				if skipJSONLDirs[strings.ToLower(e.Name())] {
					continue
				}
				walk(full, d+1)
			} else if e.Type().IsRegular() {
				if file := chatExportFile(full); file.Path != "" {
					out = append(out, file)
				}
			}
		}
	}
	walk(root, 0)
	return uniqueChatExports(out)
}

func chatExportPaths(files []ChatExportFile) []string {
	paths := make([]string, 0, len(files))
	for _, file := range files {
		paths = append(paths, file.Path)
	}
	return paths
}
