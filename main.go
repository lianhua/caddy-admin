// Caddy 配置管理器（Go 版）— 仅使用标准库
// 本机运行：go run . --demo              演示模式（内存配置，token=demo）
// 服务器运行：go build -o caddy-admin . && ./caddy-admin
// Docker：docker compose up -d --build
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const demoSample = `{
    email admin@example.com
}

example.com {
    root * /var/www/html
    file_server

    encode zstd gzip

    header {
        X-Content-Type-Options nosniff
        Referrer-Policy strict-origin-when-cross-origin
    }

    log {
        output file /var/log/caddy/access.log
    }
}

api.example.com {
    reverse_proxy 127.0.0.1:8080
}
`

type systemdConf struct {
	ConfigPath string `json:"configPath"`
	Service    string `json:"service"`
	CaddyBin   string `json:"caddyBin"`
}

type dockerConf struct {
	Container  string `json:"container"`
	ConfigPath string `json:"configPath"`
	HostPath   string `json:"hostPath"`
}

type preset struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Group string `json:"group"`
	Desc  string `json:"desc"`
	Code  string `json:"code"`
}

type appConfig struct {
	Port          int         `json:"port"`
	Host          string      `json:"host"`
	Token         string      `json:"token"`
	Mode          string      `json:"mode"`
	Systemd       systemdConf `json:"systemd"`
	Docker        dockerConf  `json:"docker"`
	BackupsDir    string      `json:"backupsDir"`
	CustomPresets []preset    `json:"customPresets"`
}

type logItem struct {
	Time  string `json:"time"`
	Level string `json:"level"`
	Msg   string `json:"msg"`
}

type systemdInfo struct {
	Binary     string `json:"binary"`
	Version    string `json:"version"`
	Active     string `json:"active"`
	FileExists bool   `json:"fileExists"`
	Path       string `json:"path"`
}

type mountInfo struct {
	Source      string `json:"source"`
	Destination string `json:"destination"`
	Type        string `json:"type"`
}

type dockerInfo struct {
	Available      bool        `json:"available"`
	ContainerFound bool        `json:"containerFound"`
	Name           string      `json:"name"`
	Status         string      `json:"status"`
	Image          string      `json:"image"`
	Version        string      `json:"version"`
	Mounts         []mountInfo `json:"mounts"`
}

type configData struct {
	Content string `json:"content"`
	Path    string `json:"path"`
	Mtime   int64  `json:"mtime"`
	Size    int    `json:"size"`
	Source  string `json:"source"`
}

type backupItem struct {
	Name  string  `json:"name"`
	Size  int64   `json:"size"`
	Mtime float64 `json:"mtime"`
}

type portItem struct {
	Proto     string `json:"proto"`
	Addr      string `json:"addr"`
	Port      int    `json:"port"`
	Process   string `json:"process"`
	Pids      string `json:"pids"`
	Container string `json:"container,omitempty"`
	Image     string `json:"image,omitempty"`
	Target    string `json:"target,omitempty"`
	State     string `json:"state,omitempty"`
}

type portsResult struct {
	OK     bool       `json:"ok"`
	Mode   string     `json:"mode"`
	Source string     `json:"source"`
	Hint   string     `json:"hint,omitempty"`
	Ports  []portItem `json:"ports"`
	Error  string     `json:"error,omitempty"`
}

type reqBody struct {
	Content  string       `json:"content"`
	Mode     string       `json:"mode"`
	Backup   *bool        `json:"backup"`
	Reload   *bool        `json:"reload"`
	Action   string       `json:"action"`
	Filename string       `json:"filename"`
	Token    string       `json:"token"`
	Password string       `json:"password"`
	Presets  []preset     `json:"presets"`
	Systemd  *systemdConf `json:"systemd"`
	Docker   *dockerConf  `json:"docker"`
}

var (
	cfg         appConfig
	mu          sync.Mutex
	demoMode    bool
	demoText    string
	demoMtime   time.Time
	lastAction  interface{}
	logs        = []logItem{}
	inContainer bool
	hostRoot    string
	configFile  string
	staticDir   string
	filenameRe  = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
)

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func fileExists(p string) bool {
	if p == "" {
		return false
	}
	st, err := os.Stat(p)
	return err == nil && !st.IsDir()
}

func randHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

func initConfig() {
	demoMode = len(os.Args) > 1 && os.Args[1] == "--demo"
	_, dockerEnvErr := os.Stat("/.dockerenv")
	inContainer = os.Getenv("CADDY_IN_DOCKER") == "1" || dockerEnvErr == nil
	hostRoot = envOr("CADDY_HOST_ROOT", "/host")

	wd, err := os.Getwd()
	if err != nil {
		wd = "."
	}
	staticDir = filepath.Join(wd, "public")
	dataDir := envOr("CADDY_ADMIN_DATA_DIR", "")
	if dataDir == "" {
		if inContainer {
			dataDir = "/app/data"
		} else {
			dataDir = wd
		}
	}
	configFile = envOr("CADDY_ADMIN_CONFIG", filepath.Join(dataDir, "config.json"))

	cfg = appConfig{
		Port:          8760,
		Host:          "0.0.0.0",
		Mode:          "auto",
		Systemd:       systemdConf{ConfigPath: "/etc/caddy/Caddyfile", Service: "caddy", CaddyBin: "caddy"},
		Docker:        dockerConf{Container: "caddy", ConfigPath: "/etc/caddy/Caddyfile", HostPath: ""},
		BackupsDir:    filepath.Join(dataDir, "backups"),
		CustomPresets: []preset{},
	}
	envPort := envOr("CADDY_ADMIN_PORT", envOr("PORT", ""))
	if p := envPort; p != "" {
		if n, e := strconv.Atoi(p); e == nil && n > 0 && n < 65536 {
			cfg.Port = n
		}
	}

	if demoMode {
		cfg.Host = "127.0.0.1"
		cfg.Token = "demo"
		cfg.Mode = "demo"
		demoText = demoSample
		demoMtime = time.Now()
		return
	}

	f, err := os.ReadFile(configFile)
	if err == nil {
		if e := json.Unmarshal(f, &cfg); e != nil {
			log.Printf("[warn] 解析 config.json 失败: %v", e)
		}
	} else if !os.IsNotExist(err) {
		log.Printf("[warn] 读取 config.json 失败: %v", err)
	}
	if envPort != "" {
		if n, e := strconv.Atoi(envPort); e == nil && n > 0 && n < 65536 {
			cfg.Port = n // 环境变量优先于 config.json
		}
	}
	if cfg.Token == "" {
		cfg.Token = randHex(18)
	}
	if cfg.Port <= 0 {
		cfg.Port = 8760
	}
	if cfg.Host == "" {
		cfg.Host = "0.0.0.0"
	}
	if cfg.Systemd.ConfigPath == "" {
		cfg.Systemd = systemdConf{ConfigPath: "/etc/caddy/Caddyfile", Service: "caddy", CaddyBin: "caddy"}
	}
	if cfg.Docker.Container == "" {
		cfg.Docker = dockerConf{Container: "caddy", ConfigPath: "/etc/caddy/Caddyfile"}
	}
	if cfg.CustomPresets == nil {
		cfg.CustomPresets = []preset{}
	}
	persistConfig()
}

func persistConfig() {
	if demoMode {
		return
	}
	if err := os.MkdirAll(filepath.Dir(configFile), 0700); err != nil {
		log.Printf("[warn] 创建数据目录失败: %v", err)
		return
	}
	b, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return
	}
	if err := os.WriteFile(configFile, b, 0600); err != nil {
		log.Printf("[warn] 写入 config.json 失败: %v", err)
		return
	}
	_ = os.Chmod(configFile, 0600)
}

func addLog(level, msg string) {
	logs = append([]logItem{{Time: time.Now().UTC().Format("2006-01-02T15:04:05Z"), Level: level, Msg: msg}}, logs...)
	if len(logs) > 100 {
		logs = logs[:100]
	}
	log.Printf("[%s] %s", strings.ToUpper(level), msg)
}

func stamp() string {
	return time.Now().Format("20060102-150405")
}

func publicSettings() map[string]interface{} {
	return map[string]interface{}{
		"mode":          cfg.Mode,
		"systemd":       cfg.Systemd,
		"docker":        cfg.Docker,
		"customPresets": cfg.CustomPresets,
	}
}

/* ---------- 命令与路径 ---------- */

func run(args ...string) (string, error) {
	if len(args) == 0 {
		return "", fmt.Errorf("空命令")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	err := cmd.Run()
	return strings.TrimSpace(buf.String()), err
}

// 容器内管理宿主机 systemd 时，用 nsenter 进入宿主机命名空间执行命令
func sysCmd(args ...string) []string {
	if inContainer && hostRoot != "" {
		return append([]string{"nsenter", "-t", "1", "-m", "-u", "-i", "-n", "-p", "--"}, args...)
	}
	return args
}

func runSys(args ...string) (string, error) {
	return run(sysCmd(args...)...)
}

// hostPath 把宿主机绝对路径转成容器内可见路径（挂载了 -v /:/host 时）
func toHost(p string) string {
	if !inContainer || hostRoot == "" || !filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(hostRoot, strings.TrimPrefix(filepath.Clean(p), "/"))
}

func firstLine(s string) string {
	for _, line := range strings.Split(s, "\n") {
		if t := strings.TrimSpace(line); t != "" {
			return t
		}
	}
	return ""
}

/* ---------- 环境探测 ---------- */

func detectSystemd() systemdInfo {
	info := systemdInfo{Path: cfg.Systemd.ConfigPath, Active: "unknown"}
	if out, err := runSys("sh", "-c", "command -v caddy"); err == nil {
		info.Binary = firstLine(out)
	}
	if info.Binary == "" {
		for _, p := range []string{"/usr/bin/caddy", "/usr/local/bin/caddy", "/opt/caddy/caddy"} {
			if fileExists(toHost(p)) {
				info.Binary = p
				break
			}
		}
	}
	if info.Binary != "" {
		if v, err := runSys(info.Binary, "version"); err == nil {
			info.Version = strings.TrimSpace(v)
		}
	}
	out, err := runSys("systemctl", "is-active", cfg.Systemd.Service)
	if err == nil {
		info.Active = strings.TrimSpace(out)
	} else if s := strings.TrimSpace(out); s != "" {
		info.Active = s
	} else {
		info.Active = "inactive"
	}
	info.FileExists = fileExists(toHost(cfg.Systemd.ConfigPath))
	return info
}

func dockerMounts() []mountInfo {
	out, err := run("docker", "inspect", cfg.Docker.Container,
		"--format", "{{range .Mounts}}{{.Source}}|{{.Destination}}|{{.Type}}\n{{end}}")
	if err != nil {
		return []mountInfo{}
	}
	result := []mountInfo{}
	for _, line := range strings.Split(out, "\n") {
		parts := strings.Split(strings.TrimSpace(line), "|")
		if len(parts) >= 3 {
			result = append(result, mountInfo{Source: parts[0], Destination: parts[1], Type: parts[2]})
		}
	}
	return result
}

func detectDocker() dockerInfo {
	info := dockerInfo{Mounts: []mountInfo{}}
	if _, err := run("docker", "version", "--format", "{{.Server.Version}}"); err != nil {
		return info
	}
	info.Available = true
	out, err := run("docker", "ps", "-a", "--filter", "name="+cfg.Docker.Container,
		"--format", "{{.Names}}|{{.Status}}|{{.Image}}")
	if err == nil {
		if line := firstLine(out); line != "" {
			parts := strings.Split(line, "|")
			info.ContainerFound = true
			info.Name = parts[0]
			if len(parts) > 1 {
				info.Status = parts[1]
			}
			if len(parts) > 2 {
				info.Image = parts[2]
			}
		}
	}
	if info.ContainerFound {
		info.Mounts = dockerMounts()
		if v, err := run("docker", "exec", cfg.Docker.Container, "caddy", "version"); err == nil {
			info.Version = strings.TrimSpace(v)
		}
	}
	return info
}

func resolveMode(requested string) string {
	m := requested
	if m == "" {
		m = cfg.Mode
	}
	if m == "demo" {
		if demoMode {
			return "demo"
		}
		return "systemd"
	}
	if m != "auto" {
		return m
	}
	sys := detectSystemd()
	if sys.Binary != "" && sys.FileExists {
		return "systemd"
	}
	if detectDocker().ContainerFound {
		return "docker"
	}
	if demoMode {
		return "demo"
	}
	return "systemd"
}

func getStatus(requested string) map[string]interface{} {
	mode := resolveMode(requested)
	sys := detectSystemd()
	dock := detectDocker()
	p, version, active, source := "", "", "", ""
	switch mode {
	case "demo":
		p, version, active, source = "(内存演示配置)", "v2 demo", "demo", "demo"
	case "docker":
		p = cfg.Docker.ConfigPath
		if cfg.Docker.HostPath != "" {
			p = cfg.Docker.HostPath
		}
		version, active, source = dock.Version, dock.Status, "容器文件"
		if cfg.Docker.HostPath != "" {
			source = "宿主目录映射"
		} else if len(dock.Mounts) > 0 {
			source = "容器挂载推导"
		}
	default:
		p, version, active, source = cfg.Systemd.ConfigPath, sys.Version, sys.Active, "系统文件"
	}
	return map[string]interface{}{
		"mode": mode, "path": p, "version": version, "active": active,
		"source": source, "demo": demoMode, "lastAction": lastAction,
		"logs": logs, "settings": publicSettings(),
		"detected": map[string]interface{}{"systemd": sys, "docker": dock},
	}
}

/* ---------- 配置读写 ---------- */

// dockerHostPath 返回宿主机视角的配置路径
func dockerHostPath() string {
	if cfg.Docker.HostPath != "" {
		return cfg.Docker.HostPath
	}
	target := cfg.Docker.ConfigPath
	for _, m := range dockerMounts() {
		if m.Source == "" || m.Destination == "" {
			continue
		}
		dst := strings.TrimSuffix(m.Destination, "/")
		if target == dst {
			return m.Source
		}
		if strings.HasPrefix(target, dst+"/") {
			candidate := filepath.Join(m.Source, strings.TrimPrefix(target, dst+"/"))
			if fileExists(toHost(candidate)) {
				return candidate
			}
		}
	}
	return ""
}

func dockerLocalPath() (string, bool) {
	hp := dockerHostPath()
	if hp == "" {
		return "", false
	}
	local := toHost(hp)
	if fileExists(local) {
		return local, true
	}
	return local, false
}

func readConfig(mode string) (configData, error) {
	mu.Lock()
	defer mu.Unlock()
	switch mode {
	case "demo":
		return configData{Content: demoText, Path: "(内存演示配置)", Mtime: demoMtime.UnixMilli(), Size: len(demoText), Source: "demo"}, nil
	case "docker":
		if local, ok := dockerLocalPath(); ok {
			st, err := os.Stat(local)
			if err != nil {
				return configData{}, err
			}
			b, err := os.ReadFile(local)
			return configData{Content: string(b), Path: local, Mtime: st.ModTime().UnixMilli(), Size: len(b), Source: "宿主目录映射"}, err
		}
		tmp := filepath.Join(os.TempDir(), "caddy-admin-read-"+randHex(6))
		defer os.Remove(tmp)
		if _, err := run("docker", "cp", cfg.Docker.Container+":"+cfg.Docker.ConfigPath, tmp); err != nil {
			return configData{}, fmt.Errorf("docker cp 读取失败: %v", err)
		}
		b, err := os.ReadFile(tmp)
		st, serr := os.Stat(tmp)
		path := cfg.Docker.Container + ":" + cfg.Docker.ConfigPath
		mtime := time.Now().UnixMilli()
		if serr == nil {
			mtime = st.ModTime().UnixMilli()
		}
		return configData{Content: string(b), Path: path, Mtime: mtime, Size: len(b), Source: "容器文件"}, err
	default:
		p := toHost(cfg.Systemd.ConfigPath)
		if !fileExists(p) {
			return configData{}, fmt.Errorf("找不到配置文件：%s（可在「环境设置」里修改路径）", cfg.Systemd.ConfigPath)
		}
		st, err := os.Stat(p)
		if err != nil {
			return configData{}, err
		}
		b, err := os.ReadFile(p)
		return configData{Content: string(b), Path: cfg.Systemd.ConfigPath, Mtime: st.ModTime().UnixMilli(), Size: len(b), Source: "系统文件"}, err
	}
}

func writeConfig(mode, content string) error {
	mu.Lock()
	defer mu.Unlock()
	switch mode {
	case "demo":
		demoText = content
		demoMtime = time.Now()
		return nil
	case "docker":
		if local, ok := dockerLocalPath(); ok {
			return os.WriteFile(local, []byte(content), 0644)
		}
		perms := "0:0 644"
		if out, err := run("docker", "exec", cfg.Docker.Container, "stat", "-c", "%u:%g %a", cfg.Docker.ConfigPath); err == nil && out != "" {
			perms = out
		}
		tmp := filepath.Join(os.TempDir(), "caddy-admin-write-"+randHex(6))
		defer os.Remove(tmp)
		if err := os.WriteFile(tmp, []byte(content), 0600); err != nil {
			return err
		}
		if _, err := run("docker", "cp", tmp, cfg.Docker.Container+":"+cfg.Docker.ConfigPath); err != nil {
			return fmt.Errorf("docker cp 写入失败: %v", err)
		}
		parts := strings.Fields(perms)
		if len(parts) >= 1 {
			_, _ = run("docker", "exec", cfg.Docker.Container, "chown", parts[0], cfg.Docker.ConfigPath)
		}
		if len(parts) >= 2 {
			_, _ = run("docker", "exec", cfg.Docker.Container, "chmod", parts[1], cfg.Docker.ConfigPath)
		}
		return nil
	default:
		p := toHost(cfg.Systemd.ConfigPath)
		if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
			return err
		}
		return os.WriteFile(p, []byte(content), 0644)
	}
}

func createBackup(mode string) (string, error) {
	if err := os.MkdirAll(cfg.BackupsDir, 0700); err != nil {
		return "", fmt.Errorf("创建备份目录失败: %v", err)
	}
	name := fmt.Sprintf("%s-Caddyfile-%s.bak", mode, stamp())
	target := filepath.Join(cfg.BackupsDir, name)
	var err error
	switch mode {
	case "demo":
		err = os.WriteFile(target, []byte(demoText), 0600)
	case "docker":
		if local, ok := dockerLocalPath(); ok {
			var b []byte
			b, err = os.ReadFile(local)
			if err == nil {
				err = os.WriteFile(target, b, 0600)
			}
		} else {
			_, err = run("docker", "cp", cfg.Docker.Container+":"+cfg.Docker.ConfigPath, target)
		}
	default:
		p := toHost(cfg.Systemd.ConfigPath)
		if fileExists(p) {
			var b []byte
			b, err = os.ReadFile(p)
			if err == nil {
				err = os.WriteFile(target, b, 0600)
			}
		} else {
			err = os.WriteFile(target, []byte(""), 0600)
		}
	}
	if err != nil {
		return "", fmt.Errorf("备份失败: %v", err)
	}
	_ = os.Chmod(target, 0600)
	return name, nil
}

func listBackups() []backupItem {
	files := []backupItem{}
	entries, err := os.ReadDir(cfg.BackupsDir)
	if err != nil {
		return files
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".bak") {
			continue
		}
		if st, err := e.Info(); err == nil {
			files = append(files, backupItem{Name: e.Name(), Size: st.Size(), Mtime: float64(st.ModTime().UnixMilli())})
		}
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Mtime > files[j].Mtime })
	return files
}

/* ---------- 验证 / 服务控制 ---------- */

func validateContent(mode, content string) (bool, string) {
	if mode == "demo" {
		depth := 0
		for _, ch := range content {
			if ch == '{' {
				depth++
			} else if ch == '}' {
				depth--
			}
			if depth < 0 {
				return false, "演示检查：出现多余的 }"
			}
		}
		if depth != 0 {
			return false, fmt.Sprintf("演示检查：有 %d 个 { 没有闭合", depth)
		}
		return true, "演示检查通过：花括号匹配，非空配置。"
	}
	if mode == "docker" {
		tmp := filepath.Join(os.TempDir(), "caddy-admin-validate-"+randHex(6)+".caddyfile")
		defer os.Remove(tmp)
		if err := os.WriteFile(tmp, []byte(content), 0600); err != nil {
			return false, err.Error()
		}
		inside := "/tmp/.caddy-admin-" + filepath.Base(tmp)
		if _, err := run("docker", "cp", tmp, cfg.Docker.Container+":"+inside); err != nil {
			return false, "复制临时配置到容器失败: " + err.Error()
		}
		defer func() { _, _ = run("docker", "exec", cfg.Docker.Container, "rm", "-f", inside) }()
		out, err := run("docker", "exec", cfg.Docker.Container, "caddy", "validate", "--config", inside, "--adapter", "caddyfile")
		if err != nil {
			if out == "" {
				out = err.Error()
			}
			return false, out
		}
		if out == "" {
			out = "配置验证通过"
		}
		return true, out
	}
	// systemd：临时文件要放在宿主机可见的位置
	hostTmp := "/tmp/caddy-admin-validate-" + randHex(6) + ".caddyfile"
	localTmp := toHost(hostTmp)
	if err := os.WriteFile(localTmp, []byte(content), 0600); err != nil {
		return false, err.Error()
	}
	defer os.Remove(localTmp)
	out, err := runSys(cfg.Systemd.CaddyBin, "validate", "--config", hostTmp, "--adapter", "caddyfile")
	if err != nil {
		if out == "" {
			out = err.Error()
		}
		return false, out
	}
	if out == "" {
		out = "配置验证通过"
	}
	return true, out
}

func controlService(mode, action string) (bool, string) {
	if action != "reload" && action != "restart" {
		return false, "未知操作: " + action
	}
	label := "重载"
	if action == "restart" {
		label = "重启"
	}
	defer func() {
		lastAction = map[string]interface{}{"action": action, "mode": mode, "ok": true, "time": time.Now().UTC().Format("2006-01-02T15:04:05Z")}
	}()

	switch mode {
	case "demo":
		time.Sleep(300 * time.Millisecond)
		msg := "演示模式：已模拟" + label + " Caddy"
		addLog("info", msg)
		return true, msg
	case "docker":
		args := []string{"restart", cfg.Docker.Container}
		if action == "reload" {
			args = []string{"kill", "--signal=USR1", cfg.Docker.Container}
		}
		out, err := run(append([]string{"docker"}, args...)...)
		if err != nil {
			lastAction = map[string]interface{}{"action": action, "mode": mode, "ok": false, "time": time.Now().UTC().Format("2006-01-02T15:04:05Z")}
			msg := out
			if msg == "" {
				msg = err.Error()
			}
			addLog("error", "Docker"+label+"失败: "+msg)
			return false, msg
		}
		addLog("info", "Docker"+label+"："+cfg.Docker.Container)
		if out == "" {
			out = "docker " + args[0] + " " + cfg.Docker.Container + " 完成"
		}
		return true, out
	default:
		out, err := runSys("systemctl", action, cfg.Systemd.Service)
		if err == nil {
			addLog("info", "systemd"+label+"："+cfg.Systemd.Service)
			if out == "" {
				out = "systemctl " + action + " " + cfg.Systemd.Service + " 完成"
			}
			return true, out
		}
		if action == "reload" {
			out2, err2 := runSys("systemctl", "restart", cfg.Systemd.Service)
			if err2 == nil {
				addLog("info", "reload 不被支持，已回退为 restart")
				if out2 == "" {
					out2 = "reload 不被支持，已自动改用 restart"
				}
				return true, out2
			}
			out = out2
			err = err2
		}
		lastAction = map[string]interface{}{"action": action, "mode": mode, "ok": false, "time": time.Now().UTC().Format("2006-01-02T15:04:05Z")}
		msg := out
		if msg == "" {
			msg = err.Error()
		}
		addLog("error", "服务"+label+"失败: "+msg)
		return false, msg
	}
}

/* ---------- HTTP ---------- */

/* ---------- 端口监听 ---------- */

func appendUnique(s []string, v string) []string {
	v = strings.TrimSpace(v)
	if v == "" {
		return s
	}
	for _, x := range s {
		if x == v {
			return s
		}
	}
	return append(s, v)
}

func demoPorts() []portItem {
	return []portItem{
		{Proto: "TCP", Addr: "0.0.0.0", Port: 80, Process: "caddy", Pids: "1234"},
		{Proto: "TCP", Addr: "0.0.0.0", Port: 443, Process: "caddy", Pids: "1234"},
		{Proto: "TCP", Addr: "0.0.0.0", Port: 8760, Process: "caddy-admin", Pids: "1"},
		{Proto: "TCP", Addr: "127.0.0.1", Port: 3306, Process: "mysqld", Pids: "812"},
	}
}

func parseSSOutput(out string) []portItem {
	items := []portItem{}
	procRe := regexp.MustCompile(`users:\(\("([^"]+)",pid=(\d+)`)
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) < 5 {
			continue
		}
		idx := 0
		proto := ""
		if f[0] == "tcp" || f[0] == "tcp6" || f[0] == "udp" || f[0] == "udp6" {
			proto = strings.ToUpper(strings.TrimSuffix(f[0], "6"))
			idx = 1
		}
		if len(f) <= idx+3 {
			continue
		}
		state := strings.ToUpper(f[idx])
		if state != "LISTEN" && state != "UNCONN" {
			continue
		}
		if proto == "" {
			lower := strings.ToLower(f[0])
			if strings.HasPrefix(lower, "tcp") {
				proto = "TCP"
			} else if strings.HasPrefix(lower, "udp") {
				proto = "UDP"
			} else {
				continue
			}
		}
		host, portStr, err := net.SplitHostPort(f[idx+3])
		if err != nil {
			continue
		}
		port, err := strconv.Atoi(portStr)
		if err != nil {
			continue
		}
		names, pids := []string{}, []string{}
		for _, m := range procRe.FindAllStringSubmatch(line, -1) {
			names = appendUnique(names, m[1])
			pids = appendUnique(pids, m[2])
		}
		items = append(items, portItem{
			Proto:   proto,
			Addr:    host,
			Port:    port,
			Process: strings.Join(names, "/"),
			Pids:    strings.Join(pids, ","),
			State:   state,
		})
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].Port != items[j].Port {
			return items[i].Port < items[j].Port
		}
		if items[i].Proto != items[j].Proto {
			return items[i].Proto < items[j].Proto
		}
		return items[i].Addr < items[j].Addr
	})
	return items
}

func dockerPorts() ([]portItem, string, error) {
	idsOut, err := run("docker", "ps", "-q", "--no-trunc")
	if err != nil {
		return nil, "", err
	}
	ids := strings.Fields(idsOut)
	items := []portItem{}
	if len(ids) == 0 {
		return items, "", nil
	}
	args := append([]string{"docker", "inspect"}, ids...)
	out, err := run(args...)
	if err != nil {
		return nil, "", err
	}
	type binding struct {
		HostIP   string `json:"HostIp"`
		HostPort string `json:"HostPort"`
	}
	type inspect struct {
		Name   string `json:"Name"`
		Config struct {
			Image        string                     `json:"Image"`
			ExposedPorts map[string]json.RawMessage `json:"ExposedPorts"`
		} `json:"Config"`
		State struct {
			Status string `json:"Status"`
		} `json:"State"`
		HostConfig struct {
			NetworkMode string `json:"NetworkMode"`
		} `json:"HostConfig"`
		NetworkSettings struct {
			Ports map[string][]binding `json:"Ports"`
		} `json:"NetworkSettings"`
	}
	var inspects []inspect
	if err := json.Unmarshal([]byte(out), &inspects); err != nil {
		return nil, "", err
	}
	for _, c := range inspects {
		name := strings.TrimPrefix(c.Name, "/")
		for key, bindings := range c.NetworkSettings.Ports {
			parts := strings.SplitN(key, "/", 2)
			proto := strings.ToUpper(parts[len(parts)-1])
			containerPort, _ := strconv.Atoi(parts[0])
			for _, b := range bindings {
				hostPort, err := strconv.Atoi(b.HostPort)
				if err != nil || hostPort <= 0 {
					continue
				}
				addr := b.HostIP
				if addr == "" || addr == "0.0.0.0" || addr == "::" {
					addr = "0.0.0.0"
				}
				items = append(items, portItem{
					Proto:     proto,
					Addr:      addr,
					Port:      hostPort,
					Process:   name,
					Pids:      "-",
					Container: name,
					Image:     c.Config.Image,
					Target:    fmt.Sprintf("%d/%s", containerPort, proto),
					State:     c.State.Status,
				})
			}
			// host 网络下没有端口映射，ExposedPorts 就是宿主机端口
			if len(bindings) == 0 && c.HostConfig.NetworkMode == "host" {
				items = append(items, portItem{
					Proto:     proto,
					Addr:      "host 网络",
					Port:      containerPort,
					Process:   name,
					Pids:      "-",
					Container: name,
					Image:     c.Config.Image,
					Target:    fmt.Sprintf("%d/%s (host)", containerPort, proto),
					State:     c.State.Status,
				})
			}
		}
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].Port != items[j].Port {
			return items[i].Port < items[j].Port
		}
		if items[i].Proto != items[j].Proto {
			return items[i].Proto < items[j].Proto
		}
		return items[i].Container < items[j].Container
	})
	hint := "仅列出已映射到宿主机的端口；使用 host 网络的容器按 ExposedPorts 列出。"
	return items, hint, nil
}

func listPorts(requested string) portsResult {
	mode := resolveMode(requested)
	r := portsResult{Mode: mode, Ports: []portItem{}}
	if mode == "demo" && demoMode {
		r.OK = true
		r.Source = "演示数据"
		r.Hint = "演示模式：这里是示例端口，不会读取真实机器。"
		r.Ports = demoPorts()
		return r
	}
	if mode == "docker" {
		items, hint, err := dockerPorts()
		if err != nil {
			r.Error = err.Error()
			return r
		}
		r.OK, r.Source, r.Hint, r.Ports = true, "docker ps + docker inspect", hint, items
		return r
	}
	out, err := runSys("ss", "-H", "-lntup")
	if err == nil {
		r.OK, r.Source, r.Ports = true, "ss -lntup（宿主机）", parseSSOutput(out)
		if inContainer && hostRoot == "" {
			r.Hint = "当前容器未挂宿主机命名空间，只能看到容器内的进程；如需查看宿主机，请按说明开启 pid/privileged 配置。"
		}
		return r
	}
	// ss 不可用/宿主命名空间没开时，退回容器内视角
	out2, err2 := run("ss", "-H", "-lntup")
	if err2 == nil {
		r.OK, r.Source, r.Ports = true, "ss -lntup（容器内）", parseSSOutput(out2)
		r.Hint = "宿主机 ss 不可用，显示的是容器内视角：" + firstLine(out)
		return r
	}
	r.Error = "读取端口失败：宿主机与容器内都找不到可用的 ss 命令（可安装 iproute2）。" + firstLine(out) + " " + firstLine(out2)
	return r
}

func writeJSON(w http.ResponseWriter, code int, v interface{}) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, msg, detail string) {
	v := map[string]interface{}{"error": msg}
	if detail != "" {
		v["detail"] = detail
	}
	writeJSON(w, 500, v)
}

func decodeBody(r *http.Request) (reqBody, error) {
	var b reqBody
	dec := json.NewDecoder(io.LimitReader(r.Body, 4<<20))
	if err := dec.Decode(&b); err != nil && err != io.EOF {
		return b, err
	}
	return b, nil
}

func safeEqual(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func authed(r *http.Request) bool {
	h := r.Header.Get("Authorization")
	return strings.HasPrefix(h, "Bearer ") && safeEqual(strings.TrimPrefix(h, "Bearer "), cfg.Token)
}

func serveStatic(w http.ResponseWriter, r *http.Request, p string) {
	rel := strings.TrimPrefix(p, "/")
	if rel == "" {
		rel = "index.html"
	}
	if strings.Contains(rel, "..") || !regexp.MustCompile(`^[A-Za-z0-9._/-]+$`).MatchString(rel) {
		http.Error(w, "bad request", 400)
		return
	}
	file := filepath.Join(staticDir, rel)
	if !fileExists(file) {
		http.NotFound(w, r)
		return
	}
	http.ServeFile(w, r, file)
}

func handle(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	if !strings.HasPrefix(p, "/api/") {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", 405)
			return
		}
		serveStatic(w, r, p)
		return
	}

	if p == "/api/health" && r.Method == http.MethodGet {
		writeJSON(w, 200, map[string]interface{}{"ok": true, "demo": demoMode, "version": "1.0.0-go"})
		return
	}

	b, bodyErr := reqBody{}, error(nil)
	if r.Method == http.MethodPost || r.Method == http.MethodPut {
		b, bodyErr = decodeBody(r)
	}

	if p == "/api/login" && r.Method == http.MethodPost {
		if bodyErr != nil {
			fail(w, "请求格式错误", bodyErr.Error())
			return
		}
		ok := safeEqual(b.Token, cfg.Token)
		if !ok {
			addLog("warn", "一次失败的登录尝试")
		}
		writeJSON(w, 200, map[string]interface{}{"ok": ok})
		return
	}

	if !authed(r) {
		writeJSON(w, 401, map[string]interface{}{"error": "未授权，请先输入访问令牌"})
		return
	}
	if bodyErr != nil {
		fail(w, "请求格式错误", bodyErr.Error())
		return
	}

	mode := func() string { return resolveMode(b.Mode) }

	switch {
	case p == "/api/status" && r.Method == http.MethodGet:
		writeJSON(w, 200, getStatus(r.URL.Query().Get("mode")))

	case p == "/api/ports" && r.Method == http.MethodGet:
		writeJSON(w, 200, listPorts(r.URL.Query().Get("mode")))

	case p == "/api/config" && r.Method == http.MethodGet:
		m := mode()
		c, err := readConfig(m)
		if err != nil {
			fail(w, "读取配置失败", err.Error())
			return
		}
		writeJSON(w, 200, struct {
			Mode string `json:"mode"`
			configData
		}{m, c})

	case p == "/api/validate" && r.Method == http.MethodPost:
		ok, out := validateContent(mode(), b.Content)
		writeJSON(w, 200, map[string]interface{}{"ok": ok, "output": out})

	case p == "/api/save" && r.Method == http.MethodPost:
		m := mode()
		ok, out := validateContent(m, b.Content)
		if !ok {
			writeJSON(w, 200, map[string]interface{}{"ok": false, "error": "配置验证未通过，未写入文件", "detail": out})
			return
		}
		backup := ""
		if b.Backup == nil || *b.Backup {
			var err error
			backup, err = createBackup(m)
			if err != nil {
				fail(w, "备份失败", err.Error())
				return
			}
		}
		if err := writeConfig(m, b.Content); err != nil {
			fail(w, "写入失败", err.Error())
			return
		}
		var action interface{}
		if b.Reload == nil || *b.Reload {
			actionOk, actionOut := controlService(m, "reload")
			action = map[string]interface{}{"ok": actionOk, "output": actionOut}
		}
		addLog("info", fmt.Sprintf("保存配置 mode=%s backup=%s", m, backup))
		c, _ := readConfig(m)
		writeJSON(w, 200, map[string]interface{}{
			"ok": true, "mode": m, "backup": backup, "path": c.Path,
			"validation": map[string]interface{}{"ok": true, "output": out}, "action": action,
		})

	case p == "/api/action" && r.Method == http.MethodPost:
		ok, out := controlService(mode(), b.Action)
		writeJSON(w, 200, map[string]interface{}{"ok": ok, "output": out})

	case p == "/api/backup" && r.Method == http.MethodPost:
		name, err := createBackup(mode())
		if err != nil {
			fail(w, "备份失败", err.Error())
			return
		}
		addLog("info", "手动备份："+name)
		writeJSON(w, 200, map[string]interface{}{"ok": true, "backup": name})

	case p == "/api/backups" && r.Method == http.MethodGet:
		writeJSON(w, 200, map[string]interface{}{"ok": true, "files": listBackups()})

	case p == "/api/backup-content" && r.Method == http.MethodGet:
		name := r.URL.Query().Get("name")
		if !filenameRe.MatchString(name) {
			fail(w, "非法备份文件名", "")
			return
		}
		data, err := os.ReadFile(filepath.Join(cfg.BackupsDir, name))
		if err != nil {
			fail(w, "备份不存在", err.Error())
			return
		}
		writeJSON(w, 200, map[string]interface{}{"ok": true, "content": string(data)})

	case p == "/api/restore" && r.Method == http.MethodPost:
		if !filenameRe.MatchString(b.Filename) {
			fail(w, "非法备份文件名", "")
			return
		}
		data, err := os.ReadFile(filepath.Join(cfg.BackupsDir, b.Filename))
		if err != nil {
			fail(w, "备份不存在", err.Error())
			return
		}
		m := mode()
		ok, out := validateContent(m, string(data))
		if !ok {
			writeJSON(w, 200, map[string]interface{}{"ok": false, "error": "备份内容验证失败，未恢复", "detail": out})
			return
		}
		backup, err := createBackup(m)
		if err != nil {
			fail(w, "备份失败", err.Error())
			return
		}
		if err := writeConfig(m, string(data)); err != nil {
			fail(w, "恢复失败", err.Error())
			return
		}
		var action interface{}
		if b.Reload == nil || *b.Reload {
			actionOk, actionOut := controlService(m, "reload")
			action = map[string]interface{}{"ok": actionOk, "output": actionOut}
		}
		addLog("info", "恢复备份："+b.Filename+"（恢复前备份 "+backup+"）")
		writeJSON(w, 200, map[string]interface{}{"ok": true, "backup": backup, "action": action})

	case p == "/api/settings" && r.Method == http.MethodPost:
		mu.Lock()
		if b.Mode != "" {
			if !map[string]bool{"auto": true, "systemd": true, "docker": true, "demo": true}[b.Mode] {
				mu.Unlock()
				fail(w, "未知模式", b.Mode)
				return
			}
			if b.Mode == "demo" && !demoMode {
				mu.Unlock()
				fail(w, "演示模式只能在 --demo 启动时使用", "")
				return
			}
			cfg.Mode = b.Mode
		}
		if b.Systemd != nil {
			if b.Systemd.ConfigPath != "" {
				cfg.Systemd.ConfigPath = b.Systemd.ConfigPath
			}
			if b.Systemd.Service != "" {
				cfg.Systemd.Service = b.Systemd.Service
			}
			if b.Systemd.CaddyBin != "" {
				cfg.Systemd.CaddyBin = b.Systemd.CaddyBin
			}
		}
		if b.Docker != nil {
			if b.Docker.Container != "" {
				cfg.Docker.Container = b.Docker.Container
			}
			if b.Docker.ConfigPath != "" {
				cfg.Docker.ConfigPath = b.Docker.ConfigPath
			}
			cfg.Docker.HostPath = b.Docker.HostPath
		}
		persistConfig()
		mu.Unlock()
		addLog("info", "更新环境设置")
		writeJSON(w, 200, getStatus(""))

	case p == "/api/presets" && r.Method == http.MethodGet:
		writeJSON(w, 200, map[string]interface{}{"ok": true, "presets": cfg.CustomPresets})

	case p == "/api/presets" && r.Method == http.MethodPost:
		if b.Presets == nil {
			fail(w, "presets 必须是数组", "")
			return
		}
		mu.Lock()
		cfg.CustomPresets = []preset{}
		for i, x := range b.Presets {
			if i >= 200 {
				break
			}
			if x.ID == "" {
				x.ID = randHex(6)
			}
			if len(x.Name) > 60 {
				x.Name = x.Name[:60]
			}
			if len(x.Desc) > 160 {
				x.Desc = x.Desc[:160]
			}
			if len(x.Code) > 20000 {
				x.Code = x.Code[:20000]
			}
			cfg.CustomPresets = append(cfg.CustomPresets, x)
		}
		persistConfig()
		mu.Unlock()
		writeJSON(w, 200, map[string]interface{}{"ok": true, "presets": cfg.CustomPresets})

	case p == "/api/hash-password" && r.Method == http.MethodPost:
		if b.Password == "" {
			fail(w, "请输入密码", "")
			return
		}
		if len(b.Password) > 256 {
			fail(w, "密码过长", "")
			return
		}
		if demoMode {
			writeJSON(w, 200, map[string]interface{}{"ok": true, "hash": "$2a$14$demoOnlyHashNotForProduction.."})
			return
		}
		var out string
		var err error
		if mode() == "docker" {
			out, err = run("docker", "exec", cfg.Docker.Container, "caddy", "hash-password", "--plaintext", b.Password)
		} else {
			out, err = runSys(cfg.Systemd.CaddyBin, "hash-password", "--plaintext", b.Password)
		}
		if err != nil {
			writeJSON(w, 200, map[string]interface{}{"ok": false, "error": "生成失败: " + out})
			return
		}
		writeJSON(w, 200, map[string]interface{}{"ok": true, "hash": out})

	case p == "/api/logs" && r.Method == http.MethodGet:
		writeJSON(w, 200, map[string]interface{}{"ok": true, "logs": logs})

	default:
		writeJSON(w, 404, map[string]interface{}{"error": "接口不存在"})
	}
}

func main() {
	initConfig()
	addr := fmt.Sprintf("%s:%d", cfg.Host, cfg.Port)
	log.Printf("Caddy 配置管理器已启动: http://%s", addr)
	log.Printf("访问令牌: %s", cfg.Token)
	if demoMode {
		log.Printf("演示模式：内存配置，不写盘")
	} else {
		log.Printf("配置文件: %s", configFile)
	}
	srv := &http.Server{
		Addr:              addr,
		Handler:           http.HandlerFunc(handle),
		ReadHeaderTimeout: 10 * time.Second,
	}
	if err := srv.ListenAndServe(); err != nil {
		log.Fatal(err)
	}
}
