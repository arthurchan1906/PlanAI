package store

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"
)

const workBaselineName = "current-work.baseline.json"
const maxWorkSourceBytes = 2 << 20
const maxWorkTotalBytes = 4 << 20
const maxWorkSources = 16
const maxBaselineBytes = 32 << 10

type workLocation struct {
	root    string
	runtime string
}

// Resolve the source tree independently of an external runtime directory.
func workLocationFor(projectDir string) (workLocation, error) {
	origin, err := filepath.Abs(projectDir)
	if err != nil {
		return workLocation{}, err
	}
	root := origin
	for dir := origin; ; dir = filepath.Dir(dir) {
		_, gitErr := os.Stat(filepath.Join(dir, ".git"))
		info, pmaiErr := os.Stat(filepath.Join(dir, ".pmai"))
		if gitErr == nil || (pmaiErr == nil && info.IsDir()) {
			root = dir
			break
		}
		if filepath.Dir(dir) == dir {
			break
		}
	}
	runtimeDir := filepath.Join(root, ".pmai")
	for _, name := range []string{"PMAI_HOME", "PLANAI_HOME", "PROJECT_OS_HOME"} {
		if value := os.Getenv(name); value != "" {
			if !filepath.IsAbs(value) {
				value = filepath.Join(root, value)
			}
			runtimeDir = filepath.Clean(value)
			break
		}
	}
	return workLocation{root: root, runtime: runtimeDir}, nil
}

type WorkSourceIssue struct {
	Path   string `json:"path"`
	Status string `json:"status"`
}

func (issue WorkSourceIssue) description() string {
	switch issue.Status {
	case "changed":
		return "内容与上次确认不同"
	case "missing":
		return "文件缺失"
	case "too_large":
		return "超过 2 MiB 核验上限"
	case "budget_exceeded":
		return "超出工作卡 4 MiB 来源总读取预算"
	case "too_many_sources":
		return "来源文件超过 16 份，请保留直接影响当前动作的文件"
	case "invalid_path":
		return "需要项目内普通文件的相对路径"
	case "unconfirmed":
		return "尚未建立此来源的基线"
	case "card_changed":
		return "卡片安排或来源列表与上次确认不同"
	case "invalid_baseline":
		return "基线记录无法读取或格式不受支持"
	default:
		return "无法核验文件"
	}
}

type WorkBaseline struct {
	Version     int               `json:"version"`
	CardSHA256  string            `json:"card_sha256"`
	ConfirmedAt string            `json:"confirmed_at"`
	Files       map[string]string `json:"files"`
	Reason      string            `json:"reason,omitempty"`
	Warning     string            `json:"warning,omitempty"`
}

func sourcePath(path string) string {
	return strings.ReplaceAll(strings.TrimSpace(path), "\\", "/")
}

func validWorkSource(path string) bool {
	return fs.ValidPath(path) && path != "." && !strings.Contains(path, ":")
}

func (w CurrentWork) projectSourceFile() string {
	if path := sourcePath(w.SourcePath); path != "" {
		return path
	}
	// Old cards use either PROJECT_STATE.md or PROJECT_STATE.md:42,57.
	// Free-form labels and paths with spaces use the explicit source_path field.
	path, lines, hasLines := strings.Cut(sourcePath(w.Source), ":")
	if !validWorkSource(path) || filepath.Ext(path) == "" || strings.IndexFunc(path, unicode.IsSpace) != -1 {
		return ""
	}
	if hasLines && (lines == "" || strings.Trim(lines, "0123456789,-") != "" || strings.IndexAny(lines, "0123456789") == -1) {
		return ""
	}
	return path
}

const missingProjectSource = "未指定可识别的项目状态文件。请在工作卡填写 source_path 后重新确认。"

func (w CurrentWork) sourceFiles() []string {
	var files []string
	seen := make(map[string]bool)
	add := func(path string) {
		path = sourcePath(path)
		if path != "" && !seen[path] {
			files = append(files, path)
			seen[path] = true
		}
	}
	add(w.projectSourceFile())
	if w.Next != nil {
		for _, evidence := range w.Next.Evidence {
			add(evidence.Path)
		}
	}
	return files
}

func (w CurrentWork) cardSHA256() string {
	// The baseline owns the actual verification time.
	w.ConfirmedAt = ""
	data, _ := json.Marshal(w)
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

func workSourceHash(root *os.Root, path string, remaining *int64) (string, string) {
	if !validWorkSource(path) {
		return "", "invalid_path"
	}
	if root == nil {
		return "", "unreadable"
	}
	name := filepath.FromSlash(path)
	info, err := root.Stat(name)
	if errors.Is(err, os.ErrNotExist) {
		return "", "missing"
	}
	if err != nil {
		return "", "unreadable"
	}
	if !info.Mode().IsRegular() {
		return "", "invalid_path"
	}
	if info.Size() > maxWorkSourceBytes {
		return "", "too_large"
	}
	if info.Size() > *remaining {
		return "", "budget_exceeded"
	}
	f, err := root.Open(name)
	if errors.Is(err, os.ErrNotExist) {
		return "", "missing"
	}
	if err != nil {
		return "", "unreadable"
	}
	defer f.Close()
	hash := sha256.New()
	n, err := io.Copy(hash, io.LimitReader(f, min(maxWorkSourceBytes, *remaining)))
	*remaining -= n
	if err != nil {
		return "", "unreadable"
	}
	after, err := root.Stat(name)
	if err != nil || !os.SameFile(info, after) || n != info.Size() || after.Size() != info.Size() || !info.ModTime().Equal(after.ModTime()) {
		return "", "unreadable"
	}
	return hex.EncodeToString(hash.Sum(nil)), ""
}

func readWorkBaseline(runtimeDir string) (WorkBaseline, error) {
	var baseline WorkBaseline
	f, err := os.Open(filepath.Join(runtimeDir, workBaselineName))
	if err != nil {
		return baseline, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxBaselineBytes+1))
	if err != nil {
		return baseline, err
	}
	if len(data) > maxBaselineBytes {
		return baseline, errors.New("current-work baseline is too large")
	}
	if err := json.Unmarshal(data, &baseline); err != nil {
		return baseline, err
	}
	if _, err := time.Parse(time.RFC3339, baseline.ConfirmedAt); err != nil || baseline.Version != 1 ||
		len(baseline.CardSHA256) != sha256.Size*2 || len(baseline.Files) == 0 {
		return baseline, errors.New("invalid current-work baseline")
	}
	return baseline, nil
}

func (w *CurrentWork) checkSources(location workLocation) {
	baseline, err := readWorkBaseline(location.runtime)
	if errors.Is(err, os.ErrNotExist) {
		if path := sourcePath(w.SourcePath); path != "" {
			w.SourceReview = []WorkSourceIssue{{Path: path, Status: "unconfirmed"}}
		}
		return
	}
	if err != nil {
		w.SourceReview = []WorkSourceIssue{{Path: workBaselineName, Status: "invalid_baseline"}}
		return
	}
	w.verifiedSources = true
	w.ConfirmedAt = baseline.ConfirmedAt
	paths := w.sourceFiles()
	if len(paths) > maxWorkSources {
		w.SourceReview = []WorkSourceIssue{{Path: "current-work.json", Status: "too_many_sources"}}
		return
	}
	if w.cardSHA256() != baseline.CardSHA256 {
		w.SourceReview = append(w.SourceReview, WorkSourceIssue{Path: "current-work.json", Status: "card_changed"})
	}
	root, err := os.OpenRoot(location.root)
	if err == nil {
		defer root.Close()
	}
	remaining := int64(maxWorkTotalBytes)
	for _, path := range paths {
		hash, status := workSourceHash(root, path, &remaining)
		if status == "" {
			switch expected := baseline.Files[path]; {
			case expected == "":
				status = "unconfirmed"
			case expected != hash:
				status = "changed"
			}
		}
		if status != "" {
			w.SourceReview = append(w.SourceReview, WorkSourceIssue{Path: path, Status: status})
		}
	}
}

// ConfirmCurrentWork records an explicitly checked card and its current sources.
// It replaces the baseline only after all project files have been read.
func ConfirmCurrentWork(projectDir, reason string) (WorkBaseline, error) {
	var baseline WorkBaseline
	location, err := workLocationFor(projectDir)
	if err != nil {
		return baseline, err
	}
	work, err := readWorkFile(location.runtime)
	if err != nil {
		return baseline, err
	}
	if work == nil {
		return baseline, errors.New("找不到 current-work.json")
	}
	paths := work.sourceFiles()
	if len(paths) == 0 {
		return baseline, errors.New("请填写 source_path 或证据条目的 path")
	}
	if len(paths) > maxWorkSources {
		return baseline, errors.New((WorkSourceIssue{Status: "too_many_sources"}).description())
	}
	root, err := os.OpenRoot(location.root)
	if err != nil {
		return baseline, err
	}
	defer root.Close()
	baseline = WorkBaseline{Version: 1, CardSHA256: work.cardSHA256(), Files: make(map[string]string), Reason: strings.TrimSpace(reason)}
	if work.projectSourceFile() == "" {
		baseline.Warning = missingProjectSource
	}
	remaining := int64(maxWorkTotalBytes)
	for _, path := range paths {
		hash, status := workSourceHash(root, path, &remaining)
		if status != "" {
			return baseline, fmt.Errorf("%s：%s", path, (WorkSourceIssue{Status: status}).description())
		}
		baseline.Files[path] = hash
	}
	latest, err := readWorkFile(location.runtime)
	if err != nil {
		return baseline, err
	}
	if latest == nil || latest.cardSHA256() != baseline.CardSHA256 {
		return baseline, errors.New("确认期间工作卡已修改，请重新核对后重试")
	}
	baseline.ConfirmedAt = time.Now().UTC().Format(time.RFC3339)
	data, err := json.MarshalIndent(baseline, "", "  ")
	if err != nil {
		return baseline, err
	}
	if len(data) > maxBaselineBytes {
		return baseline, errors.New("基线过长，请缩短确认说明")
	}
	f, err := os.CreateTemp(location.runtime, ".current-work-baseline-*")
	if err != nil {
		return baseline, err
	}
	defer os.Remove(f.Name())
	_, writeErr := f.Write(data)
	if writeErr == nil {
		writeErr = f.Sync()
	}
	if err := errors.Join(writeErr, f.Close()); err != nil {
		return baseline, err
	}
	return baseline, os.Rename(f.Name(), filepath.Join(location.runtime, workBaselineName))
}

func (w CurrentWork) ReviewBriefing() string {
	var b strings.Builder
	b.WriteString("## 当前工作待复核\n\n")
	fmt.Fprintf(&b, "- 上次记录的重点 %s。来源 %s。\n", w.Focus, w.Source)
	for _, issue := range w.SourceReview {
		fmt.Fprintf(&b, "- %s：%s\n", issue.Path, issue.description())
	}
	if next := w.Next; next != nil {
		fmt.Fprintf(&b, "- 受影响的动作 %s（%s）。核对来源后写回 %s。\n", next.Action, next.TaskID, next.WriteBack)
		fmt.Fprintf(&b, "- 上次安排的依据 %s。\n", next.Reason)
	}
	for _, item := range w.Waiting {
		fmt.Fprintf(&b, "- 上次记录的等待 %s（%s）。满足后，%s\n", item.Condition, item.TaskID, item.Resume)
	}
	b.WriteString("- 回到以上文件和工作卡复核。核实安排后运行 `aipmc brief confirm`。\n")
	return b.String()
}
