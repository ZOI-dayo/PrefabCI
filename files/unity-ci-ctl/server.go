package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"golang.org/x/sync/singleflight"
)

var (
	tsRe          = regexp.MustCompile(`^\[(\d{2}:\d{2}:\d{2})\]\s?(.*)$`)
	beeRe         = regexp.MustCompile(`\[(\d+)/(\d+)\s+[^\]]+\]\s+(\S+)`)
	errorRe       = regexp.MustCompile(`(?i)(: error CS\d+|BuildFailedException|Aborting batchmode|FSBTool ERROR|##\[error\]|\[Error\]|Fatal Error!|Error building Player|Shader error|Assertion failed|Unhandled exception|^Exception:|^[A-Za-z0-9_.]+Exception:|exit code [1-9]\d*|Scripts have compiler errors)`)
	warnRe        = regexp.MustCompile(`(?i)(: warning CS\d+|warning UAC\d+|warning:|\[Warn\]|\[Warning\]|emcc: warning:)`)
	stackLineRe   = regexp.MustCompile(`^(?:\s+at\s+|\(Filename:|UnityEngine\.|UnityEditor\.|System\.|\[/home/|##utp:|\s*$)`)
	validRepoSeg  = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	validPlatRe   = regexp.MustCompile(`^[a-z0-9_-]+$`)

	allPlatforms = []string{"webgl", "linux64", "win64", "macos", "setup"}
)

type stepWeight struct {
	Platform string
	Label    string
	Weight   float64
}

var (
	releaseWeights = []stepWeight{
		{"setup", "Checkout / LFS", 0.03},
		{"webgl", "WebGL", 0.49},
		{"linux64", "Linux", 0.16},
		{"win64", "Windows", 0.16},
		{"macos", "macOS", 0.16},
	}
	prWeights = []stepWeight{
		{"setup", "Checkout / LFS", 0.05},
		{"webgl", "WebGL", 0.95},
	}
)

type issueCacheEntry struct {
	mtime  int64
	size   int64
	offset int64
	errs   int
	warns  int
}

type apiCacheEntry struct {
	ts   time.Time
	etag string
	data []byte
}

type statusCacheEntry struct {
	ts   time.Time
	data map[string]any
}

var (
	issueMu    sync.Mutex
	issueCache = map[string]issueCacheEntry{}

	apiMu     sync.Mutex
	apiCache  = map[string]apiCacheEntry{}
	apiFlight singleflight.Group

	statusMu     sync.Mutex
	statusCache  = map[string]statusCacheEntry{}
	statusFlight singleflight.Group

	progMu      sync.Mutex
	maxProgress = map[string]int{}

	apiHTTPClient = &http.Client{Timeout: 8 * time.Second}
)

type serveConfig struct {
	Port       string
	Provider   string
	APIURL     string
	PatFile    string
	DeployRoot string
	LogDir     string
}

var srvCfg serveConfig

func apiGet(path string) ([]byte, error) {
	return apiGetWithTTL(path, 2*time.Second)
}

func apiGetWithTTL(path string, ttl time.Duration) ([]byte, error) {
	apiMu.Lock()
	cached, hasCached := apiCache[path]
	if hasCached && time.Since(cached.ts) < ttl {
		data := cached.data
		apiMu.Unlock()
		return data, nil
	}
	prevETag := ""
	var prevData []byte
	if hasCached {
		prevETag = cached.etag
		prevData = cached.data
	}
	apiMu.Unlock()

	v, err, _ := apiFlight.Do(path, func() (any, error) {
		patBytes, err := os.ReadFile(srvCfg.PatFile)
		if err != nil {
			return nil, err
		}
		token := strings.TrimSpace(string(patBytes))
		api := strings.TrimRight(srvCfg.APIURL, "/")

		req, err := http.NewRequest("GET", api+path, nil)
		if err != nil {
			return nil, err
		}
		setProviderHeaders(req, srvCfg.Provider, token)
		if prevETag != "" {
			req.Header.Set("If-None-Match", prevETag)
		}

		resp, err := apiHTTPClient.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()

		if resp.StatusCode == http.StatusNotModified && len(prevData) > 0 {
			apiMu.Lock()
			apiCache[path] = apiCacheEntry{ts: time.Now(), etag: prevETag, data: prevData}
			apiMu.Unlock()
			return prevData, nil
		}

		body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		if err != nil {
			return nil, err
		}
		if resp.StatusCode >= 300 {
			return nil, fmt.Errorf("%s API %d", srvCfg.Provider, resp.StatusCode)
		}

		newETag := strings.TrimSpace(resp.Header.Get("ETag"))
		apiMu.Lock()
		if len(apiCache) >= 512 {
			for k, e := range apiCache {
				if time.Since(e.ts) > 5*time.Minute {
					delete(apiCache, k)
				}
			}
			if len(apiCache) >= 512 {
				apiCache = map[string]apiCacheEntry{}
			}
		}
		apiCache[path] = apiCacheEntry{ts: time.Now(), etag: newETag, data: body}
		apiMu.Unlock()
		return body, nil
	})
	if err != nil {
		return nil, err
	}
	return v.([]byte), nil
}

func safeRepo(repo string) string {
	parts := strings.Split(strings.Trim(repo, "/"), "/")
	if len(parts) != 2 {
		return ""
	}
	for _, p := range parts {
		if p == "" || p == "." || p == ".." || strings.Contains(p, "..") || !validRepoSeg.MatchString(p) {
			return ""
		}
	}
	return parts[0] + "/" + parts[1]
}

func escapeRepoPath(repo string) string {
	parts := strings.Split(repo, "/")
	if len(parts) != 2 {
		return repo
	}
	return url.PathEscape(parts[0]) + "/" + url.PathEscape(parts[1])
}

func isKnownRepo(repo string) bool {
	if repo == "" {
		return false
	}
	for _, r := range discoverRepos() {
		if r == repo {
			return true
		}
	}
	return false
}

func discoverRepos() []string {
	set := map[string]bool{}

	reposDir := filepath.Join(srvCfg.DeployRoot, "repos")
	if owners, err := os.ReadDir(reposDir); err == nil {
		for _, o := range owners {
			if o.IsDir() {
				if rs, err := os.ReadDir(filepath.Join(reposDir, o.Name())); err == nil {
					for _, r := range rs {
						if r.IsDir() {
							set[o.Name()+"/"+r.Name()] = true
						}
					}
				}
			}
		}
	}

	if owners, err := os.ReadDir(srvCfg.LogDir); err == nil {
		for _, o := range owners {
			if o.IsDir() {
				if rs, err := os.ReadDir(filepath.Join(srvCfg.LogDir, o.Name())); err == nil {
					for _, r := range rs {
						if r.IsDir() {
							set[o.Name()+"/"+r.Name()] = true
						}
					}
				}
			}
		}
	}

	var out []string
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func findLogFile(repo, runNum, plat string) string {
	repo = safeRepo(repo)
	if repo == "" {
		return ""
	}
	rn, err := strconv.Atoi(runNum)
	if err != nil || rn <= 0 || strconv.Itoa(rn) != runNum {
		return ""
	}
	plat = strings.ToLower(strings.TrimSpace(plat))
	if !validPlatRe.MatchString(plat) {
		return ""
	}
	logRoot := filepath.Clean(srvCfg.LogDir)
	p := filepath.Clean(filepath.Join(logRoot, repo, "run-"+runNum, plat+".log"))
	rel, err := filepath.Rel(logRoot, p)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return ""
	}
	if _, err := os.Stat(p); err == nil {
		return p
	}
	return ""
}

func availableLogs(repo string, runNum int) []string {
	logRoot := srvCfg.LogDir
	rdir := filepath.Join(logRoot, repo, fmt.Sprintf("run-%d", runNum))
	var found []string
	for _, plat := range allPlatforms {
		if _, err := os.Stat(filepath.Join(rdir, plat+".log")); err == nil {
			found = append(found, plat)
		}
	}
	return found
}

func classifyLevel(text string) string {
	if errorRe.MatchString(text) {
		return "error"
	}
	if warnRe.MatchString(text) {
		return "warn"
	}
	return "info"
}

type logMessage struct {
	ID      int      `json:"id"`
	TS      string   `json:"ts"`
	Level   string   `json:"level"`
	Text    string   `json:"text"`
	Details []string `json:"details"`
}

func parseMessages(text string, startID int) []logMessage {
	var msgs []logMessage
	var cur *logMessage
	id := startID

	sc := bufio.NewScanner(strings.NewReader(text))
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		raw := sc.Text()
		ts := ""
		body := raw
		if m := tsRe.FindStringSubmatch(raw); m != nil {
			ts, body = m[1], m[2]
		}
		if cur != nil && stackLineRe.MatchString(body) {
			if strings.TrimSpace(body) != "" {
				cur.Details = append(cur.Details, body)
				if cur.Level == "info" {
					if lvl := classifyLevel(body); lvl != "info" {
						cur.Level = lvl
					}
				}
			}
			continue
		}
		if strings.TrimSpace(body) == "" {
			continue
		}
		if cur != nil {
			msgs = append(msgs, *cur)
		}
		cur = &logMessage{
			ID:      id,
			TS:      ts,
			Level:   classifyLevel(body),
			Text:    body,
			Details: []string{},
		}
		id++
	}
	if cur != nil {
		msgs = append(msgs, *cur)
	}
	return msgs
}

func countLogIssues(logPath string) (int, int, int64) {
	st, err := os.Stat(logPath)
	if err != nil {
		return 0, 0, 0
	}
	mt := st.ModTime().UnixNano()
	sz := st.Size()

	var startOffset int64
	var errs, warns int

	issueMu.Lock()
	if c, ok := issueCache[logPath]; ok {
		if c.mtime == mt && c.size == sz {
			issueMu.Unlock()
			return c.errs, c.warns, sz
		}
		if sz >= c.offset && c.offset > 0 {
			startOffset = c.offset
			errs = c.errs
			warns = c.warns
		}
	}
	issueMu.Unlock()

	f, err := os.Open(logPath)
	if err != nil {
		return 0, 0, sz
	}
	defer f.Close()

	if startOffset > 0 {
		if _, err := f.Seek(startOffset, io.SeekStart); err != nil {
			startOffset = 0
			errs, warns = 0, 0
			_, _ = f.Seek(0, io.SeekStart)
		}
	}

	newOffset := startOffset
	reader := bufio.NewReaderSize(f, 64*1024)
	for {
		line, readErr := reader.ReadString('\n')
		if len(line) > 0 {
			if strings.HasSuffix(line, "\n") || readErr != io.EOF {
				newOffset += int64(len(line))
				trimmed := strings.TrimRight(line, "\r\n")
				body := trimmed
				if m := tsRe.FindStringSubmatch(trimmed); m != nil {
					body = m[2]
				}
				if errorRe.MatchString(body) {
					errs++
				} else if warnRe.MatchString(body) {
					warns++
				}
			}
		}
		if readErr != nil {
			break
		}
	}

	issueMu.Lock()
	if len(issueCache) >= 1024 {
		issueCache = map[string]issueCacheEntry{}
	}
	issueCache[logPath] = issueCacheEntry{mtime: mt, size: sz, offset: newOffset, errs: errs, warns: warns}
	issueMu.Unlock()
	return errs, warns, sz
}

func parseLogDurationSec(logPath string) float64 {
	st, err := os.Stat(logPath)
	if err != nil || st.Size() == 0 {
		return 0
	}
	f, err := os.Open(logPath)
	if err != nil {
		return 0
	}
	defer f.Close()

	headBuf := make([]byte, 2048)
	n, _ := f.Read(headBuf)
	head := string(headBuf[:n])

	tail := head
	if st.Size() > 4096 {
		_, _ = f.Seek(-4096, io.SeekEnd)
		tailBuf := make([]byte, 4096)
		m, _ := f.Read(tailBuf)
		tail = string(tailBuf[:m])
	}

	parseTS := func(line string) (int, bool) {
		m := tsRe.FindStringSubmatch(line)
		if m == nil {
			return 0, false
		}
		parts := strings.Split(m[1], ":")
		h, _ := strconv.Atoi(parts[0])
		mn, _ := strconv.Atoi(parts[1])
		s, _ := strconv.Atoi(parts[2])
		return h*3600 + mn*60 + s, true
	}

	var tStart, tEnd int
	var okS, okE bool
	for _, l := range strings.Split(head, "\n") {
		if tStart, okS = parseTS(l); okS {
			break
		}
	}
	tLines := strings.Split(tail, "\n")
	for i := len(tLines) - 1; i >= 0; i-- {
		if tEnd, okE = parseTS(tLines[i]); okE {
			break
		}
	}
	if okS && okE {
		diff := tEnd - tStart
		if diff < 0 {
			diff += 86400
		}
		if diff < 1 {
			diff = 1
		}
		return float64(diff)
	}
	return 0
}

func getRepoWeights(repo string, isPR bool) []stepWeight {
	if isPR {
		return prWeights
	}
	logRoot := srvCfg.LogDir
	rdir := filepath.Join(logRoot, repo)
	wFile := filepath.Join(rdir, "weights.json")

	if st, err := os.Stat(wFile); err == nil && time.Since(st.ModTime()) < 60*time.Second {
		if raw, err := os.ReadFile(wFile); err == nil {
			var saved map[string]float64
			if json.Unmarshal(raw, &saved) == nil && len(saved) == len(releaseWeights) {
				var out []stepWeight
				for _, w := range releaseWeights {
					val := w.Weight
					if v, ok := saved[w.Platform]; ok && v > 0 {
						val = v
					}
					out = append(out, stepWeight{w.Platform, w.Label, val})
				}
				return out
			}
		}
	}

	entries, err := os.ReadDir(rdir)
	if err != nil {
		return releaseWeights
	}
	type rd struct {
		name string
		num  int
	}
	var runDirs []rd
	for _, e := range entries {
		if e.IsDir() && strings.HasPrefix(e.Name(), "run-") {
			n, _ := strconv.Atoi(strings.TrimPrefix(e.Name(), "run-"))
			runDirs = append(runDirs, rd{e.Name(), n})
		}
	}
	sort.Slice(runDirs, func(i, j int) bool { return runDirs[i].num > runDirs[j].num })
	if len(runDirs) > 5 {
		runDirs = runDirs[:5]
	}

	totals := map[string][]float64{}
	for _, r := range runDirs {
		allExist := true
		for _, w := range releaseWeights {
			if _, err := os.Stat(filepath.Join(rdir, r.name, w.Platform+".log")); err != nil {
				allExist = false
				break
			}
		}
		if !allExist {
			continue
		}
		for _, w := range releaseWeights {
			if dur := parseLogDurationSec(filepath.Join(rdir, r.name, w.Platform+".log")); dur > 0 {
				totals[w.Platform] = append(totals[w.Platform], dur)
			}
		}
	}

	hasData := false
	for _, w := range releaseWeights {
		if len(totals[w.Platform]) > 0 {
			hasData = true
			break
		}
	}
	if !hasData {
		return releaseWeights
	}

	avgs := map[string]float64{}
	sum := 0.0
	for _, w := range releaseWeights {
		arr := totals[w.Platform]
		if len(arr) > 0 {
			s := 0.0
			for _, v := range arr {
				s += v
			}
			avgs[w.Platform] = s / float64(len(arr))
		} else {
			avgs[w.Platform] = w.Weight * 450.0
		}
		sum += avgs[w.Platform]
	}
	if sum <= 0 {
		return releaseWeights
	}

	norm := map[string]float64{}
	var out []stepWeight
	for _, w := range releaseWeights {
		v := float64(int((avgs[w.Platform]/sum)*10000+0.5)) / 10000.0
		norm[w.Platform] = v
		out = append(out, stepWeight{w.Platform, w.Label, v})
	}
	if b, err := json.MarshalIndent(norm, "", "  "); err == nil {
		if tf, terr := os.CreateTemp(rdir, "weights.json.tmp.*"); terr == nil {
			tmp := tf.Name()
			_, werr := tf.Write(b)
			cerr := tf.Close()
			if werr == nil && cerr == nil {
				_ = os.Chmod(tmp, 0o644)
				_ = os.Rename(tmp, wFile)
			} else {
				_ = os.Remove(tmp)
			}
		}
	}
	return out
}

func fileContainsBefore(f *os.File, limit int64, marker string) bool {
	if limit <= 0 {
		return false
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return false
	}
	r := io.LimitReader(f, limit)
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 32*1024), 1024*1024)
	for sc.Scan() {
		if strings.Contains(sc.Text(), marker) {
			return true
		}
	}
	return false
}

func readSubProgress(logPath string) (float64, string) {
	st, err := os.Stat(logPath)
	if err != nil {
		return 0.08, ""
	}
	f, err := os.Open(logPath)
	if err != nil {
		return 0.08, ""
	}
	defer f.Close()
	var tailStart int64
	if st.Size() > 49152 {
		tailStart = st.Size() - 49152
		_, _ = f.Seek(tailStart, io.SeekStart)
	}
	b, _ := io.ReadAll(f)
	tail := string(b)

	inBuildPlayer := strings.Contains(tail, "[CIBuild] Starting BuildPlayer")
	if !inBuildPlayer && tailStart > 0 {
		inBuildPlayer = fileContainsBefore(f, tailStart, "[CIBuild] Starting BuildPlayer")
	}
	if strings.Contains(tail, "[CIBuild] Build result: Succeeded") {
		return 0.98, "Packaging"
	}
	if matches := beeRe.FindAllStringSubmatch(tail, -1); len(matches) > 0 {
		last := matches[len(matches)-1]
		c, _ := strconv.Atoi(last[1])
		t, _ := strconv.Atoi(last[2])
		if t > 0 {
			r := float64(c) / float64(t)
			base := 0.25
			span := 0.30
			if inBuildPlayer {
				base = 0.45
				span = 0.50
			}
			return base + span*r, fmt.Sprintf("%d/%d %s", c, t, last[3])
		}
	}
	if inBuildPlayer {
		return 0.45, "BuildPlayer"
	}
	if strings.Contains(tail, "[CIBuild] Building Addressables") {
		return 0.35, "Addressables"
	}
	if strings.Contains(tail, "AssetDatabase: script compilation") {
		return 0.20, "Script Compilation"
	}
	if strings.Contains(tail, "Unity Editor version:") {
		return 0.10, "Initializing"
	}
	return 0.05, ""
}

func computeWeightedProgress(repo string, runNum int, isPR bool, active map[string]any) map[string]any {
	weights := getRepoWeights(repo, isPR)
	curPlat := "setup"
	if active != nil {
		if p, ok := active["platform"].(string); ok && p != "" {
			curPlat = p
		}
	}
	curIdx := 0
	for i, w := range weights {
		if w.Platform == curPlat {
			curIdx = i
			break
		}
	}

	subP := 0.08
	subLabel := ""
	if lp := findLogFile(repo, strconv.Itoa(runNum), curPlat); lp != "" {
		subP, subLabel = readSubProgress(lp)
	}

	completedW := 0.0
	for i := 0; i < curIdx; i++ {
		completedW += weights[i].Weight
	}
	pct := int((completedW+weights[curIdx].Weight*subP)*100 + 0.5)
	if pct < 2 {
		pct = 2
	}
	if pct > 99 {
		pct = 99
	}

	progKey := fmt.Sprintf("%s#%d", repo, runNum)
	progMu.Lock()
	if len(maxProgress) >= 1024 {
		maxProgress = map[string]int{}
	}
	if prev, ok := maxProgress[progKey]; ok && pct < prev {
		pct = prev
	} else {
		maxProgress[progKey] = pct
	}
	progMu.Unlock()

	var steps []map[string]string
	for i, w := range weights {
		st := "pending"
		if i < curIdx {
			st = "done"
		} else if i == curIdx {
			st = "active"
		}
		steps = append(steps, map[string]string{
			"platform": w.Platform,
			"label":    w.Label,
			"status":   st,
		})
	}

	return map[string]any{
		"percent":   pct,
		"step":      weights[curIdx].Label,
		"platform":  curPlat,
		"sub_label": subLabel,
		"steps":     steps,
	}
}

func readActiveState(repo string) map[string]any {
	logRoot := srvCfg.LogDir
	p := filepath.Join(logRoot, repo, "active.json")
	if raw, err := os.ReadFile(p); err == nil {
		var d map[string]any
		if json.Unmarshal(raw, &d) == nil {
			return d
		}
	}
	return nil
}

func readActiveStateForRun(repo string, runNum int) map[string]any {
	logRoot := srvCfg.LogDir
	p := filepath.Join(logRoot, repo, fmt.Sprintf("run-%d", runNum), "active.json")
	if raw, err := os.ReadFile(p); err == nil {
		var d map[string]any
		if json.Unmarshal(raw, &d) == nil {
			return d
		}
	}
	if a := readActiveState(repo); a != nil {
		if arn, ok := a["run_number"].(float64); ok && int(arn) == runNum {
			return a
		}
	}
	return nil
}

func loadMetaGlob(base, pattern string) []map[string]any {
	var out []map[string]any
	matches, _ := filepath.Glob(filepath.Join(base, pattern))
	for _, p := range matches {
		if raw, err := os.ReadFile(p); err == nil {
			var d map[string]any
			if json.Unmarshal(raw, &d) == nil {
				d["_dir"] = filepath.Base(filepath.Dir(p))
				out = append(out, d)
			}
		}
	}
	return out
}

func listRunArtifacts(repo string, runNum int) []dlFile {
	deployRoot := srvCfg.DeployRoot
	d := filepath.Join(deployRoot, "repos", repo, "artifacts", fmt.Sprintf("run-%d", runNum))
	if raw, err := os.ReadFile(filepath.Join(d, "meta.json")); err == nil {
		var m dlMeta
		if json.Unmarshal(raw, &m) == nil && len(m.Files) > 0 {
			return m.Files
		}
	}
	return []dlFile{}
}

func normalizeGitHubStatus(status, conclusion string) string {
	switch status {
	case "completed":
		switch conclusion {
		case "success", "neutral", "skipped":
			return "success"
		case "cancelled":
			return "cancelled"
		default:
			return "failure"
		}
	case "in_progress":
		return "running"
	case "waiting":
		return "waiting"
	default:
		return "queued"
	}
}

func fetchGiteaRuns(repo string) ([]map[string]any, error) {
	body, err := apiGet(fmt.Sprintf("/repos/%s/actions/tasks?limit=30", escapeRepoPath(repo)))
	if err != nil {
		return nil, err
	}
	var tasks struct {
		Runs []struct {
			ID         int64  `json:"id"`
			Name       string `json:"name"`
			HeadBranch string `json:"head_branch"`
			HeadSHA    string `json:"head_sha"`
			RunNumber  int    `json:"run_number"`
			Event      string `json:"event"`
			Title      string `json:"display_title"`
			Status     string `json:"status"`
			WorkflowID string `json:"workflow_id"`
			URL        string `json:"url"`
			CreatedAt  string `json:"created_at"`
			UpdatedAt  string `json:"updated_at"`
			StartedAt  string `json:"run_started_at"`
		} `json:"workflow_runs"`
	}
	if err := json.Unmarshal(body, &tasks); err != nil {
		return nil, err
	}

	grouped := map[string]map[string]any{}
	for _, r := range tasks.Runs {
		rn := r.RunNumber
		if rn == 0 {
			continue
		}
		key := fmt.Sprintf("%s#%d", r.WorkflowID, rn)
		if _, ok := grouped[key]; !ok {
			sha := r.HeadSHA
			if len(sha) > 7 {
				sha = sha[:7]
			}
			st := r.StartedAt
			if st == "" {
				st = r.CreatedAt
			}
			grouped[key] = map[string]any{
				"run_number": rn,
				"id":         r.ID,
				"workflow":   r.WorkflowID,
				"event":      r.Event,
				"branch":     r.HeadBranch,
				"sha":        sha,
				"title":      r.Title,
				"url":        r.URL,
				"status":     r.Status,
				"started_at": st,
				"updated_at": r.UpdatedAt,
				"jobs":       []map[string]any{},
			}
		}
		g := grouped[key]
		jobs := g["jobs"].([]map[string]any)
		jobs = append(jobs, map[string]any{"name": r.Name, "status": r.Status})
		g["jobs"] = jobs

		hasRun, hasFail := false, false
		for _, j := range jobs {
			js := j["status"].(string)
			if js == "running" || js == "waiting" || js == "queued" {
				hasRun = true
			} else if js == "failure" || js == "cancelled" {
				hasFail = true
			}
		}
		if hasRun {
			g["status"] = "running"
		} else if hasFail {
			g["status"] = "failure"
		} else {
			g["status"] = "success"
		}
	}

	var runs []map[string]any
	for _, g := range grouped {
		runs = append(runs, g)
	}
	return runs, nil
}

func fetchGitHubRuns(repo string) ([]map[string]any, error) {
	escRepo := escapeRepoPath(repo)
	body, err := apiGet(fmt.Sprintf("/repos/%s/actions/runs?per_page=15", escRepo))
	if err != nil {
		return nil, err
	}
	var resp struct {
		Runs []struct {
			ID         int64  `json:"id"`
			Name       string `json:"name"`
			HeadBranch string `json:"head_branch"`
			HeadSHA    string `json:"head_sha"`
			RunNumber  int    `json:"run_number"`
			Event      string `json:"event"`
			Title      string `json:"display_title"`
			Status     string `json:"status"`
			Conclusion string `json:"conclusion"`
			Path       string `json:"path"`
			HTMLURL    string `json:"html_url"`
			CreatedAt  string `json:"created_at"`
			UpdatedAt  string `json:"updated_at"`
			StartedAt  string `json:"run_started_at"`
		} `json:"workflow_runs"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, err
	}

	var runs []map[string]any
	for idx, r := range resp.Runs {
		if r.RunNumber == 0 {
			continue
		}
		sha := r.HeadSHA
		if len(sha) > 7 {
			sha = sha[:7]
		}
		st := r.StartedAt
		if st == "" {
			st = r.CreatedAt
		}
		wf := r.Name
		if r.Path != "" {
			wf = filepath.Base(r.Path)
		}
		normStatus := normalizeGitHubStatus(r.Status, r.Conclusion)
		jobs := []map[string]any{{"name": r.Name, "status": normStatus}}

		if r.Status != "completed" || idx < 5 {
			jobTTL := 2 * time.Second
			if r.Status == "completed" {
				jobTTL = 10 * time.Minute
			}
			if jb, jerr := apiGetWithTTL(fmt.Sprintf("/repos/%s/actions/runs/%d/jobs?per_page=50", escRepo, r.ID), jobTTL); jerr == nil {
				var jr struct {
					Jobs []struct {
						Name       string `json:"name"`
						Status     string `json:"status"`
						Conclusion string `json:"conclusion"`
					} `json:"jobs"`
				}
				if json.Unmarshal(jb, &jr) == nil && len(jr.Jobs) > 0 {
					jobs = make([]map[string]any, 0, len(jr.Jobs))
					for _, j := range jr.Jobs {
						jobs = append(jobs, map[string]any{
							"name":   j.Name,
							"status": normalizeGitHubStatus(j.Status, j.Conclusion),
						})
					}
				}
			}
		}

		runs = append(runs, map[string]any{
			"run_number": r.RunNumber,
			"id":         r.ID,
			"workflow":   wf,
			"event":      r.Event,
			"branch":     r.HeadBranch,
			"sha":        sha,
			"title":      r.Title,
			"url":        r.HTMLURL,
			"status":     normStatus,
			"started_at": st,
			"updated_at": r.UpdatedAt,
			"jobs":       jobs,
		})
	}
	return runs, nil
}

func buildRepoStatus(repo string) (map[string]any, error) {
	key := "repo:" + repo
	statusMu.Lock()
	if c, ok := statusCache[key]; ok && time.Since(c.ts) < 1*time.Second {
		statusMu.Unlock()
		return c.data, nil
	}
	statusMu.Unlock()

	v, err, _ := statusFlight.Do(key, func() (any, error) {
		res, err := buildRepoStatusUncached(repo)
		if err != nil {
			return nil, err
		}
		statusMu.Lock()
		if len(statusCache) >= 128 {
			statusCache = map[string]statusCacheEntry{}
		}
		statusCache[key] = statusCacheEntry{ts: time.Now(), data: res}
		statusMu.Unlock()
		return res, nil
	})
	if err != nil {
		return nil, err
	}
	return v.(map[string]any), nil
}

func buildRepoStatusUncached(repo string) (map[string]any, error) {
	var runs []map[string]any
	var err error
	if srvCfg.Provider == "github" {
		runs, err = fetchGitHubRuns(repo)
	} else {
		runs, err = fetchGiteaRuns(repo)
	}
	if err != nil {
		return nil, err
	}
	sort.Slice(runs, func(i, j int) bool {
		sa, _ := runs[i]["started_at"].(string)
		sb, _ := runs[j]["started_at"].(string)
		if sa != sb {
			return sa > sb
		}
		ia, _ := runs[i]["id"].(int64)
		ib, _ := runs[j]["id"].(int64)
		return ia > ib
	})
	if len(runs) > 15 {
		runs = runs[:15]
	}

	active := readActiveState(repo)
	for _, r := range runs {
		rn := r["run_number"].(int)
		logs := availableLogs(repo, rn)
		r["logs"] = logs
		r["has_log"] = len(logs) > 0
		totErr, totWarn := 0, 0
		stats := map[string]any{}
		for _, plat := range logs {
			if lp := findLogFile(repo, strconv.Itoa(rn), plat); lp != "" {
				e, w, sz := countLogIssues(lp)
				totErr += e
				totWarn += w
				stats[plat] = map[string]any{"errors": e, "warnings": w, "bytes": sz}
			}
		}
		r["error_count"] = totErr
		r["warning_count"] = totWarn
		r["log_stats"] = stats
		r["artifacts"] = listRunArtifacts(repo, rn)

		if r["status"] == "running" {
			actForRun := readActiveStateForRun(repo, rn)
			r["progress"] = computeWeightedProgress(repo, rn, r["event"] == "pull_request", actForRun)
		}
	}

	deployRoot := srvCfg.DeployRoot
	baseMeta := filepath.Join(deployRoot, "repos", repo)

	rawWebGL := loadMetaGlob(baseMeta, "*/meta.json")
	var mainW, prW []map[string]any
	for _, x := range rawWebGL {
		d := x["_dir"].(string)
		if d == "downloads" || d == "artifacts" || d == "repos" {
			continue
		}
		if x["kind"] == "pr" {
			prW = append(prW, x)
		} else {
			mainW = append(mainW, x)
		}
	}
	sort.Slice(prW, func(i, j int) bool {
		a, _ := prW[i]["pr_number"].(float64)
		b, _ := prW[j]["pr_number"].(float64)
		return a > b
	})
	webglPreviews := append(mainW, prW...)
	if webglPreviews == nil {
		webglPreviews = []map[string]any{}
	}

	dls := loadMetaGlob(baseMeta, "downloads/*/meta.json")
	sort.Slice(dls, func(i, j int) bool {
		a, _ := dls[i]["updated_at"].(string)
		b, _ := dls[j]["updated_at"].(string)
		return a > b
	})
	if dls == nil {
		dls = []map[string]any{}
	}

	return map[string]any{
		"provider":       srvCfg.Provider,
		"repo":           repo,
		"repos":          discoverRepos(),
		"active":         active,
		"runs":           runs,
		"webgl_previews": webglPreviews,
		"downloads":      dls,
	}, nil
}

func buildOverview() map[string]any {
	const key = "overview"
	statusMu.Lock()
	if c, ok := statusCache[key]; ok && time.Since(c.ts) < 1*time.Second {
		statusMu.Unlock()
		return c.data
	}
	statusMu.Unlock()

	v, _, _ := statusFlight.Do(key, func() (any, error) {
		res := buildOverviewUncached()
		statusMu.Lock()
		statusCache[key] = statusCacheEntry{ts: time.Now(), data: res}
		statusMu.Unlock()
		return res, nil
	})
	return v.(map[string]any)
}

func buildOverviewUncached() map[string]any {
	repos := discoverRepos()
	summaries := []map[string]any{}
	activeBuilds := []map[string]any{}
	for _, repo := range repos {
		st, err := buildRepoStatus(repo)
		if err != nil {
			summaries = append(summaries, map[string]any{"repo": repo, "error": err.Error()})
			continue
		}
		runs := st["runs"].([]map[string]any)
		var latest map[string]any
		if len(runs) > 0 {
			latest = runs[0]
		}
		for _, r := range runs {
			if r["status"] == "running" {
				cp := map[string]any{"repo": repo}
				for k, v := range r {
					cp[k] = v
				}
				activeBuilds = append(activeBuilds, cp)
			}
		}
		wList := st["webgl_previews"].([]map[string]any)
		dList := st["downloads"].([]map[string]any)
		var mainW map[string]any
		for _, w := range wList {
			if w["kind"] != "pr" {
				mainW = w
				break
			}
		}
		summaries = append(summaries, map[string]any{
			"repo":           repo,
			"latest":         latest,
			"webgl_count":    len(wList),
			"download_count": len(dList),
			"main_webgl":     mainW,
		})
	}
	return map[string]any{"provider": srvCfg.Provider, "repos": summaries, "active_builds": activeBuilds}
}

func getLogsPayload(repo, runNum, plat, levelFilter, query string, offset int64) map[string]any {
	lp := findLogFile(repo, runNum, plat)
	if lp == "" {
		return nil
	}
	st, err := os.Stat(lp)
	if err != nil {
		return nil
	}
	size := st.Size()

	if levelFilter == "error" || levelFilter == "warn" || query != "" {
		f, err := os.Open(lp)
		if err != nil {
			return nil
		}
		defer f.Close()
		qLow := strings.ToLower(query)
		const maxRing = 500
		ring := make([]logMessage, maxRing)
		ringIdx := 0
		total := 0
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
		var cur *logMessage
		id := 0
		flushCur := func() {
			if cur == nil {
				return
			}
			keep := true
			if levelFilter == "error" && cur.Level != "error" {
				keep = false
			} else if levelFilter == "warn" && cur.Level != "error" && cur.Level != "warn" {
				keep = false
			}
			if keep && qLow != "" {
				hay := strings.ToLower(cur.Text + "\n" + strings.Join(cur.Details, "\n"))
				if !strings.Contains(hay, qLow) {
					keep = false
				}
			}
			if keep {
				ring[ringIdx] = *cur
				ringIdx = (ringIdx + 1) % maxRing
				total++
			}
			cur = nil
		}
		for sc.Scan() {
			raw := sc.Text()
			ts := ""
			body := raw
			if m := tsRe.FindStringSubmatch(raw); m != nil {
				ts, body = m[1], m[2]
			}
			if cur != nil && stackLineRe.MatchString(body) {
				if strings.TrimSpace(body) != "" {
					cur.Details = append(cur.Details, body)
					if cur.Level == "info" {
						if lvl := classifyLevel(body); lvl != "info" {
							cur.Level = lvl
						}
					}
				}
				continue
			}
			if strings.TrimSpace(body) == "" {
				continue
			}
			flushCur()
			cur = &logMessage{
				ID:      id,
				TS:      ts,
				Level:   classifyLevel(body),
				Text:    body,
				Details: []string{},
			}
			id++
		}
		flushCur()
		trunc := total > maxRing
		var filtered []logMessage
		if total == 0 {
			filtered = []logMessage{}
		} else if !trunc {
			filtered = make([]logMessage, total)
			copy(filtered, ring[:total])
		} else {
			filtered = make([]logMessage, maxRing)
			copy(filtered, ring[ringIdx:])
			copy(filtered[maxRing-ringIdx:], ring[:ringIdx])
		}
		return map[string]any{
			"repo":          repo,
			"run_number":    runNum,
			"platform":      plat,
			"total_bytes":   size,
			"next_offset":   size,
			"total_matches": total,
			"truncated":     trunc,
			"messages":      filtered,
		}
	}

	alignStart := false
	if offset < 0 || offset > size {
		offset = size - 65536
		if offset < 0 {
			offset = 0
		}
		alignStart = offset > 0
	}
	if offset == 0 && size > 131072 {
		offset = size - 131072
		alignStart = true
	}

	f, err := os.Open(lp)
	if err != nil {
		return nil
	}
	defer f.Close()
	_, _ = f.Seek(offset, io.SeekStart)
	buf := make([]byte, 262144)
	n, _ := f.Read(buf)
	chunk := buf[:n]

	// Align start to newline boundary only when we rewound into the middle of the file.
	if alignStart && len(chunk) > 0 {
		if nl := strings.IndexByte(string(chunk), '\n'); nl >= 0 {
			offset += int64(nl + 1)
			chunk = chunk[nl+1:]
		}
	}
	// Trim trailing partial line so incremental appends don't split a line/UTF-8 rune.
	if len(chunk) > 0 && offset+int64(len(chunk)) < size {
		if lastNL := strings.LastIndexByte(string(chunk), '\n'); lastNL >= 0 {
			chunk = chunk[:lastNL+1]
		}
	}

	newOff := offset + int64(len(chunk))
	msgs := parseMessages(string(chunk), int(offset))
	if msgs == nil {
		msgs = []logMessage{}
	}
	return map[string]any{
		"repo":          repo,
		"run_number":    runNum,
		"platform":      plat,
		"offset":        offset,
		"next_offset":   newOff,
		"total_bytes":   size,
		"total_matches": len(msgs),
		"truncated":     false,
		"messages":      msgs,
	}
}

func handleWS(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer conn.CloseNow()
	conn.SetReadLimit(64 * 1024)

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	var sendMu sync.Mutex
	sendJSON := func(obj any) error {
		sendMu.Lock()
		defer sendMu.Unlock()
		wctx, wcancel := context.WithTimeout(ctx, 5*time.Second)
		defer wcancel()
		return wsjson.Write(wctx, conn, obj)
	}

	var stateMu sync.Mutex
	var subGen uint64
	view := "overview"
	repo := ""
	run := ""
	plat := ""
	level := "all"
	query := ""
	var offset int64 = -1

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer cancel()
		pingTicker := time.NewTicker(30 * time.Second)
		defer pingTicker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-pingTicker.C:
				pctx, pcancel := context.WithTimeout(ctx, 5*time.Second)
				err := conn.Ping(pctx)
				pcancel()
				if err != nil {
					return
				}
			}
		}
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		defer cancel()
		lastSnap := ""
		var lastGen uint64
		ticker := time.NewTicker(1500 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}

			stateMu.Lock()
			gen, v, rp, rn, pl, lv, q, off := subGen, view, repo, run, plat, level, query, offset
			stateMu.Unlock()

			if gen != lastGen {
				lastSnap = ""
				lastGen = gen
			}

			if v == "overview" {
				ov := buildOverview()
				b, _ := json.Marshal(ov)
				snap := string(b)
				if snap != lastSnap {
					lastSnap = snap
					if sendJSON(map[string]any{"type": "overview", "data": ov}) != nil {
						return
					}
				}
			} else if rp != "" {
				if st, err := buildRepoStatus(rp); err == nil {
					b, _ := json.Marshal(st)
					snap := string(b)
					if snap != lastSnap {
						lastSnap = snap
						if sendJSON(map[string]any{"type": "status", "data": st}) != nil {
							return
						}
					}
				}
				if v == "detail" && rn != "" && pl != "" && lv == "all" && q == "" && off >= 0 {
					if lp := findLogFile(rp, rn, pl); lp != "" {
						if fi, err := os.Stat(lp); err == nil && fi.Size() > off {
							if payload := getLogsPayload(rp, rn, pl, "all", "", off); payload != nil {
								msgs := payload["messages"].([]logMessage)
								if len(msgs) > 0 {
									stateMu.Lock()
									if subGen != gen {
										stateMu.Unlock()
										continue
									}
									offset = payload["next_offset"].(int64)
									stateMu.Unlock()
									if sendJSON(map[string]any{"type": "log_append", "data": payload}) != nil {
										return
									}
								}
							}
						}
					}
				}
			}
		}
	}()

	for {
		var msg struct {
			Type     string `json:"type"`
			View     string `json:"view"`
			Repo     string `json:"repo"`
			Run      string `json:"run"`
			Platform string `json:"platform"`
			Level    string `json:"level"`
			Q        string `json:"q"`
		}
		if err := wsjson.Read(ctx, conn, &msg); err != nil {
			break
		}
		if msg.Type != "subscribe" {
			continue
		}

		rp := safeRepo(msg.Repo)
		if msg.Repo != "" && (rp == "" || !isKnownRepo(rp)) {
			_ = sendJSON(map[string]any{"type": "error", "error": "repository not found in CI portal"})
			continue
		}
		pl := strings.ToLower(strings.TrimSpace(msg.Platform))
		if pl != "" && !validPlatRe.MatchString(pl) {
			pl = ""
		}
		v := msg.View
		if v != "repo" && v != "detail" {
			v = "overview"
		}
		if v != "overview" && rp == "" {
			v = "overview"
		}
		lv := msg.Level
		if lv != "error" && lv != "warn" {
			lv = "all"
		}

		stateMu.Lock()
		subGen++
		curGen := subGen
		view = v
		repo = rp
		run = msg.Run
		plat = pl
		level = lv
		query = msg.Q
		offset = -1
		rn, q := run, query
		stateMu.Unlock()

		if v == "overview" {
			_ = sendJSON(map[string]any{"type": "overview", "data": buildOverview()})
		} else {
			if st, err := buildRepoStatus(rp); err == nil {
				_ = sendJSON(map[string]any{"type": "status", "data": st})
			} else {
				_ = sendJSON(map[string]any{"type": "error", "error": "failed to load repository status"})
			}
			if v == "detail" && rn != "" && pl != "" {
				if lp := getLogsPayload(rp, rn, pl, lv, q, 0); lp != nil {
					stateMu.Lock()
					if subGen == curGen {
						offset = lp["next_offset"].(int64)
					}
					stateMu.Unlock()
					_ = sendJSON(map[string]any{"type": "log_snapshot", "data": lp})
				}
			}
		}
	}
	cancel()
	wg.Wait()
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	b, _ := json.Marshal(v)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_, _ = w.Write(b)
}

func writeEmbeddedDist(deployRoot string) error {
	_ = os.RemoveAll(filepath.Join(deployRoot, "assets"))
	return fs.WalkDir(embeddedDist, "dist", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel := strings.TrimPrefix(p, "dist")
		rel = strings.TrimPrefix(rel, "/")
		if rel == "" {
			return nil
		}
		target := filepath.Join(deployRoot, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		data, err := embeddedDist.ReadFile(p)
		if err != nil {
			return err
		}
		_ = os.MkdirAll(filepath.Dir(target), 0o755)
		tmp := fmt.Sprintf("%s.tmp.%d", target, os.Getpid())
		if err := os.WriteFile(tmp, data, 0o644); err != nil {
			return err
		}
		return os.Rename(tmp, target)
	})
}

func cmdServe(ctx context.Context) error {
	var err error
	if srvCfg.Port, err = requireEnv("CI_STATUS_PORT"); err != nil {
		return err
	}
	if srvCfg.Provider, err = requireEnv("CI_PROVIDER"); err != nil {
		return err
	}
	srvCfg.Provider = strings.ToLower(srvCfg.Provider)
	if srvCfg.Provider != "gitea" && srvCfg.Provider != "github" {
		return fmt.Errorf("invalid CI_PROVIDER=%q (must be 'gitea' or 'github')", srvCfg.Provider)
	}
	if srvCfg.APIURL, err = requireEnv("CI_API_URL"); err != nil {
		return err
	}
	if srvCfg.PatFile, err = requireEnv("CI_PAT_FILE"); err != nil {
		return err
	}
	if srvCfg.DeployRoot, err = requireEnv("UNITY_DEPLOY_ROOT"); err != nil {
		return err
	}
	if srvCfg.LogDir, err = requireEnv("CI_LOG_DIR"); err != nil {
		return err
	}
	_ = os.MkdirAll(srvCfg.DeployRoot, 0o755)
	_ = os.MkdirAll(srvCfg.LogDir, 0o775)

	if err := writeEmbeddedDist(srvCfg.DeployRoot); err != nil {
		return fmt.Errorf("write embedded dist: %w", err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/ws", handleWS)
	mux.HandleFunc("GET /api/health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]bool{"ok": true})
	})
	mux.HandleFunc("GET /api/repos", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, buildOverview())
	})
	mux.HandleFunc("GET /api/status", func(w http.ResponseWriter, r *http.Request) {
		rp := safeRepo(r.URL.Query().Get("repo"))
		if rp == "" {
			writeJSON(w, 400, map[string]string{"error": "missing or invalid repo query parameter"})
			return
		}
		if !isKnownRepo(rp) {
			writeJSON(w, 404, map[string]string{"error": "repository not found in CI portal"})
			return
		}
		st, err := buildRepoStatus(rp)
		if err != nil {
			fmt.Fprintf(os.Stderr, "[server] status error for %s: %v\n", rp, err)
			writeJSON(w, 502, map[string]string{"error": "failed to query CI provider"})
			return
		}
		writeJSON(w, 200, st)
	})
	mux.HandleFunc("GET /api/logs/", func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/logs/"), "/"), "/")
		if len(parts) != 4 {
			writeJSON(w, 400, map[string]string{"error": "expected /api/logs/<owner>/<repo>/<run>/<platform>"})
			return
		}
		rp := safeRepo(parts[0] + "/" + parts[1])
		plat := strings.ToLower(parts[3])
		if rp == "" || plat == "" || strings.Contains(plat, "..") || strings.ContainsAny(plat, "/\\") {
			writeJSON(w, 400, map[string]string{"error": "invalid repo or platform"})
			return
		}
		var off int64
		if rawOff := strings.TrimSpace(r.URL.Query().Get("offset")); rawOff != "" {
			parsedOff, perr := strconv.ParseInt(rawOff, 10, 64)
			if perr != nil || parsedOff < 0 {
				writeJSON(w, 400, map[string]string{"error": "invalid offset query parameter"})
				return
			}
			off = parsedOff
		}
		lvl := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("level")))
		if lvl == "" {
			lvl = "all"
		}
		if lvl != "all" && lvl != "error" && lvl != "warn" {
			writeJSON(w, 400, map[string]string{"error": "invalid level query parameter"})
			return
		}
		pl := getLogsPayload(rp, parts[2], plat, lvl, strings.TrimSpace(r.URL.Query().Get("q")), off)
		if pl == nil {
			writeJSON(w, 404, map[string]string{"error": "log not found"})
			return
		}
		writeJSON(w, 200, pl)
	})

	addr := "127.0.0.1:" + srvCfg.Port
	srv := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}
	go func() {
		<-ctx.Done()
		sctx, scancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer scancel()
		_ = srv.Shutdown(sctx)
	}()

	fmt.Println("unity-ci-ctl serving on", addr)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
