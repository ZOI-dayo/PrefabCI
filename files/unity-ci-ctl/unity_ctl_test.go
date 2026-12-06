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
