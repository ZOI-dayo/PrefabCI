package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

var runnerHTTPClient = &http.Client{Timeout: 15 * time.Second}

func validatePositiveInt(s, name string) (string, error) {
	s = strings.TrimSpace(s)
	n, err := strconv.Atoi(s)
	if err != nil || n <= 0 || strconv.Itoa(n) != s {
		return "", fmt.Errorf("invalid %s=%q (must be positive integer)", name, s)
	}
	return s, nil
}

var (
	branchSlugUnsafeRe = regexp.MustCompile(`[^a-zA-Z0-9._-]+`)
	safeFileNameRe     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	desktopTargetMap   = map[string]string{
		"win64":   "Win64",
		"macos":   "OSX",
		"linux64": "Linux64",
	}
)

// Retention caps for published build output. Both can be overridden per
// environment; the defaults keep a repo's publish root bounded without
// needing every workflow to set them.
const (
	defaultKeepDownloadRefs = 10
	defaultKeepPRPreviews   = 5
)

func sanitizeFileName(raw, label string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" || strings.Contains(s, "..") || strings.ContainsAny(s, "/\\") || !safeFileNameRe.MatchString(s) {
		return "", fmt.Errorf("invalid %s=%q", label, raw)
	}
	return s, nil
}

func sanitizeBranchSlug(refName string) (string, error) {
	s := strings.TrimSpace(refName)
	s = strings.ReplaceAll(s, "/", "-")
	s = branchSlugUnsafeRe.ReplaceAllString(s, "-")
	s = strings.Trim(s, ".-")
	if s == "" || s == "." || s == ".." || strings.Contains(s, "..") {
		return "", fmt.Errorf("invalid branch/ref name: %q", refName)
	}
	if s == "downloads" || s == "artifacts" || strings.HasPrefix(s, "pr-") {
		s = "branch-" + s
	}
	return s, nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	defer out.Close()
	if _, err := io.Copy(out, in); err != nil {
		return err
	}
	return out.Close()
}

func requireEnv(k string) (string, error) {
	v := strings.TrimSpace(os.Getenv(k))
	if v == "" {
		return "", fmt.Errorf("missing required environment variable: %s (please configure it)", k)
	}
	return v, nil
}

func requireEnvs(keys ...string) error {
	for _, k := range keys {
		if _, err := requireEnv(k); err != nil {
			return err
		}
	}
	return nil
}

func repoShortName(repo string) string {
	parts := strings.Split(strings.Trim(repo, "/"), "/")
	if len(parts) > 0 && parts[len(parts)-1] != "" {
		return parts[len(parts)-1]
	}
	return "UnityApp"
}

func writeActiveState(logRoot, repo, runNum, step, platform string) {
	logDir := filepath.Join(logRoot, repo)
	runDir := filepath.Join(logDir, "run-"+runNum)
	_ = os.MkdirAll(runDir, 0o775)
	_ = os.Chmod(logDir, 0o775)
	_ = os.Chmod(runDir, 0o775)
	rn, _ := strconv.Atoi(runNum)
	b, _ := json.Marshal(map[string]any{
		"repo":       repo,
		"run_number": rn,
		"step":       step,
		"platform":   platform,
	})
	payload := append(b, '\n')
	tmpRun := filepath.Join(runDir, fmt.Sprintf(".active.json.tmp.%d", os.Getpid()))
	if os.WriteFile(tmpRun, payload, 0o664) == nil {
		_ = os.Rename(tmpRun, filepath.Join(runDir, "active.json"))
	}
	tmp := filepath.Join(logDir, fmt.Sprintf(".active.json.tmp.%d", os.Getpid()))
	if os.WriteFile(tmp, payload, 0o664) == nil {
		_ = os.Rename(tmp, filepath.Join(logDir, "active.json"))
	}
}

func appendTimestampedLine(logPath, line string) {
	_ = os.MkdirAll(filepath.Dir(logPath), 0o775)
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o664)
	if err != nil {
		return
	}
	defer f.Close()
	ts := time.Now().UTC().Format("15:04:05")
	_, _ = fmt.Fprintf(f, "[%s] %s\n", ts, line)
}

func acquireFlock(lockPath string) (func(), error) {
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o755); err != nil {
		return nil, err
	}
	lf, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(lf.Fd()), syscall.LOCK_EX); err != nil {
		_ = lf.Close()
		return nil, err
	}
	return func() {
		_ = syscall.Flock(int(lf.Fd()), syscall.LOCK_UN)
		_ = lf.Close()
	}, nil
}

func ensureLibraryLink(cacheRoot, repo, platform, workspace string) (func(), error) {
	lockPath := filepath.Join(cacheRoot, repo, platform, ".library.lock")
	unlock, err := acquireFlock(lockPath)
	if err != nil {
		return nil, err
	}
	cacheLib := filepath.Join(cacheRoot, repo, platform, "Library")
	if err := os.MkdirAll(cacheLib, 0o755); err != nil {
		unlock()
		return nil, err
	}
	wsLib := filepath.Join(workspace, "Library")
	_ = os.RemoveAll(wsLib)
	if err := os.Symlink(cacheLib, wsLib); err != nil {
		unlock()
		return nil, err
	}
	return func() {
		if fi, err := os.Lstat(wsLib); err == nil && (fi.Mode()&os.ModeSymlink) != 0 {
			_ = os.Remove(wsLib)
		}
		unlock()
	}, nil
}

const ciBuildCSMeta = `fileFormatVersion: 2
guid: 7b6e3f8a9c4d4f128a1b5c6d7e8f9a01
MonoImporter:
  externalObjects: {}
  serializedVersion: 2
  defaultReferences: []
  executionOrder: 0
  icon: {instanceID: 0}
  userData: 
  assetBundleName: 
  assetBundleVariant: 
`;

func ensureCIBuildCS(workspace string) (func(), error) {
	target := filepath.Join(workspace, "Assets", "Editor", "CIBuild.cs")
	metaTarget := target + ".meta"
	if _, err := os.Stat(target); err == nil {
		return func() {}, nil
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return nil, err
	}
	if err := os.WriteFile(target, embeddedCIBuildCS, 0o644); err != nil {
		return nil, err
	}
	wroteMeta := false
	if _, err := os.Stat(metaTarget); os.IsNotExist(err) {
		if os.WriteFile(metaTarget, []byte(ciBuildCSMeta), 0o644) == nil {
			wroteMeta = true
		}
	}
	return func() {
		_ = os.Remove(target)
		if wroteMeta {
			_ = os.Remove(metaTarget)
		}
	}, nil
}

func runUnityAndStream(ctx context.Context, unityBin string, unityArgs []string, unityLog, destLog string) error {
	_ = os.MkdirAll(filepath.Dir(destLog), 0o775)
	_ = os.WriteFile(unityLog, nil, 0o644)

	stopCh := make(chan struct{})
	doneCh := make(chan struct{})
	var tailMu sync.Mutex
	tailLines := make([]string, 0, 60)
	pushTail := func(line string) {
		tailMu.Lock()
		if len(tailLines) >= 60 {
			copy(tailLines, tailLines[1:])
			tailLines[len(tailLines)-1] = line
		} else {
			tailLines = append(tailLines, line)
		}
		tailMu.Unlock()
	}

	go func() {
		defer close(doneCh)
		f, err := os.Open(unityLog)
		if err != nil {
			return
		}
		defer f.Close()
		out, err := os.OpenFile(destLog, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			return
		}
		defer out.Close()

		bw := bufio.NewWriterSize(out, 64*1024)
		defer bw.Flush()
		reader := bufio.NewReaderSize(f, 64*1024)
		var partial strings.Builder
		writeLine := func(line string) {
			line = strings.TrimRight(line, "\r\n")
			ts := time.Now().UTC().Format("15:04:05")
			_, _ = fmt.Fprintf(bw, "[%s] %s\n", ts, line)
			pushTail(line)
		}

		for {
			chunk, err := reader.ReadString('\n')
			if len(chunk) > 0 {
				if strings.HasSuffix(chunk, "\n") {
					if partial.Len() > 0 {
						partial.WriteString(chunk)
						writeLine(partial.String())
						partial.Reset()
					} else {
						writeLine(chunk)
					}
				} else {
					partial.WriteString(chunk)
				}
			}
			if err == io.EOF {
				_ = bw.Flush()
				select {
				case <-stopCh:
					for {
						c2, e2 := reader.ReadString('\n')
						if len(c2) > 0 {
							partial.WriteString(c2)
							if strings.HasSuffix(c2, "\n") {
								writeLine(partial.String())
								partial.Reset()
							}
						}
						if e2 != nil {
							if partial.Len() > 0 {
								writeLine(partial.String())
								partial.Reset()
							}
							_ = bw.Flush()
							return
						}
					}
				case <-time.After(150 * time.Millisecond):
				}
			} else if err != nil {
				if partial.Len() > 0 {
					writeLine(partial.String())
				}
				_ = bw.Flush()
				return
			}
		}
	}()

	cmd := exec.CommandContext(ctx, unityBin, unityArgs...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process != nil && cmd.Process.Pid > 0 {
			return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		}
		return nil
	}
	cmd.WaitDelay = 5 * time.Second
	runErr := cmd.Run()
	close(stopCh)
	<-doneCh

	if runErr != nil {
		tailMu.Lock()
		if len(tailLines) > 0 {
			fmt.Println("=== Unity build failed (tail) ===")
			fmt.Println(strings.Join(tailLines, "\n"))
		}
		tailMu.Unlock()
	}
	return runErr
}

func chmodTree(root string) error {
	return filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil
		}
		if info.IsDir() {
			return os.Chmod(p, 0o755)
		}
		mode := info.Mode().Perm()
		if mode&0o111 != 0 {
			return os.Chmod(p, 0o755)
		}
		return os.Chmod(p, 0o644)
	})
}

func copyDir(src, dst string) error {
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing symlink in build output: %s", p)
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		if err := copyFile(p, target); err != nil {
			return err
		}
		if info, err := d.Info(); err == nil && info.Mode().Perm()&0o111 != 0 {
			return os.Chmod(target, 0o755)
		}
		return nil
	})
}

func cmdLFSPull(ctx context.Context) error {
	if err := requireEnvs("GITHUB_REPOSITORY", "GITHUB_RUN_NUMBER", "GITHUB_WORKSPACE", "LOG_ROOT", "CACHE_ROOT"); err != nil {
		return err
	}
	repo := safeRepo(os.Getenv("GITHUB_REPOSITORY"))
	if repo == "" {
		return fmt.Errorf("invalid GITHUB_REPOSITORY")
	}
	runNum, err := validatePositiveInt(os.Getenv("GITHUB_RUN_NUMBER"), "GITHUB_RUN_NUMBER")
	if err != nil {
		return err
	}
	ws := os.Getenv("GITHUB_WORKSPACE")
	logRoot := os.Getenv("LOG_ROOT")
	cacheRoot := os.Getenv("CACHE_ROOT")
	setupLog := filepath.Join(logRoot, repo, "run-"+runNum, "setup.log")

	writeActiveState(logRoot, repo, runNum, "Checkout / LFS", "setup")
	appendTimestampedLine(setupLog, fmt.Sprintf("[ci] Run #%s started (%s)", runNum, os.Getenv("GITHUB_EVENT_NAME")))

	lfsCache := filepath.Join(cacheRoot, repo, "lfs")
	if err := os.MkdirAll(lfsCache, 0o755); err != nil {
		return err
	}
	unlockLFS, err := acquireFlock(filepath.Join(cacheRoot, repo, ".lfs.lock"))
	if err != nil {
		return err
	}
	defer unlockLFS()

	cfg := exec.CommandContext(ctx, "git", "-C", ws, "config", "lfs.storage", lfsCache)
	if out, err := cfg.CombinedOutput(); err != nil {
		return fmt.Errorf("git config lfs.storage: %v: %s", err, out)
	}

	pull := exec.CommandContext(ctx, "git", "-C", ws, "lfs", "pull")
	out, err := pull.CombinedOutput()
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line != "" {
			appendTimestampedLine(setupLog, line)
		}
	}
	return err
}

func cmdInstallLicense() error {
	raw, err := requireEnv("UNITY_LICENSE_XML")
	if err != nil {
		return err
	}
	decoded, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		return fmt.Errorf("decode UNITY_LICENSE_XML (expected base64): %w", err)
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		home = "/root"
	}
	licDir := filepath.Join(home, ".config", "unity3d", "Unity", "licenses")
	if err := os.MkdirAll(licDir, 0o700); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(licDir, "UnityEntitlementLicense.xml"), decoded, 0o600)
}

func cmdBuildWebGL(ctx context.Context) error {
	if err := requireEnvs("GITHUB_REPOSITORY", "GITHUB_RUN_NUMBER", "GITHUB_WORKSPACE", "GITHUB_EVENT_NAME", "GITHUB_SHA", "GITHUB_REF_NAME", "DEPLOY_ROOT", "LOG_ROOT", "CACHE_ROOT", "UNITY_VERSIONS_DIR"); err != nil {
		return err
	}
	maxVersions, err := requireUnityMaxVersions()
	if err != nil {
		return err
	}
	versionsDir := os.Getenv("UNITY_VERSIONS_DIR")
	repo := safeRepo(os.Getenv("GITHUB_REPOSITORY"))
	if repo == "" {
		return fmt.Errorf("invalid GITHUB_REPOSITORY")
	}
	runNum, err := validatePositiveInt(os.Getenv("GITHUB_RUN_NUMBER"), "GITHUB_RUN_NUMBER")
	if err != nil {
		return err
	}
	ws := os.Getenv("GITHUB_WORKSPACE")
	eventName := os.Getenv("GITHUB_EVENT_NAME")
	sha := os.Getenv("GITHUB_SHA")
	refName := os.Getenv("GITHUB_REF_NAME")
	headRef := os.Getenv("GITHUB_HEAD_REF")
	if headRef == "" {
		headRef = refName
	}
	prNum := os.Getenv("PR_NUMBER")
	prTitle := os.Getenv("PR_TITLE")
	deployRoot := os.Getenv("DEPLOY_ROOT")
	logRoot := os.Getenv("LOG_ROOT")
	cacheRoot := os.Getenv("CACHE_ROOT")
	webglLog := filepath.Join(logRoot, repo, "run-"+runNum, "webgl.log")
	unityLog := filepath.Join(ws, "unity-build-webgl.log")

	writeActiveState(logRoot, repo, runNum, "WebGL", "webgl")

	unlinkLib, err := ensureLibraryLink(cacheRoot, repo, "webgl", ws)
	if err != nil {
		return err
	}
	defer unlinkLib()

	cleanCS, err := ensureCIBuildCS(ws)
	if err != nil {
		return err
	}
	defer cleanCS()

	unityVersion, err := readProjectUnityVersion(ws)
	if err != nil {
		return err
	}
	unityBin, releaseUnity, err := ensureUnity(versionsDir, maxVersions, unityVersion, "webgl", webglLog)
	if err != nil {
		return err
	}
	defer releaseUnity()

	outDir := filepath.Join(ws, "build", "WebGL")
	args := []string{
		"-batchmode", "-nographics", "-quit", "-disable-assembly-updater",
		"-projectPath", ws,
		"-buildTarget", "WebGL",
		"-executeMethod", "CIBuild.Build",
		"-ciTarget", "WebGL",
		"-ciWebGLCompression", "disabled",
		"-ciOutput", outDir,
		"-logFile", unityLog,
	}
	webglOpt := strings.TrimSpace(os.Getenv("UNITY_WEBGL_OPTIMIZATION"))
	if webglOpt == "" && eventName == "pull_request" {
		webglOpt = "buildtimes"
	}
	if webglOpt != "" {
		args = append(args, "-ciWebGLOptimization", webglOpt)
	}
	if err := runUnityAndStream(ctx, unityBin, args, unityLog, webglLog); err != nil {
		return err
	}

	brotliQuality := "5"
	if eventName == "pull_request" {
		brotliQuality = "2"
	}
	buildSub := filepath.Join(outDir, "Build")
	var wg sync.WaitGroup
	var compErr error
	var errMu sync.Mutex
	for _, name := range []string{"WebGL.data", "WebGL.wasm", "WebGL.framework.js"} {
		fp := filepath.Join(buildSub, name)
		if _, err := os.Stat(fp); err == nil {
			wg.Add(1)
			go func(p string) {
				defer wg.Done()
				c := exec.Command("brotli", "-q", brotliQuality, "-f", "-o", p+".br", p)
				if out, err := c.CombinedOutput(); err != nil {
					errMu.Lock()
					compErr = fmt.Errorf("brotli %s: %v: %s", p, err, out)
					errMu.Unlock()
					return
				}
				_ = os.Remove(p)
			}(fp)
		}
	}
	wg.Wait()
	if compErr != nil {
		return compErr
	}

	idxPath := filepath.Join(outDir, "index.html")
	idxBytes, err := os.ReadFile(idxPath)
	if err != nil {
		return err
	}
	re := regexp.MustCompile(`(WebGL\.(?:data|wasm|framework\.js))"`)
	updatedIdx := re.ReplaceAll(idxBytes, []byte(`${1}.br"`))
	if err := os.WriteFile(idxPath, updatedIdx, 0o644); err != nil {
		return err
	}

	var subdir, kind, branch, title string
	var prInt *int
	if eventName == "pull_request" {
		prNum, err = validatePositiveInt(prNum, "PR_NUMBER")
		if err != nil {
			return err
		}
		subdir = "pr-" + prNum
		kind = "pr"
		branch = headRef
		title = prTitle
		if title == "" {
			title = "PR #" + prNum
		}
		if n, err := strconv.Atoi(prNum); err == nil {
			prInt = &n
		}
	} else {
		slug, err := sanitizeBranchSlug(refName)
		if err != nil {
			return err
		}
		subdir = slug
		kind = "main"
		branch = refName
		title = refName
	}

	repoDeploy := filepath.Join(deployRoot, "repos", repo)
	_ = os.MkdirAll(repoDeploy, 0o755)
	targetDir := filepath.Join(repoDeploy, subdir)
	tmpDir := fmt.Sprintf("%s.tmp.%d", targetDir, os.Getpid())
	_ = os.RemoveAll(tmpDir)
	defer os.RemoveAll(tmpDir)
	if err := copyDir(outDir, tmpDir); err != nil {
		return err
	}

	urlPath := fmt.Sprintf("/repos/%s/%s/", repo, subdir)
	meta := map[string]any{
		"kind":        kind,
		"pr_number":   prInt,
		"title":       title,
		"branch":      branch,
		"commit":      sha,
		"compression": "brotli",
		"updated_at":  time.Now().UTC().Format(time.RFC3339),
		"url":         urlPath,
	}
	metaBytes, _ := json.MarshalIndent(meta, "", "  ")
	if err := os.WriteFile(filepath.Join(tmpDir, "meta.json"), metaBytes, 0o644); err != nil {
		return err
	}
	if err := chmodTree(tmpDir); err != nil {
		return err
	}
	oldDir := fmt.Sprintf("%s.old.%d", targetDir, os.Getpid())
	_ = os.RemoveAll(oldDir)
	hadOld := false
	if _, err := os.Stat(targetDir); err == nil {
		if err := os.Rename(targetDir, oldDir); err != nil {
			return err
		}
		hadOld = true
	}
	if err := os.Rename(tmpDir, targetDir); err != nil {
		if hadOld {
			_ = os.Rename(oldDir, targetDir)
		}
		return err
	}
	if hadOld {
		_ = os.RemoveAll(oldDir)
	}
	keepPreviews, err := envIntDefault("CI_KEEP_PR_PREVIEWS", defaultKeepPRPreviews)
	if err != nil {
		return err
	}
	pruneRefDirs(repoDeploy, keepPreviews, "pr-", subdir)
	return nil
}

func cmdBuildDesktop(ctx context.Context, platform, target, outName, label string) error {
	platform = strings.ToLower(strings.TrimSpace(platform))
	expectedTarget, ok := desktopTargetMap[platform]
	if !ok {
		return fmt.Errorf("unsupported desktop platform: %q", platform)
	}
	target = strings.TrimSpace(target)
	if target != expectedTarget {
		return fmt.Errorf("invalid target %q for platform %q (expected %q)", target, platform, expectedTarget)
	}
	if err := requireEnvs("GITHUB_REPOSITORY", "GITHUB_RUN_NUMBER", "GITHUB_WORKSPACE", "GITHUB_SHA", "GITHUB_REF_NAME", "DEPLOY_ROOT", "LOG_ROOT", "CACHE_ROOT", "UNITY_VERSIONS_DIR"); err != nil {
		return err
	}
	maxVersions, err := requireUnityMaxVersions()
	if err != nil {
		return err
	}
	versionsDir := os.Getenv("UNITY_VERSIONS_DIR")
	repo := safeRepo(os.Getenv("GITHUB_REPOSITORY"))
	if repo == "" {
		return fmt.Errorf("invalid GITHUB_REPOSITORY")
	}
	runNum, err := validatePositiveInt(os.Getenv("GITHUB_RUN_NUMBER"), "GITHUB_RUN_NUMBER")
	if err != nil {
		return err
	}
	ws := os.Getenv("GITHUB_WORKSPACE")
	sha := os.Getenv("GITHUB_SHA")
	refName := os.Getenv("GITHUB_REF_NAME")
	refSlug, err := sanitizeBranchSlug(refName)
	if err != nil {
		return err
	}
	deployRoot := os.Getenv("DEPLOY_ROOT")
	logRoot := os.Getenv("LOG_ROOT")
	cacheRoot := os.Getenv("CACHE_ROOT")
	appName := strings.TrimSpace(os.Getenv("APP_NAME"))
	if appName == "" {
		appName = repoShortName(repo)
	}
	appName, err = sanitizeFileName(appName, "APP_NAME")
	if err != nil {
		return err
	}

	outName = strings.ReplaceAll(outName, "{APP}", appName)
	outName, err = sanitizeFileName(outName, "out_name")
	if err != nil {
		return err
	}
	platLog := filepath.Join(logRoot, repo, "run-"+runNum, platform+".log")
	unityLog := filepath.Join(ws, "unity-build-"+platform+".log")

	writeActiveState(logRoot, repo, runNum, label, platform)

	unlinkLib, err := ensureLibraryLink(cacheRoot, repo, platform, ws)
	if err != nil {
		return err
	}
	defer unlinkLib()

	cleanCS, err := ensureCIBuildCS(ws)
	if err != nil {
		return err
	}
	defer cleanCS()

	unityVersion, err := readProjectUnityVersion(ws)
	if err != nil {
		return err
	}
	unityBin, releaseUnity, err := ensureUnity(versionsDir, maxVersions, unityVersion, platform, platLog)
	if err != nil {
		return err
	}
	defer releaseUnity()

	outDir := filepath.Join(ws, "build", target)
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return err
	}

	args := []string{
		"-batchmode", "-nographics", "-quit", "-disable-assembly-updater",
		"-projectPath", ws,
		"-buildTarget", target,
		"-executeMethod", "CIBuild.Build",
		"-ciTarget", target,
		"-ciOutput", filepath.Join(outDir, outName),
		"-logFile", unityLog,
	}
	if err := runUnityAndStream(ctx, unityBin, args, unityLog, platLog); err != nil {
		return err
	}

	repoDeploy := filepath.Join(deployRoot, "repos", repo)
	dlDir := filepath.Join(repoDeploy, "downloads", refSlug)
	artDir := filepath.Join(repoDeploy, "artifacts", "run-"+runNum)
	_ = os.MkdirAll(dlDir, 0o755)
	_ = os.MkdirAll(artDir, 0o755)

	zipName := fmt.Sprintf("%s-%s-%s.zip", appName, refSlug, platform)
	zipTmp := filepath.Join(dlDir, fmt.Sprintf(".%s.tmp.%d", zipName, os.Getpid()))
	zipPath := filepath.Join(dlDir, zipName)
	artPath := filepath.Join(artDir, zipName)

	_ = os.Remove(zipTmp)
	zipCmd := exec.Command("zip", "-1", "-r", "-y", "-q", zipTmp, ".", "-x", "*_BackUpThisFolder_ButDontShipItWithYourGame*", "*_BurstDebugInformation_DoNotShip*")
	zipCmd.Dir = outDir
	if out, err := zipCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("zip %s: %v: %s", zipName, err, out)
	}
	_ = os.Chmod(zipTmp, 0o644)
	if err := os.Rename(zipTmp, zipPath); err != nil {
		return err
	}
	_ = os.Remove(artPath)
	if err := os.Link(zipPath, artPath); err != nil {
		if cerr := copyFile(zipPath, artPath); cerr != nil {
			return fmt.Errorf("publish artifact %s: %w", artPath, cerr)
		}
	}

	fi, err := os.Stat(zipPath)
	if err != nil {
		return err
	}
	sizeStr := fmt.Sprintf("%.1f MB", float64(fi.Size())/(1024*1024))

	if err := updateDownloadMeta(filepath.Join(dlDir, "meta.json"), refSlug, sha, platform, label, zipName, sizeStr, fmt.Sprintf("/repos/%s/downloads/%s", repo, refSlug)); err != nil {
		return err
	}
	if err := updateDownloadMeta(filepath.Join(artDir, "meta.json"), refSlug, sha, platform, label, zipName, sizeStr, fmt.Sprintf("/repos/%s/artifacts/run-%s", repo, runNum)); err != nil {
		return err
	}

	_ = chmodTree(dlDir)
	_ = chmodTree(artDir)

	pruneOldDirs(filepath.Join(repoDeploy, "artifacts"), 5)
	pruneOldDirs(filepath.Join(logRoot, repo), 25)
	keepDownloads, err := envIntDefault("CI_KEEP_DOWNLOAD_REFS", defaultKeepDownloadRefs)
	if err != nil {
		return err
	}
	pruneRefDirs(filepath.Join(repoDeploy, "downloads"), keepDownloads, "", refSlug)
	return nil
}

type dlFile struct {
	Platform string `json:"platform"`
	Label    string `json:"label"`
	Name     string `json:"name"`
	URL      string `json:"url"`
	Size     string `json:"size"`
}

type dlMeta struct {
	Ref       string   `json:"ref"`
	Commit    string   `json:"commit"`
	UpdatedAt string   `json:"updated_at"`
	Files     []dlFile `json:"files"`
}

func metaLockPath(metaPath string) string {
	lockRoot := os.Getenv("CACHE_ROOT")
	if lockRoot == "" {
		lockRoot = os.TempDir()
	} else {
		lockRoot = filepath.Join(lockRoot, ".locks")
	}
	sum := sha256.Sum256([]byte(metaPath))
	return filepath.Join(lockRoot, "meta-"+hex.EncodeToString(sum[:8])+".lock")
}

func updateDownloadMeta(metaPath, refSlug, sha, platform, label, zipName, sizeStr, baseURL string) error {
	unlock, err := acquireFlock(metaLockPath(metaPath))
	if err != nil {
		return fmt.Errorf("lock %s: %w", metaPath, err)
	}
	defer unlock()

	var m dlMeta
	if raw, err := os.ReadFile(metaPath); err == nil {
		_ = json.Unmarshal(raw, &m)
	}
	var filtered []dlFile
	for _, f := range m.Files {
		if f.Platform != platform {
			filtered = append(filtered, f)
		}
	}
	filtered = append(filtered, dlFile{
		Platform: platform,
		Label:    label,
		Name:     zipName,
		URL:      fmt.Sprintf("%s/%s", baseURL, zipName),
		Size:     sizeStr,
	})
	order := map[string]int{"win64": 0, "macos": 1, "linux64": 2}
	sort.Slice(filtered, func(i, j int) bool {
		return order[filtered[i].Platform] < order[filtered[j].Platform]
	})
	m.Ref = refSlug
	m.Commit = sha
	m.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	m.Files = filtered
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	tmpPath := fmt.Sprintf("%s.tmp.%d", metaPath, os.Getpid())
	defer os.Remove(tmpPath)
	if err := os.WriteFile(tmpPath, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmpPath, metaPath)
}

func pruneOldDirs(parent string, keep int) {
	entries, err := os.ReadDir(parent)
	if err != nil {
		return
	}
	type runDir struct {
		name string
		num  int
	}
	var dirs []runDir
	for _, e := range entries {
		if e.IsDir() && strings.HasPrefix(e.Name(), "run-") {
			n, _ := strconv.Atoi(strings.TrimPrefix(e.Name(), "run-"))
			dirs = append(dirs, runDir{name: e.Name(), num: n})
		}
	}
	sort.Slice(dirs, func(i, j int) bool { return dirs[i].num > dirs[j].num })
	for i := keep; i < len(dirs); i++ {
		_ = os.RemoveAll(filepath.Join(parent, dirs[i].name))
	}
}

// envIntDefault reads an optional positive-integer setting, returning def when
// the variable is unset. A present but invalid value is an error rather than a
// silent fallback, so a typo cannot quietly disable retention.
func envIntDefault(key string, def int) (int, error) {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return def, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 {
		return 0, fmt.Errorf("invalid %s=%q (must be integer >= 1)", key, raw)
	}
	return n, nil
}

// pruneRefDirs deletes the oldest numeric ref directories under parent,
// keeping the newest keep. Only names of the form prefix+<positive integer>
// are candidates, so non-numeric refs such as main, tags and branch slugs are
// never touched and release downloads survive.
//
// prefix is "" for downloads/<pr-number> and "pr-" for pr-<number> previews.
// protect names the directory just published, so rebuilding an older PR cannot
// delete the preview it is about to serve.
//
// Convention: a pull_request build uses the PR number as GITHUB_REF_NAME, so a
// purely numeric directory name means "PR ref". A branch or tag named only with
// digits would be treated the same way.
func pruneRefDirs(parent string, keep int, prefix, protect string) {
	if keep < 1 {
		return
	}
	entries, err := os.ReadDir(parent)
	if err != nil {
		return
	}
	type refDir struct {
		name string
		num  int
	}
	var dirs []refDir
	for _, e := range entries {
		name := e.Name()
		if !e.IsDir() || name == protect || !strings.HasPrefix(name, prefix) {
			continue
		}
		rest := strings.TrimPrefix(name, prefix)
		n, err := strconv.Atoi(rest)
		if err != nil || n <= 0 || strconv.Itoa(n) != rest {
			continue
		}
		dirs = append(dirs, refDir{name: name, num: n})
	}
	sort.Slice(dirs, func(i, j int) bool { return dirs[i].num > dirs[j].num })
	for i := keep; i < len(dirs); i++ {
		_ = os.RemoveAll(filepath.Join(parent, dirs[i].name))
	}
}

func setProviderHeaders(req *http.Request, provider, token string) {
	if provider == "github" {
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
		req.Header.Set("User-Agent", "unity-ci-ctl")
	} else {
		req.Header.Set("Authorization", "token "+token)
		req.Header.Set("Accept", "application/json")
	}
}

func parseNextLink(linkHeader, baseAPIURL string) string {
	baseU, err := url.Parse(baseAPIURL)
	if err != nil || baseU.Scheme == "" || baseU.Host == "" {
		return ""
	}
	for _, part := range strings.Split(linkHeader, ",") {
		part = strings.TrimSpace(part)
		if strings.Contains(part, `rel="next"`) {
			s := strings.Index(part, "<")
			e := strings.Index(part, ">")
			if s >= 0 && e > s {
				raw := part[s+1 : e]
				u, err := url.Parse(raw)
				if err != nil || u.Scheme != baseU.Scheme || u.Host != baseU.Host {
					continue
				}
				return raw
			}
		}
	}
	return ""
}

func cmdPRComment() error {
	if err := requireEnvs("CI_PROVIDER", "CI_API_URL", "GITHUB_REPOSITORY", "CI_TOKEN", "PR_NUMBER", "PREVIEW_URL", "PORTAL_URL"); err != nil {
		return err
	}
	provider := strings.ToLower(strings.TrimSpace(os.Getenv("CI_PROVIDER")))
	if provider != "gitea" && provider != "github" {
		return fmt.Errorf("invalid CI_PROVIDER=%q (must be 'gitea' or 'github')", provider)
	}
	apiURL := strings.TrimRight(os.Getenv("CI_API_URL"), "/")
	repo := safeRepo(os.Getenv("GITHUB_REPOSITORY"))
	if repo == "" {
		return fmt.Errorf("invalid GITHUB_REPOSITORY")
	}
	token := os.Getenv("CI_TOKEN")
	prNum, err := validatePositiveInt(os.Getenv("PR_NUMBER"), "PR_NUMBER")
	if err != nil {
		return err
	}
	sha := strings.TrimSpace(os.Getenv("COMMIT_SHA"))
	if sha == "" {
		sha = strings.TrimSpace(os.Getenv("GITHUB_SHA"))
	}
	previewURL := os.Getenv("PREVIEW_URL")
	portalURL := os.Getenv("PORTAL_URL")
	if len(sha) > 7 {
		sha = sha[:7]
	}

	const marker = "<!-- unity-ci-preview -->"
	body := fmt.Sprintf("%s\n### WebGL Preview Ready\n\n- **Preview URL**: %s\n- **Portal**: %s\n- **Commit**: `%s`\n", marker, previewURL, portalURL, sha)

	commentsURL := fmt.Sprintf("%s/repos/%s/issues/%s/comments", apiURL, repo, prNum)
	var existingID int64
	nextURL := commentsURL + "?per_page=100"
	for page := 0; nextURL != "" && page < 10; page++ {
		req, err := http.NewRequest("GET", nextURL, nil)
		if err != nil {
			return err
		}
		setProviderHeaders(req, provider, token)
		resp, err := runnerHTTPClient.Do(req)
		if err != nil {
			return err
		}
		rawBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		resp.Body.Close()
		if resp.StatusCode >= 300 {
			snippet := string(rawBody)
			if len(snippet) > 512 {
				snippet = snippet[:512]
			}
			return fmt.Errorf("comment list API status %d: %s", resp.StatusCode, snippet)
		}
		var comments []struct {
			ID   int64  `json:"id"`
			Body string `json:"body"`
		}
		if err := json.Unmarshal(rawBody, &comments); err != nil {
			return err
		}
		for _, c := range comments {
			if strings.Contains(c.Body, marker) {
				existingID = c.ID
				break
			}
		}
		if existingID > 0 {
			break
		}
		nextURL = parseNextLink(resp.Header.Get("Link"), apiURL)
	}

	payload, _ := json.Marshal(map[string]string{"body": body})
	method := "POST"
	targetURL := commentsURL
	if existingID > 0 {
		method = "PATCH"
		targetURL = fmt.Sprintf("%s/repos/%s/issues/comments/%d", apiURL, repo, existingID)
	}
	req2, err := http.NewRequest(method, targetURL, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	setProviderHeaders(req2, provider, token)
	req2.Header.Set("Content-Type", "application/json")
	resp2, err := runnerHTTPClient.Do(req2)
	if err != nil {
		return err
	}
	defer resp2.Body.Close()
	if resp2.StatusCode >= 300 {
		errBody, _ := io.ReadAll(io.LimitReader(resp2.Body, 512))
		return fmt.Errorf("comment API status %d: %s", resp2.StatusCode, string(errBody))
	}
	return nil
}

func cmdCleanupPR() error {
	if err := requireEnvs("GITHUB_REPOSITORY", "PR_NUMBER", "DEPLOY_ROOT"); err != nil {
		return err
	}
	repo := safeRepo(os.Getenv("GITHUB_REPOSITORY"))
	if repo == "" {
		return fmt.Errorf("invalid GITHUB_REPOSITORY")
	}
	prNum, err := validatePositiveInt(os.Getenv("PR_NUMBER"), "PR_NUMBER")
	if err != nil {
		return err
	}
	deployRoot := os.Getenv("DEPLOY_ROOT")
	repoDeploy := filepath.Join(deployRoot, "repos", repo)
	// A closed PR owns both its WebGL preview and the desktop zips published
	// under its PR number; leaving the zips behind was the unbounded growth.
	for _, d := range []string{
		filepath.Join(repoDeploy, "pr-"+prNum),
		filepath.Join(repoDeploy, "downloads", prNum),
	} {
		if _, err := os.Stat(d); err == nil {
			if err := os.RemoveAll(d); err != nil {
				return fmt.Errorf("remove %s: %w", d, err)
			}
			fmt.Println("Removed", d)
		}
	}
	return nil
}
