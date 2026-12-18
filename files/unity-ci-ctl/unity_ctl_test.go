package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSafeRepo(t *testing.T) {
	valid := []string{"owner/repo", "zoi_dayo/Antonym", "org-1/my.game"}
	for _, v := range valid {
		if got := safeRepo(v); got != v {
			t.Errorf("safeRepo(%q) = %q, want %q", v, got, v)
		}
	}
	invalid := []string{"", "owner", "a/b/c", "../etc", "owner/..%2fetc", "owner/repo?x=1", "owner/repo#frag", "./repo"}
	for _, v := range invalid {
		if got := safeRepo(v); got != "" {
			t.Errorf("safeRepo(%q) = %q, want empty", v, got)
		}
	}
}

func TestValidateUnityVersion(t *testing.T) {
	if got, err := validateUnityVersion("6000.7.0b11"); err != nil || got != "6000.7.0b11" {
		t.Fatalf("unexpected result: %q, %v", got, err)
	}
	for _, bad := range []string{"", "../../etc", "6000.0/../../x", "abc", "6000.0.1f1;rm -rf"} {
		if _, err := validateUnityVersion(bad); err == nil {
			t.Errorf("validateUnityVersion(%q) expected error, got nil", bad)
		}
	}
}

func TestSanitizeBranchSlug(t *testing.T) {
	if got, err := sanitizeBranchSlug("feature/webgl-fix"); err != nil || got != "feature-webgl-fix" {
		t.Errorf("got %q, %v", got, err)
	}
	for _, reserved := range []string{"downloads", "artifacts", "pr-12"} {
		got, err := sanitizeBranchSlug(reserved)
		if err != nil || got != "branch-"+reserved {
			t.Errorf("sanitizeBranchSlug(%q) = %q, %v", reserved, got, err)
		}
	}
	if _, err := sanitizeBranchSlug("../.."); err == nil {
		t.Errorf("expected error for ../..")
	}
}

func TestFindLogFileTraversal(t *testing.T) {
	tmp := t.TempDir()
	origLogDir := srvCfg.LogDir
	t.Cleanup(func() { srvCfg.LogDir = origLogDir })
	srvCfg.LogDir = tmp
	dir := filepath.Join(tmp, "owner", "repo", "run-1")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(dir, "webgl.log")
	if err := os.WriteFile(logPath, []byte("ok\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if got := findLogFile("owner/repo", "1", "webgl"); got != logPath {
		t.Errorf("findLogFile valid = %q, want %q", got, logPath)
	}
	for _, badPlat := range []string{"../../etc/passwd", "../setup", "webgl.log", "web/gl"} {
		if got := findLogFile("owner/repo", "1", badPlat); got != "" {
			t.Errorf("findLogFile(%q) = %q, want empty", badPlat, got)
		}
	}
	if got := findLogFile("owner/repo", "-1", "webgl"); got != "" {
		t.Errorf("findLogFile negative run = %q, want empty", got)
	}
}

func TestParseMessagesStartID(t *testing.T) {
	msgs := parseMessages("[12:00:00] first line\n[12:00:01] second line\n", 100)
	if len(msgs) != 2 || msgs[0].ID != 100 || msgs[1].ID != 101 {
		t.Fatalf("unexpected msgs: %+v", msgs)
	}
}

func TestPruneUnityVersions(t *testing.T) {
	tmp := t.TempDir()
	now := time.Now()
	vers := []struct {
		name string
		age  time.Duration
	}{
		{"6000.0.1f1", 3 * time.Hour},
		{"6000.0.2f1", 2 * time.Hour},
		{"6000.0.3f1", 1 * time.Hour},
	}
	for _, v := range vers {
		d := filepath.Join(tmp, v.name)
		_ = os.MkdirAll(d, 0o755)
		lu := filepath.Join(d, ".last_used")
		_ = os.WriteFile(lu, []byte("x\n"), 0o644)
		ts := now.Add(-v.age)
		_ = os.Chtimes(lu, ts, ts)
	}

	pruneUnityVersions(tmp, 2, "6000.0.3f1", "")

	if _, err := os.Stat(filepath.Join(tmp, "6000.0.1f1")); !os.IsNotExist(err) {
		t.Errorf("expected oldest version 6000.0.1f1 to be pruned")
	}
	if _, err := os.Stat(filepath.Join(tmp, "6000.0.2f1")); err != nil {
		t.Errorf("expected 6000.0.2f1 to remain: %v", err)
	}
	if _, err := os.Stat(filepath.Join(tmp, "6000.0.3f1")); err != nil {
		t.Errorf("expected 6000.0.3f1 to remain: %v", err)
	}
}

func TestGetLogsPayloadIncremental(t *testing.T) {
	tmp := t.TempDir()
	origLogDir := srvCfg.LogDir
	t.Cleanup(func() { srvCfg.LogDir = origLogDir })
	srvCfg.LogDir = tmp
	dir := filepath.Join(tmp, "owner", "repo", "run-1")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	lp := filepath.Join(dir, "webgl.log")
	if err := os.WriteFile(lp, []byte("[00:00:01] line one\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	p1 := getLogsPayload("owner/repo", "1", "webgl", "all", "", 0)
	if p1 == nil {
		t.Fatal("expected initial payload")
	}
	off := p1["next_offset"].(int64)
	if msgs1 := p1["messages"].([]logMessage); len(msgs1) != 1 || msgs1[0].Text != "line one" {
		t.Fatalf("unexpected initial msgs: %+v", msgs1)
	}

	// Append a single line and ensure it is not dropped by newline alignment.
	f, err := os.OpenFile(lp, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString("[00:00:02] line two\n")
	_ = f.Close()

	p2 := getLogsPayload("owner/repo", "1", "webgl", "all", "", off)
	if p2 == nil {
		t.Fatal("expected incremental payload")
	}
	if msgs2 := p2["messages"].([]logMessage); len(msgs2) != 1 || msgs2[0].Text != "line two" {
		t.Fatalf("expected 'line two', got: %+v", msgs2)
	}
}

func TestNewIntegrityHasher(t *testing.T) {
	if _, _, err := newIntegrityHasher("unknown-abc"); err == nil {
		t.Errorf("expected error for unsupported integrity format")
	}
	h, verify, err := newIntegrityHasher("sha256-47DEQpj8HBSa+/TImW+5JCeuQeRkm5NMpJWZG3hSuFU=")
	if err != nil {
		t.Fatal(err)
	}
	if err := verify(h.Sum(nil)); err != nil {
		t.Errorf("empty sha256 mismatch: %v", err)
	}
	hm, verifym, err := newIntegrityHasher("md5-1B2M2Y8AsgTpgAmY7PhCfg==")
	if err != nil {
		t.Fatal(err)
	}
	if err := verifym(hm.Sum(nil)); err != nil {
		t.Errorf("empty md5 mismatch: %v", err)
	}
}

func TestSanitizeFileName(t *testing.T) {
	for _, ok := range []string{"MyGame.exe", "Antonym.app", "game-1_2"} {
		if _, err := sanitizeFileName(ok, "out_name"); err != nil {
			t.Errorf("sanitizeFileName(%q) unexpected err: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "../evil", "dir/file", "a\\b", ".hidden", "name;rm"} {
		if _, err := sanitizeFileName(bad, "out_name"); err == nil {
			t.Errorf("sanitizeFileName(%q) expected error", bad)
		}
	}
}

func TestParseNextLinkSameOrigin(t *testing.T) {
	base := "https://api.github.com"
	same := `<https://api.github.com/repos/a/b/issues/1/comments?page=2>; rel="next"`
	if got := parseNextLink(same, base); got != "https://api.github.com/repos/a/b/issues/1/comments?page=2" {
		t.Errorf("parseNextLink same origin got %q", got)
	}
	crossHost := `<https://evil.example.com/steal>; rel="next"`
	if got := parseNextLink(crossHost, base); got != "" {
		t.Errorf("parseNextLink cross host got %q, want empty", got)
	}
	downgrade := `<http://api.github.com/repos/a/b>; rel="next"`
	if got := parseNextLink(downgrade, base); got != "" {
		t.Errorf("parseNextLink scheme downgrade got %q, want empty", got)
	}
}

func TestValidateUnityDownloadURL(t *testing.T) {
	if err := validateUnityDownloadURL("https://download.unity3d.com/download_unity/abc/LinuxEditor.tar.xz"); err != nil {
		t.Errorf("expected valid unity CDN URL, got %v", err)
	}
	for _, bad := range []string{
		"http://download.unity3d.com/foo.tar.xz",
		"https://evil.example.com/Unity.tar.xz",
		"file:///etc/passwd",
	} {
		if err := validateUnityDownloadURL(bad); err == nil {
			t.Errorf("validateUnityDownloadURL(%q) expected error", bad)
		}
	}
}

func TestCountLogIssuesIncremental(t *testing.T) {
	tmp := t.TempDir()
	lp := filepath.Join(tmp, "build.log")
	if err := os.WriteFile(lp, []byte("[00:00:01] info line\n[00:00:02] Assets/A.cs(1,1): error CS0001: boom\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	e, w, _ := countLogIssues(lp)
	if e != 1 || w != 0 {
		t.Fatalf("initial count = (%d, %d), want (1, 0)", e, w)
	}

	// Append a warning without trailing newline yet, then complete it.
	f, err := os.OpenFile(lp, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString("[00:00:03] Assets/B.cs(2,1): warning CS0168: unused")
	_ = f.Close()
	_, _, _ = countLogIssues(lp)

	f, err = os.OpenFile(lp, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(" var\n")
	_ = f.Close()
	e, w, _ = countLogIssues(lp)
	if e != 1 || w != 1 {
		t.Fatalf("after append = (%d, %d), want (1, 1)", e, w)
	}

	// Truncate and rewrite with 0 issues.
	if err := os.WriteFile(lp, []byte("[00:00:04] clean\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	e, w, _ = countLogIssues(lp)
	if e != 0 || w != 0 {
		t.Fatalf("after truncate = (%d, %d), want (0, 0)", e, w)
	}
}

func TestGetLogsPayloadRingBufferFilter(t *testing.T) {
	tmp := t.TempDir()
	origLogDir := srvCfg.LogDir
	t.Cleanup(func() { srvCfg.LogDir = origLogDir })
	srvCfg.LogDir = tmp

	dir := filepath.Join(tmp, "owner", "repo", "run-1")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	lp := filepath.Join(dir, "webgl.log")
	var content string
	for i := 0; i < 600; i++ {
		content += "[00:00:01] [Error] failure\n"
	}
	if err := os.WriteFile(lp, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	pl := getLogsPayload("owner/repo", "1", "webgl", "error", "", 0)
	if pl == nil {
		t.Fatal("expected payload")
	}
	if got := pl["total_matches"].(int); got != 600 {
		t.Errorf("total_matches = %d, want 600", got)
	}
	if trunc := pl["truncated"].(bool); !trunc {
		t.Errorf("expected truncated=true")
	}
	msgs := pl["messages"].([]logMessage)
	if len(msgs) != 500 || msgs[0].ID != 100 || msgs[499].ID != 599 {
		t.Errorf("unexpected ring slice: len=%d firstID=%d lastID=%d", len(msgs), msgs[0].ID, msgs[len(msgs)-1].ID)
	}
}

func TestPruneRefDirsDownloads(t *testing.T) {
	tmp := t.TempDir()
	for _, name := range []string{"23", "24", "25", "26", "main", "v1.0.0", "feat-login"} {
		if err := os.MkdirAll(filepath.Join(tmp, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	pruneRefDirs(tmp, 2, "", "")

	for _, gone := range []string{"23", "24"} {
		if _, err := os.Stat(filepath.Join(tmp, gone)); !os.IsNotExist(err) {
			t.Errorf("expected numeric ref %s to be pruned", gone)
		}
	}
	// Newest numeric refs survive, and so does every non-numeric ref: main,
	// tags and branch slugs are release output, not PR churn.
	for _, kept := range []string{"25", "26", "main", "v1.0.0", "feat-login"} {
		if _, err := os.Stat(filepath.Join(tmp, kept)); err != nil {
			t.Errorf("expected %s to remain: %v", kept, err)
		}
	}
}

func TestPruneRefDirsProtectsCurrentRef(t *testing.T) {
	tmp := t.TempDir()
	for _, name := range []string{"3", "40", "41", "42"} {
		if err := os.MkdirAll(filepath.Join(tmp, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// Rebuilding an old PR must not delete the output it just published.
	pruneRefDirs(tmp, 2, "", "3")

	if _, err := os.Stat(filepath.Join(tmp, "3")); err != nil {
		t.Errorf("expected protected ref 3 to remain: %v", err)
	}
	if _, err := os.Stat(filepath.Join(tmp, "40")); !os.IsNotExist(err) {
		t.Errorf("expected 40 to be pruned")
	}
}

func TestPruneRefDirsPRPrefix(t *testing.T) {
	tmp := t.TempDir()
	for _, name := range []string{"pr-7", "pr-8", "pr-9", "main", "artifacts"} {
		if err := os.MkdirAll(filepath.Join(tmp, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	pruneRefDirs(tmp, 1, "pr-", "")

	for _, gone := range []string{"pr-7", "pr-8"} {
		if _, err := os.Stat(filepath.Join(tmp, gone)); !os.IsNotExist(err) {
			t.Errorf("expected %s to be pruned", gone)
		}
	}
	for _, kept := range []string{"pr-9", "main", "artifacts"} {
		if _, err := os.Stat(filepath.Join(tmp, kept)); err != nil {
			t.Errorf("expected %s to remain: %v", kept, err)
		}
	}
}

func TestEnvIntDefault(t *testing.T) {
	const key = "CI_TEST_KEEP_REFS"

	t.Setenv(key, "")
	if n, err := envIntDefault(key, 3); err != nil || n != 3 {
		t.Errorf("unset: got n=%d err=%v, want 3", n, err)
	}

	t.Setenv(key, "7")
	if n, err := envIntDefault(key, 3); err != nil || n != 7 {
		t.Errorf("override: got n=%d err=%v, want 7", n, err)
	}

	for _, bad := range []string{"0", "-2", "abc", "1.5"} {
		t.Setenv(key, bad)
		if _, err := envIntDefault(key, 3); err == nil {
			t.Errorf("value %q: expected an error", bad)
		}
	}
}
