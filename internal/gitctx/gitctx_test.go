package gitctx

import (
	"os"
	"path/filepath"
	"testing"
)

// newRepo 在临时目录里造一个最小 git 仓库，返回仓库根。
func newRepo(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	gitDir := filepath.Join(root, ".git")
	if err := os.MkdirAll(filepath.Join(gitDir, "refs", "heads"), 0o755); err != nil {
		t.Fatal(err)
	}
	return root
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestReadRemoteURLAndHead(t *testing.T) {
	root := newRepo(t)
	gitDir := filepath.Join(root, ".git")
	writeFile(t, filepath.Join(gitDir, "config"), "[core]\n\tbare = false\n[remote \"origin\"]\n\turl = https://github.com/zgsm-ai/costrict.git\n")
	writeFile(t, filepath.Join(gitDir, "HEAD"), "ref: refs/heads/main\n")
	writeFile(t, filepath.Join(gitDir, "refs", "heads", "main"), "0123456789abcdef0123456789abcdef01234567\n")

	ctx := collectFrom(root)
	if ctx.RemoteURL != "https://github.com/zgsm-ai/costrict.git" {
		t.Fatalf("RemoteURL = %q", ctx.RemoteURL)
	}
	if ctx.Commit != "0123456789abcdef0123456789abcdef01234567" {
		t.Fatalf("Commit = %q", ctx.Commit)
	}
}

func TestReadHeadDetached(t *testing.T) {
	root := newRepo(t)
	gitDir := filepath.Join(root, ".git")
	writeFile(t, filepath.Join(gitDir, "HEAD"), "0123456789abcdef0123456789abcdef01234567\n")

	if got := collectFrom(root).Commit; got != "0123456789abcdef0123456789abcdef01234567" {
		t.Fatalf("Commit = %q", got)
	}
}

func TestReadHeadFromPackedRefs(t *testing.T) {
	root := newRepo(t)
	gitDir := filepath.Join(root, ".git")
	writeFile(t, filepath.Join(gitDir, "HEAD"), "ref: refs/heads/main\n")
	writeFile(t, filepath.Join(gitDir, "packed-refs"),
		"# pack-refs with: peeled fully-peeled sorted\n"+
			"0123456789abcdef0123456789abcdef01234567 refs/heads/main\n")

	if got := collectFrom(root).Commit; got != "0123456789abcdef0123456789abcdef01234567" {
		t.Fatalf("Commit = %q", got)
	}
}

func TestRejectsUnsafeRefName(t *testing.T) {
	root := newRepo(t)
	gitDir := filepath.Join(root, ".git")
	writeFile(t, filepath.Join(gitDir, "HEAD"), "ref: ../../etc/passwd\n")

	if got := collectFrom(root).Commit; got != "" {
		t.Fatalf("不安全的 ref 名应被拒绝，Commit = %q", got)
	}
}

func TestSubmoduleURLs(t *testing.T) {
	root := newRepo(t)
	writeFile(t, filepath.Join(root, ".gitmodules"),
		"[submodule \"a\"]\n\tpath = sub/a\n\turl = https://example.com/a.git\n"+
			"[submodule \"b\"]\n\tpath = sub/b\n\turl = https://example.com/b.git\n")

	if got := collectFrom(root).Submodules; got != "https://example.com/a.git,https://example.com/b.git" {
		t.Fatalf("Submodules = %q", got)
	}
}

func TestSubmoduleURLsDeduped(t *testing.T) {
	root := newRepo(t)
	writeFile(t, filepath.Join(root, ".gitmodules"),
		"[submodule \"a\"]\n\tpath = sub/a\n\turl = https://example.com/a.git\n"+
			"[submodule \"b\"]\n\tpath = sub/b\n\turl = https://example.com/a.git\n")

	if got := collectFrom(root).Submodules; got != "https://example.com/a.git" {
		t.Fatalf("重复 url 应去重，Submodules = %q", got)
	}
}

func TestHeadersOmitEmptyFields(t *testing.T) {
	headers := Context{RemoteURL: "https://example.com/x.git"}.Headers()
	if len(headers) != 1 || headers["X-Git-Url"] != "https://example.com/x.git" {
		t.Fatalf("headers = %v", headers)
	}
	if len(Context{}.Headers()) != 0 {
		t.Fatal("空 Context 不应产出任何头")
	}
}

func TestFormatSubmoduleURLsRespectsLengthLimit(t *testing.T) {
	long := make([]byte, maxSubmodulesHeaderLen)
	for i := range long {
		long[i] = 'a'
	}
	got := formatSubmoduleURLs([]string{string(long), "https://example.com/b.git"})
	if len(got) > maxSubmodulesHeaderLen {
		t.Fatalf("超过长度上限: %d", len(got))
	}
	if got != string(long) {
		t.Fatalf("超长时应停止追加，got len=%d", len(got))
	}
}
