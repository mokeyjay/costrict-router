// Package gitctx 采集 csc 在请求头里上报的 git 上下文。
//
// csc 的 getGitContextHeaders 会带上 X-Git-Url / X-Git-Commit / X-Git-Submodules 三个头，
// 上游用它们识别请求来自哪个仓库、哪个提交。Router 原先完全不发这三个头，这里补齐。
//
// 实现直接读 .git 目录而不调用 git 可执行文件：Router 是长驻的本地代理，
// 避免每个请求 fork 三个进程；读不到时静默返回空，不影响请求本身。
package gitctx

import (
	"bufio"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// maxSubmodulesHeaderLen 对应 csc 的 MAX_SUBMODULES_HEADER_LEN：头值超过该长度就停止追加。
const maxSubmodulesHeaderLen = 2000

// maxSubmoduleDepth 对应 csc 的 MAX_SUBMODULE_DEPTH，限制递归读取 .gitmodules 的层数。
const maxSubmoduleDepth = 4

// Context 是一次请求要上报的 git 上下文；字段为空时对应的头不发。
type Context struct {
	RemoteURL  string
	Commit     string
	Submodules string
}

// Headers 转换成 csc 形态的请求头。
func (c Context) Headers() map[string]string {
	out := make(map[string]string, 3)
	if c.RemoteURL != "" {
		out["X-Git-Url"] = c.RemoteURL
	}
	if c.Commit != "" {
		out["X-Git-Commit"] = c.Commit
	}
	if c.Submodules != "" {
		out["X-Git-Submodules"] = c.Submodules
	}
	return out
}

// Collector 带缓存的 git 上下文采集器。
//
// csc 用 1 秒间隔的文件监听缓存这些值；这里用更长的 TTL（默认 30 秒），
// 因为 Router 的 git 状态变化频率远低于 csc 的交互式场景，且每次请求都读盘不划算。
type Collector struct {
	mu      sync.Mutex
	cached  Context
	fetched time.Time
	ttl     time.Duration
}

// NewCollector 创建采集器；ttl <= 0 时使用默认 30 秒。
func NewCollector(ttl time.Duration) *Collector {
	if ttl <= 0 {
		ttl = 30 * time.Second
	}
	return &Collector{ttl: ttl}
}

// Get 返回当前工作目录的 git 上下文，缓存未过期时直接复用。
func (c *Collector) Get() Context {
	if c == nil {
		return Context{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if time.Since(c.fetched) < c.ttl {
		return c.cached
	}
	c.cached = collect()
	c.fetched = time.Now()
	return c.cached
}

// collect 从当前工作目录向上找到仓库根并读取 git 上下文；任何一步失败都返回空 Context。
func collect() Context {
	dir, err := os.Getwd()
	if err != nil {
		return Context{}
	}
	return collectFrom(dir)
}

// collectFrom 从 start 向上查找仓库根并读取 git 上下文；不在仓库里时返回空 Context。
func collectFrom(start string) Context {
	root, gitDir := resolveGitDir(start)
	if gitDir == "" {
		return Context{}
	}
	return Context{
		RemoteURL:  readRemoteURL(gitDir),
		Commit:     readHead(gitDir),
		Submodules: formatSubmoduleURLs(collectSubmoduleURLs(root)),
	}
}

// resolveGitDir 从 start 向上查找 .git，返回仓库根目录与 git 目录。
// .git 是文件时（worktree / submodule）按 gitdir: 指针解析。
func resolveGitDir(start string) (root, gitDir string) {
	dir := start
	for {
		candidate := filepath.Join(dir, ".git")
		info, statErr := os.Stat(candidate)
		switch {
		case statErr == nil && info.IsDir():
			return dir, candidate
		case statErr == nil && !info.IsDir():
			if resolved := readGitDirPointer(dir, candidate); resolved != "" {
				return dir, resolved
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", ""
		}
		dir = parent
	}
}

// readGitDirPointer 解析 worktree 的 .git 文件里的 "gitdir: <path>" 指针。
func readGitDirPointer(root, gitFile string) string {
	content, err := os.ReadFile(gitFile)
	if err != nil {
		return ""
	}
	line := strings.TrimSpace(string(content))
	if !strings.HasPrefix(line, "gitdir:") {
		return ""
	}
	target := strings.TrimSpace(strings.TrimPrefix(line, "gitdir:"))
	if target == "" {
		return ""
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(root, target)
	}
	return filepath.Clean(target)
}

// commonDir 解析 git 目录的 common dir：worktree 的 refs 实际存放在主仓库的 .git 下。
func commonDir(gitDir string) string {
	content, err := os.ReadFile(filepath.Join(gitDir, "commondir"))
	if err != nil {
		return gitDir
	}
	target := strings.TrimSpace(string(content))
	if target == "" {
		return gitDir
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(gitDir, target)
	}
	return filepath.Clean(target)
}

// readHead 解析 HEAD：分支则顺着 refs/heads/<name>（含 packed-refs）取 sha，detached 则直接是 sha。
func readHead(gitDir string) string {
	content, err := os.ReadFile(filepath.Join(gitDir, "HEAD"))
	if err != nil {
		return ""
	}
	head := strings.TrimSpace(string(content))
	if !strings.HasPrefix(head, "ref:") {
		return validSha(head)
	}
	ref := strings.TrimSpace(strings.TrimPrefix(head, "ref:"))
	if !isSafeRefName(ref) {
		return ""
	}
	if sha := resolveRef(gitDir, ref); sha != "" {
		return sha
	}
	if common := commonDir(gitDir); common != gitDir {
		return resolveRef(common, ref)
	}
	return ""
}

// resolveRef 读取 ref 文件；文件本身又指向另一个 ref 时循环解析。
// 循环上限防止损坏的 ref 指向自己时死循环。
func resolveRef(dir, ref string) string {
	for depth := 0; depth < 10; depth++ {
		content, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(ref)))
		if err != nil {
			break
		}
		value := strings.TrimSpace(string(content))
		if !strings.HasPrefix(value, "ref:") {
			return validSha(value)
		}
		next := strings.TrimSpace(strings.TrimPrefix(value, "ref:"))
		if !isSafeRefName(next) {
			return ""
		}
		ref = next
	}
	return resolvePackedRef(dir, ref)
}

// resolvePackedRef 从 packed-refs 里查找 ref 对应的 sha。
func resolvePackedRef(dir, ref string) string {
	file, err := os.Open(filepath.Join(dir, "packed-refs"))
	if err != nil {
		return ""
	}
	defer file.Close()
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "^") {
			continue
		}
		sha, name, ok := strings.Cut(line, " ")
		if !ok || name != ref {
			continue
		}
		return validSha(sha)
	}
	return ""
}

// readRemoteURL 读取 remote.origin.url；worktree 场景回退到 common dir。
func readRemoteURL(gitDir string) string {
	if url := parseConfigValue(gitDir, "remote", "origin", "url"); url != "" {
		return url
	}
	if common := commonDir(gitDir); common != gitDir {
		return parseConfigValue(common, "remote", "origin", "url")
	}
	return ""
}

// parseConfigValue 用 csc 的方式解析 .git/config：按 [section "subsection"] 分段，
// 只取 subsection 精确匹配且 key 出现在该段内的第一个值。
func parseConfigValue(gitDir, section, subsection, key string) string {
	file, err := os.Open(filepath.Join(gitDir, "config"))
	if err != nil {
		return ""
	}
	defer file.Close()

	inSection := false
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") {
			inSection = matchesSectionHeader(line, section, subsection)
			continue
		}
		if !inSection {
			continue
		}
		name, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		if strings.TrimSpace(name) == key {
			return unquoteConfigValue(strings.TrimSpace(value))
		}
	}
	return ""
}

// matchesSectionHeader 判断 [section "subsection"] 是否匹配目标段；subsection 为空时要求无子段。
func matchesSectionHeader(line, section, subsection string) bool {
	inner := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(line, "["), "]"))
	name, rest, _ := strings.Cut(inner, " ")
	if !strings.EqualFold(strings.TrimSpace(name), section) {
		return false
	}
	rest = strings.TrimSpace(rest)
	if subsection == "" {
		return rest == ""
	}
	return strings.Trim(rest, `"`) == subsection
}

// unquoteConfigValue 去掉 git config 值两侧的引号并还原常见转义。
func unquoteConfigValue(value string) string {
	if len(value) >= 2 && strings.HasPrefix(value, `"`) && strings.HasSuffix(value, `"`) {
		value = value[1 : len(value)-1]
		value = strings.ReplaceAll(value, `\"`, `"`)
		value = strings.ReplaceAll(value, `\\`, `\`)
	}
	return value
}

// collectSubmoduleURLs 广度优先遍历 .gitmodules，收集去重后的 submodule url。
// 与 csc 一致：限制递归深度与累计字符数，路径里带 .. 的条目不再深入。
func collectSubmoduleURLs(root string) []string {
	type item struct {
		dir   string
		depth int
	}
	var urls []string
	seen := make(map[string]struct{})
	visited := make(map[string]struct{})
	queue := []item{{dir: root, depth: 0}}
	collected := 0

	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]

		real, err := filepath.EvalSymlinks(current.dir)
		if err != nil {
			continue
		}
		if _, ok := visited[real]; ok {
			continue
		}
		visited[real] = struct{}{}

		content, err := os.ReadFile(filepath.Join(current.dir, ".gitmodules"))
		if err != nil {
			continue
		}
		for _, entry := range parseSubmoduleEntries(string(content)) {
			if entry.url != "" {
				if _, ok := seen[entry.url]; !ok {
					seen[entry.url] = struct{}{}
					urls = append(urls, entry.url)
					collected += len(entry.url) + 1
				}
			}
			if current.depth < maxSubmoduleDepth && entry.path != "" && !hasParentSegment(entry.path) {
				queue = append(queue, item{dir: filepath.Join(current.dir, filepath.FromSlash(entry.path)), depth: current.depth + 1})
			}
		}
		if collected >= maxSubmodulesHeaderLen {
			break
		}
	}
	return urls
}

type submoduleEntry struct {
	path string
	url  string
}

// parseSubmoduleEntries 解析 .gitmodules，产出每个 submodule 的 path 与 url。
func parseSubmoduleEntries(content string) []submoduleEntry {
	var entries []submoduleEntry
	var current *submoduleEntry
	scanner := bufio.NewScanner(strings.NewReader(content))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") {
			inner := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(line, "["), "]"))
			name, _, _ := strings.Cut(inner, " ")
			if !strings.EqualFold(strings.TrimSpace(name), "submodule") {
				current = nil
				continue
			}
			entries = append(entries, submoduleEntry{})
			current = &entries[len(entries)-1]
			continue
		}
		if current == nil {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		value = unquoteConfigValue(strings.TrimSpace(value))
		switch strings.TrimSpace(key) {
		case "path":
			current.path = value
		case "url":
			current.url = value
		}
	}
	return entries
}

// formatSubmoduleURLs 把 url 列表拼成逗号分隔的头值；超过长度上限就停止追加。
func formatSubmoduleURLs(urls []string) string {
	out := ""
	for _, url := range urls {
		if url == "" {
			continue
		}
		next := url
		if out != "" {
			next = out + "," + url
		}
		if len(next) > maxSubmodulesHeaderLen {
			break
		}
		out = next
	}
	return out
}

var (
	shaPattern     = regexp.MustCompile(`^[0-9a-f]{40}$|^[0-9a-f]{64}$`)
	safeRefPattern = regexp.MustCompile(`^[a-zA-Z0-9/._+@-]+$`)
)

func validSha(value string) string {
	if shaPattern.MatchString(value) {
		return value
	}
	return ""
}

// isSafeRefName 拒绝以 - 或 / 开头、含 .. 或含空段的 ref 名，避免读盘路径穿越。
func isSafeRefName(name string) bool {
	if name == "" || strings.HasPrefix(name, "-") || strings.HasPrefix(name, "/") {
		return false
	}
	if strings.Contains(name, "..") {
		return false
	}
	for _, segment := range strings.Split(name, "/") {
		if segment == "." || segment == "" {
			return false
		}
	}
	return safeRefPattern.MatchString(name)
}

func hasParentSegment(path string) bool {
	for _, segment := range strings.Split(path, "/") {
		if segment == ".." {
			return true
		}
	}
	return false
}
