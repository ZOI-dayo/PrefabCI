package main

import (
	"bufio"
	"context"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"hash"
	"io"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type unityReleaseResp struct {
	Results []struct {
		Version   string `json:"version"`
		Downloads []struct {
			URL          string        `json:"url"`
			Type         string        `json:"type"`
			Architecture string        `json:"architecture"`
			Integrity    string        `json:"integrity"`
			Modules      []unityModule `json:"modules"`
		} `json:"downloads"`
	} `json:"results"`
}

type unityModule struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Type        string `json:"type"`
	URL         string `json:"url"`
	Destination string `json:"destination"`
	Integrity   string `json:"integrity"`
}

var validUnityVersionRe = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+[a-zA-Z0-9._-]*$`)

var unityHTTPClient = &http.Client{Timeout: 30 * time.Minute}
var unityAPIClient = &http.Client{Timeout: 30 * time.Second}

func validateUnityVersion(v string) (string, error) {
	v = strings.TrimSpace(v)
	if !validUnityVersionRe.MatchString(v) || strings.Contains(v, "..") {
		return "", fmt.Errorf("invalid Unity version string: %q", v)
	}
	return v, nil
}

func readProjectUnityVersion(workspace string) (string, error) {
	pvPath := filepath.Join(workspace, "ProjectSettings", "ProjectVersion.txt")
	if raw, err := os.ReadFile(pvPath); err == nil {
		for _, line := range strings.Split(string(raw), "\n") {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, "m_EditorVersion:") {
				v := strings.TrimSpace(strings.TrimPrefix(line, "m_EditorVersion:"))
				if v != "" {
					return validateUnityVersion(v)
				}
			}
		}
	}
	if v := strings.TrimSpace(os.Getenv("UNITY_VERSION")); v != "" {
		return validateUnityVersion(v)
	}
	return "", fmt.Errorf("could not determine Unity version from %s and UNITY_VERSION is not set", pvPath)
}

func platformModuleCandidates(platformKey string) (candidates []string, playbackSubdir string) {
	switch platformKey {
	case "webgl":
		return []string{"webgl"}, "WebGLSupport"
	case "linux64":
		return []string{"linux-coreclr", "linux-il2cpp", "linux-mono"}, "LinuxStandaloneSupport"
	case "win64":
		return []string{"windows-coreclr", "windows-mono"}, "WindowsStandaloneSupport"
	case "macos":
		return []string{"mac-coreclr", "mac-mono"}, "MacStandaloneSupport"
	default:
		return nil, ""
	}
}

func readInstalledModules(verDir string) map[string]bool {
	res := map[string]bool{}
	raw, err := os.ReadFile(filepath.Join(verDir, ".installed_modules"))
	if err != nil {
		return res
	}
	for _, line := range strings.Split(string(raw), "\n") {
		id := strings.TrimSpace(line)
		if id != "" {
			res[id] = true
		}
	}
	return res
}

func addInstalledModule(verDir, id string) error {
	mods := readInstalledModules(verDir)
	mods[id] = true
	var lines []string
	for k := range mods {
		lines = append(lines, k)
	}
	sort.Strings(lines)
	return os.WriteFile(filepath.Join(verDir, ".installed_modules"), []byte(strings.Join(lines, "\n")+"\n"), 0o644)
}

func touchLastUsed(verDir string) {
	p := filepath.Join(verDir, ".last_used")
	now := time.Now()
	if _, err := os.Stat(p); os.IsNotExist(err) {
		_ = os.WriteFile(p, []byte(now.UTC().Format(time.RFC3339)+"\n"), 0o644)
	} else {
		_ = os.Chtimes(p, now, now)
	}
}

func versionLastUsedTime(verDir string) time.Time {
	if fi, err := os.Stat(filepath.Join(verDir, ".last_used")); err == nil {
		return fi.ModTime()
	}
	if fi, err := os.Stat(verDir); err == nil {
		return fi.ModTime()
	}
	return time.Time{}
}

func pruneUnityVersions(versionsDir string, maxVersions int, keepVersion, logPath string) {
	if maxVersions <= 0 {
		return
	}
	entries, err := os.ReadDir(versionsDir)
	if err != nil {
		return
	}
	type verEntry struct {
		name string
		ts   time.Time
	}
	var list []verEntry
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") || strings.Contains(e.Name(), ".tmp.") {
			continue
		}
		list = append(list, verEntry{
			name: e.Name(),
			ts:   versionLastUsedTime(filepath.Join(versionsDir, e.Name())),
		})
	}
	if len(list) <= maxVersions {
		return
	}
	sort.Slice(list, func(i, j int) bool {
		return list[i].ts.Before(list[j].ts)
	})
	excess := len(list) - maxVersions
	for _, v := range list {
		if excess <= 0 {
			break
		}
		if v.name == keepVersion {
			continue
		}
		// Skip versions currently in use by a concurrent build.
		useLockPath := filepath.Join(versionsDir, "."+v.name+".use.lock")
		lf, lerr := os.OpenFile(useLockPath, os.O_CREATE|os.O_RDWR, 0o644)
		if lerr != nil {
			continue
		}
		if err := syscall.Flock(int(lf.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			_ = lf.Close()
			continue
		}
		msg := fmt.Sprintf("[unity-mgr] Pruning cached Unity version %s (max=%d)", v.name, maxVersions)
		fmt.Println(msg)
		if logPath != "" {
			appendTimestampedLine(logPath, msg)
		}
		_ = os.RemoveAll(filepath.Join(versionsDir, v.name))
		_ = syscall.Flock(int(lf.Fd()), syscall.LOCK_UN)
		_ = lf.Close()
		excess--
	}
}

func targetUnityArch() string {
	switch runtime.GOARCH {
	case "arm64":
		return "ARM64"
	default:
		return "X86_64"
	}
}

type selectedUnityDownload struct {
	URL       string
	Type      string
	Integrity string
	Modules   []unityModule
}

func fetchUnityRelease(version string) (*selectedUnityDownload, error) {
	u := fmt.Sprintf("https://services.api.unity.com/unity/editor/release/v1/releases?version=%s&platform=LINUX", url.QueryEscape(version))
	resp, err := unityAPIClient.Get(u)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("unity releases API returned %d for version %s", resp.StatusCode, version)
	}
	var parsed unityReleaseResp
	if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
		return nil, err
	}
	wantArch := targetUnityArch()
	for _, r := range parsed.Results {
		if r.Version != version {
			continue
		}
		for _, dl := range r.Downloads {
			if strings.EqualFold(dl.Architecture, wantArch) || dl.Architecture == "" {
				return &selectedUnityDownload{
					URL:       dl.URL,
					Type:      dl.Type,
					Integrity: dl.Integrity,
					Modules:   dl.Modules,
				}, nil
			}
		}
	}
	return nil, fmt.Errorf("unity version %s (%s) not found in Unity Releases API for LINUX", version, wantArch)
}

func newIntegrityHasher(integrity string) (hash.Hash, func([]byte) error, error) {
	integrity = strings.TrimSpace(integrity)
	if integrity == "" {
		fmt.Fprintln(os.Stderr, "[unity-mgr] warning: empty integrity hash; skipping checksum verification")
		return nil, func([]byte) error { return nil }, nil
	}
	checkB64 := func(algo, wantB64 string) func([]byte) error {
		return func(sum []byte) error {
			gotB64 := base64.StdEncoding.EncodeToString(sum)
			if gotB64 != wantB64 {
				return fmt.Errorf("%s integrity mismatch: got %s want %s", algo, gotB64, wantB64)
			}
			return nil
		}
	}
	switch {
	case strings.HasPrefix(integrity, "sha256-"):
		return sha256.New(), checkB64("sha256", strings.TrimPrefix(integrity, "sha256-")), nil
	case strings.HasPrefix(integrity, "sha384-"):
		return sha512.New384(), checkB64("sha384", strings.TrimPrefix(integrity, "sha384-")), nil
	case strings.HasPrefix(integrity, "sha512-"):
		return sha512.New(), checkB64("sha512", strings.TrimPrefix(integrity, "sha512-")), nil
	case strings.HasPrefix(integrity, "sha1-"):
		fmt.Fprintln(os.Stderr, "[unity-mgr] warning: verifying download with weak sha1 integrity hash")
		return sha1.New(), checkB64("sha1", strings.TrimPrefix(integrity, "sha1-")), nil
	case strings.HasPrefix(integrity, "md5-"):
		fmt.Fprintln(os.Stderr, "[unity-mgr] warning: verifying download with weak md5 integrity hash")
		return md5.New(), checkB64("md5", strings.TrimPrefix(integrity, "md5-")), nil
	case len(integrity) == 64:
		return sha256.New(), func(sum []byte) error {
			gotHex := hex.EncodeToString(sum)
			if !strings.EqualFold(gotHex, integrity) {
				return fmt.Errorf("sha256 integrity mismatch: got %s want %s", gotHex, integrity)
			}
			return nil
		}, nil
	default:
		return nil, nil, fmt.Errorf("unsupported integrity format: %q", integrity)
	}
}

func validateUnityDownloadURL(rawURL string) error {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return fmt.Errorf("invalid download URL %q: %w", rawURL, err)
	}
	if u.Scheme != "https" {
		return fmt.Errorf("download URL must use https: %q", rawURL)
	}
	host := strings.ToLower(u.Hostname())
	allowedSuffixes := []string{".unity3d.com", ".unity.com", ".googleapis.com"}
	allowedExact := map[string]bool{
		"download.unity3d.com":   true,
		"beta.unity3d.com":       true,
		"storage.googleapis.com": true,
	}
	if allowedExact[host] {
		return nil
	}
	for _, suf := range allowedSuffixes {
		if strings.HasSuffix(host, suf) {
			return nil
		}
	}
	return fmt.Errorf("disallowed download host %q", host)
}

func downloadToFileOnce(rawURL, destPath, integrity string) error {
	h, verifyFn, err := newIntegrityHasher(integrity)
	if err != nil {
		return err
	}
	client := &http.Client{
		Timeout: unityHTTPClient.Timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return fmt.Errorf("too many redirects")
			}
			return validateUnityDownloadURL(req.URL.String())
		},
	}
	resp, err := client.Get(rawURL)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("download %s returned HTTP %d", rawURL, resp.StatusCode)
	}
	out, err := os.Create(destPath)
	if err != nil {
		return err
	}
	defer out.Close()

	var dst io.Writer = out
	if h != nil {
		dst = io.MultiWriter(out, h)
	}
	if _, err := io.Copy(dst, resp.Body); err != nil {
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	if h != nil {
		return verifyFn(h.Sum(nil))
	}
	return nil
}

func downloadToFile(rawURL, destPath, integrity string) error {
	if err := validateUnityDownloadURL(rawURL); err != nil {
		return err
	}
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Duration(attempt) * 2 * time.Second)
		}
		if err := downloadToFileOnce(rawURL, destPath, integrity); err == nil {
			return nil
		} else {
			lastErr = err
			_ = os.Remove(destPath)
		}
	}
	return lastErr
}

func tarHasEditorPrefix(archivePath string) bool {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := exec.CommandContext(ctx, "tar", "-tf", archivePath)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return false
	}
	if err := cmd.Start(); err != nil {
		return false
	}
	scanner := bufio.NewScanner(stdout)
	found := false
	for i := 0; i < 5 && scanner.Scan(); i++ {
		line := strings.TrimPrefix(strings.TrimSpace(scanner.Text()), "./")
		if strings.HasPrefix(line, "Editor/") {
			found = true
			break
		}
	}
	cancel()
	_ = stdout.Close()
	_ = cmd.Wait()
	return found
}

func resolveModuleDest(verDir, destTemplate string) (string, error) {
	if destTemplate == "" {
		return verDir, nil
	}
	resolved := filepath.Clean(strings.ReplaceAll(destTemplate, "{UNITY_PATH}", verDir))
	rel, err := filepath.Rel(verDir, resolved)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("module destination escapes version directory: %q", destTemplate)
	}
	return resolved, nil
}

func extractModule(archivePath, modType, verDir, destTemplate string) error {
	dest, err := resolveModuleDest(verDir, destTemplate)
	if err != nil {
		return err
	}
	switch strings.ToUpper(modType) {
	case "TAR_XZ":
		target := dest
		if tarHasEditorPrefix(archivePath) {
			target = verDir
		}
		if err := os.MkdirAll(target, 0o755); err != nil {
			return err
		}
		if out, err := exec.Command("tar", "-xJf", archivePath, "-C", target).CombinedOutput(); err != nil {
			return fmt.Errorf("tar extract %s: %v: %s", archivePath, err, out)
		}
		return nil
	case "ZIP":
		if err := os.MkdirAll(dest, 0o755); err != nil {
			return err
		}
		if out, err := exec.Command("unzip", "-oq", archivePath, "-d", dest).CombinedOutput(); err != nil {
			return fmt.Errorf("unzip %s: %v: %s", archivePath, err, out)
		}
		return nil
	case "PKG":
		tmpPkg, err := os.MkdirTemp("", "unity-pkg-*")
		if err != nil {
			return err
		}
		defer os.RemoveAll(tmpPkg)
		if out, err := exec.Command("7z", "x", "-y", "-o"+tmpPkg, archivePath).CombinedOutput(); err != nil {
			return fmt.Errorf("7z pkg %s: %v: %s", archivePath, err, out)
		}
		var payloadPath string
		_ = filepath.Walk(tmpPkg, func(p string, info os.FileInfo, err error) error {
			if err == nil && !info.IsDir() && (info.Name() == "Payload~" || info.Name() == "Payload") {
				payloadPath = p
				return io.EOF
			}
			return nil
		})
		if payloadPath == "" {
			return fmt.Errorf("no Payload found inside pkg %s", archivePath)
		}
		if err := os.MkdirAll(dest, 0o755); err != nil {
			return err
		}
		// macOS .pkg Payload is typically gzip-compressed cpio; decompress with 7z then unpack with cpio.
		if _, err := exec.LookPath("cpio"); err == nil {
			decompDir := filepath.Join(tmpPkg, "decomp")
			_ = os.MkdirAll(decompDir, 0o755)
			if out, err := exec.Command("7z", "x", "-y", "-o"+decompDir, payloadPath).CombinedOutput(); err != nil {
				return fmt.Errorf("7z payload %s: %v: %s", payloadPath, err, out)
			}
			// Find extracted cpio file or extract directly if 7z already unpacked files.
			entries, _ := os.ReadDir(decompDir)
			if len(entries) == 1 && !entries[0].IsDir() {
				cpioFile := filepath.Join(decompDir, entries[0].Name())
				f, ferr := os.Open(cpioFile)
				if ferr != nil {
					return ferr
				}
				defer f.Close()
				cpioCmd := exec.Command("cpio", "-idmu", "--no-absolute-filenames")
				cpioCmd.Dir = dest
				cpioCmd.Stdin = f
				if out, cerr := cpioCmd.CombinedOutput(); cerr != nil {
					return fmt.Errorf("cpio extract %s: %v: %s", cpioFile, cerr, out)
				}
				return nil
			}
		}
		if out, err := exec.Command("7z", "x", "-y", "-o"+dest, payloadPath).CombinedOutput(); err != nil {
			return fmt.Errorf("7z payload %s: %v: %s", payloadPath, err, out)
		}
		return nil
	default:
		return fmt.Errorf("unsupported module archive type: %s", modType)
	}
}

func ensureUnity(versionsDir string, maxVersions int, version, platformKey, logPath string) (string, func(), error) {
	var err error
	if version, err = validateUnityVersion(version); err != nil {
		return "", nil, err
	}
	if err := os.MkdirAll(versionsDir, 0o755); err != nil {
		return "", nil, err
	}

	// Acquire shared use lock first? Acquire global lock during check/install, then downgrade/hold shared use lock for the build.
	lockFile, err := os.OpenFile(filepath.Join(versionsDir, ".lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return "", nil, err
	}
	if err := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX); err != nil {
		_ = lockFile.Close()
		return "", nil, err
	}
	releaseGlobal := func() {
		_ = syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN)
		_ = lockFile.Close()
	}

	verDir := filepath.Join(versionsDir, version)
	unityBin := filepath.Join(verDir, "Editor", "Unity")
	candidates, pbSubdir := platformModuleCandidates(platformKey)

	hasEditor := false
	if fi, err := os.Stat(unityBin); err == nil && !fi.IsDir() {
		hasEditor = true
	}

	installedMods := readInstalledModules(verDir)
	hasModule := len(candidates) == 0
	if !hasModule && pbSubdir != "" {
		if _, err := os.Stat(filepath.Join(verDir, "Editor", "Data", "PlaybackEngines", pbSubdir)); err == nil {
			for _, c := range candidates {
				if installedMods[c] {
					hasModule = true
					break
				}
			}
		}
	}

	if !(hasEditor && hasModule) {
		logMsg := func(msg string) {
			fmt.Println(msg)
			if logPath != "" {
				appendTimestampedLine(logPath, msg)
			}
		}

		logMsg(fmt.Sprintf("[unity-mgr] Resolving Unity %s (platform=%s)...", version, platformKey))
		dl, err := fetchUnityRelease(version)
		if err != nil {
			releaseGlobal()
			return "", nil, err
		}

		if !hasEditor {
			if maxVersions > 1 {
				pruneUnityVersions(versionsDir, maxVersions-1, version, logPath)
			}
			logMsg(fmt.Sprintf("[unity-mgr] Downloading Unity Editor %s...", version))
			tmpArchive := filepath.Join(versionsDir, fmt.Sprintf(".editor-%s-%d.tar.xz", version, os.Getpid()))
			defer os.Remove(tmpArchive)
			if err := downloadToFile(dl.URL, tmpArchive, dl.Integrity); err != nil {
				releaseGlobal()
				return "", nil, err
			}

			tmpDir := filepath.Join(versionsDir, fmt.Sprintf(".%s.tmp.%d", version, os.Getpid()))
			_ = os.RemoveAll(tmpDir)
			if err := os.MkdirAll(tmpDir, 0o755); err != nil {
				releaseGlobal()
				return "", nil, err
			}
			logMsg(fmt.Sprintf("[unity-mgr] Extracting Unity Editor %s...", version))
			if out, err := exec.Command("tar", "-xJf", tmpArchive, "-C", tmpDir).CombinedOutput(); err != nil {
				_ = os.RemoveAll(tmpDir)
				releaseGlobal()
				return "", nil, fmt.Errorf("extract editor %s: %v: %s", version, err, out)
			}
			_ = os.RemoveAll(verDir)
			if err := os.Rename(tmpDir, verDir); err != nil {
				_ = os.RemoveAll(tmpDir)
				releaseGlobal()
				return "", nil, err
			}
			_ = os.Remove(tmpArchive)
			if fi, err := os.Stat(unityBin); err != nil || fi.IsDir() {
				releaseGlobal()
				return "", nil, fmt.Errorf("Unity binary missing after extract: %s", unityBin)
			}
		}

		if !hasModule && len(candidates) > 0 {
			var chosen *unityModule
			for _, wantID := range candidates {
				for i := range dl.Modules {
					if dl.Modules[i].ID == wantID {
						chosen = &dl.Modules[i]
						break
					}
				}
				if chosen != nil {
					break
				}
			}
			if chosen == nil {
				releaseGlobal()
				return "", nil, fmt.Errorf("no matching module (%v) found for Unity %s", candidates, version)
			}
			logMsg(fmt.Sprintf("[unity-mgr] Downloading module %s for Unity %s...", chosen.ID, version))
			tmpMod := filepath.Join(versionsDir, fmt.Sprintf(".mod-%s-%s-%d", version, chosen.ID, os.Getpid()))
			defer os.Remove(tmpMod)
			if err := downloadToFile(chosen.URL, tmpMod, chosen.Integrity); err != nil {
				releaseGlobal()
				return "", nil, err
			}
			logMsg(fmt.Sprintf("[unity-mgr] Extracting module %s...", chosen.ID))
			if err := extractModule(tmpMod, chosen.Type, verDir, chosen.Destination); err != nil {
				releaseGlobal()
				return "", nil, err
			}
			if pbSubdir != "" {
				pbDir := filepath.Join(verDir, "Editor", "Data", "PlaybackEngines", pbSubdir)
				if _, err := os.Stat(pbDir); err != nil {
					releaseGlobal()
					return "", nil, fmt.Errorf("module %s extracted but %s not found", chosen.ID, pbDir)
				}
			}
			if err := addInstalledModule(verDir, chosen.ID); err != nil {
				releaseGlobal()
				return "", nil, err
			}
			_ = os.Remove(tmpMod)
		}
	}

	// Acquire shared in-use lock on this version before releasing global lock.
	useLockPath := filepath.Join(versionsDir, "."+version+".use.lock")
	useFile, err := os.OpenFile(useLockPath, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		releaseGlobal()
		return "", nil, err
	}
	if err := syscall.Flock(int(useFile.Fd()), syscall.LOCK_SH); err != nil {
		_ = useFile.Close()
		releaseGlobal()
		return "", nil, err
	}

	touchLastUsed(verDir)
	pruneUnityVersions(versionsDir, maxVersions, version, logPath)
	releaseGlobal()

	releaseUse := func() {
		_ = syscall.Flock(int(useFile.Fd()), syscall.LOCK_UN)
		_ = useFile.Close()
	}
	return unityBin, releaseUse, nil
}

func requireUnityMaxVersions() (int, error) {
	raw, err := requireEnv("UNITY_MAX_VERSIONS")
	if err != nil {
		return 0, err
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 {
		return 0, fmt.Errorf("invalid UNITY_MAX_VERSIONS=%q (must be integer >= 1)", raw)
	}
	return n, nil
}
